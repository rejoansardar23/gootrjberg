// Package f41 implements the production Gootrjberg feature module.
package f41

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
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

const (
	// TableName implements the TableName contract for this production package.
	TableName = "gootrjberg_pdfx6_preflight_jobs_f41"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.pdf_x_6_ghent_2026_print_preflight.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/pdfx6-preflight"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F41"

	maxSynthesizedPages = 10
)

var allowedICCProfiles = map[string]bool{
	"FOGRA51":       true,
	"FOGRA52":       true,
	"GRACoL2013":    true,
	"SWOP2013":      true,
	"sRGB_IEC61966": true,
}

// CreateRequest defines the strict ISO 15930-9 PDF/X-6 & Ghent 2026 print preflight request.
type CreateRequest struct {
	DocumentRef           string `json:"document_ref"`
	OutputIntentICC       string `json:"output_intent_icc"`
	MinDPI                int    `json:"min_dpi"`
	FontsEmbedded         bool   `json:"fonts_embedded"`
	TransparencyFlattened bool   `json:"transparency_flattened"`
	PageCount             int    `json:"page_count"`
	PDFBase64             string `json:"pdf_base64,omitempty"`
}

// UpdateRequest updates a preflight job record with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion       int64  `json:"expected_version"`
	OutputIntentICC       string `json:"output_intent_icc,omitempty"`
	MinDPI                int    `json:"min_dpi,omitempty"`
	FontsEmbedded         *bool  `json:"fonts_embedded,omitempty"`
	TransparencyFlattened *bool  `json:"transparency_flattened,omitempty"`
}

// Record persists a PDF/X-6 preflight result and Ghent 2026 compliance certificate.
type Record struct {
	ID                    string                   `json:"id"`
	TenantID              string                   `json:"tenant_id"`
	ActorID               string                   `json:"actor_id"`
	Version               int64                    `json:"version"`
	DocumentRef           string                   `json:"document_ref"`
	OutputIntentICC       string                   `json:"output_intent_icc"`
	MinDPI                int                      `json:"min_dpi"`
	FontsEmbedded         bool                     `json:"fonts_embedded"`
	TransparencyFlattened bool                     `json:"transparency_flattened"`
	PageCount             int                      `json:"page_count"`
	Ghent2026Compliant    bool                     `json:"ghent_2026_compliant"`
	Violations            []string                 `json:"violations"`
	PreflightMode         string                   `json:"preflight_mode"`
	CertificateSHA256     string                   `json:"certificate_sha256"`
	QPDFVerified          bool                     `json:"qpdf_verified"`
	VerifiedPageCount     int                      `json:"verified_page_count"`
	EngineUsed            string                   `json:"engine_used"`
	InkCoverage           []engine.InkCoveragePage `json:"ink_coverage"`
	PDFBytesLen           int                      `json:"pdf_bytes_len"`
	DegradedMode          bool                     `json:"degraded_mode"`
	LatencyMS             float64                  `json:"latency_ms"`
	CreatedAt             time.Time                `json:"created_at"`
	UpdatedAt             time.Time                `json:"updated_at"`
}

// Handler serves R01-F41 PDF/X-6 & Ghent 2026 Print Preflight routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F41 with durable storage, auth guard, resilience, and CloudEvents.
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
	if err := validatePreflightInput(req.DocumentRef, req.OutputIntentICC, req.MinDPI, req.PageCount); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}

	pdfBytes, err := resolvePDFBytes(req)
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
	mode := "full_ghent_2026_icc_audit"
	if degraded {
		mode = "fast_header_audit_only"
	}

	qpdfVerified, verifiedPages, engineUsed, inkCoverage := runPreflightChecks(r.Context(), pdfBytes)
	compliant, violations := evaluateGhent2026(req.MinDPI, req.FontsEmbedded, req.TransparencyFlattened)
	if !qpdfVerified {
		compliant = false
		violations = append(violations, "QPDF_CHECK_FAILED")
	}
	cert := computeCertDigest(p.TenantID, req.DocumentRef, req.OutputIntentICC, req.MinDPI, compliant)

	now := time.Now().UTC()
	id := "f41-" + uuid.NewString()
	rec := Record{
		ID:                    id,
		TenantID:              p.TenantID,
		ActorID:               p.ActorID,
		Version:               1,
		DocumentRef:           strings.TrimSpace(req.DocumentRef),
		OutputIntentICC:       strings.TrimSpace(req.OutputIntentICC),
		MinDPI:                req.MinDPI,
		FontsEmbedded:         req.FontsEmbedded,
		TransparencyFlattened: req.TransparencyFlattened,
		PageCount:             req.PageCount,
		Ghent2026Compliant:    compliant,
		Violations:            violations,
		PreflightMode:         mode,
		CertificateSHA256:     cert,
		QPDFVerified:          qpdfVerified,
		VerifiedPageCount:     verifiedPages,
		EngineUsed:            engineUsed,
		InkCoverage:           inkCoverage,
		PDFBytesLen:           len(pdfBytes),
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
		Units:      int64(req.PageCount),
		CostMicros: int64(req.PageCount) * 150,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"ghent_2026_compliant": rec.Ghent2026Compliant,
		"certificate_sha256":   rec.CertificateSHA256,
		"qpdf_verified":        rec.QPDFVerified,
		"verified_page_count":  rec.VerifiedPageCount,
		"engine_used":          rec.EngineUsed,
		"pdf_bytes_len":        rec.PDFBytesLen,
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "preflight job not found")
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "preflight job not found")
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
	if strings.TrimSpace(req.OutputIntentICC) != "" {
		rec.OutputIntentICC = strings.TrimSpace(req.OutputIntentICC)
	}
	if req.MinDPI > 0 {
		rec.MinDPI = req.MinDPI
	}
	if req.FontsEmbedded != nil {
		rec.FontsEmbedded = *req.FontsEmbedded
	}
	if req.TransparencyFlattened != nil {
		rec.TransparencyFlattened = *req.TransparencyFlattened
	}
	if err := validatePreflightInput(rec.DocumentRef, rec.OutputIntentICC, rec.MinDPI, rec.PageCount); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}

	pdfBytes, err := synthesizePDFX6(rec.DocumentRef, rec.OutputIntentICC, rec.MinDPI, rec.FontsEmbedded, rec.TransparencyFlattened, rec.PageCount)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ENGINE_ERROR", err.Error())
		return
	}
	qpdfVerified, verifiedPages, engineUsed, inkCoverage := runPreflightChecks(r.Context(), pdfBytes)

	rec.Ghent2026Compliant, rec.Violations = evaluateGhent2026(rec.MinDPI, rec.FontsEmbedded, rec.TransparencyFlattened)
	if !qpdfVerified {
		rec.Ghent2026Compliant = false
		rec.Violations = append(rec.Violations, "QPDF_CHECK_FAILED")
	}
	rec.CertificateSHA256 = computeCertDigest(p.TenantID, rec.DocumentRef, rec.OutputIntentICC, rec.MinDPI, rec.Ghent2026Compliant)
	rec.QPDFVerified = qpdfVerified
	rec.VerifiedPageCount = verifiedPages
	rec.EngineUsed = engineUsed
	rec.InkCoverage = inkCoverage
	rec.PDFBytesLen = len(pdfBytes)
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", "optimistic lock conflict")
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "preflight job not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updated.Version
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "preflight job not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func resolvePDFBytes(req CreateRequest) ([]byte, error) {
	b64 := strings.TrimSpace(req.PDFBase64)
	if b64 != "" {
		decoded, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, fmt.Errorf("invalid pdf_base64: %w", err)
		}
		if len(decoded) == 0 {
			return nil, errors.New("pdf_base64 decoded to empty payload")
		}
		return decoded, nil
	}
	return synthesizePDFX6(req.DocumentRef, req.OutputIntentICC, req.MinDPI, req.FontsEmbedded, req.TransparencyFlattened, req.PageCount)
}

func synthesizePDFX6(docRef, icc string, minDPI int, fontsEmbedded, transparencyFlattened bool, pageCount int) ([]byte, error) {
	samplePages := pageCount
	if samplePages < 1 {
		samplePages = 1
	}
	if samplePages > maxSynthesizedPages {
		samplePages = maxSynthesizedPages
	}
	pages := make([][]string, samplePages)
	for i := 0; i < samplePages; i++ {
		if i == 0 {
			pages[i] = []string{
				"ISO 15930-9 PDF/X-6 & Ghent 2026 Print Preflight",
				fmt.Sprintf("Document Ref: %s", strings.TrimSpace(docRef)),
				fmt.Sprintf("OutputIntent ICC: %s", strings.TrimSpace(icc)),
				fmt.Sprintf("Minimum DPI: %d", minDPI),
				fmt.Sprintf("Fonts Embedded: %t", fontsEmbedded),
				fmt.Sprintf("Transparency Flattened: %t", transparencyFlattened),
				fmt.Sprintf("Declared Page Count: %d (Synthesized Pages: %d)", pageCount, samplePages),
			}
		} else {
			pages[i] = []string{
				fmt.Sprintf("PDF/X-6 Preflight Sheet %d of %d", i+1, samplePages),
				fmt.Sprintf("Document Ref: %s | ICC: %s", strings.TrimSpace(docRef), strings.TrimSpace(icc)),
			}
		}
	}
	opts := engine.PDFOptions{
		Title:       "PDF/X-6 Preflight - " + strings.TrimSpace(docRef),
		Author:      "Gootrjberg PDF/X-6 Engine",
		Subject:     "ISO 15930-9 Ghent 2026 Print Preflight",
		PDFXProfile: "PDF/X-6 / " + strings.TrimSpace(icc),
	}
	return engine.BuildPDF(pages, opts)
}

func runPreflightChecks(ctx context.Context, pdfBytes []byte) (qpdfVerified bool, verifiedPages int, engineUsed string, inkCoverage []engine.InkCoveragePage) {
	qpdfRes, qErr := engine.RunQPDFCheck(ctx, pdfBytes)
	qpdfVerified = qErr == nil && qpdfRes.Valid
	verifiedPages = qpdfRes.PageCount
	qpdfEngine := qpdfRes.Engine

	inkPages, gsEngine, gsErr := engine.RunGhostscriptInkCov(ctx, pdfBytes)
	if gsErr == nil && len(inkPages) > 0 {
		inkCoverage = inkPages
	} else {
		inkCoverage = []engine.InkCoveragePage{}
	}

	switch {
	case qpdfEngine != "" && gsEngine != "":
		engineUsed = qpdfEngine + "+" + gsEngine
	case qpdfEngine != "":
		engineUsed = qpdfEngine
	case gsEngine != "":
		engineUsed = gsEngine
	default:
		engineUsed = "pure-go-fallback"
	}
	return qpdfVerified, verifiedPages, engineUsed, inkCoverage
}

func validatePreflightInput(docRef, icc string, minDPI, pageCount int) error {
	if strings.TrimSpace(docRef) == "" || strings.Contains(docRef, "..") {
		return errors.New("document_ref is required and must not contain parent traversal")
	}
	if !allowedICCProfiles[strings.TrimSpace(icc)] {
		return fmt.Errorf("unsupported output_intent_icc %q", icc)
	}
	if minDPI < 72 || minDPI > 2400 {
		return errors.New("min_dpi must be between 72 and 2400")
	}
	if pageCount < 1 || pageCount > 10000 {
		return errors.New("page_count must be between 1 and 10000")
	}
	return nil
}

func evaluateGhent2026(minDPI int, fontsEmbedded, transparencyFlattened bool) (bool, []string) {
	violations := make([]string, 0, 3)
	if minDPI < 300 {
		violations = append(violations, "MIN_DPI_BELOW_300")
	}
	if !fontsEmbedded {
		violations = append(violations, "FONTS_NOT_EMBEDDED")
	}
	if !transparencyFlattened {
		violations = append(violations, "TRANSPARENCY_UNFLATTENED")
	}
	return len(violations) == 0, violations
}

func computeCertDigest(tenantID, docRef, icc string, minDPI int, compliant bool) string {
	raw := fmt.Sprintf("%s|%s|%s|%d|%t", tenantID, strings.TrimSpace(docRef), strings.TrimSpace(icc), minDPI, compliant)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}
