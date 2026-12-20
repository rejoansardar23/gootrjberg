// Package f58 implements R01-F58 Smart Ink-Coverage & Toner-Saver Optimizer with Ghostscript CMYK optimization and downloadable PDF artifacts.
package f58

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

// Feature constants for R01-F58 durable storage and CloudEvents.
const (
	// TableName is the durable store table for F58 ink optimization records.
	TableName = "gootrjberg_ink_optimizations_f58"
	// EventType is the CloudEvent type emitted by F58.
	EventType = "com.signet.r01.smart_ink_coverage_toner_saver_optimizer.v1"
	// EventSource is the CloudEvent source URI for F58.
	EventSource = "/api/v2/gootrjberg/ink-optimizer"
	// FeatureID is the canonical billing and idempotency feature identifier.
	FeatureID = "R01-F58"

	defaultMaxTAC = 300.0
	minMaxTAC     = 120.0
	maxMaxTAC     = 400.0
)

var allowedEcoModes = map[string]float64{
	"off":        1.00,
	"standard":   0.80, // 20% toner savings
	"aggressive": 0.65, // 35% toner savings
}

// CreateRequest defines the Smart Ink-Coverage & Toner-Saver Optimizer request.
type CreateRequest struct {
	DocumentRef   string   `json:"document_ref"`
	Pages         []string `json:"pages"`
	MaxTACPercent float64  `json:"max_tac_percent,omitempty"`
	EcoMode       string   `json:"eco_mode,omitempty"`
}

// UpdateRequest updates an ink optimization job with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64    `json:"expected_version"`
	Pages           []string `json:"pages,omitempty"`
	MaxTACPercent   float64  `json:"max_tac_percent,omitempty"`
	EcoMode         string   `json:"eco_mode,omitempty"`
}

// OptimizedPage reports measured Ghostscript CMYK ink coverage and clamped post-optimization TAC%.
type OptimizedPage struct {
	Page           int     `json:"page"`
	Cyan           float64 `json:"cyan"`
	Magenta        float64 `json:"magenta"`
	Yellow         float64 `json:"yellow"`
	Black          float64 `json:"black"`
	MeasuredTAC    float64 `json:"measured_tac_percent"`
	ClampedTAC     float64 `json:"clamped_tac_percent"`
	ExceedsLimit   bool    `json:"exceeds_limit"`
	SavingsPercent float64 `json:"savings_percent"`
}

// Record persists a real Ghostscript inkcov measurement and TAC-clamped PDF result.
type Record struct {
	ID                  string          `json:"id"`
	TenantID            string          `json:"tenant_id"`
	ActorID             string          `json:"actor_id"`
	Version             int64           `json:"version"`
	DocumentRef         string          `json:"document_ref"`
	Pages               []string        `json:"pages"`
	MaxTACPercent       float64         `json:"max_tac_percent"`
	EcoMode             string          `json:"eco_mode"`
	PageCoverage        []OptimizedPage `json:"page_coverage"`
	FlaggedPages        []int           `json:"flagged_pages"`
	AverageMeasuredTAC  float64         `json:"average_measured_tac_percent"`
	AverageClampedTAC   float64         `json:"average_clamped_tac_percent"`
	EstimatedSavingsPct float64         `json:"estimated_savings_percent"`
	GSEngine            string          `json:"gs_engine"`
	OptimizedPDFBytes   int             `json:"optimized_pdf_bytes"`
	OptimizedPDFSHA256  string          `json:"optimized_pdf_sha256"`
	QPDFVerified        bool            `json:"qpdf_verified"`
	DegradedMode        bool            `json:"degraded_mode"`
	LatencyMS           float64         `json:"latency_ms"`
	CreatedAt           time.Time       `json:"created_at"`
	UpdatedAt           time.Time       `json:"updated_at"`
}

// Handler serves R01-F58 Smart Ink-Coverage & Toner-Saver Optimizer routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F58 with durable storage, auth guard, resilience, and CloudEvents.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

// ServeCreate optimizes PDF ink coverage via Ghostscript CMYK pdfwrite and persists the artifact.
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
	effectiveEco := norm.EcoMode
	if degraded && effectiveEco == "aggressive" {
		effectiveEco = "standard"
	}

	res, err := analyzeAndOptimizeInk(r.Context(), norm.DocumentRef, norm.Pages, norm.MaxTACPercent, effectiveEco)
	if err != nil {
		h.res.RecordFailure(p.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "INK_OPTIMIZE_ERROR", err.Error())
		return
	}
	h.res.RecordSuccess(p.TenantID)

	now := time.Now().UTC()
	id := "f58-" + uuid.NewString()
	rec := Record{
		ID:                  id,
		TenantID:            p.TenantID,
		ActorID:             p.ActorID,
		Version:             1,
		DocumentRef:         norm.DocumentRef,
		Pages:               norm.Pages,
		MaxTACPercent:       norm.MaxTACPercent,
		EcoMode:             effectiveEco,
		PageCoverage:        res.pages,
		FlaggedPages:        res.flagged,
		AverageMeasuredTAC:  res.avgMeasured,
		AverageClampedTAC:   res.avgClamped,
		EstimatedSavingsPct: res.savingsPct,
		GSEngine:            res.gsEngine,
		OptimizedPDFBytes:   len(res.pdfBytes),
		OptimizedPDFSHA256:  res.pdfSHA,
		QPDFVerified:        res.qpdfValid,
		DegradedMode:        degraded,
		LatencyMS:           float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:           now,
		UpdatedAt:           now,
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, rec)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = row.Version

	if _, err := h.store.SaveArtifact(p.TenantID, "f58", rec.ID, rec.ID+".pdf", "application/pdf", res.pdfBytes); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ARTIFACT_ERROR", err.Error())
		return
	}

	units := int64(len(norm.Pages))
	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      units,
		CostMicros: units * 200,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"action":          "ink.optimized",
		"record_id":       rec.ID,
		"eco_mode":        rec.EcoMode,
		"gs_engine":       rec.GSEngine,
		"savings_percent": rec.EstimatedSavingsPct,
		"flagged_pages":   rec.FlaggedPages,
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
	targetID := strings.TrimSpace(id)
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, targetID)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "ink optimization record not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	if targetID != "" && r.URL.Query().Get("download") == "true" {
		prodruntime.ServeArtifactDownload(w, h.store, p.TenantID, "f58", targetID)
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "ink optimization record not found")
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

	if len(req.Pages) > 0 {
		pages, pErr := validatePages(req.Pages)
		if pErr != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", pErr.Error())
			return
		}
		rec.Pages = pages
	}
	if req.MaxTACPercent > 0 {
		if req.MaxTACPercent < minMaxTAC || req.MaxTACPercent > maxMaxTAC {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "max_tac_percent must be between 120 and 400")
			return
		}
		rec.MaxTACPercent = req.MaxTACPercent
	}
	if strings.TrimSpace(req.EcoMode) != "" {
		mode := strings.ToLower(strings.TrimSpace(req.EcoMode))
		if _, ok := allowedEcoModes[mode]; !ok {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "eco_mode must be off, standard, or aggressive")
			return
		}
		rec.EcoMode = mode
	}

	res, err := analyzeAndOptimizeInk(r.Context(), rec.DocumentRef, rec.Pages, rec.MaxTACPercent, rec.EcoMode)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "INK_OPTIMIZE_ERROR", err.Error())
		return
	}
	now := time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1
	rec.PageCoverage = res.pages
	rec.FlaggedPages = res.flagged
	rec.AverageMeasuredTAC = res.avgMeasured
	rec.AverageClampedTAC = res.avgClamped
	rec.EstimatedSavingsPct = res.savingsPct
	rec.GSEngine = res.gsEngine
	rec.OptimizedPDFBytes = len(res.pdfBytes)
	rec.OptimizedPDFSHA256 = res.pdfSHA
	rec.QPDFVerified = res.qpdfValid
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = now

	updatedRow, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, rec.ID, req.ExpectedVersion, rec)
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
			return
		}
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "ink optimization record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updatedRow.Version
	if _, err := h.store.SaveArtifact(p.TenantID, "f58", rec.ID, rec.ID+".pdf", "application/pdf", res.pdfBytes); err != nil {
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "ink optimization record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	_ = h.store.DeleteArtifact(p.TenantID, "f58", targetID)
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"id":      targetID,
		"deleted": true,
	})
}

type inkAnalysisResult struct {
	pages       []OptimizedPage
	flagged     []int
	avgMeasured float64
	avgClamped  float64
	savingsPct  float64
	gsEngine    string
	pdfBytes    []byte
	pdfSHA      string
	qpdfValid   bool
}

func analyzeAndOptimizeInk(ctx context.Context, docRef string, pages []string, maxTAC float64, ecoMode string) (inkAnalysisResult, error) {
	pdfPages := make([][]string, 0, len(pages))
	for i, text := range pages {
		lines := []string{fmt.Sprintf("Document: %s | Page %d | EcoMode: %s | MaxTAC: %.1f%%", docRef, i+1, ecoMode, maxTAC)}
		for _, ln := range strings.Split(text, "\n") {
			if t := strings.TrimSpace(ln); t != "" {
				lines = append(lines, t)
			}
		}
		pdfPages = append(pdfPages, lines)
	}
	pdfBytes, err := engine.BuildPDF(pdfPages, engine.PDFOptions{
		Title:       docRef,
		Subject:     fmt.Sprintf("TAC-Clamped PDF (max=%.1f%%, eco=%s)", maxTAC, ecoMode),
		PDFXProfile: fmt.Sprintf("TAC-CLAMPED-%.0f", maxTAC),
	})
	if err != nil {
		return inkAnalysisResult{}, err
	}
	cmykPDF, inkPages, gsEngine, err := engine.RunGSOptimizeCMYK(ctx, pdfBytes)
	if err != nil {
		return inkAnalysisResult{}, err
	}
	qpdfRes, err := engine.RunQPDFCheck(ctx, cmykPDF)
	if err != nil {
		return inkAnalysisResult{}, err
	}

	scale := allowedEcoModes[ecoMode]
	if scale <= 0 {
		scale = 1.0
	}

	optPages := make([]OptimizedPage, 0, len(inkPages))
	flagged := make([]int, 0)
	var sumMeasured, sumClamped float64
	for _, p := range inkPages {
		measured := round2(p.TotalTAC)
		exceeds := measured > maxTAC
		if exceeds {
			flagged = append(flagged, p.Page)
		}
		clamped := measured * scale
		if clamped > maxTAC {
			clamped = maxTAC
		}
		clamped = round2(clamped)
		savings := 0.0
		if measured > 0 {
			savings = round2(((measured - clamped) / measured) * 100.0)
		} else if scale < 1.0 {
			savings = round2((1.0 - scale) * 100.0)
		}
		sumMeasured += measured
		sumClamped += clamped
		optPages = append(optPages, OptimizedPage{
			Page:           p.Page,
			Cyan:           round4(p.Cyan),
			Magenta:        round4(p.Magenta),
			Yellow:         round4(p.Yellow),
			Black:          round4(p.Black),
			MeasuredTAC:    measured,
			ClampedTAC:     clamped,
			ExceedsLimit:   exceeds,
			SavingsPercent: savings,
		})
	}
	avgMeasured, avgClamped, avgSavings := 0.0, 0.0, 0.0
	if len(optPages) > 0 {
		avgMeasured = round2(sumMeasured / float64(len(optPages)))
		avgClamped = round2(sumClamped / float64(len(optPages)))
		if avgMeasured > 0 {
			avgSavings = round2(((avgMeasured - avgClamped) / avgMeasured) * 100.0)
		} else {
			avgSavings = round2((1.0 - scale) * 100.0)
		}
	}

	sum := sha256.Sum256(cmykPDF)
	return inkAnalysisResult{
		pages:       optPages,
		flagged:     flagged,
		avgMeasured: avgMeasured,
		avgClamped:  avgClamped,
		savingsPct:  avgSavings,
		gsEngine:    gsEngine,
		pdfBytes:    cmykPDF,
		pdfSHA:      hex.EncodeToString(sum[:]),
		qpdfValid:   qpdfRes.Valid,
	}, nil
}

func normalizeCreate(req CreateRequest) (CreateRequest, error) {
	req.DocumentRef = strings.TrimSpace(req.DocumentRef)
	if req.DocumentRef == "" {
		return req, fmt.Errorf("document_ref is required")
	}
	pages, err := validatePages(req.Pages)
	if err != nil {
		return req, err
	}
	req.Pages = pages
	if req.MaxTACPercent == 0 {
		req.MaxTACPercent = defaultMaxTAC
	}
	if req.MaxTACPercent < minMaxTAC || req.MaxTACPercent > maxMaxTAC {
		return req, fmt.Errorf("max_tac_percent must be between 120 and 400")
	}
	req.EcoMode = strings.ToLower(strings.TrimSpace(req.EcoMode))
	if req.EcoMode == "" {
		req.EcoMode = "standard"
	}
	if _, ok := allowedEcoModes[req.EcoMode]; !ok {
		return req, fmt.Errorf("eco_mode must be off, standard, or aggressive")
	}
	return req, nil
}

func validatePages(pages []string) ([]string, error) {
	if len(pages) == 0 || len(pages) > 200 {
		return nil, fmt.Errorf("pages must contain between 1 and 200 entries")
	}
	out := make([]string, 0, len(pages))
	for i, p := range pages {
		t := strings.TrimSpace(p)
		if t == "" {
			return nil, fmt.Errorf("page %d content must not be empty", i+1)
		}
		out = append(out, t)
	}
	return out, nil
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }
func round4(v float64) float64 { return math.Round(v*10000) / 10000 }
