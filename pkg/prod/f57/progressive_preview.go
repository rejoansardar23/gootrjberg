// Package f57 implements the production Gootrjberg feature module.
package f57

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/engine"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName implements the TableName contract for this production package.
	TableName = "gootrjberg_preview_streams_f57"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.progressive_page_by_page_streaming_preview.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/progressive-preview"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F57"

	defaultPreviewFormat = "svg"
	defaultThumbnailW    = 480
	minThumbnailW        = 160
	maxThumbnailW        = 1920
	degradedMaxThumbW    = 320
	minPages             = 1
	maxPages             = 200
)

var allowedFormats = map[string]bool{
	"svg":       true,
	"webp-meta": true,
	"png-meta":  true,
}

var htmlTagRE = regexp.MustCompile(`<[^>]*>`)

var xmlEscaper = strings.NewReplacer(
	"&", "&amp;",
	"<", "&lt;",
	">", "&gt;",
	`"`, "&quot;",
	"'", "&apos;",
)

// PageFrame captures a single progressively rendered preview frame.
type PageFrame struct {
	PageNumber     int     `json:"page_number"`
	WidthPX        int     `json:"width_px"`
	HeightPX       int     `json:"height_px"`
	Format         string  `json:"format"`
	FrameSHA256    string  `json:"frame_sha256"`
	PreviewDataURI string  `json:"preview_data_uri"`
	ByteSize       int     `json:"byte_size"`
	RenderedMS     float64 `json:"rendered_ms"`
}

// CreateRequest defines the strict progressive page-by-page streaming preview request.
type CreateRequest struct {
	DocumentTitle    string   `json:"document_title"`
	Pages            []string `json:"pages"`
	PreviewFormat    string   `json:"preview_format,omitempty"`
	ThumbnailWidthPX int      `json:"thumbnail_width_px,omitempty"`
}

// UpdateRequest updates a preview stream configuration with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion  int64    `json:"expected_version"`
	DocumentTitle    string   `json:"document_title,omitempty"`
	Pages            []string `json:"pages,omitempty"`
	PreviewFormat    string   `json:"preview_format,omitempty"`
	ThumbnailWidthPX int      `json:"thumbnail_width_px,omitempty"`
}

// Record persists a progressive preview stream job and its ordered page frames.
type Record struct {
	ID               string      `json:"id"`
	TenantID         string      `json:"tenant_id"`
	ActorID          string      `json:"actor_id"`
	Version          int64       `json:"version"`
	DocumentTitle    string      `json:"document_title"`
	PreviewFormat    string      `json:"preview_format"`
	ThumbnailWidthPX int         `json:"thumbnail_width_px"`
	PageCount        int         `json:"page_count"`
	FirstPageMS      float64     `json:"first_page_ms"`
	Frames           []PageFrame `json:"frames"`
	PDFBytes         int         `json:"pdf_bytes"`
	PDFSHA256        string      `json:"pdf_sha256"`
	QPDFVerified     bool        `json:"qpdf_verified"`
	StreamSHA256     string      `json:"stream_sha256"`
	DegradedMode     bool        `json:"degraded_mode"`
	LatencyMS        float64     `json:"latency_ms"`
	CreatedAt        time.Time   `json:"created_at"`
	UpdatedAt        time.Time   `json:"updated_at"`
}

// Handler serves R01-F57 Progressive Page-by-Page Streaming Preview routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F57 with durable storage, auth guard, resilience, and SSE events.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

// ServeCreate implements the ServeCreate contract for this production package.
func (h *Handler) ServeCreate(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if !h.res.AllowRate(p.TenantID) {
		prodruntime.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "tenant rate limit exceeded")
		return
	}

	var req CreateRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, 4<<20, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}

	docTitle, pages, format, thumbW, err := normalizeAndValidateCreate(req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}

	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	reqHash := prodruntime.ComputeRequestHash(rawBody)
	if idemKey != "" {
		existing, err := h.store.CheckIdempotency(r.Context(), p.TenantID, FeatureID, idemKey, reqHash)
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", err.Error())
			return
		}
		if err != nil {
			prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
			return
		}
		if existing != nil {
			prodruntime.WriteJSONReplay(w, http.StatusOK, existing.ResponseJSON)
			return
		}
	}

	degraded := h.res.IsDegraded(p.TenantID) || h.res.IsCircuitOpen(p.TenantID)
	if degraded && thumbW > degradedMaxThumbW {
		thumbW = degradedMaxThumbW
	}

	now := time.Now().UTC()
	id := "f57-" + uuid.NewString()

	res, err := buildProgressivePreview(r.Context(), docTitle, pages, format, thumbW)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "PREVIEW_ERROR", err.Error())
		return
	}

	rec := Record{
		ID:               id,
		TenantID:         p.TenantID,
		ActorID:          p.ActorID,
		Version:          1,
		DocumentTitle:    docTitle,
		PreviewFormat:    format,
		ThumbnailWidthPX: thumbW,
		PageCount:        len(pages),
		FirstPageMS:      res.firstPageMS,
		Frames:           res.frames,
		PDFBytes:         res.pdfBytes,
		PDFSHA256:        res.pdfSHA256,
		QPDFVerified:     res.qpdfVerified,
		StreamSHA256:     res.streamSHA256,
		DegradedMode:     degraded,
		LatencyMS:        float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:        now,
		UpdatedAt:        now,
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, rec)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = row.Version

	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      int64(len(pages)),
		CostMicros: int64(len(pages)) * 120,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.publishStreamEvents(p.TenantID, id, rec)

	encoded, _ := json.Marshal(rec)
	if idemKey != "" {
		_ = h.store.SaveIdempotency(r.Context(), db.IdempotencyRecord{
			TenantID:     p.TenantID,
			Scope:        FeatureID,
			Key:          idemKey,
			RequestHash:  reqHash,
			StatusCode:   http.StatusCreated,
			ResponseJSON: encoded,
			CreatedAt:    now,
		})
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write(encoded)
}

// ServeList implements the ServeList contract for this production package.
func (h *Handler) ServeList(w http.ResponseWriter, r *http.Request) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if !h.res.AllowRate(p.TenantID) {
		prodruntime.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "tenant rate limit exceeded")
		return
	}
	rows, err := h.store.ListRows(r.Context(), TableName, p.TenantID)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	items := make([]Record, 0, len(rows))
	for _, row := range rows {
		var rec Record
		if json.Unmarshal(row.Payload, &rec) == nil {
			rec.Version = row.Version
			items = append(items, rec)
		}
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"items": items, "count": len(items)})
}

// ServeGet implements the ServeGet contract for this production package.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if !h.res.AllowRate(p.TenantID) {
		prodruntime.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "tenant rate limit exceeded")
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "preview stream not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	var rec Record
	if err := json.Unmarshal(row.Payload, &rec); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "DECODE_ERROR", err.Error())
		return
	}
	rec.Version = row.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeUpdate implements the ServeUpdate contract for this production package.
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request, id string) {
	start := time.Now()
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if !h.res.AllowRate(p.TenantID) {
		prodruntime.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "tenant rate limit exceeded")
		return
	}

	var req UpdateRequest
	if _, err := prodruntime.DecodeStrictJSON(r.Body, 4<<20, &req); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	if req.ExpectedVersion < 1 {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "expected_version must be >= 1")
		return
	}

	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "preview stream not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	var rec Record
	if err := json.Unmarshal(row.Payload, &rec); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "DECODE_ERROR", err.Error())
		return
	}

	if strings.TrimSpace(req.DocumentTitle) != "" {
		rec.DocumentTitle = strings.TrimSpace(req.DocumentTitle)
	}
	if strings.TrimSpace(req.PreviewFormat) != "" {
		rec.PreviewFormat = strings.TrimSpace(req.PreviewFormat)
	}
	if req.ThumbnailWidthPX != 0 {
		rec.ThumbnailWidthPX = req.ThumbnailWidthPX
	}

	pages := req.Pages
	if len(pages) == 0 {
		pages = make([]string, rec.PageCount)
		for i := 0; i < rec.PageCount; i++ {
			pages[i] = fmt.Sprintf("%s - Page %d of %d", rec.DocumentTitle, i+1, rec.PageCount)
		}
	}

	docTitle, validPages, format, thumbW, err := normalizeAndValidateCreate(CreateRequest{
		DocumentTitle:    rec.DocumentTitle,
		Pages:            pages,
		PreviewFormat:    rec.PreviewFormat,
		ThumbnailWidthPX: rec.ThumbnailWidthPX,
	})
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}

	degraded := h.res.IsDegraded(p.TenantID) || h.res.IsCircuitOpen(p.TenantID)
	if degraded && thumbW > degradedMaxThumbW {
		thumbW = degradedMaxThumbW
	}

	res, err := buildProgressivePreview(r.Context(), docTitle, validPages, format, thumbW)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "PREVIEW_ERROR", err.Error())
		return
	}

	rec.DocumentTitle = docTitle
	rec.PreviewFormat = format
	rec.ThumbnailWidthPX = thumbW
	rec.PageCount = len(validPages)
	rec.FirstPageMS = res.firstPageMS
	rec.Frames = res.frames
	rec.PDFBytes = res.pdfBytes
	rec.PDFSHA256 = res.pdfSHA256
	rec.QPDFVerified = res.qpdfVerified
	rec.StreamSHA256 = res.streamSHA256
	rec.DegradedMode = degraded
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", "optimistic lock conflict")
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "preview stream not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updated.Version
	h.publishStreamEvents(p.TenantID, id, rec)
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeDelete implements the ServeDelete contract for this production package.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if !h.res.AllowRate(p.TenantID) {
		prodruntime.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "tenant rate limit exceeded")
		return
	}
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "preview stream not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

// ServeEvents implements the ServeEvents contract for this production package.
func (h *Handler) ServeEvents(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if _, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "preview stream not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	evs := h.events.List(p.TenantID, id, strings.TrimSpace(r.Header.Get("Last-Event-ID")))
	prodruntime.WriteSSE(w, evs)
}

func (h *Handler) publishStreamEvents(tenantID, id string, rec Record) {
	for _, f := range rec.Frames {
		h.events.Publish(tenantID, id, prodruntime.NewCloudEvent(
			"ev-"+uuid.NewString(),
			EventSource,
			EventType,
			id,
			tenantID,
			map[string]any{
				"phase":            "page_frame",
				"version":          rec.Version,
				"page_number":      f.PageNumber,
				"total_pages":      rec.PageCount,
				"width_px":         f.WidthPX,
				"height_px":        f.HeightPX,
				"format":           f.Format,
				"frame_sha256":     f.FrameSHA256,
				"preview_data_uri": f.PreviewDataURI,
				"byte_size":        f.ByteSize,
				"rendered_ms":      f.RenderedMS,
			},
		))
	}
	h.events.Publish(tenantID, id, prodruntime.NewCloudEvent(
		"ev-"+uuid.NewString(),
		EventSource,
		EventType,
		id,
		tenantID,
		map[string]any{
			"phase":         "stream_complete",
			"version":       rec.Version,
			"page_count":    rec.PageCount,
			"first_page_ms": rec.FirstPageMS,
			"pdf_bytes":     rec.PDFBytes,
			"pdf_sha256":    rec.PDFSHA256,
			"qpdf_verified": rec.QPDFVerified,
			"stream_sha256": rec.StreamSHA256,
			"degraded_mode": rec.DegradedMode,
		},
	))
}

func normalizeAndValidateCreate(req CreateRequest) (string, []string, string, int, error) {
	title := strings.TrimSpace(req.DocumentTitle)
	if title == "" {
		return "", nil, "", 0, errors.New("document_title is required")
	}
	if len(req.Pages) < minPages || len(req.Pages) > maxPages {
		return "", nil, "", 0, fmt.Errorf("pages must contain between %d and %d entries", minPages, maxPages)
	}
	pages := make([]string, len(req.Pages))
	copy(pages, req.Pages)

	format := strings.TrimSpace(req.PreviewFormat)
	if format == "" {
		format = defaultPreviewFormat
	}
	if !allowedFormats[format] {
		return "", nil, "", 0, fmt.Errorf("unsupported preview_format %q (allowed: svg, webp-meta, png-meta)", format)
	}

	thumbW := req.ThumbnailWidthPX
	if thumbW == 0 {
		thumbW = defaultThumbnailW
	}
	if thumbW < minThumbnailW || thumbW > maxThumbnailW {
		return "", nil, "", 0, fmt.Errorf("thumbnail_width_px must be between %d and %d", minThumbnailW, maxThumbnailW)
	}

	return title, pages, format, thumbW, nil
}

type previewResult struct {
	frames       []PageFrame
	firstPageMS  float64
	pdfBytes     int
	pdfSHA256    string
	qpdfVerified bool
	streamSHA256 string
}

func buildProgressivePreview(ctx context.Context, title string, pages []string, format string, thumbW int) (previewResult, error) {
	pdfPages := make([][]string, len(pages))
	for i, raw := range pages {
		plain := stripHTMLTags(raw)
		lines := wrapSnippetLines(plain, 80, 40)
		if len(lines) == 0 {
			lines = []string{fmt.Sprintf("Page %d", i+1)}
		}
		pdfPages[i] = append([]string{
			fmt.Sprintf("Document: %s", title),
			fmt.Sprintf("Page %d of %d", i+1, len(pages)),
		}, lines...)
	}

	pdfData, err := engine.BuildPDF(pdfPages, engine.PDFOptions{
		Title:   title,
		Subject: fmt.Sprintf("R01-F57 Progressive Preview (%d pages)", len(pages)),
	})
	if err != nil {
		return previewResult{}, fmt.Errorf("build pdf: %w", err)
	}
	checkRes, err := engine.RunQPDFCheck(ctx, pdfData)
	if err != nil {
		return previewResult{}, fmt.Errorf("qpdf check failed: %w", err)
	}
	pdfSum := sha256.Sum256(pdfData)
	pdfSHA := hex.EncodeToString(pdfSum[:])

	// A4 aspect ratio (595.28 x 841.89)
	thumbH := int(math.Round(float64(thumbW) * 841.89 / 595.28))
	frames := make([]PageFrame, 0, len(pages))
	streamHash := sha256.New()
	streamHash.Write([]byte(pdfSHA))

	var firstPageMS float64
	for i, raw := range pages {
		pStart := time.Now()
		pageNum := i + 1
		plain := stripHTMLTags(raw)
		snippet := wrapSnippetLines(plain, 42, 6)
		svg := renderPageSVG(title, pageNum, len(pages), thumbW, thumbH, snippet)

		var payload []byte
		var dataURI string
		if format == "svg" {
			payload = []byte(svg)
			dataURI = "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString(payload)
		} else {
			meta := map[string]any{
				"format":      format,
				"page_number": pageNum,
				"width_px":    thumbW,
				"height_px":   thumbH,
				"svg":         svg,
			}
			metaBytes, _ := json.Marshal(meta)
			payload = metaBytes
			dataURI = "data:application/json;base64," + base64.StdEncoding.EncodeToString(payload)
		}

		fSum := sha256.Sum256(payload)
		fSHA := hex.EncodeToString(fSum[:])
		renderedMS := float64(time.Since(pStart).Microseconds()) / 1000.0
		if i == 0 {
			firstPageMS = renderedMS
		}
		streamHash.Write([]byte("|"))
		streamHash.Write([]byte(fSHA))

		frames = append(frames, PageFrame{
			PageNumber:     pageNum,
			WidthPX:        thumbW,
			HeightPX:       thumbH,
			Format:         format,
			FrameSHA256:    fSHA,
			PreviewDataURI: dataURI,
			ByteSize:       len(payload),
			RenderedMS:     renderedMS,
		})
	}

	return previewResult{
		frames:       frames,
		firstPageMS:  firstPageMS,
		pdfBytes:     len(pdfData),
		pdfSHA256:    pdfSHA,
		qpdfVerified: checkRes.Valid,
		streamSHA256: hex.EncodeToString(streamHash.Sum(nil)),
	}, nil
}

func renderPageSVG(title string, pageNum, totalPages, w, h int, lines []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="%d" height="%d" viewBox="0 0 %d %d">`, w, h, w, h)
	fmt.Fprintf(&b, `<rect width="%d" height="%d" fill="#ffffff" stroke="#d1d5db" stroke-width="1"/>`, w, h)
	fmt.Fprintf(&b, `<text x="16" y="28" font-family="sans-serif" font-size="14" font-weight="bold" fill="#111827">%s</text>`, xmlEscaper.Replace(truncateRunes(title, 36)))
	fmt.Fprintf(&b, `<text x="16" y="48" font-family="sans-serif" font-size="11" fill="#6b7280">Page %d / %d</text>`, pageNum, totalPages)
	fmt.Fprintf(&b, `<line x1="16" y1="58" x2="%d" y2="58" stroke="#e5e7eb" stroke-width="1"/>`, w-16)
	y := 80
	for _, line := range lines {
		if y > h-20 {
			break
		}
		fmt.Fprintf(&b, `<text x="16" y="%d" font-family="monospace" font-size="11" fill="#374151">%s</text>`, y, xmlEscaper.Replace(line))
		y += 18
	}
	b.WriteString(`</svg>`)
	return b.String()
}

func stripHTMLTags(input string) string {
	s := htmlTagRE.ReplaceAllString(input, " ")
	fields := strings.Fields(s)
	return strings.Join(fields, " ")
}

func wrapSnippetLines(text string, maxChars, maxLines int) []string {
	words := strings.Fields(text)
	if len(words) == 0 {
		return nil
	}
	lines := make([]string, 0, maxLines)
	cur := words[0]
	for _, w := range words[1:] {
		if len([]rune(cur))+1+len([]rune(w)) <= maxChars {
			cur += " " + w
		} else {
			lines = append(lines, cur)
			if len(lines) >= maxLines {
				return lines
			}
			cur = w
		}
	}
	if len(lines) < maxLines {
		lines = append(lines, cur)
	}
	return lines
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}
