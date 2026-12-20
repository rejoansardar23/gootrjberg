// Package f59 implements R01-F59 Cross-Document Master TOC & Hyperlink Compiler with real PDF link annotations, outlines, and downloadable artifacts.
package f59

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/engine"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

// Feature constants for R01-F59 durable storage and CloudEvents.
const (
	// TableName is the durable store table for F59 binder records.
	TableName = "gootrjberg_master_toc_binders_f59"
	// EventType is the CloudEvent type emitted by F59.
	EventType = "com.signet.r01.cross_document_master_toc_hyperlink_compiler.v1"
	// EventSource is the CloudEvent source URI for F59.
	EventSource = "/api/v2/gootrjberg/master-toc"
	// FeatureID is the canonical billing and idempotency feature identifier.
	FeatureID = "R01-F59"
)

var allowedFormats = map[string]bool{
	"html":     true,
	"docx":     true,
	"xlsx":     true,
	"pdf":      true,
	"markdown": true,
}

// SourceDoc describes one heterogeneous document part in a unified binder.
type SourceDoc struct {
	Title        string `json:"title"`
	SourceFormat string `json:"source_format"`
	Pages        int    `json:"pages"`
	Content      string `json:"content,omitempty"`
}

// TOCEntry maps an auto-numbered TOC line to its exact binder page range and GoTo anchor.
type TOCEntry struct {
	Index        int    `json:"index"`
	Title        string `json:"title"`
	SourceFormat string `json:"source_format"`
	StartPage    int    `json:"start_page"`
	EndPage      int    `json:"end_page"`
	AnchorID     string `json:"anchor_id"`
}

// CreateRequest defines the Cross-Document Master TOC & Hyperlink Compiler request.
type CreateRequest struct {
	BinderTitle string      `json:"binder_title"`
	Documents   []SourceDoc `json:"documents"`
}

// UpdateRequest updates a binder with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64       `json:"expected_version"`
	BinderTitle     string      `json:"binder_title,omitempty"`
	Documents       []SourceDoc `json:"documents,omitempty"`
}

// Record persists a compiled cross-document binder with master TOC and QPDF verification.
type Record struct {
	ID                string      `json:"id"`
	TenantID          string      `json:"tenant_id"`
	ActorID           string      `json:"actor_id"`
	Version           int64       `json:"version"`
	BinderTitle       string      `json:"binder_title"`
	Documents         []SourceDoc `json:"documents"`
	TOCEntries        []TOCEntry  `json:"toc_entries"`
	InternalLinkCount int         `json:"internal_link_count"`
	TotalPages        int         `json:"total_pages"`
	PDFBytes          int         `json:"pdf_bytes"`
	PDFSHA256         string      `json:"pdf_sha256"`
	QPDFVerified      bool        `json:"qpdf_verified"`
	QPDFEngine        string      `json:"qpdf_engine"`
	DegradedMode      bool        `json:"degraded_mode"`
	LatencyMS         float64     `json:"latency_ms"`
	CreatedAt         time.Time   `json:"created_at"`
	UpdatedAt         time.Time   `json:"updated_at"`
}

// Handler serves R01-F59 Cross-Document Master TOC & Hyperlink Compiler routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F59 with durable storage, auth guard, resilience, and CloudEvents.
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
	compiled, err := compileBinder(r.Context(), norm.BinderTitle, norm.Documents)
	if err != nil {
		h.res.RecordFailure(p.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "BINDER_COMPILE_ERROR", err.Error())
		return
	}
	h.res.RecordSuccess(p.TenantID)

	now := time.Now().UTC()
	id := "f59-" + uuid.NewString()
	rec := Record{
		ID:                id,
		TenantID:          p.TenantID,
		ActorID:           p.ActorID,
		Version:           1,
		BinderTitle:       norm.BinderTitle,
		Documents:         norm.Documents,
		TOCEntries:        compiled.tocEntries,
		InternalLinkCount: len(compiled.tocEntries),
		TotalPages:        compiled.totalPages,
		PDFBytes:          len(compiled.pdfBytes),
		PDFSHA256:         compiled.pdfSHA,
		QPDFVerified:      compiled.qpdfRes.Valid,
		QPDFEngine:        compiled.qpdfRes.Engine,
		DegradedMode:      degraded,
		LatencyMS:         float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:         now,
		UpdatedAt:         now,
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, rec)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = row.Version

	if _, err := h.store.SaveArtifact(p.TenantID, "f59", rec.ID, rec.ID+".pdf", "application/pdf", compiled.pdfBytes); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ARTIFACT_ERROR", err.Error())
		return
	}

	units := int64(compiled.totalPages)
	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      units,
		CostMicros: units * 150,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"action":        "binder.compiled",
		"total_pages":   rec.TotalPages,
		"link_count":    rec.InternalLinkCount,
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
	targetID := strings.TrimSpace(id)
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, targetID)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "binder not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	if targetID != "" && r.URL.Query().Get("download") == "true" {
		prodruntime.ServeArtifactDownload(w, h.store, p.TenantID, "f59", targetID)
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "binder not found")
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
	if strings.TrimSpace(req.BinderTitle) != "" {
		rec.BinderTitle = strings.TrimSpace(req.BinderTitle)
	}
	if len(req.Documents) > 0 {
		docs, vErr := validateDocs(req.Documents)
		if vErr != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", vErr.Error())
			return
		}
		rec.Documents = docs
	}

	compiled, err := compileBinder(r.Context(), rec.BinderTitle, rec.Documents)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "BINDER_COMPILE_ERROR", err.Error())
		return
	}
	now := time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1
	rec.TOCEntries = compiled.tocEntries
	rec.InternalLinkCount = len(compiled.tocEntries)
	rec.TotalPages = compiled.totalPages
	rec.PDFBytes = len(compiled.pdfBytes)
	rec.PDFSHA256 = compiled.pdfSHA
	rec.QPDFVerified = compiled.qpdfRes.Valid
	rec.QPDFEngine = compiled.qpdfRes.Engine
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = now

	updatedRow, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, rec.ID, req.ExpectedVersion, rec)
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updatedRow.Version
	if _, err := h.store.SaveArtifact(p.TenantID, "f59", rec.ID, rec.ID+".pdf", "application/pdf", compiled.pdfBytes); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ARTIFACT_ERROR", err.Error())
		return
	}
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
	targetID := strings.TrimSpace(id)
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, targetID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "binder not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	_ = h.store.DeleteArtifact(p.TenantID, "f59", targetID)
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": targetID, "deleted": true})
}

// ServeEvents streams CloudEvents v1.0 notifications for a compiled binder over SSE.
func (h *Handler) ServeEvents(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, strings.TrimSpace(id))
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "binder not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	var rec Record
	_ = json.Unmarshal(row.Payload, &rec)

	ev := prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, rec.ID, p.TenantID, map[string]any{
		"status":      "compiled",
		"total_pages": rec.TotalPages,
		"link_count":  rec.InternalLinkCount,
		"pdf_sha256":  rec.PDFSHA256,
	})
	prodruntime.WriteSafeSSEEvents(w, []prodruntime.CloudEvent{ev})
}

type binderResult struct {
	tocEntries []TOCEntry
	totalPages int
	pdfBytes   []byte
	pdfSHA     string
	qpdfRes    engine.QPDFCheckResult
}

func compileBinder(ctx context.Context, binderTitle string, docs []SourceDoc) (binderResult, error) {
	// Pass 1: compute exact page offsets (Page 1 is Master TOC)
	entries := make([]TOCEntry, 0, len(docs))
	pdfLinks := make([]engine.PDFLink, 0, len(docs))
	nextPage := 2
	tocLines := make([]string, 0, 1+len(docs))
	tocLines = append(tocLines, "Master Table of Contents")
	for i, d := range docs {
		start := nextPage
		end := start + d.Pages - 1
		anchor := fmt.Sprintf("goto-doc-%02d-p%d", i+1, start)
		entries = append(entries, TOCEntry{
			Index:        i + 1,
			Title:        d.Title,
			SourceFormat: d.SourceFormat,
			StartPage:    start,
			EndPage:      end,
			AnchorID:     anchor,
		})
		tocLines = append(tocLines, fmt.Sprintf("%d. %s [%s] .......... pp. %d-%d (#%s)", i+1, d.Title, strings.ToUpper(d.SourceFormat), start, end, anchor))
		yTop := 760.0 - float64(i)*15.4
		if yTop < 68 {
			yTop = 68
		}
		pdfLinks = append(pdfLinks, engine.PDFLink{
			SourcePage: 1,
			TargetPage: start,
			Title:      d.Title,
			Rect:       [4]float64{54, yTop - 14, 520, yTop},
		})
		nextPage = end + 1
	}

	// Pass 2: assemble unified PDF pages (Page 1 TOC + all part pages)
	pdfPages := make([][]string, 0, nextPage-1)
	pdfPages = append(pdfPages, tocLines)
	for i, d := range docs {
		for p := 1; p <= d.Pages; p++ {
			pageLines := []string{
				fmt.Sprintf("Section %d: %s (%s) — Part Page %d of %d", i+1, d.Title, strings.ToUpper(d.SourceFormat), p, d.Pages),
				fmt.Sprintf("Anchor: %s", entries[i].AnchorID),
			}
			if d.Content != "" {
				pageLines = append(pageLines, d.Content)
			}
			pdfPages = append(pdfPages, pageLines)
		}
	}

	pdfBytes, err := engine.BuildPDF(pdfPages, engine.PDFOptions{
		Title:   binderTitle,
		Subject: "Cross-Document Master TOC Unified Binder",
		Links:   pdfLinks,
	})
	if err != nil {
		return binderResult{}, err
	}
	qpdfRes, err := engine.RunQPDFCheck(ctx, pdfBytes)
	if err != nil {
		return binderResult{}, err
	}
	sum := sha256.Sum256(pdfBytes)
	return binderResult{
		tocEntries: entries,
		totalPages: len(pdfPages),
		pdfBytes:   pdfBytes,
		pdfSHA:     hex.EncodeToString(sum[:]),
		qpdfRes:    qpdfRes,
	}, nil
}

func normalizeCreate(req CreateRequest) (CreateRequest, error) {
	req.BinderTitle = strings.TrimSpace(req.BinderTitle)
	if req.BinderTitle == "" {
		return req, fmt.Errorf("binder_title is required")
	}
	docs, err := validateDocs(req.Documents)
	if err != nil {
		return req, err
	}
	req.Documents = docs
	return req, nil
}

func validateDocs(docs []SourceDoc) ([]SourceDoc, error) {
	if len(docs) == 0 || len(docs) > 100 {
		return nil, fmt.Errorf("documents must contain between 1 and 100 entries")
	}
	out := make([]SourceDoc, 0, len(docs))
	for i, d := range docs {
		t := strings.TrimSpace(d.Title)
		if t == "" {
			return nil, fmt.Errorf("document %d requires non-empty title", i+1)
		}
		fmtStr := strings.ToLower(strings.TrimSpace(d.SourceFormat))
		if fmtStr == "" {
			fmtStr = "html"
		}
		if !allowedFormats[fmtStr] {
			return nil, fmt.Errorf("document %d unsupported source_format %q", i+1, fmtStr)
		}
		pages := d.Pages
		if pages <= 0 {
			pages = 1
		}
		if pages > 100 {
			return nil, fmt.Errorf("document %d pages must be <= 100", i+1)
		}
		out = append(out, SourceDoc{
			Title:        t,
			SourceFormat: fmtStr,
			Pages:        pages,
			Content:      strings.TrimSpace(d.Content),
		})
	}
	return out, nil
}
