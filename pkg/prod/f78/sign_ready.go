// Package f78 implements R01-F78 Sign-Ready AcroForm & Coordinate-Anchor Compiler with real PDF widgets.
package f78

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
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
	TableName = "gootrjberg_sign_ready_f78"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.sign_ready_acroform_coordinate_anchor_compiler.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/sign-ready-acroform"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F78"
)

var pageDimensionsPt = map[string][2]float64{
	"A4":     {595.28, 841.89},
	"LETTER": {612.00, 792.00},
	"LEGAL":  {612.00, 1008.00},
}

// HTMLFieldSpec represents a DOM element annotated with `data-signet-field` in CSS pixels (96 DPI, top-left origin).
type HTMLFieldSpec struct {
	FieldName string  `json:"field_name"`
	FieldType string  `json:"field_type"` // SIGNATURE, INITIALS, DATE, TEXT
	Page      int     `json:"page"`
	XPx       float64 `json:"x_px"`
	YPx       float64 `json:"y_px"`
	WidthPx   float64 `json:"width_px"`
	HeightPx  float64 `json:"height_px"`
}

// FieldAnchor is the compiled PDF bottom-left coordinate anchor (72 pt) for R33 Documenso signing.
type FieldAnchor struct {
	FieldName string     `json:"field_name"`
	FieldType string     `json:"field_type"`
	Page      int        `json:"page"`
	BBoxPt    [4]float64 `json:"bbox_pt"` // [llx, lly, urx, ury] in PDF bottom-left points
}

// CreateRequest defines a Sign-Ready AcroForm & Coordinate-Anchor compile job.
type CreateRequest struct {
	DocumentTitle string          `json:"document_title"`
	PageSize      string          `json:"page_size,omitempty"`
	Fields        []HTMLFieldSpec `json:"fields"`
}

// UpdateRequest updates page size or fields with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64           `json:"expected_version"`
	PageSize        string          `json:"page_size,omitempty"`
	Fields          []HTMLFieldSpec `json:"fields,omitempty"`
}

// Record persists the compiled R33 Documenso field anchors and QPDF-verified PDF.
type Record struct {
	ID            string          `json:"id"`
	TenantID      string          `json:"tenant_id"`
	ActorID       string          `json:"actor_id"`
	Version       int64           `json:"version"`
	DocumentTitle string          `json:"document_title"`
	PageSize      string          `json:"page_size"`
	PageWidthPt   float64         `json:"page_width_pt"`
	PageHeightPt  float64         `json:"page_height_pt"`
	Fields        []HTMLFieldSpec `json:"fields"`
	FieldAnchors  []FieldAnchor   `json:"field_anchors"`
	PDFBytes      int             `json:"pdf_bytes"`
	PDFSHA256     string          `json:"pdf_sha256"`
	QPDFVerified  bool            `json:"qpdf_verified"`
	QPDFEngine    string          `json:"qpdf_engine"`
	DegradedMode  bool            `json:"degraded_mode"`
	LatencyMS     float64         `json:"latency_ms"`
	CreatedAt     time.Time       `json:"created_at"`
	UpdatedAt     time.Time       `json:"updated_at"`
}

// Handler serves R01-F78 Sign-Ready AcroForm & Coordinate-Anchor Compiler routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler constructs an R01-F78 HTTP handler.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

// ServeCreate validates a sign-ready compile request, emits a PDF with real /AcroForm /Widget annotations
// at exact converted coordinates, verifies it with QPDF, and persists the PDF artifact.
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
	norm, dims, err := normalizeCreate(req)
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
	anchors, pdfBytes, pdfSHA, qpdfRes, err := compileSignReady(r.Context(), norm, dims)
	if err != nil {
		h.res.RecordFailure(p.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "SIGN_READY_ERROR", err.Error())
		return
	}
	h.res.RecordSuccess(p.TenantID)

	now := time.Now().UTC()
	id := "f78-" + uuid.NewString()
	rec := Record{
		ID:            id,
		TenantID:      p.TenantID,
		ActorID:       p.ActorID,
		Version:       1,
		DocumentTitle: norm.DocumentTitle,
		PageSize:      norm.PageSize,
		PageWidthPt:   dims[0],
		PageHeightPt:  dims[1],
		Fields:        norm.Fields,
		FieldAnchors:  anchors,
		PDFBytes:      len(pdfBytes),
		PDFSHA256:     pdfSHA,
		QPDFVerified:  qpdfRes.Valid,
		QPDFEngine:    qpdfRes.Engine,
		DegradedMode:  degraded,
		LatencyMS:     float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:     now,
		UpdatedAt:     now,
	}

	if _, err := h.store.SaveArtifact(p.TenantID, "f78", rec.ID, rec.ID+"-signready.pdf", "application/pdf", pdfBytes); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ARTIFACT_ERROR", err.Error())
		return
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, rec)
	if err != nil {
		_ = h.store.DeleteArtifact(p.TenantID, "f78", rec.ID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = row.Version

	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      int64(len(anchors)),
		CostMicros: int64(len(anchors)) * 75,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"action":        "signready.compiled",
		"anchor_count":  len(anchors),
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

// ServeList returns all sign-ready AcroForm records for the authenticated tenant.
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

// ServeGet returns a sign-ready AcroForm record or streams its PDF artifact when ?download=true.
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
	trimmedID := strings.TrimSpace(id)
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, trimmedID)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "sign-ready record not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	if r.URL.Query().Get("download") == "true" {
		prodruntime.ServeArtifactDownload(w, h.store, p.TenantID, "f78", trimmedID)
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

// ServeUpdate recompiles page size or AcroForm fields with optimistic locking and updates the PDF artifact.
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
	if req.ExpectedVersion <= 0 {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "expected_version must be >= 1")
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, strings.TrimSpace(id))
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "sign-ready record not found")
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
	pageSize := rec.PageSize
	if strings.TrimSpace(req.PageSize) != "" {
		pageSize = strings.ToUpper(strings.TrimSpace(req.PageSize))
	}
	fields := rec.Fields
	if len(req.Fields) > 0 {
		fields = req.Fields
	}
	norm, dims, err := normalizeCreate(CreateRequest{
		DocumentTitle: rec.DocumentTitle,
		PageSize:      pageSize,
		Fields:        fields,
	})
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	anchors, pdfBytes, pdfSHA, qpdfRes, err := compileSignReady(r.Context(), norm, dims)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "SIGN_READY_ERROR", err.Error())
		return
	}
	rec.Version = req.ExpectedVersion + 1
	rec.PageSize = norm.PageSize
	rec.PageWidthPt = dims[0]
	rec.PageHeightPt = dims[1]
	rec.Fields = norm.Fields
	rec.FieldAnchors = anchors
	rec.PDFBytes = len(pdfBytes)
	rec.PDFSHA256 = pdfSHA
	rec.QPDFVerified = qpdfRes.Valid
	rec.QPDFEngine = qpdfRes.Engine
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()

	updatedRow, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, rec.ID, req.ExpectedVersion, rec)
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	if _, err := h.store.SaveArtifact(p.TenantID, "f78", rec.ID, rec.ID+"-signready.pdf", "application/pdf", pdfBytes); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ARTIFACT_ERROR", err.Error())
		return
	}
	rec.Version = updatedRow.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeDelete soft-deletes a sign-ready AcroForm record and removes its persisted PDF artifact.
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
	trimmedID := strings.TrimSpace(id)
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, trimmedID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "sign-ready record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	_ = h.store.DeleteArtifact(p.TenantID, "f78", trimmedID)
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": trimmedID, "deleted": true})
}

func compileSignReady(ctx context.Context, req CreateRequest, dims [2]float64) ([]FieldAnchor, []byte, string, engine.QPDFCheckResult, error) {
	const pxToPt = 72.0 / 96.0 // exact 0.75 pt/px
	anchors := make([]FieldAnchor, 0, len(req.Fields))
	acroFields := make([]engine.PDFAcroField, 0, len(req.Fields))
	lines := make([]string, 0, 1+len(req.Fields))
	lines = append(lines, fmt.Sprintf("Sign-Ready R33 AcroForm Package: %s (%s)", req.DocumentTitle, req.PageSize))
	for _, f := range req.Fields {
		llx := round2(f.XPx * pxToPt)
		urx := round2((f.XPx + f.WidthPx) * pxToPt)
		ury := round2(dims[1] - (f.YPx * pxToPt))
		lly := round2(dims[1] - ((f.YPx + f.HeightPx) * pxToPt))
		anchors = append(anchors, FieldAnchor{
			FieldName: f.FieldName,
			FieldType: f.FieldType,
			Page:      f.Page,
			BBoxPt:    [4]float64{llx, lly, urx, ury},
		})
		pdfFT := "Tx"
		switch f.FieldType {
		case "SIGNATURE":
			pdfFT = "Sig"
		case "INITIALS":
			pdfFT = "Btn"
		}
		acroFields = append(acroFields, engine.PDFAcroField{
			Name:      f.FieldName,
			FieldType: pdfFT,
			Page:      f.Page,
			Rect:      [4]float64{llx, lly, urx, ury},
			Required:  f.FieldType == "SIGNATURE",
		})
		lines = append(lines, fmt.Sprintf("Field %s (%s) p%d bboxPt=[%.2f, %.2f, %.2f, %.2f]", f.FieldName, f.FieldType, f.Page, llx, lly, urx, ury))
	}
	pdfBytes, err := engine.BuildPDF([][]string{lines}, engine.PDFOptions{
		Title:          req.DocumentTitle,
		Subject:        "Sign-Ready AcroForm R33 Coordinate-Anchor PDF",
		PageWidthPt:    dims[0],
		PageHeightPt:   dims[1],
		AcroFormFields: acroFields,
	})
	if err != nil {
		return nil, nil, "", engine.QPDFCheckResult{}, err
	}
	qpdfRes, err := engine.RunQPDFCheck(ctx, pdfBytes)
	if err != nil {
		return nil, nil, "", engine.QPDFCheckResult{}, err
	}
	sum := sha256.Sum256(pdfBytes)
	return anchors, pdfBytes, hex.EncodeToString(sum[:]), qpdfRes, nil
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func normalizeCreate(req CreateRequest) (CreateRequest, [2]float64, error) {
	req.DocumentTitle = strings.TrimSpace(req.DocumentTitle)
	if req.DocumentTitle == "" {
		return req, [2]float64{}, fmt.Errorf("document_title is required")
	}
	req.PageSize = strings.ToUpper(strings.TrimSpace(req.PageSize))
	if req.PageSize == "" {
		req.PageSize = "A4"
	}
	dims, ok := pageDimensionsPt[req.PageSize]
	if !ok {
		return req, [2]float64{}, fmt.Errorf("page_size must be A4, LETTER, or LEGAL")
	}
	if len(req.Fields) == 0 || len(req.Fields) > 200 {
		return req, [2]float64{}, fmt.Errorf("fields must contain 1..200 entries")
	}
	for i := range req.Fields {
		req.Fields[i].FieldName = strings.TrimSpace(req.Fields[i].FieldName)
		req.Fields[i].FieldType = strings.ToUpper(strings.TrimSpace(req.Fields[i].FieldType))
		if req.Fields[i].FieldType == "" {
			req.Fields[i].FieldType = "SIGNATURE"
		}
		if req.Fields[i].FieldName == "" || req.Fields[i].Page < 1 || req.Fields[i].WidthPx <= 0 || req.Fields[i].HeightPx <= 0 {
			return req, [2]float64{}, fmt.Errorf("fields[%d] requires field_name, page>=1, width_px>0, height_px>0", i)
		}
	}
	return req, dims, nil
}
