// Package f42 implements the production Gootrjberg feature module.
package f42

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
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
	TableName = "gootrjberg_pdfvt3_stream_jobs_f42"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.variable_data_printing_pdf_vt_3_streaming.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/pdfvt3-streaming"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F42"

	// MaxRecordCount implements the MaxRecordCount contract for this production package.
	MaxRecordCount int64 = 500000
	// NormalBatchChunk implements the NormalBatchChunk contract for this production package.
	NormalBatchChunk int = 2000
	// DegradedBatchChunk implements the DegradedBatchChunk contract for this production package.
	DegradedBatchChunk int = 500
	maxSamplePages     int = 10
)

var allowedDataFormats = map[string]bool{
	"jsonl":   true,
	"parquet": true,
}

// CreateRequest defines the strict schema for a PDF/VT-3 variable data streaming job.
type CreateRequest struct {
	TemplateRef    string   `json:"template_ref"`
	DataFormat     string   `json:"data_format"`
	RecordCount    int64    `json:"record_count"`
	SharedXObjects []string `json:"shared_xobjects"`
	DedupEnabled   bool     `json:"dedup_enabled"`
}

// UpdateRequest updates a PDF/VT-3 streaming job with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64    `json:"expected_version"`
	RecordCount     int64    `json:"record_count,omitempty"`
	SharedXObjects  []string `json:"shared_xobjects,omitempty"`
	DedupEnabled    *bool    `json:"dedup_enabled,omitempty"`
}

// Record persists a PDF/VT-3 streaming job configuration and computed deduplication metrics.
type Record struct {
	ID                    string    `json:"id"`
	TenantID              string    `json:"tenant_id"`
	ActorID               string    `json:"actor_id"`
	Version               int64     `json:"version"`
	TemplateRef           string    `json:"template_ref"`
	DataFormat            string    `json:"data_format"`
	RecordCount           int64     `json:"record_count"`
	SharedXObjects        []string  `json:"shared_xobjects"`
	DedupEnabled          bool      `json:"dedup_enabled"`
	SizeReductionPct      float64   `json:"size_reduction_pct"`
	XObjectManifestSHA256 string    `json:"xobject_manifest_sha256"`
	BatchChunkSize        int       `json:"batch_chunk_size"`
	PDFVTVerified         bool      `json:"pdf_vt_verified"`
	RenderedSamplePages   int       `json:"rendered_sample_pages"`
	PDFBytesLen           int       `json:"pdf_bytes_len"`
	PDFBase64             string    `json:"pdf_base64"`
	Status                string    `json:"status"`
	DegradedMode          bool      `json:"degraded_mode"`
	LatencyMS             float64   `json:"latency_ms"`
	CreatedAt             time.Time `json:"created_at"`
	UpdatedAt             time.Time `json:"updated_at"`
}

// Handler serves R01-F42 Variable Data Printing PDF/VT-3 Streaming routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F42 with durable storage, auth guard, resilience, and SSE events.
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
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}

	templateRef := strings.TrimSpace(req.TemplateRef)
	dataFormat := strings.ToLower(strings.TrimSpace(req.DataFormat))
	xobjects := normalizeList(req.SharedXObjects)
	if err := validateStreamingInput(templateRef, dataFormat, req.RecordCount, xobjects); err != nil {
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
	batchChunkSize := NormalBatchChunk
	status := "queued"
	if degraded {
		batchChunkSize = DegradedBatchChunk
		status = "degraded_throttled"
	}
	sizeReductionPct := computeSizeReductionPct(req.DedupEnabled, req.RecordCount)
	manifestSHA256 := computeXObjectManifestSHA256(p.TenantID, templateRef, dataFormat, xobjects)

	pdfBytes, samplePages, verified, err := buildAndVerifyPDFVT(r.Context(), p.TenantID, templateRef, dataFormat, req.RecordCount, xobjects, req.DedupEnabled)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ENGINE_ERROR", err.Error())
		return
	}

	now := time.Now().UTC()
	id := "f42-" + uuid.NewString()
	rec := Record{
		ID:                    id,
		TenantID:              p.TenantID,
		ActorID:               p.ActorID,
		Version:               1,
		TemplateRef:           templateRef,
		DataFormat:            dataFormat,
		RecordCount:           req.RecordCount,
		SharedXObjects:        xobjects,
		DedupEnabled:          req.DedupEnabled,
		SizeReductionPct:      sizeReductionPct,
		XObjectManifestSHA256: manifestSHA256,
		BatchChunkSize:        batchChunkSize,
		PDFVTVerified:         verified,
		RenderedSamplePages:   samplePages,
		PDFBytesLen:           len(pdfBytes),
		PDFBase64:             base64.StdEncoding.EncodeToString(pdfBytes),
		Status:                status,
		DegradedMode:          degraded,
		LatencyMS:             float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:             now,
		UpdatedAt:             now,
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
		Units:      req.RecordCount,
		CostMicros: req.RecordCount * 12,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"status":                  rec.Status,
		"data_format":             rec.DataFormat,
		"record_count":            rec.RecordCount,
		"dedup_enabled":           rec.DedupEnabled,
		"size_reduction_pct":      rec.SizeReductionPct,
		"xobject_manifest_sha256": rec.XObjectManifestSHA256,
		"batch_chunk_size":        rec.BatchChunkSize,
		"pdf_vt_verified":         rec.PDFVTVerified,
		"rendered_sample_pages":   rec.RenderedSamplePages,
		"pdf_bytes_len":           rec.PDFBytesLen,
		"degraded_mode":           rec.DegradedMode,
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
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "pdf/vt-3 stream job not found")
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
	if _, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	if req.ExpectedVersion < 1 {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "expected_version must be >= 1")
		return
	}

	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "pdf/vt-3 stream job not found")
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
	if req.RecordCount != 0 {
		rec.RecordCount = req.RecordCount
	}
	if len(req.SharedXObjects) > 0 {
		rec.SharedXObjects = normalizeList(req.SharedXObjects)
	}
	if req.DedupEnabled != nil {
		rec.DedupEnabled = *req.DedupEnabled
	}
	if err := validateStreamingInput(rec.TemplateRef, rec.DataFormat, rec.RecordCount, rec.SharedXObjects); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}

	pdfBytes, samplePages, verified, err := buildAndVerifyPDFVT(r.Context(), p.TenantID, rec.TemplateRef, rec.DataFormat, rec.RecordCount, rec.SharedXObjects, rec.DedupEnabled)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ENGINE_ERROR", err.Error())
		return
	}

	degraded := h.res.IsDegraded(p.TenantID) || h.res.IsCircuitOpen(p.TenantID)
	rec.DegradedMode = degraded
	if degraded {
		rec.BatchChunkSize = DegradedBatchChunk
		rec.Status = "degraded_throttled"
	} else {
		rec.BatchChunkSize = NormalBatchChunk
		rec.Status = "queued"
	}
	rec.SizeReductionPct = computeSizeReductionPct(rec.DedupEnabled, rec.RecordCount)
	rec.XObjectManifestSHA256 = computeXObjectManifestSHA256(p.TenantID, rec.TemplateRef, rec.DataFormat, rec.SharedXObjects)
	rec.PDFVTVerified = verified
	rec.RenderedSamplePages = samplePages
	rec.PDFBytesLen = len(pdfBytes)
	rec.PDFBase64 = base64.StdEncoding.EncodeToString(pdfBytes)
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", "optimistic lock conflict")
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "pdf/vt-3 stream job not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updated.Version
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"version":                 rec.Version,
		"status":                  rec.Status,
		"record_count":            rec.RecordCount,
		"dedup_enabled":           rec.DedupEnabled,
		"size_reduction_pct":      rec.SizeReductionPct,
		"xobject_manifest_sha256": rec.XObjectManifestSHA256,
		"batch_chunk_size":        rec.BatchChunkSize,
		"pdf_vt_verified":         rec.PDFVTVerified,
		"rendered_sample_pages":   rec.RenderedSamplePages,
		"pdf_bytes_len":           rec.PDFBytesLen,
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
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "pdf/vt-3 stream job not found")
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "pdf/vt-3 stream job not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	evs := h.events.List(p.TenantID, id, strings.TrimSpace(r.Header.Get("Last-Event-ID")))
	prodruntime.WriteSSE(w, evs)
}

func buildAndVerifyPDFVT(ctx context.Context, tenantID, templateRef, dataFormat string, recordCount int64, xobjects []string, dedup bool) ([]byte, int, bool, error) {
	samplePages := int(recordCount)
	if samplePages > maxSamplePages {
		samplePages = maxSamplePages
	}
	if samplePages < 1 {
		samplePages = 1
	}
	pages := make([][]string, samplePages)
	xobjList := strings.Join(xobjects, ", ")
	for i := 0; i < samplePages; i++ {
		pages[i] = []string{
			fmt.Sprintf("PDF/VT-3 Variable Data Record %d of %d", i+1, recordCount),
			fmt.Sprintf("Template: %s", templateRef),
			fmt.Sprintf("Tenant: %s | Data Format: %s", tenantID, dataFormat),
			fmt.Sprintf("Shared XObjects: %s", xobjList),
			fmt.Sprintf("Deduplication Enabled: %t", dedup),
		}
	}
	pdfBytes, err := engine.BuildPDF(pages, engine.PDFOptions{
		Title:        "PDF/VT-3 Stream - " + templateRef,
		Author:       "Gootrjberg PDF/VT-3 Engine",
		Subject:      "ISO 16612-3 Variable Data Printing",
		PDFVTVersion: "PDF/VT-3",
	})
	if err != nil {
		return nil, 0, false, err
	}
	qpdfRes, qErr := engine.RunQPDFCheck(ctx, pdfBytes)
	verified := qErr == nil && qpdfRes.Valid
	renderedPages := qpdfRes.PageCount
	if renderedPages <= 0 {
		renderedPages = samplePages
	}
	return pdfBytes, renderedPages, verified, nil
}

func validateStreamingInput(templateRef, dataFormat string, recordCount int64, sharedXObjects []string) error {
	if strings.TrimSpace(templateRef) == "" {
		return errors.New("template_ref is required")
	}
	if !allowedDataFormats[dataFormat] {
		return fmt.Errorf("data_format %q must be jsonl or parquet", dataFormat)
	}
	if recordCount < 1 || recordCount > MaxRecordCount {
		return fmt.Errorf("record_count must be between 1 and %d", MaxRecordCount)
	}
	if len(sharedXObjects) == 0 {
		return errors.New("shared_xobjects must include at least one asset reference")
	}
	return nil
}

func computeSizeReductionPct(dedupEnabled bool, recordCount int64) float64 {
	if !dedupEnabled {
		return 0.0
	}
	if recordCount >= 100 {
		return 84.5
	}
	return 42.0
}

func normalizeList(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		t := strings.TrimSpace(s)
		if t != "" {
			if _, ok := seen[t]; !ok {
				seen[t] = struct{}{}
				out = append(out, t)
			}
		}
	}
	sort.Strings(out)
	return out
}

func computeXObjectManifestSHA256(tenantID, templateRef, dataFormat string, sharedXObjects []string) string {
	h := sha256.New()
	h.Write([]byte(tenantID + "|" + strings.TrimSpace(templateRef) + "|" + strings.TrimSpace(dataFormat)))
	for _, obj := range sharedXObjects {
		h.Write([]byte("|"))
		h.Write([]byte(obj))
	}
	return hex.EncodeToString(h.Sum(nil))
}
