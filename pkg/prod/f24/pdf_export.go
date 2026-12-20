// Package f24 implements the production Gootrjberg feature module.
package f24

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	// TableName is the durable SQL table for deterministic PDF export jobs.
	TableName = "gootrjberg_document_export_jobs_f24"
	// EventType is the CloudEvents v1.0 type emitted on mutations.
	EventType = "com.signet.r01.r01_deterministic_pdf_branded_report_export.v1"
	// FeatureID identifies Feature 24.
	FeatureID = "R01-F24"
)

var validPDFProfiles = map[string]string{
	"pdf/a-1b": "PDF/A-1b",
	"pdf/a-2b": "PDF/A-2b",
	"pdf/a-3b": "PDF/A-3b",
}

var validRenderEngines = map[string]bool{
	"chromium":    true,
	"libreoffice": true,
}

var validJobStatuses = map[string]bool{
	"queued":    true,
	"completed": true,
	"failed":    true,
}

// ExportJob represents a tenant-scoped deterministic PDF export job record.
type ExportJob struct {
	ID            string    `json:"id"`
	TenantID      string    `json:"tenant_id"`
	ActorID       string    `json:"actor_id"`
	TemplateRef   string    `json:"template_ref"`
	PDFProfile    string    `json:"pdf_profile"`
	RenderEngine  string    `json:"render_engine"`
	HTMLBody      string    `json:"html_body"`
	OutputSHA256  string    `json:"output_sha256"`
	PDFBytesLen   int       `json:"pdf_bytes_len"`
	QPDFVerified  bool      `json:"qpdf_verified"`
	VerifiedPages int       `json:"verified_pages"`
	PDFBase64     string    `json:"pdf_base64,omitempty"`
	RenderMode    string    `json:"render_mode"`
	Status        string    `json:"status"`
	DegradedMode  bool      `json:"degraded_mode"`
	LatencyMS     float64   `json:"latency_ms"`
	Version       int64     `json:"version"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// CreateExportJobRequest validates a PDF export job creation payload.
type CreateExportJobRequest struct {
	TemplateRef  string `json:"template_ref"`
	PDFProfile   string `json:"pdf_profile,omitempty"`
	RenderEngine string `json:"render_engine,omitempty"`
	HTMLBody     string `json:"html_body"`
	Status       string `json:"status,omitempty"`
}

// UpdateExportJobRequest validates a PDF export job update payload with optimistic locking.
type UpdateExportJobRequest struct {
	ExpectedVersion int64  `json:"expected_version"`
	TemplateRef     string `json:"template_ref,omitempty"`
	PDFProfile      string `json:"pdf_profile,omitempty"`
	RenderEngine    string `json:"render_engine,omitempty"`
	HTMLBody        string `json:"html_body,omitempty"`
	Status          string `json:"status,omitempty"`
}

// Handler serves R01-F24 deterministic PDF export CRUD endpoints.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler constructs a production-wired R01-F24 handler.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

func normalizePDFProfile(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "PDF/A-2b", true
	}
	canonical, ok := validPDFProfiles[strings.ToLower(trimmed)]
	return canonical, ok
}

func normalizeRenderEngine(raw string) (string, bool) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return "chromium", true
	}
	return trimmed, validRenderEngines[trimmed]
}

func computeOutputSHA256(templateRef, pdfProfile, renderEngine, htmlBody string) string {
	hasher := sha256.New()
	hasher.Write([]byte(templateRef))
	hasher.Write([]byte("\n"))
	hasher.Write([]byte(pdfProfile))
	hasher.Write([]byte("\n"))
	hasher.Write([]byte(renderEngine))
	hasher.Write([]byte("\n"))
	hasher.Write([]byte(htmlBody))
	return hex.EncodeToString(hasher.Sum(nil))
}

// ServeCreate creates a deterministic PDF export job and records usage.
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

	var req CreateExportJobRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}

	templateRef := strings.TrimSpace(req.TemplateRef)
	if templateRef == "" || strings.Contains(templateRef, "..") {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_TEMPLATE_REF", "template_ref is required and must not contain ..")
		return
	}
	pdfProfile, ok := normalizePDFProfile(req.PDFProfile)
	if !ok {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PDF_PROFILE", "pdf_profile must be PDF/A-1b, PDF/A-2b, or PDF/A-3b")
		return
	}
	renderEngine, ok := normalizeRenderEngine(req.RenderEngine)
	if !ok {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_RENDER_ENGINE", "render_engine must be chromium or libreoffice")
		return
	}
	if strings.TrimSpace(req.HTMLBody) == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_HTML_BODY", "html_body is required")
		return
	}
	status := strings.ToLower(strings.TrimSpace(req.Status))
	if status == "" {
		status = "completed"
	}
	if !validJobStatuses[status] {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_STATUS", "status must be queued, completed, or failed")
		return
	}

	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	reqHash := prodruntime.ComputeRequestHash(rawBody)
	if idemKey != "" {
		existing, err := h.store.CheckIdempotency(r.Context(), p.TenantID, FeatureID, idemKey, reqHash)
		if err != nil {
			if errors.Is(err, db.ErrConflict) {
				prodruntime.WriteError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", err.Error())
				return
			}
			prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
			return
		}
		if existing != nil {
			prodruntime.WriteJSONReplay(w, http.StatusOK, existing.ResponseJSON)
			return
		}
	}

	degraded := h.res.IsCircuitOpen(p.TenantID) || h.res.IsDegraded(p.TenantID)
	renderMode := "standard"
	if degraded {
		renderEngine = "libreoffice"
		renderMode = "minimal"
	}

	id := "f24-" + uuid.NewString()
	now := time.Now().UTC()
	pdfBytes, pdfErr := engine.BuildPDF([][]string{{
		"Template: " + templateRef,
		"Profile: " + pdfProfile + " | Engine: " + renderEngine,
		req.HTMLBody,
	}}, engine.PDFOptions{Title: templateRef, Subject: pdfProfile})
	qpdfVerified := false
	verifiedPages := 0
	pdfB64 := ""
	outputSHA := computeOutputSHA256(templateRef, pdfProfile, renderEngine, req.HTMLBody)
	if pdfErr == nil && len(pdfBytes) > 0 {
		if chk, cErr := engine.RunQPDFCheck(r.Context(), pdfBytes); cErr == nil && chk.Valid {
			qpdfVerified = true
			verifiedPages = chk.PageCount
		}
		pdfB64 = base64.StdEncoding.EncodeToString(pdfBytes)
	}

	job := ExportJob{
		ID:            id,
		TenantID:      p.TenantID,
		ActorID:       p.ActorID,
		TemplateRef:   templateRef,
		PDFProfile:    pdfProfile,
		RenderEngine:  renderEngine,
		HTMLBody:      req.HTMLBody,
		OutputSHA256:  outputSHA,
		PDFBytesLen:   len(pdfBytes),
		QPDFVerified:  qpdfVerified,
		VerifiedPages: verifiedPages,
		PDFBase64:     pdfB64,
		RenderMode:    renderMode,
		Status:        status,
		DegradedMode:  degraded,
		LatencyMS:     float64(time.Since(start).Microseconds()) / 1000.0,
		Version:       1,
		CreatedAt:     now,
		UpdatedAt:     now,
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, job)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "PERSIST_FAILED", err.Error())
		return
	}
	job.Version = row.Version

	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      1,
		CostMicros: 50,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), "/api/v2/gootrjberg/pdf-export", EventType, id, p.TenantID, map[string]any{
		"id":            job.ID,
		"template_ref":  job.TemplateRef,
		"pdf_profile":   job.PDFProfile,
		"render_engine": job.RenderEngine,
		"output_sha256": job.OutputSHA256,
		"degraded_mode": job.DegradedMode,
		"version":       job.Version,
	}))

	respBytes, _ := json.Marshal(job)
	if idemKey != "" {
		_ = h.store.SaveIdempotency(r.Context(), db.IdempotencyRecord{
			TenantID:     p.TenantID,
			Scope:        FeatureID,
			Key:          idemKey,
			RequestHash:  reqHash,
			StatusCode:   http.StatusCreated,
			ResponseJSON: respBytes,
			CreatedAt:    now,
		})
	}
	prodruntime.WriteJSON(w, http.StatusCreated, job)
}

// ServeList lists tenant-scoped PDF export jobs.
func (h *Handler) ServeList(w http.ResponseWriter, r *http.Request) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	rows, err := h.store.ListRows(r.Context(), TableName, p.TenantID)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "LIST_FAILED", err.Error())
		return
	}
	items := make([]ExportJob, 0, len(rows))
	for _, row := range rows {
		var job ExportJob
		if json.Unmarshal(row.Payload, &job) == nil {
			job.Version = row.Version
			items = append(items, job)
		}
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"feature_id": FeatureID,
		"tenant_id":  p.TenantID,
		"count":      len(items),
		"items":      items,
	})
}

// ServeGet returns a single tenant-scoped PDF export job.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "export job not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var job ExportJob
	_ = json.Unmarshal(row.Payload, &job)
	job.Version = row.Version
	prodruntime.WriteJSON(w, http.StatusOK, job)
}

// ServeUpdate updates a PDF export job with optimistic version locking and recomputes output_sha256.
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request, id string) {
	start := time.Now()
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	var req UpdateExportJobRequest
	if _, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	if req.ExpectedVersion < 1 {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_FAILED", "expected_version must be >= 1")
		return
	}
	existing, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "export job not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var job ExportJob
	_ = json.Unmarshal(existing.Payload, &job)

	if req.TemplateRef != "" {
		templateRef := strings.TrimSpace(req.TemplateRef)
		if templateRef == "" || strings.Contains(templateRef, "..") {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_TEMPLATE_REF", "template_ref must not contain ..")
			return
		}
		job.TemplateRef = templateRef
	}
	if req.PDFProfile != "" {
		pdfProfile, ok := normalizePDFProfile(req.PDFProfile)
		if !ok {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PDF_PROFILE", "pdf_profile must be PDF/A-1b, PDF/A-2b, or PDF/A-3b")
			return
		}
		job.PDFProfile = pdfProfile
	}
	if req.RenderEngine != "" {
		renderEngine, ok := normalizeRenderEngine(req.RenderEngine)
		if !ok {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_RENDER_ENGINE", "render_engine must be chromium or libreoffice")
			return
		}
		job.RenderEngine = renderEngine
	}
	if req.HTMLBody != "" {
		if strings.TrimSpace(req.HTMLBody) == "" {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_HTML_BODY", "html_body must not be blank")
			return
		}
		job.HTMLBody = req.HTMLBody
	}
	if req.Status != "" {
		s := strings.ToLower(strings.TrimSpace(req.Status))
		if !validJobStatuses[s] {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_STATUS", "status must be queued, completed, or failed")
			return
		}
		job.Status = s
	}

	degraded := h.res.IsCircuitOpen(p.TenantID) || h.res.IsDegraded(p.TenantID)
	job.DegradedMode = degraded
	if degraded {
		job.RenderEngine = "libreoffice"
		job.RenderMode = "minimal"
	} else {
		job.RenderMode = "standard"
	}
	job.OutputSHA256 = computeOutputSHA256(job.TemplateRef, job.PDFProfile, job.RenderEngine, job.HTMLBody)
	job.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	job.UpdatedAt = time.Now().UTC()

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, job)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "export job not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "UPDATE_FAILED", err.Error())
		return
	}
	job.Version = updated.Version
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), "/api/v2/gootrjberg/pdf-export", EventType, id, p.TenantID, map[string]any{
		"id":            job.ID,
		"template_ref":  job.TemplateRef,
		"pdf_profile":   job.PDFProfile,
		"render_engine": job.RenderEngine,
		"output_sha256": job.OutputSHA256,
		"degraded_mode": job.DegradedMode,
		"version":       job.Version,
	}))
	prodruntime.WriteJSON(w, http.StatusOK, job)
}

// ServeDelete soft-deletes a PDF export job.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "export job not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "DELETE_FAILED", err.Error())
		return
	}
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), "/api/v2/gootrjberg/pdf-export", EventType, id, p.TenantID, map[string]any{
		"id":      id,
		"deleted": true,
	}))
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": id, "deleted": true})
}
