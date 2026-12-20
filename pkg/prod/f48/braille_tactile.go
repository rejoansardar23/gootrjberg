// Package f48 implements the production Gootrjberg feature module.
package f48

import (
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

const (
	// TableName implements the TableName contract for this production package.
	TableName = "gootrjberg_braille_exports_f48"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.braille_brf_pef_tactile_graphics_exporter.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/braille-exporter"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID           = "R01-F48"
	defaultCellsPerLine = 40
	defaultLinesPerPage = 25
	tactileMinStrokeMM  = 0.8
)

var allowedBrailleTables = map[string]bool{
	"en-ueb-g2": true,
	"en-ueb-g1": true,
	"de-g2":     true,
	"fr-bfu-g2": true,
	"es-g1":     true,
}

var allowedOutputFormats = map[string]bool{
	"BRF":          true,
	"PEF":          true,
	"DUAL_BRF_PEF": true,
}

// CreateRequest defines the R01-F48 Braille BRF/PEF and tactile graphics export request.
type CreateRequest struct {
	SourceText        string `json:"source_text"`
	BrailleTable      string `json:"braille_table"`
	OutputFormat      string `json:"output_format"`
	CellsPerLine      int    `json:"cells_per_line"`
	LinesPerPage      int    `json:"lines_per_page"`
	TactileSVGEnabled bool   `json:"tactile_svg_enabled"`
}

// UpdateRequest updates a Braille export job record with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion   int64  `json:"expected_version"`
	BrailleTable      string `json:"braille_table,omitempty"`
	OutputFormat      string `json:"output_format,omitempty"`
	TactileSVGEnabled *bool  `json:"tactile_svg_enabled,omitempty"`
}

// Record persists a Braille BRF/PEF and tactile graphics export job.
type Record struct {
	ID                    string    `json:"id"`
	TenantID              string    `json:"tenant_id"`
	ActorID               string    `json:"actor_id"`
	Version               int64     `json:"version"`
	SourceText            string    `json:"source_text"`
	BrailleTable          string    `json:"braille_table"`
	OutputFormat          string    `json:"output_format"`
	CellsPerLine          int       `json:"cells_per_line"`
	LinesPerPage          int       `json:"lines_per_page"`
	TactileSVGEnabled     bool      `json:"tactile_svg_enabled"`
	EffectiveTactileSVG   bool      `json:"effective_tactile_svg"`
	EstimatedBraillePages int       `json:"estimated_braille_pages"`
	TactileMinStrokeMM    float64   `json:"tactile_min_stroke_mm"`
	ExportMode            string    `json:"export_mode"`
	BRFContent            string    `json:"brf_content"`
	UnicodeBraille        string    `json:"unicode_braille"`
	PEFXML                string    `json:"pef_xml,omitempty"`
	TactileSVG            string    `json:"tactile_svg,omitempty"`
	ActualCellCount       int       `json:"actual_cell_count"`
	EmbossSHA256          string    `json:"emboss_sha256"`
	DegradedMode          bool      `json:"degraded_mode"`
	LatencyMS             float64   `json:"latency_ms"`
	CreatedAt             time.Time `json:"created_at"`
	UpdatedAt             time.Time `json:"updated_at"`
}

// Handler serves R01-F48 Braille BRF/PEF & Tactile Graphics Exporter routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F48 with durable storage, auth guard, resilience, and CloudEvents.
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
	if req.CellsPerLine == 0 {
		req.CellsPerLine = defaultCellsPerLine
	}
	if req.LinesPerPage == 0 {
		req.LinesPerPage = defaultLinesPerPage
	}
	if err := validateBrailleInput(req.SourceText, req.BrailleTable, req.OutputFormat, req.CellsPerLine, req.LinesPerPage); err != nil {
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
	mode := "full_braille_and_tactile_export"
	if degraded {
		mode = "text_braille_only_degraded"
	}

	now := time.Now().UTC()
	id := "f48-" + uuid.NewString()
	rec := Record{
		ID:                 id,
		TenantID:           p.TenantID,
		ActorID:            p.ActorID,
		Version:            1,
		SourceText:         strings.TrimSpace(req.SourceText),
		BrailleTable:       strings.TrimSpace(req.BrailleTable),
		OutputFormat:       strings.TrimSpace(req.OutputFormat),
		CellsPerLine:       req.CellsPerLine,
		LinesPerPage:       req.LinesPerPage,
		TactileSVGEnabled:  req.TactileSVGEnabled,
		TactileMinStrokeMM: tactileMinStrokeMM,
		ExportMode:         mode,
		DegradedMode:       degraded,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	applyBrailleEngine(&rec)
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0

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
		Units:      int64(rec.EstimatedBraillePages),
		CostMicros: int64(rec.EstimatedBraillePages) * 120,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"braille_table":           rec.BrailleTable,
		"output_format":           rec.OutputFormat,
		"estimated_braille_pages": rec.EstimatedBraillePages,
		"actual_cell_count":       rec.ActualCellCount,
		"effective_tactile_svg":   rec.EffectiveTactileSVG,
		"emboss_sha256":           rec.EmbossSHA256,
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "braille export job not found")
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "braille export job not found")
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
	if strings.TrimSpace(req.BrailleTable) != "" {
		rec.BrailleTable = strings.TrimSpace(req.BrailleTable)
	}
	if strings.TrimSpace(req.OutputFormat) != "" {
		rec.OutputFormat = strings.TrimSpace(req.OutputFormat)
	}
	if req.TactileSVGEnabled != nil {
		rec.TactileSVGEnabled = *req.TactileSVGEnabled
	}
	if err := validateBrailleInput(rec.SourceText, rec.BrailleTable, rec.OutputFormat, rec.CellsPerLine, rec.LinesPerPage); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	rec.DegradedMode = h.res.IsDegraded(p.TenantID) || h.res.IsCircuitOpen(p.TenantID)
	if rec.DegradedMode {
		rec.ExportMode = "text_braille_only_degraded"
	} else {
		rec.ExportMode = "full_braille_and_tactile_export"
	}
	applyBrailleEngine(&rec)
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", "optimistic lock conflict")
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "braille export job not found")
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "braille export job not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func applyBrailleEngine(rec *Record) {
	grade := 1
	if strings.Contains(strings.ToLower(rec.BrailleTable), "g2") {
		grade = 2
	}
	brf, uni, cellCount := engine.GenerateBrailleBRF(rec.SourceText, grade)
	rec.BRFContent = brf
	rec.UnicodeBraille = uni
	rec.ActualCellCount = cellCount

	if rec.OutputFormat == "PEF" || rec.OutputFormat == "DUAL_BRF_PEF" {
		title := rec.ID
		if title == "" {
			title = "Braille Export"
		}
		rec.PEFXML = engine.GenerateBraillePEF(title, uni, rec.CellsPerLine, rec.LinesPerPage)
	} else {
		rec.PEFXML = ""
	}

	rec.EffectiveTactileSVG = rec.TactileSVGEnabled && !rec.DegradedMode
	if rec.EffectiveTactileSVG {
		rec.TactileSVG = engine.GenerateTactileSVG(uni)
	} else {
		rec.TactileSVG = ""
	}

	rec.EstimatedBraillePages = estimateBraillePages(rec.ActualCellCount, rec.CellsPerLine, rec.LinesPerPage)
	rec.TactileMinStrokeMM = tactileMinStrokeMM
	rec.EmbossSHA256 = computeEmbossSHA256(
		rec.TenantID,
		rec.SourceText,
		rec.BrailleTable,
		rec.OutputFormat,
		rec.CellsPerLine,
		rec.LinesPerPage,
		rec.EffectiveTactileSVG,
		rec.BRFContent,
		rec.PEFXML,
		rec.TactileSVG,
	)
}

func validateBrailleInput(sourceText, brailleTable, outputFormat string, cellsPerLine, linesPerPage int) error {
	if strings.TrimSpace(sourceText) == "" {
		return errors.New("source_text is required and must be non-empty")
	}
	if !allowedBrailleTables[strings.TrimSpace(brailleTable)] {
		return fmt.Errorf("unsupported braille_table %q", brailleTable)
	}
	if !allowedOutputFormats[strings.TrimSpace(outputFormat)] {
		return fmt.Errorf("unsupported output_format %q", outputFormat)
	}
	if cellsPerLine < 20 || cellsPerLine > 44 {
		return errors.New("cells_per_line must be between 20 and 44")
	}
	if linesPerPage < 10 || linesPerPage > 32 {
		return errors.New("lines_per_page must be between 10 and 32")
	}
	return nil
}

func estimateBraillePages(cellCount, cellsPerLine, linesPerPage int) int {
	charsPerPage := cellsPerLine * linesPerPage
	if charsPerPage < 1 {
		return 1
	}
	if cellCount < 1 {
		return 1
	}
	pages := (cellCount + charsPerPage - 1) / charsPerPage
	if pages < 1 {
		return 1
	}
	return pages
}

func computeEmbossSHA256(tenantID, sourceText, brailleTable, outputFormat string, cellsPerLine, linesPerPage int, effectiveTactile bool, brf, pef, tactile string) string {
	raw := fmt.Sprintf("%s|%s|%s|%d|%d|%t|%s|%s|%s|%s",
		tenantID,
		strings.TrimSpace(brailleTable),
		strings.TrimSpace(outputFormat),
		cellsPerLine,
		linesPerPage,
		effectiveTactile,
		strings.TrimSpace(sourceText),
		brf,
		pef,
		tactile,
	)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}
