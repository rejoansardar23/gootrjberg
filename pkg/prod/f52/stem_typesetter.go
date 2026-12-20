// Package f52 implements the production Gootrjberg feature module.
package f52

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
	TableName = "gootrjberg_stem_jobs_f52"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.mathml_4_chemical_smiles_vector_typesetter.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/stem-typesetter"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F52"
)

var allowedNotationEngines = map[string]bool{
	"mathml4":    true,
	"typst_math": true,
	"latex_svg":  true,
}

// CreateRequest defines the R01-F52 MathML 4 & Chemical SMILES vector typesetting request.
type CreateRequest struct {
	NotationEngine  string   `json:"notation_engine"`
	MathExpressions []string `json:"math_expressions"`
	SmilesMolecules []string `json:"smiles_molecules"`
}

// UpdateRequest updates a STEM typesetting job record with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64    `json:"expected_version"`
	NotationEngine  string   `json:"notation_engine,omitempty"`
	MathExpressions []string `json:"math_expressions,omitempty"`
	SmilesMolecules []string `json:"smiles_molecules,omitempty"`
}

// Record persists a STEM vector typesetting job and its SVG bundle digest.
type Record struct {
	ID                 string    `json:"id"`
	TenantID           string    `json:"tenant_id"`
	ActorID            string    `json:"actor_id"`
	Version            int64     `json:"version"`
	NotationEngine     string    `json:"notation_engine"`
	MathExpressions    []string  `json:"math_expressions"`
	SmilesMolecules    []string  `json:"smiles_molecules"`
	EquationCount      int       `json:"equation_count"`
	MoleculeCount      int       `json:"molecule_count"`
	ZeroRasterFallback bool      `json:"zero_raster_fallback"`
	TruncatedDegraded  bool      `json:"truncated_degraded"`
	SVGBundleSHA256    string    `json:"svg_bundle_sha256"`
	SVGMarkup          string    `json:"svg_markup"`
	SVGBytes           int       `json:"svg_bytes"`
	RenderedTokens     int       `json:"rendered_tokens"`
	PDFBytesLen        int       `json:"pdf_bytes_len"`
	DegradedMode       bool      `json:"degraded_mode"`
	LatencyMS          float64   `json:"latency_ms"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// Handler serves R01-F52 MathML 4 & Chemical SMILES Vector Typesetter routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F52 with durable storage, auth guard, resilience, and CloudEvents.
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
	notationEngine := strings.TrimSpace(req.NotationEngine)
	mathExprs := normalizeEntries(req.MathExpressions)
	smiles := normalizeEntries(req.SmilesMolecules)
	if err := validateStemInput(notationEngine, mathExprs, smiles); err != nil {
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
	totalItems := len(mathExprs) + len(smiles)
	truncated := degraded && totalItems > 50

	rendered, err := renderSTEMBundle(notationEngine, mathExprs, smiles, truncated)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ENGINE_ERROR", err.Error())
		return
	}
	digest := computeSVGBundleDigest(p.TenantID, notationEngine, mathExprs, smiles, degraded)

	now := time.Now().UTC()
	id := "f52-" + uuid.NewString()
	rec := Record{
		ID:                 id,
		TenantID:           p.TenantID,
		ActorID:            p.ActorID,
		Version:            1,
		NotationEngine:     notationEngine,
		MathExpressions:    mathExprs,
		SmilesMolecules:    smiles,
		EquationCount:      len(mathExprs),
		MoleculeCount:      len(smiles),
		ZeroRasterFallback: true,
		TruncatedDegraded:  truncated,
		SVGBundleSHA256:    digest,
		SVGMarkup:          rendered.svgMarkup,
		SVGBytes:           len(rendered.svgMarkup),
		RenderedTokens:     rendered.tokenCount,
		PDFBytesLen:        rendered.pdfBytesLen,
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
		Units:      int64(totalItems),
		CostMicros: int64(totalItems) * 120,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"notation_engine":      rec.NotationEngine,
		"equation_count":       rec.EquationCount,
		"molecule_count":       rec.MoleculeCount,
		"zero_raster_fallback": rec.ZeroRasterFallback,
		"truncated_degraded":   rec.TruncatedDegraded,
		"svg_bundle_sha256":    rec.SVGBundleSHA256,
		"svg_bytes":            rec.SVGBytes,
		"rendered_tokens":      rec.RenderedTokens,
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "stem typesetting job not found")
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "stem typesetting job not found")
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
	if strings.TrimSpace(req.NotationEngine) != "" {
		rec.NotationEngine = strings.TrimSpace(req.NotationEngine)
	}
	if req.MathExpressions != nil {
		rec.MathExpressions = normalizeEntries(req.MathExpressions)
	}
	if req.SmilesMolecules != nil {
		rec.SmilesMolecules = normalizeEntries(req.SmilesMolecules)
	}
	if err := validateStemInput(rec.NotationEngine, rec.MathExpressions, rec.SmilesMolecules); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}

	degraded := h.res.IsDegraded(p.TenantID) || h.res.IsCircuitOpen(p.TenantID)
	totalItems := len(rec.MathExpressions) + len(rec.SmilesMolecules)
	truncated := degraded && totalItems > 50

	rendered, err := renderSTEMBundle(rec.NotationEngine, rec.MathExpressions, rec.SmilesMolecules, truncated)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ENGINE_ERROR", err.Error())
		return
	}

	rec.EquationCount = len(rec.MathExpressions)
	rec.MoleculeCount = len(rec.SmilesMolecules)
	rec.ZeroRasterFallback = true
	rec.DegradedMode = degraded
	rec.TruncatedDegraded = truncated
	rec.SVGBundleSHA256 = computeSVGBundleDigest(p.TenantID, rec.NotationEngine, rec.MathExpressions, rec.SmilesMolecules, degraded)
	rec.SVGMarkup = rendered.svgMarkup
	rec.SVGBytes = len(rendered.svgMarkup)
	rec.RenderedTokens = rendered.tokenCount
	rec.PDFBytesLen = rendered.pdfBytesLen
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", "optimistic lock conflict")
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "stem typesetting job not found")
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "stem typesetting job not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

type stemRenderResult struct {
	svgMarkup   string
	tokenCount  int
	pdfBytesLen int
}

// renderSTEMBundle renders MathML/LaTeX equations and SMILES molecules into vector SVG via
// engine.RenderSTEMToSVG and archives them in a real PDF via engine.BuildPDF.
func renderSTEMBundle(notationEngine string, mathExprs, smiles []string, truncated bool) (stemRenderResult, error) {
	type svgEntry struct {
		markup string
		height int
	}
	const degradedCap = 50
	entries := make([]svgEntry, 0, len(mathExprs)+len(smiles))
	pdfLines := make([]string, 0, len(mathExprs)+len(smiles)+2)
	pdfLines = append(pdfLines, fmt.Sprintf("Notation Engine: %s", notationEngine))
	totalTokens := 0
	count := 0

	for _, expr := range mathExprs {
		if truncated && count >= degradedCap {
			break
		}
		svg, toks := engine.RenderSTEMToSVG(notationEngine, expr)
		entries = append(entries, svgEntry{markup: svg, height: 72})
		pdfLines = append(pdfLines, fmt.Sprintf("MATH [%d tokens]: %s", toks, expr))
		totalTokens += toks
		count++
	}
	for _, mol := range smiles {
		if truncated && count >= degradedCap {
			break
		}
		svg, atoms := engine.RenderSTEMToSVG("SMILES", mol)
		entries = append(entries, svgEntry{markup: svg, height: 100})
		pdfLines = append(pdfLines, fmt.Sprintf("SMILES [%d atoms]: %s", atoms, mol))
		totalTokens += atoms
		count++
	}

	var svgMarkup string
	if len(entries) == 1 {
		svgMarkup = entries[0].markup
	} else {
		var groups strings.Builder
		y := 0
		for _, entry := range entries {
			fmt.Fprintf(&groups, `<g transform="translate(0,%d)">%s</g>`, y, entry.markup)
			y += entry.height + 12
		}
		totalH := y
		if totalH < 72 {
			totalH = 72
		}
		svgMarkup = fmt.Sprintf(
			`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 640 %d" width="640" height="%d">%s</svg>`,
			totalH, totalH, groups.String(),
		)
	}

	pdfBytes, err := engine.BuildPDF([][]string{pdfLines}, engine.PDFOptions{
		Title:   "STEM Typesetter Archival Bundle",
		Subject: fmt.Sprintf("engine=%s items=%d tokens=%d", notationEngine, count, totalTokens),
	})
	if err != nil {
		return stemRenderResult{}, fmt.Errorf("build stem archival pdf: %w", err)
	}

	return stemRenderResult{
		svgMarkup:   svgMarkup,
		tokenCount:  totalTokens,
		pdfBytesLen: len(pdfBytes),
	}, nil
}

func normalizeEntries(entries []string) []string {
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		out = append(out, strings.TrimSpace(entry))
	}
	return out
}

func validateStemInput(notationEngine string, mathExprs, smiles []string) error {
	if !allowedNotationEngines[strings.TrimSpace(notationEngine)] {
		return fmt.Errorf("unsupported notation_engine %q", notationEngine)
	}
	if len(mathExprs) == 0 && len(smiles) == 0 {
		return errors.New("at least one of math_expressions or smiles_molecules must be non-empty")
	}
	for _, expr := range mathExprs {
		if containsUnsafeMarkup(expr) {
			return errors.New("math_expressions entry contains disallowed script or javascript: content")
		}
	}
	for _, mol := range smiles {
		if containsUnsafeMarkup(mol) {
			return errors.New("smiles_molecules entry contains disallowed script or javascript: content")
		}
	}
	return nil
}

func containsUnsafeMarkup(s string) bool {
	lower := strings.ToLower(s)
	return strings.Contains(lower, "<script") || strings.Contains(lower, "javascript:")
}

func computeSVGBundleDigest(tenantID, notationEngine string, mathExprs, smiles []string, degraded bool) string {
	var b strings.Builder
	b.WriteString(tenantID)
	b.WriteByte('|')
	b.WriteString(strings.TrimSpace(notationEngine))
	b.WriteByte('|')
	if degraded {
		b.WriteString("degraded")
	} else {
		b.WriteString("full")
	}
	b.WriteByte('|')
	b.WriteString(strings.Join(mathExprs, ";"))
	b.WriteByte('|')
	b.WriteString(strings.Join(smiles, ";"))
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}
