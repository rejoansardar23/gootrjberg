// Package f54 implements the R01-F54 EPUB 3 dual-output publishing pipeline (EPUB 3.3 + PDF/X).
package f54

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/engine"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName is the durable store table name for R01-F54 publication records.
	TableName = "gootrjberg_epub_publications_f54"
	// EventType is the CloudEvents type emitted by R01-F54.
	EventType = "com.signet.r01.epub_3_dual_output_publishing_pipeline.v1"
	// EventSource is the HTTP route prefix and CloudEvents source for R01-F54.
	EventSource = "/api/v2/gootrjberg/epub-dual-publish"
	// FeatureID identifies the R01-F54 feature in usage ledgers and idempotency records.
	FeatureID = "R01-F54"

	maxChapters = 200
)

var allowedLayoutModes = map[string]bool{
	"reflowable": true,
	"fixed":      true,
}

// Chapter represents a single publication chapter rendered to both EPUB 3 XHTML and PDF/X.
type Chapter struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

// CreateRequest defines the dual-output EPUB 3 + PDF/X publishing request.
type CreateRequest struct {
	Title      string    `json:"title"`
	Author     string    `json:"author,omitempty"`
	Language   string    `json:"language,omitempty"`
	LayoutMode string    `json:"layout_mode,omitempty"`
	EmbedFonts bool      `json:"embed_fonts,omitempty"`
	Chapters   []Chapter `json:"chapters"`
}

// UpdateRequest updates a publication with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64     `json:"expected_version"`
	Title           string    `json:"title,omitempty"`
	Author          string    `json:"author,omitempty"`
	Language        string    `json:"language,omitempty"`
	LayoutMode      string    `json:"layout_mode,omitempty"`
	EmbedFonts      *bool     `json:"embed_fonts,omitempty"`
	Chapters        []Chapter `json:"chapters,omitempty"`
}

// Record persists a dual-output EPUB 3 + PDF/X publication artifact.
type Record struct {
	ID                 string    `json:"id"`
	TenantID           string    `json:"tenant_id"`
	ActorID            string    `json:"actor_id"`
	Version            int64     `json:"version"`
	Title              string    `json:"title"`
	Author             string    `json:"author"`
	Language           string    `json:"language"`
	LayoutMode         string    `json:"layout_mode"`
	EmbedFonts         bool      `json:"embed_fonts"`
	Chapters           []Chapter `json:"chapters"`
	ChapterCount       int       `json:"chapter_count"`
	EPUBEntries        []string  `json:"epub_entries"`
	EPUBBytes          int       `json:"epub_bytes"`
	EPUBSHA256         string    `json:"epub_sha256"`
	EPUBValidStructure bool      `json:"epub_valid_structure"`
	PDFBytes           int       `json:"pdf_bytes"`
	PDFSHA256          string    `json:"pdf_sha256"`
	QPDFVerified       bool      `json:"qpdf_verified"`
	QPDFEngine         string    `json:"qpdf_engine"`
	DegradedMode       bool      `json:"degraded_mode"`
	LatencyMS          float64   `json:"latency_ms"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// Handler serves R01-F54 EPUB 3 Dual-Output Publishing Pipeline routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F54 with durable storage, auth guard, resilience, and CloudEvents.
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
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, 2<<20, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	norm, err := normalizeCreate(req)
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
	effectiveEmbedFonts := norm.EmbedFonts && !degraded

	now := time.Now().UTC()
	id := "f54-" + uuid.NewString()
	artifacts, err := buildDualOutput(r.Context(), id, norm.Title, norm.Author, norm.Language, norm.LayoutMode, norm.Chapters, now)
	if err != nil {
		h.res.RecordFailure(p.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "DUAL_PUBLISH_ERROR", err.Error())
		return
	}
	h.res.RecordSuccess(p.TenantID)

	rec := Record{
		ID:                 id,
		TenantID:           p.TenantID,
		ActorID:            p.ActorID,
		Version:            1,
		Title:              norm.Title,
		Author:             norm.Author,
		Language:           norm.Language,
		LayoutMode:         norm.LayoutMode,
		EmbedFonts:         effectiveEmbedFonts,
		Chapters:           norm.Chapters,
		ChapterCount:       len(norm.Chapters),
		EPUBEntries:        artifacts.epubEntries,
		EPUBBytes:          len(artifacts.epubBytes),
		EPUBSHA256:         artifacts.epubSHA,
		EPUBValidStructure: artifacts.epubValid,
		PDFBytes:           len(artifacts.pdfBytes),
		PDFSHA256:          artifacts.pdfSHA,
		QPDFVerified:       artifacts.qpdfCheck.Valid,
		QPDFEngine:         artifacts.qpdfCheck.Engine,
		DegradedMode:       degraded,
		LatencyMS:          float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:          now,
		UpdatedAt:          now,
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, rec)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = row.Version
	if _, err := h.store.SaveArtifact(p.TenantID, "f54", rec.ID, rec.ID+".epub", "application/epub+zip", artifacts.epubBytes); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ARTIFACT_ERROR", err.Error())
		return
	}

	units := int64(len(norm.Chapters))
	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      units,
		CostMicros: units * 250,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"action":        "epub.dual.published",
		"record_id":     rec.ID,
		"chapter_count": rec.ChapterCount,
		"epub_sha256":   rec.EPUBSHA256,
		"pdf_sha256":    rec.PDFSHA256,
		"qpdf_verified": rec.QPDFVerified,
	}))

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
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"items": items,
		"count": len(items),
	})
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
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, strings.TrimSpace(id))
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "publication record not found")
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
	if r.URL.Query().Get("download") == "true" {
		prodruntime.ServeArtifactDownload(w, h.store, p.TenantID, "f54", rec.ID)
		return
	}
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
	if _, err := prodruntime.DecodeStrictJSON(r.Body, 2<<20, &req); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	if req.ExpectedVersion <= 0 {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "expected_version must be >= 1")
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, strings.TrimSpace(id))
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "publication record not found")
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

	if strings.TrimSpace(req.Title) != "" {
		rec.Title = strings.TrimSpace(req.Title)
	}
	if strings.TrimSpace(req.Author) != "" {
		rec.Author = strings.TrimSpace(req.Author)
	}
	if strings.TrimSpace(req.Language) != "" {
		rec.Language = strings.TrimSpace(req.Language)
	}
	if strings.TrimSpace(req.LayoutMode) != "" {
		mode := strings.ToLower(strings.TrimSpace(req.LayoutMode))
		if !allowedLayoutModes[mode] {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "layout_mode must be reflowable or fixed")
			return
		}
		rec.LayoutMode = mode
	}
	if req.EmbedFonts != nil {
		rec.EmbedFonts = *req.EmbedFonts
	}
	if len(req.Chapters) > 0 {
		chs, vErr := validateChapters(req.Chapters)
		if vErr != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", vErr.Error())
			return
		}
		rec.Chapters = chs
		rec.ChapterCount = len(chs)
	}

	now := time.Now().UTC()
	artifacts, err := buildDualOutput(r.Context(), rec.ID, rec.Title, rec.Author, rec.Language, rec.LayoutMode, rec.Chapters, now)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "DUAL_PUBLISH_ERROR", err.Error())
		return
	}
	rec.Version = req.ExpectedVersion + 1
	rec.EPUBEntries = artifacts.epubEntries
	rec.EPUBBytes = len(artifacts.epubBytes)
	rec.EPUBSHA256 = artifacts.epubSHA
	rec.EPUBValidStructure = artifacts.epubValid
	rec.PDFBytes = len(artifacts.pdfBytes)
	rec.PDFSHA256 = artifacts.pdfSHA
	rec.QPDFVerified = artifacts.qpdfCheck.Valid
	rec.QPDFEngine = artifacts.qpdfCheck.Engine
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = now

	updatedRow, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, rec.ID, req.ExpectedVersion, rec)
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
			return
		}
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "publication record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updatedRow.Version
	if _, err := h.store.SaveArtifact(p.TenantID, "f54", rec.ID, rec.ID+".epub", "application/epub+zip", artifacts.epubBytes); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ARTIFACT_ERROR", err.Error())
		return
	}

	h.events.Publish(p.TenantID, rec.ID, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, rec.ID, p.TenantID, map[string]any{
		"action":    "epub.dual.updated",
		"record_id": rec.ID,
		"version":   rec.Version,
	}))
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
	// Soft-delete target record only; immutable prod_usage_ledger is NEVER refunded.
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, strings.TrimSpace(id)); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "publication record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	_ = h.store.DeleteArtifact(p.TenantID, "f54", strings.TrimSpace(id))
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"id":      strings.TrimSpace(id),
		"deleted": true,
	})
}

// ServeEvents streams CloudEvents for the given publication record over SSE.
func (h *Handler) ServeEvents(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, strings.TrimSpace(id))
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "publication record not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	var rec Record
	_ = json.Unmarshal(row.Payload, &rec)

	ev := prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, rec.ID, p.TenantID, map[string]any{
		"status":        "published",
		"epub_sha256":   rec.EPUBSHA256,
		"pdf_sha256":    rec.PDFSHA256,
		"qpdf_verified": rec.QPDFVerified,
		"chapter_count": rec.ChapterCount,
	})
	prodruntime.WriteSafeSSEEvents(w, []prodruntime.CloudEvent{ev})
}

type dualOutputArtifacts struct {
	epubBytes   []byte
	epubSHA     string
	epubEntries []string
	epubValid   bool
	pdfBytes    []byte
	pdfSHA      string
	qpdfCheck   engine.QPDFCheckResult
}

func buildDualOutput(ctx context.Context, bookID, title, author, lang, layoutMode string, chapters []Chapter, ts time.Time) (dualOutputArtifacts, error) {
	epubBytes, entries, err := BuildEPUB3(bookID, title, author, lang, layoutMode, chapters, ts)
	if err != nil {
		return dualOutputArtifacts{}, err
	}
	validEPUB := VerifyEPUB3Structure(epubBytes)

	pages := make([][]string, 0, len(chapters))
	for i, ch := range chapters {
		lines := []string{
			fmt.Sprintf("Chapter %d: %s", i+1, ch.Title),
			fmt.Sprintf("Layout: %s | Language: %s", layoutMode, lang),
		}
		for _, ln := range strings.Split(ch.Body, "\n") {
			if t := strings.TrimSpace(ln); t != "" {
				lines = append(lines, t)
			}
		}
		pages = append(pages, lines)
	}
	pdfBytes, err := engine.BuildPDF(pages, engine.PDFOptions{
		Title:       title,
		Author:      author,
		Subject:     "EPUB 3 Dual-Output Print Edition",
		PDFXProfile: "PDF/X-6:2020",
	})
	if err != nil {
		return dualOutputArtifacts{}, err
	}
	qpdfRes, err := engine.RunQPDFCheck(ctx, pdfBytes)
	if err != nil {
		return dualOutputArtifacts{}, err
	}
	epubSum := sha256.Sum256(epubBytes)
	pdfSum := sha256.Sum256(pdfBytes)
	return dualOutputArtifacts{
		epubBytes:   epubBytes,
		epubSHA:     hex.EncodeToString(epubSum[:]),
		epubEntries: entries,
		epubValid:   validEPUB,
		pdfBytes:    pdfBytes,
		pdfSHA:      hex.EncodeToString(pdfSum[:]),
		qpdfCheck:   qpdfRes,
	}, nil
}

// BuildEPUB3 generates a standards-compliant EPUB 3.3 ZIP archive with uncompressed first mimetype entry,
// META-INF/container.xml, OEBPS/content.opf, OEBPS/nav.xhtml, OEBPS/toc.ncx, and chapter XHTML files.
func BuildEPUB3(bookID, title, author, lang, layoutMode string, chapters []Chapter, ts time.Time) ([]byte, []string, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	entries := make([]string, 0, 5+len(chapters))

	// 1. EPUB 3 spec requires uncompressed "mimetype" as the very first ZIP entry.
	mh := &zip.FileHeader{
		Name:     "mimetype",
		Method:   zip.Store,
		Modified: ts,
	}
	mw, err := zw.CreateHeader(mh)
	if err != nil {
		return nil, nil, err
	}
	if _, err := mw.Write([]byte("application/epub+zip")); err != nil {
		return nil, nil, err
	}
	entries = append(entries, "mimetype")

	addDeflated := func(name, content string) error {
		fh := &zip.FileHeader{
			Name:     name,
			Method:   zip.Deflate,
			Modified: ts,
		}
		fw, err := zw.CreateHeader(fh)
		if err != nil {
			return err
		}
		if _, err := fw.Write([]byte(content)); err != nil {
			return err
		}
		entries = append(entries, name)
		return nil
	}

	// 2. META-INF/container.xml
	containerXML := `<?xml version="1.0" encoding="UTF-8"?>
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles>
    <rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/>
  </rootfiles>
</container>`
	if err := addDeflated("META-INF/container.xml", containerXML); err != nil {
		return nil, nil, err
	}

	// 3. Chapter XHTML files + manifest/spine/nav/ncx entries
	var manifestItems, spineItems, navItems, ncxPoints strings.Builder
	for i, ch := range chapters {
		chFile := fmt.Sprintf("chapter_%03d.xhtml", i+1)
		chID := fmt.Sprintf("ch%03d", i+1)
		escTitle := html.EscapeString(ch.Title)
		escBody := html.EscapeString(ch.Body)
		chXHTML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE html>
<html xmlns="http://www.w3.org/1999/xhtml" xml:lang="%s" lang="%s">
<head><title>%s</title></head>
<body><section><h1>%s</h1><p>%s</p></section></body>
</html>`, html.EscapeString(lang), html.EscapeString(lang), escTitle, escTitle, escBody)
		if err := addDeflated("OEBPS/"+chFile, chXHTML); err != nil {
			return nil, nil, err
		}
		fmt.Fprintf(&manifestItems, `    <item id="%s" href="%s" media-type="application/xhtml+xml"/>`+"\n", chID, chFile)
		fmt.Fprintf(&spineItems, `    <itemref idref="%s"/>`+"\n", chID)
		fmt.Fprintf(&navItems, `      <li><a href="%s">%s</a></li>`+"\n", chFile, escTitle)
		fmt.Fprintf(&ncxPoints, `    <navPoint id="np-%d" playOrder="%d"><navLabel><text>%s</text></navLabel><content src="%s"/></navPoint>`+"\n", i+1, i+1, escTitle, chFile)
	}

	// 4. OEBPS/nav.xhtml (EPUB 3 Navigation Document)
	navXHTML := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE html>
<html xmlns="http://www.w3.org/1999/xhtml" xmlns:epub="http://www.idpf.org/2007/ops" xml:lang="%s">
<head><title>Table of Contents</title></head>
<body>
  <nav epub:type="toc" id="toc">
    <h1>Table of Contents</h1>
    <ol>
%s    </ol>
  </nav>
</body>
</html>`, html.EscapeString(lang), navItems.String())
	if err := addDeflated("OEBPS/nav.xhtml", navXHTML); err != nil {
		return nil, nil, err
	}

	// 5. OEBPS/toc.ncx (backward-compatible NCX)
	tocNCX := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<ncx xmlns="http://www.daisy.org/z3986/2005/ncx/" version="2005-1">
  <head><meta name="dtb:uid" content="urn:uuid:%s"/></head>
  <docTitle><text>%s</text></docTitle>
  <navMap>
%s  </navMap>
</ncx>`, html.EscapeString(bookID), html.EscapeString(title), ncxPoints.String())
	if err := addDeflated("OEBPS/toc.ncx", tocNCX); err != nil {
		return nil, nil, err
	}

	// 6. OEBPS/content.opf (EPUB 3 Package Document)
	renditionLayout := "reflowable"
	if layoutMode == "fixed" {
		renditionLayout = "pre-paginated"
	}
	contentOPF := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<package xmlns="http://www.idpf.org/2007/opf" version="3.0" unique-identifier="pub-id">
  <metadata xmlns:dc="http://purl.org/dc/elements/1.1/">
    <dc:identifier id="pub-id">urn:uuid:%s</dc:identifier>
    <dc:title>%s</dc:title>
    <dc:creator>%s</dc:creator>
    <dc:language>%s</dc:language>
    <meta property="dcterms:modified">%s</meta>
    <meta property="rendition:layout">%s</meta>
  </metadata>
  <manifest>
    <item id="nav" href="nav.xhtml" media-type="application/xhtml+xml" properties="nav"/>
    <item id="ncx" href="toc.ncx" media-type="application/x-dtbncx+xml"/>
%s  </manifest>
  <spine toc="ncx">
%s  </spine>
</package>`,
		html.EscapeString(bookID),
		html.EscapeString(title),
		html.EscapeString(author),
		html.EscapeString(lang),
		ts.UTC().Format("2006-01-02T15:04:05Z"),
		renditionLayout,
		manifestItems.String(),
		spineItems.String(),
	)
	if err := addDeflated("OEBPS/content.opf", contentOPF); err != nil {
		return nil, nil, err
	}

	if err := zw.Close(); err != nil {
		return nil, nil, err
	}
	return buf.Bytes(), entries, nil
}

// VerifyEPUB3Structure verifies EPUB 3 container invariants: valid ZIP, first stored entry "mimetype",
// META-INF/container.xml, OEBPS/content.opf, OEBPS/nav.xhtml, and OEBPS/toc.ncx.
func VerifyEPUB3Structure(epubBytes []byte) bool {
	zr, err := zip.NewReader(bytes.NewReader(epubBytes), int64(len(epubBytes)))
	if err != nil || len(zr.File) < 5 {
		return false
	}
	if zr.File[0].Name != "mimetype" || zr.File[0].Method != zip.Store {
		return false
	}
	seen := make(map[string]bool, len(zr.File))
	for _, f := range zr.File {
		seen[f.Name] = true
	}
	return seen["META-INF/container.xml"] && seen["OEBPS/content.opf"] && seen["OEBPS/nav.xhtml"] && seen["OEBPS/toc.ncx"]
}

func normalizeCreate(req CreateRequest) (CreateRequest, error) {
	req.Title = strings.TrimSpace(req.Title)
	if req.Title == "" {
		return req, fmt.Errorf("title is required")
	}
	req.Author = strings.TrimSpace(req.Author)
	if req.Author == "" {
		req.Author = "Gootrjberg Publisher"
	}
	req.Language = strings.TrimSpace(req.Language)
	if req.Language == "" {
		req.Language = "en"
	}
	req.LayoutMode = strings.ToLower(strings.TrimSpace(req.LayoutMode))
	if req.LayoutMode == "" {
		req.LayoutMode = "reflowable"
	}
	if !allowedLayoutModes[req.LayoutMode] {
		return req, fmt.Errorf("layout_mode must be reflowable or fixed")
	}
	chs, err := validateChapters(req.Chapters)
	if err != nil {
		return req, err
	}
	req.Chapters = chs
	return req, nil
}

func validateChapters(chapters []Chapter) ([]Chapter, error) {
	if len(chapters) == 0 || len(chapters) > maxChapters {
		return nil, fmt.Errorf("chapters must contain between 1 and %d entries", maxChapters)
	}
	out := make([]Chapter, 0, len(chapters))
	for i, ch := range chapters {
		t := strings.TrimSpace(ch.Title)
		b := strings.TrimSpace(ch.Body)
		if t == "" || b == "" {
			return nil, fmt.Errorf("chapter %d requires non-empty title and body", i+1)
		}
		out = append(out, Chapter{Title: t, Body: b})
	}
	return out, nil
}
