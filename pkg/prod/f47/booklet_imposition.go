// Package f47 implements the production Gootrjberg feature module.
package f47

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
	TableName = "gootrjberg_imposition_jobs_f47"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.booklet_imposition_signature_sheet_layout.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/booklet-imposition"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F47"
)

var allowedLayouts = map[string]bool{
	"saddle_stitch": true,
	"2_up":          true,
	"4_up":          true,
}

var allowedSheetSizes = map[string]bool{
	"A3":      true,
	"SRA3":    true,
	"TABLOID": true,
	"B2":      true,
}

var allowedBindingEdges = map[string]bool{
	"left":  true,
	"right": true,
	"top":   true,
}

// SheetSide represents a front/back imposed press-sheet pair.
type SheetSide struct {
	SheetIndex int    `json:"sheet_index"`
	FrontPair  [2]int `json:"front_pair"`
	BackPair   [2]int `json:"back_pair"`
}

// CreateRequest defines the strict booklet imposition & signature sheet-layout request.
type CreateRequest struct {
	DocumentRef    string  `json:"document_ref"`
	LayoutMode     string  `json:"layout_mode"`
	SignaturePages int     `json:"signature_pages"`
	SheetSize      string  `json:"sheet_size"`
	BindingEdge    string  `json:"binding_edge"`
	GutterMM       float64 `json:"gutter_mm"`
	CreepMM        float64 `json:"creep_mm"`
}

// UpdateRequest updates an imposition job with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64    `json:"expected_version"`
	LayoutMode      string   `json:"layout_mode,omitempty"`
	SignaturePages  int      `json:"signature_pages,omitempty"`
	GutterMM        *float64 `json:"gutter_mm,omitempty"`
	CreepMM         *float64 `json:"creep_mm,omitempty"`
}

// Record persists an imposed signature sheet layout with deterministic page-order matrix.
type Record struct {
	ID               string      `json:"id"`
	TenantID         string      `json:"tenant_id"`
	ActorID          string      `json:"actor_id"`
	Version          int64       `json:"version"`
	DocumentRef      string      `json:"document_ref"`
	LayoutMode       string      `json:"layout_mode"`
	SignaturePages   int         `json:"signature_pages"`
	SheetSize        string      `json:"sheet_size"`
	BindingEdge      string      `json:"binding_edge"`
	GutterMM         float64     `json:"gutter_mm"`
	CreepMM          float64     `json:"creep_mm"`
	SheetOrder       []SheetSide `json:"sheet_order"`
	FoldMarksEnabled bool        `json:"fold_marks_enabled"`
	ImpositionSHA256 string      `json:"imposition_sha256"`
	ImposedPDFBytes  int         `json:"imposed_pdf_bytes"`
	QPDFVerified     bool        `json:"qpdf_verified"`
	QPDFEngine       string      `json:"qpdf_engine"`
	ImposedPDFBase64 string      `json:"imposed_pdf_base64"`
	DegradedMode     bool        `json:"degraded_mode"`
	LatencyMS        float64     `json:"latency_ms"`
	CreatedAt        time.Time   `json:"created_at"`
	UpdatedAt        time.Time   `json:"updated_at"`
}

// Handler serves R01-F47 Booklet Imposition & Signature Sheet-Layout routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F47 with durable storage, auth guard, resilience, and SSE events.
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
	if err := validateImposition(req.DocumentRef, req.LayoutMode, req.SignaturePages, req.SheetSize, req.BindingEdge, req.GutterMM, req.CreepMM); err != nil {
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
	docRef := strings.TrimSpace(req.DocumentRef)
	layoutMode := strings.TrimSpace(req.LayoutMode)
	sheetSize := strings.TrimSpace(req.SheetSize)
	bindingEdge := strings.TrimSpace(req.BindingEdge)
	sheets := computeSignatureSheets(req.SignaturePages)
	digest := computeImpositionDigest(p.TenantID, docRef, layoutMode, req.SignaturePages, sheets)

	imposedPDF, qpdfVerified, qpdfEngine, err := renderImposedBooklet(r.Context(), docRef, layoutMode, sheetSize, bindingEdge, req.SignaturePages, sheets)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "IMPOSITION_ERROR", err.Error())
		return
	}

	now := time.Now().UTC()
	id := "f47-" + uuid.NewString()
	rec := Record{
		ID:               id,
		TenantID:         p.TenantID,
		ActorID:          p.ActorID,
		Version:          1,
		DocumentRef:      docRef,
		LayoutMode:       layoutMode,
		SignaturePages:   req.SignaturePages,
		SheetSize:        sheetSize,
		BindingEdge:      bindingEdge,
		GutterMM:         req.GutterMM,
		CreepMM:          req.CreepMM,
		SheetOrder:       sheets,
		FoldMarksEnabled: !degraded,
		ImpositionSHA256: digest,
		ImposedPDFBytes:  len(imposedPDF),
		QPDFVerified:     qpdfVerified,
		QPDFEngine:       qpdfEngine,
		ImposedPDFBase64: base64.StdEncoding.EncodeToString(imposedPDF),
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
		Units:      int64(len(sheets)),
		CostMicros: int64(len(sheets)) * 250,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"signature_pages":   rec.SignaturePages,
		"physical_sheets":   len(rec.SheetOrder),
		"imposition_sha256": rec.ImpositionSHA256,
		"imposed_pdf_bytes": rec.ImposedPDFBytes,
		"qpdf_verified":     rec.QPDFVerified,
		"qpdf_engine":       rec.QPDFEngine,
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "imposition job not found")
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "imposition job not found")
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
	if strings.TrimSpace(req.LayoutMode) != "" {
		rec.LayoutMode = strings.TrimSpace(req.LayoutMode)
	}
	if req.SignaturePages > 0 {
		rec.SignaturePages = req.SignaturePages
	}
	if req.GutterMM != nil {
		rec.GutterMM = *req.GutterMM
	}
	if req.CreepMM != nil {
		rec.CreepMM = *req.CreepMM
	}
	if err := validateImposition(rec.DocumentRef, rec.LayoutMode, rec.SignaturePages, rec.SheetSize, rec.BindingEdge, rec.GutterMM, rec.CreepMM); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	rec.SheetOrder = computeSignatureSheets(rec.SignaturePages)
	rec.ImpositionSHA256 = computeImpositionDigest(p.TenantID, rec.DocumentRef, rec.LayoutMode, rec.SignaturePages, rec.SheetOrder)
	imposedPDF, qpdfVerified, qpdfEngine, err := renderImposedBooklet(r.Context(), rec.DocumentRef, rec.LayoutMode, rec.SheetSize, rec.BindingEdge, rec.SignaturePages, rec.SheetOrder)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "IMPOSITION_ERROR", err.Error())
		return
	}
	rec.ImposedPDFBytes = len(imposedPDF)
	rec.QPDFVerified = qpdfVerified
	rec.QPDFEngine = qpdfEngine
	rec.ImposedPDFBase64 = base64.StdEncoding.EncodeToString(imposedPDF)
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", "optimistic lock conflict")
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "imposition job not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updated.Version
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"version":           rec.Version,
		"signature_pages":   rec.SignaturePages,
		"imposed_pdf_bytes": rec.ImposedPDFBytes,
		"qpdf_verified":     rec.QPDFVerified,
		"qpdf_engine":       rec.QPDFEngine,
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "imposition job not found")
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "imposition job not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	evs := h.events.List(p.TenantID, id, strings.TrimSpace(r.Header.Get("Last-Event-ID")))
	prodruntime.WriteSSE(w, evs)
}

func validateImposition(docRef, layout string, sigPages int, sheetSize, edge string, gutter, creep float64) error {
	if strings.TrimSpace(docRef) == "" || strings.Contains(docRef, "..") {
		return errors.New("document_ref is required and must not contain parent traversal")
	}
	if !allowedLayouts[strings.TrimSpace(layout)] {
		return fmt.Errorf("unsupported layout_mode %q", layout)
	}
	if sigPages < 4 || sigPages > 64 || sigPages%4 != 0 {
		return errors.New("signature_pages must be a multiple of 4 between 4 and 64")
	}
	if !allowedSheetSizes[strings.TrimSpace(sheetSize)] {
		return fmt.Errorf("unsupported sheet_size %q", sheetSize)
	}
	if !allowedBindingEdges[strings.TrimSpace(edge)] {
		return fmt.Errorf("unsupported binding_edge %q", edge)
	}
	if gutter < 0 || gutter > 50 {
		return errors.New("gutter_mm must be between 0 and 50")
	}
	if creep < 0 || creep > 10 {
		return errors.New("creep_mm must be between 0 and 10")
	}
	return nil
}

// computeSignatureSheets produces deterministic saddle-stitch front/back press sheet pairs.
func computeSignatureSheets(n int) []SheetSide {
	sheetCount := n / 4
	out := make([]SheetSide, 0, sheetCount)
	for i := 0; i < sheetCount; i++ {
		frontLeft := n - (2 * i)
		frontRight := (2 * i) + 1
		backLeft := (2 * i) + 2
		backRight := n - (2 * i) - 1
		out = append(out, SheetSide{
			SheetIndex: i + 1,
			FrontPair:  [2]int{frontLeft, frontRight},
			BackPair:   [2]int{backLeft, backRight},
		})
	}
	return out
}

func impositionPageOrder(sheets []SheetSide) []int {
	order := make([]int, 0, len(sheets)*4)
	for _, s := range sheets {
		order = append(order, s.FrontPair[0], s.FrontPair[1], s.BackPair[0], s.BackPair[1])
	}
	return order
}

func renderImposedBooklet(ctx context.Context, docRef, layoutMode, sheetSize, bindingEdge string, sigPages int, sheets []SheetSide) ([]byte, bool, string, error) {
	pages := make([][]string, sigPages)
	for i := 0; i < sigPages; i++ {
		pages[i] = []string{
			fmt.Sprintf("Document: %s", docRef),
			fmt.Sprintf("Layout: %s | Sheet: %s | Binding: %s", layoutMode, sheetSize, bindingEdge),
			fmt.Sprintf("Source Page %d of %d", i+1, sigPages),
		}
	}
	srcPDF, err := engine.BuildPDF(pages, engine.PDFOptions{
		Title:   "Booklet Imposition: " + docRef,
		Subject: fmt.Sprintf("R01-F47 %s %d-page signature", layoutMode, sigPages),
	})
	if err != nil {
		return nil, false, "", fmt.Errorf("build source pdf: %w", err)
	}
	order := impositionPageOrder(sheets)
	imposedPDF, imposeEngine, err := engine.RunQPDFImpose(ctx, srcPDF, order)
	if err != nil {
		return nil, false, imposeEngine, fmt.Errorf("impose pdf: %w", err)
	}
	checkRes, err := engine.RunQPDFCheck(ctx, imposedPDF)
	if err != nil {
		return nil, false, checkRes.Engine, fmt.Errorf("verify imposed pdf: %w", err)
	}
	qpdfEngine := checkRes.Engine
	if qpdfEngine == "" {
		qpdfEngine = imposeEngine
	}
	return imposedPDF, checkRes.Valid, qpdfEngine, nil
}

func computeImpositionDigest(tenantID, docRef, layout string, sigPages int, sheets []SheetSide) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s|%s|%s|%d", tenantID, strings.TrimSpace(docRef), strings.TrimSpace(layout), sigPages)
	for _, s := range sheets {
		fmt.Fprintf(h, "|%d:%d,%d/%d,%d", s.SheetIndex, s.FrontPair[0], s.FrontPair[1], s.BackPair[0], s.BackPair[1])
	}
	return hex.EncodeToString(h.Sum(nil))
}
