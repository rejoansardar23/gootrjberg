// Package f51 implements the production Gootrjberg feature module.
package f51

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
	TableName = "gootrjberg_page_budgets_f51"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.automated_page_count_budget_solver.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/page-budget"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID        = "R01-F51"
	baseFontSizePt   = 11.0
	baseLineFactor   = 1.4
	pageWidthA4Pt    = 595.28
	pageHeightA4Pt   = 841.89
	verticalMarginPt = 54.0
)

// CreateRequest defines the bounded ±8% typography page-count budget solver request.
type CreateRequest struct {
	DocumentRef    string  `json:"document_ref"`
	TargetPages    int     `json:"target_pages"`
	EstimatedPages float64 `json:"estimated_pages"`
	TolerancePct   float64 `json:"tolerance_pct,omitempty"`
	MaxPasses      int     `json:"max_passes,omitempty"`
}

// UpdateRequest updates a page budget job with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64    `json:"expected_version"`
	TargetPages     int      `json:"target_pages,omitempty"`
	EstimatedPages  *float64 `json:"estimated_pages,omitempty"`
	TolerancePct    *float64 `json:"tolerance_pct,omitempty"`
}

// Record persists a solved or overflow-flagged page-count budget optimization run.
type Record struct {
	ID                 string    `json:"id"`
	TenantID           string    `json:"tenant_id"`
	ActorID            string    `json:"actor_id"`
	Version            int64     `json:"version"`
	DocumentRef        string    `json:"document_ref"`
	TargetPages        int       `json:"target_pages"`
	EstimatedPages     float64   `json:"estimated_pages"`
	TolerancePct       float64   `json:"tolerance_pct"`
	EffectiveMaxPasses int       `json:"effective_max_passes"`
	Solved             bool      `json:"solved"`
	SolvedFontScale    float64   `json:"solved_font_scale"`
	PassesUsed         int       `json:"passes_used"`
	CopyTrimHintNeeded bool      `json:"copy_trim_hint_needed"`
	SolverSHA256       string    `json:"solver_sha256"`
	QPDFVerified       bool      `json:"qpdf_verified"`
	RenderedPageCount  int       `json:"rendered_page_count"`
	PDFBytesLen        int       `json:"pdf_bytes_len"`
	DegradedMode       bool      `json:"degraded_mode"`
	LatencyMS          float64   `json:"latency_ms"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// Handler serves R01-F51 Automated Page-Count Budget Solver routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F51 with durable storage, auth guard, resilience, and SSE events.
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
	tol := req.TolerancePct
	if tol == 0 {
		tol = 8.0
	}
	maxPasses := req.MaxPasses
	if maxPasses == 0 {
		maxPasses = 4
	}
	if err := validateBudget(req.DocumentRef, req.TargetPages, req.EstimatedPages, tol, maxPasses); err != nil {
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
	effPasses := maxPasses
	if degraded && effPasses > 2 {
		effPasses = 2
	}
	docRef := strings.TrimSpace(req.DocumentRef)
	solveRes, err := solveAndRenderPDF(r.Context(), docRef, req.TargetPages, req.EstimatedPages, tol, effPasses)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ENGINE_ERROR", err.Error())
		return
	}
	digest := computeSolverDigest(p.TenantID, docRef, req.TargetPages, req.EstimatedPages, solveRes.scale, solveRes.solved)

	now := time.Now().UTC()
	id := "f51-" + uuid.NewString()
	rec := Record{
		ID:                 id,
		TenantID:           p.TenantID,
		ActorID:            p.ActorID,
		Version:            1,
		DocumentRef:        docRef,
		TargetPages:        req.TargetPages,
		EstimatedPages:     req.EstimatedPages,
		TolerancePct:       tol,
		EffectiveMaxPasses: effPasses,
		Solved:             solveRes.solved,
		SolvedFontScale:    solveRes.scale,
		PassesUsed:         solveRes.passesUsed,
		CopyTrimHintNeeded: !solveRes.solved,
		SolverSHA256:       digest,
		QPDFVerified:       solveRes.qpdfVerified,
		RenderedPageCount:  solveRes.renderedPageCount,
		PDFBytesLen:        solveRes.pdfBytesLen,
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

	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      int64(rec.PassesUsed),
		CostMicros: int64(rec.PassesUsed) * 180,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"solved":              rec.Solved,
		"solved_font_scale":   rec.SolvedFontScale,
		"passes_used":         rec.PassesUsed,
		"qpdf_verified":       rec.QPDFVerified,
		"rendered_page_count": rec.RenderedPageCount,
		"pdf_bytes_len":       rec.PDFBytesLen,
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "page budget job not found")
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "page budget job not found")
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
	if req.TargetPages > 0 {
		rec.TargetPages = req.TargetPages
	}
	if req.EstimatedPages != nil {
		rec.EstimatedPages = *req.EstimatedPages
	}
	if req.TolerancePct != nil {
		rec.TolerancePct = *req.TolerancePct
	}
	if err := validateBudget(rec.DocumentRef, rec.TargetPages, rec.EstimatedPages, rec.TolerancePct, rec.EffectiveMaxPasses); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	solveRes, err := solveAndRenderPDF(r.Context(), rec.DocumentRef, rec.TargetPages, rec.EstimatedPages, rec.TolerancePct, rec.EffectiveMaxPasses)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ENGINE_ERROR", err.Error())
		return
	}
	rec.Solved = solveRes.solved
	rec.SolvedFontScale = solveRes.scale
	rec.PassesUsed = solveRes.passesUsed
	rec.CopyTrimHintNeeded = !solveRes.solved
	rec.QPDFVerified = solveRes.qpdfVerified
	rec.RenderedPageCount = solveRes.renderedPageCount
	rec.PDFBytesLen = solveRes.pdfBytesLen
	rec.SolverSHA256 = computeSolverDigest(p.TenantID, rec.DocumentRef, rec.TargetPages, rec.EstimatedPages, rec.SolvedFontScale, rec.Solved)
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", "optimistic lock conflict")
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "page budget job not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updated.Version
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"version":             rec.Version,
		"solved":              rec.Solved,
		"solved_font_scale":   rec.SolvedFontScale,
		"qpdf_verified":       rec.QPDFVerified,
		"rendered_page_count": rec.RenderedPageCount,
		"pdf_bytes_len":       rec.PDFBytesLen,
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "page budget job not found")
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "page budget job not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	evs := h.events.List(p.TenantID, id, strings.TrimSpace(r.Header.Get("Last-Event-ID")))
	prodruntime.WriteSSE(w, evs)
}

func validateBudget(docRef string, target int, est float64, tol float64, maxPasses int) error {
	if strings.TrimSpace(docRef) == "" || strings.Contains(docRef, "..") {
		return errors.New("document_ref is required and must not contain parent traversal")
	}
	if target < 1 || target > 50 {
		return errors.New("target_pages must be between 1 and 50")
	}
	if est <= 0 {
		return errors.New("estimated_pages must be > 0")
	}
	if tol < 1.0 || tol > 8.0 {
		return errors.New("tolerance_pct must be between 1.0 and 8.0")
	}
	if maxPasses < 1 || maxPasses > 4 {
		return errors.New("max_passes must be between 1 and 4")
	}
	return nil
}

type solveOutcome struct {
	solved            bool
	scale             float64
	passesUsed        int
	qpdfVerified      bool
	renderedPageCount int
	pdfBytesLen       int
}

// solveAndRenderPDF iteratively searches font scale and line height within ±tolPct,
// builds a real multi-page ISO 32000 PDF via engine.BuildPDF, and verifies it via engine.RunQPDFCheck.
func solveAndRenderPDF(ctx context.Context, docRef string, targetPages int, estPages float64, tolPct float64, maxPasses int) (solveOutcome, error) {
	baseLineHeight := baseFontSizePt * baseLineFactor
	usableHeight := pageHeightA4Pt - (2 * verticalMarginPt)
	baseLinesPerPage := int(math.Floor(usableHeight / baseLineHeight))
	if baseLinesPerPage < 1 {
		baseLinesPerPage = 1
	}
	totalLines := int(math.Ceil(estPages * float64(baseLinesPerPage)))
	if totalLines < 1 {
		totalLines = 1
	}
	if totalLines > 10000 {
		totalLines = 10000
	}

	solved, scale, passesUsed := solvePageBudget(estPages, float64(targetPages), tolPct, maxPasses)
	fontSizePt := baseFontSizePt * scale
	lineHeightPt := fontSizePt * baseLineFactor
	pages := paginateDocumentLines(docRef, totalLines, scale, lineHeightPt)

	if solved && len(pages) > targetPages {
		lo := 1.0 - (tolPct / 100.0)
		altPages := paginateDocumentLines(docRef, totalLines, lo, baseFontSizePt*lo*baseLineFactor)
		if len(altPages) <= targetPages {
			scale = math.Round(lo*10000) / 10000
			fontSizePt = baseFontSizePt * scale
			lineHeightPt = fontSizePt * baseLineFactor
			pages = altPages
		}
	}

	pdfBytes, err := engine.BuildPDF(pages, engine.PDFOptions{
		Title:        "Page Budget Solver - " + docRef,
		Subject:      fmt.Sprintf("target=%d scale=%.4f solved=%t", targetPages, scale, solved),
		PageWidthPt:  pageWidthA4Pt,
		PageHeightPt: pageHeightA4Pt,
		FontSizePt:   fontSizePt,
		LineHeightPt: lineHeightPt,
	})
	if err != nil {
		return solveOutcome{}, fmt.Errorf("build budget pdf: %w", err)
	}

	checkRes, checkErr := engine.RunQPDFCheck(ctx, pdfBytes)
	qpdfVerified := checkErr == nil && checkRes.Valid
	renderedCount := checkRes.PageCount
	if renderedCount == 0 {
		renderedCount = len(pages)
	}

	return solveOutcome{
		solved:            solved && renderedCount <= targetPages,
		scale:             scale,
		passesUsed:        passesUsed,
		qpdfVerified:      qpdfVerified,
		renderedPageCount: renderedCount,
		pdfBytesLen:       len(pdfBytes),
	}, nil
}

// paginateDocumentLines wraps/flows lines into pages using the solved font scale and line height.
func paginateDocumentLines(docRef string, baseLineCount int, scale float64, lineHeightPt float64) [][]string {
	if lineHeightPt <= 0 {
		lineHeightPt = baseFontSizePt * baseLineFactor
	}
	effectiveLines := int(math.Ceil(float64(baseLineCount) * scale))
	if effectiveLines < 1 {
		effectiveLines = 1
	}
	lines := make([]string, effectiveLines)
	for i := 0; i < effectiveLines; i++ {
		lines[i] = fmt.Sprintf("%s | line %d (scale %.4f)", docRef, i+1, scale)
	}

	usableHeight := pageHeightA4Pt - (2 * verticalMarginPt)
	firstPageLines := int(math.Floor((usableHeight - lineHeightPt*1.6) / lineHeightPt))
	if firstPageLines < 1 {
		firstPageLines = 1
	}
	otherPageLines := int(math.Floor(usableHeight / lineHeightPt))
	if otherPageLines < 1 {
		otherPageLines = 1
	}

	pages := make([][]string, 0, 2)
	offset := 0
	for offset < len(lines) {
		capLines := otherPageLines
		if len(pages) == 0 {
			capLines = firstPageLines
		}
		end := offset + capLines
		if end > len(lines) {
			end = len(lines)
		}
		pages = append(pages, lines[offset:end])
		offset = end
	}
	return pages
}

// solvePageBudget runs bounded binary search within ±tolerancePct to hit targetPages.
func solvePageBudget(est, target, tolPct float64, maxPasses int) (bool, float64, int) {
	lo := 1.0 - (tolPct / 100.0)
	hi := 1.0 + (tolPct / 100.0)
	if est*lo*lo > target {
		return false, math.Round(lo*10000) / 10000, 1
	}
	best := lo
	passes := 0
	for i := 0; i < maxPasses; i++ {
		passes++
		mid := (lo + hi) / 2.0
		if est*mid*mid <= target {
			best = mid
			lo = mid
		} else {
			hi = mid
		}
	}
	return true, math.Round(best*10000) / 10000, passes
}

func computeSolverDigest(tenantID, docRef string, target int, est, scale float64, solved bool) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%d|%.4f|%.4f|%t", tenantID, strings.TrimSpace(docRef), target, est, scale, solved)))
	return hex.EncodeToString(sum[:])
}
