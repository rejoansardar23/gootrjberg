// Package f56 implements the production Gootrjberg feature module.
package f56

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName implements the TableName contract for this production package.
	TableName = "gootrjberg_wcag_proofs_f56"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.wcag_contrast_color_blindness_proofing_gate.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/wcag-proofing"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F56"

	defaultConformanceLevel = "AA"
	defaultFontSizePt       = 12.0
	minElements             = 1
	maxElements             = 200
)

var (
	allowedConformanceLevels = map[string]bool{
		"AA":  true,
		"AAA": true,
	}

	allowedSimulateModes = map[string]bool{
		"protanopia":   true,
		"deuteranopia": true,
		"tritanopia":   true,
	}

	defaultSimulateModes = []string{"protanopia", "deuteranopia"}
)

type rgbLinear struct {
	r float64
	g float64
	b float64
}

type rgbSRGB struct {
	r uint8
	g uint8
	b uint8
}

// ColorElement describes a single foreground/background text element to proof.
type ColorElement struct {
	Selector      string  `json:"selector"`
	ForegroundHex string  `json:"foreground_hex"`
	BackgroundHex string  `json:"background_hex"`
	FontSizePt    float64 `json:"font_size_pt,omitempty"`
	IsBold        bool    `json:"is_bold,omitempty"`
	XPt           float64 `json:"x_pt,omitempty"`
	YPt           float64 `json:"y_pt,omitempty"`
}

// Violation captures a WCAG 2.1 contrast failure and optional auto-fix suggestion.
type Violation struct {
	Selector           string             `json:"selector"`
	XPt                float64            `json:"x_pt"`
	YPt                float64            `json:"y_pt"`
	ForegroundHex      string             `json:"foreground_hex"`
	BackgroundHex      string             `json:"background_hex"`
	ContrastRatio      float64            `json:"contrast_ratio"`
	RequiredRatio      float64            `json:"required_ratio"`
	SimulatedRatios    map[string]float64 `json:"simulated_ratios"`
	AutoFixedHex       string             `json:"auto_fixed_hex,omitempty"`
	FixedContrastRatio float64            `json:"fixed_contrast_ratio,omitempty"`
}

// CreateRequest defines the WCAG contrast & color-blindness proofing request.
type CreateRequest struct {
	DocumentRef      string         `json:"document_ref"`
	ConformanceLevel string         `json:"conformance_level,omitempty"`
	AutoFix          bool           `json:"auto_fix,omitempty"`
	SimulateModes    []string       `json:"simulate_modes,omitempty"`
	Elements         []ColorElement `json:"elements"`
}

// UpdateRequest updates a WCAG proofing record with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion  int64          `json:"expected_version"`
	ConformanceLevel string         `json:"conformance_level,omitempty"`
	AutoFix          *bool          `json:"auto_fix,omitempty"`
	SimulateModes    []string       `json:"simulate_modes,omitempty"`
	Elements         []ColorElement `json:"elements,omitempty"`
}

// Record persists a WCAG 2.1 contrast & color-blindness proofing result.
type Record struct {
	ID               string         `json:"id"`
	TenantID         string         `json:"tenant_id"`
	ActorID          string         `json:"actor_id"`
	Version          int64          `json:"version"`
	DocumentRef      string         `json:"document_ref"`
	ConformanceLevel string         `json:"conformance_level"`
	AutoFix          bool           `json:"auto_fix"`
	SimulateModes    []string       `json:"simulate_modes"`
	Elements         []ColorElement `json:"elements"`
	Passed           bool           `json:"passed"`
	ViolationCount   int            `json:"violation_count"`
	Violations       []Violation    `json:"violations"`
	MinContrastRatio float64        `json:"min_contrast_ratio"`
	ProofSHA256      string         `json:"proof_sha256"`
	DegradedMode     bool           `json:"degraded_mode"`
	LatencyMS        float64        `json:"latency_ms"`
	CreatedAt        time.Time      `json:"created_at"`
	UpdatedAt        time.Time      `json:"updated_at"`
}

// Handler serves R01-F56 WCAG Contrast & Color-Blindness Proofing Gate routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F56 with durable storage, auth guard, resilience, and CloudEvents.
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

	docRef, level, modes, normElements, err := validateInput(req.DocumentRef, req.ConformanceLevel, req.SimulateModes, req.Elements)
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
	violations, minRatio, passed := evaluateElements(normElements, level, req.AutoFix, modes)
	proofSHA := computeProofDigest(p.TenantID, docRef, level, req.AutoFix, modes, normElements, passed, len(violations), minRatio)

	now := time.Now().UTC()
	id := "f56-" + uuid.NewString()
	rec := Record{
		ID:               id,
		TenantID:         p.TenantID,
		ActorID:          p.ActorID,
		Version:          1,
		DocumentRef:      docRef,
		ConformanceLevel: level,
		AutoFix:          req.AutoFix,
		SimulateModes:    modes,
		Elements:         normElements,
		Passed:           passed,
		ViolationCount:   len(violations),
		Violations:       violations,
		MinContrastRatio: minRatio,
		ProofSHA256:      proofSHA,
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

	units := int64(len(normElements))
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
		"document_ref":       rec.DocumentRef,
		"conformance_level":  rec.ConformanceLevel,
		"passed":             rec.Passed,
		"violation_count":    rec.ViolationCount,
		"min_contrast_ratio": rec.MinContrastRatio,
		"proof_sha256":       rec.ProofSHA256,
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "wcag proof not found")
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "wcag proof not found")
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

	level := rec.ConformanceLevel
	if strings.TrimSpace(req.ConformanceLevel) != "" {
		level = req.ConformanceLevel
	}
	autoFix := rec.AutoFix
	if req.AutoFix != nil {
		autoFix = *req.AutoFix
	}
	modes := rec.SimulateModes
	if req.SimulateModes != nil {
		modes = req.SimulateModes
	}
	elements := rec.Elements
	if req.Elements != nil {
		elements = req.Elements
	}

	docRef, normLevel, normModes, normElements, err := validateInput(rec.DocumentRef, level, modes, elements)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}

	degraded := h.res.IsDegraded(p.TenantID) || h.res.IsCircuitOpen(p.TenantID)
	violations, minRatio, passed := evaluateElements(normElements, normLevel, autoFix, normModes)
	proofSHA := computeProofDigest(p.TenantID, docRef, normLevel, autoFix, normModes, normElements, passed, len(violations), minRatio)

	rec.DocumentRef = docRef
	rec.ConformanceLevel = normLevel
	rec.AutoFix = autoFix
	rec.SimulateModes = normModes
	rec.Elements = normElements
	rec.Passed = passed
	rec.ViolationCount = len(violations)
	rec.Violations = violations
	rec.MinContrastRatio = minRatio
	rec.ProofSHA256 = proofSHA
	rec.DegradedMode = degraded
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", "optimistic lock conflict")
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "wcag proof not found")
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "wcag proof not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func validateInput(docRef, level string, modes []string, elements []ColorElement) (string, string, []string, []ColorElement, error) {
	trimmedRef := strings.TrimSpace(docRef)
	if trimmedRef == "" || strings.Contains(trimmedRef, "..") {
		return "", "", nil, nil, errors.New("document_ref is required and must not contain parent traversal")
	}

	normLevel := strings.ToUpper(strings.TrimSpace(level))
	if normLevel == "" {
		normLevel = defaultConformanceLevel
	}
	if !allowedConformanceLevels[normLevel] {
		return "", "", nil, nil, fmt.Errorf("conformance_level %q must be AA or AAA", level)
	}

	var normModes []string
	if len(modes) == 0 {
		normModes = append([]string(nil), defaultSimulateModes...)
	} else {
		seen := make(map[string]bool, len(modes))
		for _, m := range modes {
			trimmed := strings.ToLower(strings.TrimSpace(m))
			if !allowedSimulateModes[trimmed] {
				return "", "", nil, nil, fmt.Errorf("simulate_modes entry %q must be protanopia, deuteranopia, or tritanopia", m)
			}
			if !seen[trimmed] {
				seen[trimmed] = true
				normModes = append(normModes, trimmed)
			}
		}
	}

	if len(elements) < minElements || len(elements) > maxElements {
		return "", "", nil, nil, fmt.Errorf("elements must contain between %d and %d items", minElements, maxElements)
	}

	normElements := make([]ColorElement, 0, len(elements))
	for i, el := range elements {
		sel := strings.TrimSpace(el.Selector)
		if sel == "" {
			return "", "", nil, nil, fmt.Errorf("elements[%d].selector is required", i)
		}
		fg, err := parseHexColor(el.ForegroundHex)
		if err != nil {
			return "", "", nil, nil, fmt.Errorf("elements[%d].foreground_hex: %w", i, err)
		}
		bg, err := parseHexColor(el.BackgroundHex)
		if err != nil {
			return "", "", nil, nil, fmt.Errorf("elements[%d].background_hex: %w", i, err)
		}
		fontSize := el.FontSizePt
		if fontSize == 0 {
			fontSize = defaultFontSizePt
		} else if fontSize < 0 {
			return "", "", nil, nil, fmt.Errorf("elements[%d].font_size_pt must be >= 0", i)
		}
		normElements = append(normElements, ColorElement{
			Selector:      sel,
			ForegroundHex: formatHexColor(fg),
			BackgroundHex: formatHexColor(bg),
			FontSizePt:    fontSize,
			IsBold:        el.IsBold,
			XPt:           el.XPt,
			YPt:           el.YPt,
		})
	}

	return trimmedRef, normLevel, normModes, normElements, nil
}

func parseHexColor(s string) (rgbSRGB, error) {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) != 7 || trimmed[0] != '#' {
		return rgbSRGB{}, fmt.Errorf("invalid hex color %q (expected #RRGGBB)", s)
	}
	v, err := strconv.ParseUint(trimmed[1:], 16, 24)
	if err != nil {
		return rgbSRGB{}, fmt.Errorf("invalid hex color %q: %w", s, err)
	}
	return rgbSRGB{
		r: uint8((v >> 16) & 0xFF),
		g: uint8((v >> 8) & 0xFF),
		b: uint8(v & 0xFF),
	}, nil
}

func formatHexColor(c rgbSRGB) string {
	return fmt.Sprintf("#%02X%02X%02X", c.r, c.g, c.b)
}

func sRGBChannelToLinear(v uint8) float64 {
	c := float64(v) / 255.0
	if c <= 0.03928 {
		return c / 12.92
	}
	return math.Pow((c+0.055)/1.055, 2.4)
}

func toLinear(c rgbSRGB) rgbLinear {
	return rgbLinear{
		r: sRGBChannelToLinear(c.r),
		g: sRGBChannelToLinear(c.g),
		b: sRGBChannelToLinear(c.b),
	}
}

func relativeLuminance(c rgbLinear) float64 {
	return 0.2126*c.r + 0.7152*c.g + 0.0722*c.b
}

func contrastRatio(l1, l2 float64) float64 {
	lighter := math.Max(l1, l2)
	darker := math.Min(l1, l2)
	return (lighter + 0.05) / (darker + 0.05)
}

func clamp01(v float64) float64 {
	if v < 0.0 {
		return 0.0
	}
	if v > 1.0 {
		return 1.0
	}
	return v
}

func simulateCVD(c rgbLinear, mode string) rgbLinear {
	var r, g, b float64
	switch mode {
	case "protanopia":
		r = 0.152286*c.r + 1.052583*c.g - 0.204868*c.b
		g = 0.114503*c.r + 0.786281*c.g + 0.099216*c.b
		b = -0.003882*c.r - 0.048116*c.g + 1.051998*c.b
	case "deuteranopia":
		r = 0.367322*c.r + 0.860646*c.g - 0.227968*c.b
		g = 0.280085*c.r + 0.672501*c.g + 0.047413*c.b
		b = -0.011820*c.r + 0.042940*c.g + 0.968881*c.b
	case "tritanopia":
		r = 1.255528*c.r - 0.076749*c.g - 0.178779*c.b
		g = -0.078411*c.r + 0.930809*c.g + 0.147602*c.b
		b = 0.004733*c.r + 0.691367*c.g + 0.303900*c.b
	default:
		return c
	}
	return rgbLinear{
		r: clamp01(r),
		g: clamp01(g),
		b: clamp01(b),
	}
}

func requiredContrastRatio(level string, fontSizePt float64, isBold bool) float64 {
	isLarge := fontSizePt >= 18.0 || (isBold && fontSizePt >= 14.0)
	if level == "AAA" {
		if isLarge {
			return 4.5
		}
		return 7.0
	}
	if isLarge {
		return 3.0
	}
	return 4.5
}

func lerpChannel(from, target uint8, t float64) uint8 {
	v := math.Round(float64(from)*(1.0-t) + float64(target)*t)
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return uint8(v)
}

func autoFixForeground(fg, bg rgbSRGB, required float64) (rgbSRGB, float64) {
	bgLum := relativeLuminance(toLinear(bg))
	maxLight := contrastRatio(1.0, bgLum)
	maxDark := contrastRatio(0.0, bgLum)

	var target uint8
	if bgLum < 0.5 {
		if maxLight >= required || maxLight >= maxDark {
			target = 255
		} else {
			target = 0
		}
	} else {
		if maxDark >= required || maxDark >= maxLight {
			target = 0
		} else {
			target = 255
		}
	}

	best := rgbSRGB{r: target, g: target, b: target}
	bestRatio := contrastRatio(relativeLuminance(toLinear(best)), bgLum)

	for step := 1; step <= 255; step++ {
		t := float64(step) / 255.0
		cand := rgbSRGB{
			r: lerpChannel(fg.r, target, t),
			g: lerpChannel(fg.g, target, t),
			b: lerpChannel(fg.b, target, t),
		}
		ratio := contrastRatio(relativeLuminance(toLinear(cand)), bgLum)
		if ratio >= required {
			return cand, ratio
		}
		if ratio > bestRatio {
			best = cand
			bestRatio = ratio
		}
	}
	return best, bestRatio
}

func round4(v float64) float64 {
	return math.Round(v*10000.0) / 10000.0
}

func evaluateElements(elements []ColorElement, level string, autoFix bool, modes []string) ([]Violation, float64, bool) {
	violations := make([]Violation, 0)
	minRatio := math.MaxFloat64

	for _, el := range elements {
		fg, _ := parseHexColor(el.ForegroundHex)
		bg, _ := parseHexColor(el.BackgroundHex)
		fgLin := toLinear(fg)
		bgLin := toLinear(bg)
		ratio := contrastRatio(relativeLuminance(fgLin), relativeLuminance(bgLin))
		if ratio < minRatio {
			minRatio = ratio
		}

		reqRatio := requiredContrastRatio(level, el.FontSizePt, el.IsBold)
		if ratio < reqRatio {
			simRatios := make(map[string]float64, len(modes))
			for _, mode := range modes {
				sfg := simulateCVD(fgLin, mode)
				sbg := simulateCVD(bgLin, mode)
				simRatios[mode] = round4(contrastRatio(relativeLuminance(sfg), relativeLuminance(sbg)))
			}
			v := Violation{
				Selector:        el.Selector,
				XPt:             el.XPt,
				YPt:             el.YPt,
				ForegroundHex:   el.ForegroundHex,
				BackgroundHex:   el.BackgroundHex,
				ContrastRatio:   round4(ratio),
				RequiredRatio:   reqRatio,
				SimulatedRatios: simRatios,
			}
			if autoFix {
				fixed, fixedRatio := autoFixForeground(fg, bg, reqRatio)
				v.AutoFixedHex = formatHexColor(fixed)
				v.FixedContrastRatio = round4(fixedRatio)
			}
			violations = append(violations, v)
		}
	}

	if minRatio == math.MaxFloat64 {
		minRatio = 0
	}
	return violations, round4(minRatio), len(violations) == 0
}

func computeProofDigest(tenantID, docRef, level string, autoFix bool, modes []string, elements []ColorElement, passed bool, violationCount int, minRatio float64) string {
	sortedModes := append([]string(nil), modes...)
	sort.Strings(sortedModes)
	elParts := make([]string, 0, len(elements))
	for _, el := range elements {
		elParts = append(elParts, fmt.Sprintf("%s:%s:%s:%.2f:%t:%.2f:%.2f",
			el.Selector, el.ForegroundHex, el.BackgroundHex, el.FontSizePt, el.IsBold, el.XPt, el.YPt))
	}
	raw := fmt.Sprintf("%s|%s|%s|%t|%s|%s|%t|%d|%.4f",
		tenantID,
		docRef,
		level,
		autoFix,
		strings.Join(sortedModes, ","),
		strings.Join(elParts, ";"),
		passed,
		violationCount,
		minRatio,
	)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}
