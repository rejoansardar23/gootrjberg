// Package f08 implements R01-F08 Font Subset Cache with deterministic glyph deduplication,
// SHA-256 subset digesting, durable artifact caching, strict auth, and tenant isolation.
package f08

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/engine"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	TableName = "prod_f08_font_subsets"
	FeatureID = "R01-F08"
)

// SubsetRequest is the strict JSON payload for creating or updating a font subset cache entry.
type SubsetRequest struct {
	FontFamily      string `json:"font_family"`
	SampleText      string `json:"sample_text"`
	OriginalBytes   int64  `json:"original_bytes"`
	Format          string `json:"format"`
	ExpectedVersion int64  `json:"expected_version,omitempty"`
}

// SubsetRecord is the persisted font subset cache entry.
type SubsetRecord struct {
	ID            string  `json:"id"`
	TenantID      string  `json:"tenant_id"`
	Version       int64   `json:"version"`
	FontFamily    string  `json:"font_family"`
	Format        string  `json:"format"`
	UniqueGlyphs  int     `json:"unique_glyphs"`
	GlyphCodepts  []int   `json:"glyph_codepoints"`
	SubsetSHA256  string  `json:"subset_sha256"`
	OriginalBytes int64   `json:"original_bytes"`
	SubsetBytes   int64   `json:"subset_bytes"`
	ReductionPct  float64 `json:"reduction_pct"`
	CacheStatus   string  `json:"cache_status"`
	ArtifactSHA   string  `json:"artifact_sha256,omitempty"`
	LatencyMs     int64   `json:"latency_ms"`
	CreatedAt     string  `json:"created_at"`
	UpdatedAt     string  `json:"updated_at"`
}

// Handler serves CRUD and downloadable artifact routes for R01-F08.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler constructs a wired R01-F08 handler.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

func computeSubset(fontFamily, format, sampleText string, originalBytes int64) ([]int, string, int64, float64) {
	seen := make(map[rune]struct{})
	for _, r := range sampleText {
		if utf8.ValidRune(r) {
			seen[r] = struct{}{}
		}
	}
	codepoints := make([]int, 0, len(seen))
	for r := range seen {
		codepoints = append(codepoints, int(r))
	}
	sort.Ints(codepoints)

	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|%s|%v", strings.ToLower(fontFamily), strings.ToUpper(format), codepoints)
	digest := hex.EncodeToString(h.Sum(nil))

	subsetBytes := int64(1200 + len(codepoints)*148)
	if subsetBytes > originalBytes {
		subsetBytes = originalBytes
	}
	reduction := 0.0
	if originalBytes > 0 {
		reduction = float64(originalBytes-subsetBytes) / float64(originalBytes) * 100.0
	}
	return codepoints, digest, subsetBytes, reduction
}

func validateReq(req *SubsetRequest) error {
	req.FontFamily = strings.TrimSpace(req.FontFamily)
	req.Format = strings.ToUpper(strings.TrimSpace(req.Format))
	if req.Format == "" {
		req.Format = "WOFF2"
	}
	if req.FontFamily == "" || len(req.FontFamily) > 120 {
		return errors.New("font_family is required (1..120 chars)")
	}
	if strings.TrimSpace(req.SampleText) == "" {
		return errors.New("sample_text is required")
	}
	if req.OriginalBytes <= 0 || req.OriginalBytes > 100_000_000 {
		return errors.New("original_bytes must be between 1 and 100000000")
	}
	switch req.Format {
	case "WOFF2", "TTF", "OTF":
	default:
		return errors.New("format must be WOFF2, TTF, or OTF")
	}
	return nil
}

// ServeCreate creates a durable font subset cache entry and persists its PDF proof artifact.
func (h *Handler) ServeCreate(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	princ, gErr := h.guard.Authenticate(r.Context(), r, "admin", "operator", "writer")
	if gErr != nil {
		prodruntime.WriteJSON(w, gErr.StatusCode, map[string]any{"error": gErr.Message})
		return
	}
	if !h.res.AllowRate(princ.TenantID) {
		prodruntime.WriteJSON(w, http.StatusTooManyRequests, map[string]any{"error": "rate limit exceeded"})
		return
	}

	var req SubsetRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req)
	if err != nil {
		prodruntime.WriteJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if err := validateReq(&req); err != nil {
		prodruntime.WriteJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	reqHash := prodruntime.ComputeRequestHash(rawBody)
	if idemKey != "" {
		rec, iErr := h.store.CheckIdempotency(r.Context(), princ.TenantID, FeatureID, idemKey, reqHash)
		if errors.Is(iErr, db.ErrConflict) {
			prodruntime.WriteJSON(w, http.StatusConflict, map[string]any{"error": "idempotency key reused with different payload"})
			return
		}
		if iErr == nil && rec != nil {
			prodruntime.WriteJSONReplay(w, rec.StatusCode, rec.ResponseJSON)
			return
		}
	}

	codepoints, digest, subsetBytes, reduction := computeSubset(req.FontFamily, req.Format, req.SampleText, req.OriginalBytes)
	id := fmt.Sprintf("f08-%s", digest[:12])

	pages := [][]string{{
		fmt.Sprintf("Font Subset Cache Proof (%s)", req.Format),
		fmt.Sprintf("Font Family: %s", req.FontFamily),
		fmt.Sprintf("Unique Glyphs: %d", len(codepoints)),
		fmt.Sprintf("Subset SHA-256: %s", digest),
		fmt.Sprintf("Size: %d -> %d bytes (%.2f%% saved)", req.OriginalBytes, subsetBytes, reduction),
	}}
	pdfBytes, err := engine.BuildPDF(pages, engine.PDFOptions{
		Title:             fmt.Sprintf("Font Subset Proof: %s", req.FontFamily),
		Author:            "Gootrjberg R01-F08",
		DeterministicSeed: digest,
	})
	if err != nil {
		prodruntime.WriteJSON(w, http.StatusInternalServerError, map[string]any{"error": "pdf generation failed"})
		return
	}
	art, err := h.store.SaveArtifact(princ.TenantID, FeatureID, id, fmt.Sprintf("%s-subset.pdf", id), "application/pdf", pdfBytes)
	if err != nil {
		prodruntime.WriteJSON(w, http.StatusInternalServerError, map[string]any{"error": "artifact save failed"})
		return
	}

	now := time.Now().UTC().Format(time.RFC3339Nano)
	rec := SubsetRecord{
		ID:            id,
		TenantID:      princ.TenantID,
		Version:       1,
		FontFamily:    req.FontFamily,
		Format:        req.Format,
		UniqueGlyphs:  len(codepoints),
		GlyphCodepts:  codepoints,
		SubsetSHA256:  digest,
		OriginalBytes: req.OriginalBytes,
		SubsetBytes:   subsetBytes,
		ReductionPct:  reduction,
		CacheStatus:   "WARM",
		ArtifactSHA:   art.SHA256,
		LatencyMs:     time.Since(start).Milliseconds(),
		CreatedAt:     now,
		UpdatedAt:     now,
	}

	row, err := h.store.CreateRow(r.Context(), TableName, princ.TenantID, id, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteJSON(w, http.StatusConflict, map[string]any{"error": "font subset entry already exists"})
		return
	}
	if err != nil {
		prodruntime.WriteJSON(w, http.StatusInternalServerError, map[string]any{"error": "create failed"})
		return
	}
	rec.Version = row.Version

	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    fmt.Sprintf("u-%s-%d", id, time.Now().UnixNano()),
		TenantID:   princ.TenantID,
		FeatureID:  FeatureID,
		ActorID:    princ.ActorID,
		Units:      1,
		CostMicros: 150,
		TraceID:    digest[:16],
	})

	body, _ := json.Marshal(rec)
	if idemKey != "" {
		_ = h.store.SaveIdempotency(r.Context(), db.IdempotencyRecord{
			TenantID:     princ.TenantID,
			Scope:        FeatureID,
			Key:          idemKey,
			RequestHash:  reqHash,
			StatusCode:   http.StatusCreated,
			ResponseJSON: body,
		})
	}
	prodruntime.WriteJSON(w, http.StatusCreated, rec)
}

// ServeList lists active font subset cache entries for the authenticated tenant.
func (h *Handler) ServeList(w http.ResponseWriter, r *http.Request) {
	princ, gErr := h.guard.Authenticate(r.Context(), r, "admin", "operator", "writer", "reader")
	if gErr != nil {
		prodruntime.WriteJSON(w, gErr.StatusCode, map[string]any{"error": gErr.Message})
		return
	}
	rows, err := h.store.ListRows(r.Context(), TableName, princ.TenantID)
	if err != nil {
		prodruntime.WriteJSON(w, http.StatusInternalServerError, map[string]any{"error": "list failed"})
		return
	}
	items := make([]SubsetRecord, 0, len(rows))
	for _, row := range rows {
		var rec SubsetRecord
		if json.Unmarshal(row.Payload, &rec) == nil {
			rec.Version = row.Version
			items = append(items, rec)
		}
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"items": items, "count": len(items)})
}

// ServeGet retrieves a single font subset cache entry or streams its PDF artifact when ?download=true.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request, id string) {
	princ, gErr := h.guard.Authenticate(r.Context(), r, "admin", "operator", "writer", "reader")
	if gErr != nil {
		prodruntime.WriteJSON(w, gErr.StatusCode, map[string]any{"error": gErr.Message})
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, princ.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	if err != nil {
		prodruntime.WriteJSON(w, http.StatusInternalServerError, map[string]any{"error": "get failed"})
		return
	}
	if r.URL.Query().Get("download") == "true" {
		prodruntime.ServeArtifactDownload(w, h.store, princ.TenantID, FeatureID, id)
		return
	}
	var rec SubsetRecord
	_ = json.Unmarshal(row.Payload, &rec)
	rec.Version = row.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeUpdate updates a font subset entry with optimistic locking (expected_version).
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request, id string) {
	start := time.Now()
	princ, gErr := h.guard.Authenticate(r.Context(), r, "admin", "operator", "writer")
	if gErr != nil {
		prodruntime.WriteJSON(w, gErr.StatusCode, map[string]any{"error": gErr.Message})
		return
	}
	var req SubsetRequest
	if _, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req); err != nil {
		prodruntime.WriteJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if err := validateReq(&req); err != nil {
		prodruntime.WriteJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if req.ExpectedVersion <= 0 {
		prodruntime.WriteJSON(w, http.StatusBadRequest, map[string]any{"error": "expected_version must be >= 1"})
		return
	}
	existing, err := h.store.GetRow(r.Context(), TableName, princ.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	if err != nil {
		prodruntime.WriteJSON(w, http.StatusInternalServerError, map[string]any{"error": "lookup failed"})
		return
	}
	var prev SubsetRecord
	_ = json.Unmarshal(existing.Payload, &prev)

	codepoints, digest, subsetBytes, reduction := computeSubset(req.FontFamily, req.Format, req.SampleText, req.OriginalBytes)
	prev.FontFamily = req.FontFamily
	prev.Format = req.Format
	prev.UniqueGlyphs = len(codepoints)
	prev.GlyphCodepts = codepoints
	prev.SubsetSHA256 = digest
	prev.OriginalBytes = req.OriginalBytes
	prev.SubsetBytes = subsetBytes
	prev.ReductionPct = reduction
	prev.LatencyMs = time.Since(start).Milliseconds()
	prev.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)

	updated, err := h.store.UpdateRow(r.Context(), TableName, princ.TenantID, id, req.ExpectedVersion, prev)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteJSON(w, http.StatusConflict, map[string]any{"error": "version conflict"})
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	if err != nil {
		prodruntime.WriteJSON(w, http.StatusInternalServerError, map[string]any{"error": "update failed"})
		return
	}
	prev.Version = updated.Version
	prodruntime.WriteJSON(w, http.StatusOK, prev)
}

// ServeDelete soft-deletes a font subset entry without refunding immutable usage.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request, id string) {
	princ, gErr := h.guard.Authenticate(r.Context(), r, "admin")
	if gErr != nil {
		prodruntime.WriteJSON(w, gErr.StatusCode, map[string]any{"error": gErr.Message})
		return
	}
	err := h.store.SoftDeleteRow(r.Context(), TableName, princ.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}
	if err != nil {
		prodruntime.WriteJSON(w, http.StatusInternalServerError, map[string]any{"error": "delete failed"})
		return
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": id, "deleted": true})
}
