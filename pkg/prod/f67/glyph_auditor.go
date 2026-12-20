// Package f67 implements the production Gootrjberg feature module.
package f67

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName implements the TableName contract for this production package.
	TableName = "gootrjberg_glyph_audits_f67"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.font_fallback_trap_missing_glyph_auditor.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/glyph-auditor"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F67"

	defaultSelector = "body"
	maxFonts        = 20
)

// CreateRequest defines the Font-Fallback Trap & Missing-Glyph Auditor request.
type CreateRequest struct {
	DocumentRef    string   `json:"document_ref"`
	RequestedFonts []string `json:"requested_fonts"`
	SampleText     string   `json:"sample_text"`
	Selector       string   `json:"selector,omitempty"`
	StrictGlyphs   bool     `json:"strict_glyphs,omitempty"`
}

// UpdateRequest updates an existing glyph audit record with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64    `json:"expected_version"`
	RequestedFonts  []string `json:"requested_fonts,omitempty"`
	SampleText      *string  `json:"sample_text,omitempty"`
	StrictGlyphs    *bool    `json:"strict_glyphs,omitempty"`
}

// Record persists a font-fallback trap and missing-glyph audit result.
type Record struct {
	ID                 string    `json:"id"`
	TenantID           string    `json:"tenant_id"`
	ActorID            string    `json:"actor_id"`
	Version            int64     `json:"version"`
	DocumentRef        string    `json:"document_ref"`
	RequestedFonts     []string  `json:"requested_fonts"`
	SampleText         string    `json:"sample_text"`
	Selector           string    `json:"selector"`
	StrictGlyphs       bool      `json:"strict_glyphs"`
	DetectedScripts    []string  `json:"detected_scripts"`
	MissingCodepoints  []string  `json:"missing_codepoints"`
	MissingGlyphCount  int       `json:"missing_glyph_count"`
	FallbackWarnings   []string  `json:"fallback_warnings"`
	OffendingSelectors []string  `json:"offending_selectors"`
	Passed             bool      `json:"passed"`
	AuditSHA256        string    `json:"audit_sha256"`
	DegradedMode       bool      `json:"degraded_mode"`
	LatencyMS          float64   `json:"latency_ms"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// Handler serves R01-F67 Font-Fallback Trap & Missing-Glyph Auditor routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler implements the NewHandler contract for this production package.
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
	audit := runGlyphAudit(norm.DocumentRef, norm.RequestedFonts, norm.SampleText, norm.Selector, norm.StrictGlyphs)
	h.res.RecordSuccess(p.TenantID)

	now := time.Now().UTC()
	id := "f67-" + uuid.NewString()
	rec := Record{
		ID:                 id,
		TenantID:           p.TenantID,
		ActorID:            p.ActorID,
		Version:            1,
		DocumentRef:        norm.DocumentRef,
		RequestedFonts:     norm.RequestedFonts,
		SampleText:         norm.SampleText,
		Selector:           norm.Selector,
		StrictGlyphs:       norm.StrictGlyphs,
		DetectedScripts:    audit.detectedScripts,
		MissingCodepoints:  audit.missingCodepoints,
		MissingGlyphCount:  audit.missingGlyphCount,
		FallbackWarnings:   audit.fallbackWarnings,
		OffendingSelectors: audit.offendingSelectors,
		Passed:             audit.passed,
		AuditSHA256:        audit.sha256Hex,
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

	units := int64(utf8.RuneCountInString(norm.SampleText))
	if units < 1 {
		units = 1
	}
	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      units,
		CostMicros: units * 25,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"action":              "glyph_audit.completed",
		"document_ref":        rec.DocumentRef,
		"passed":              rec.Passed,
		"missing_glyph_count": rec.MissingGlyphCount,
		"fallback_warnings":   len(rec.FallbackWarnings),
		"audit_sha256":        rec.AuditSHA256,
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
	w.Header().Set("Cache-Control", "no-store")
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
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, strings.TrimSpace(id))
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "glyph audit not found")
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
	w.Header().Set("Cache-Control", "no-store")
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "glyph audit not found")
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
	if len(req.RequestedFonts) > 0 {
		fonts, vErr := validateFonts(req.RequestedFonts)
		if vErr != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", vErr.Error())
			return
		}
		rec.RequestedFonts = fonts
	}
	if req.SampleText != nil {
		if !utf8.ValidString(*req.SampleText) || strings.TrimSpace(*req.SampleText) == "" {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "sample_text must be non-empty valid UTF-8")
			return
		}
		rec.SampleText = *req.SampleText
	}
	if req.StrictGlyphs != nil {
		rec.StrictGlyphs = *req.StrictGlyphs
	}

	audit := runGlyphAudit(rec.DocumentRef, rec.RequestedFonts, rec.SampleText, rec.Selector, rec.StrictGlyphs)
	now := time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1
	rec.DetectedScripts = audit.detectedScripts
	rec.MissingCodepoints = audit.missingCodepoints
	rec.MissingGlyphCount = audit.missingGlyphCount
	rec.FallbackWarnings = audit.fallbackWarnings
	rec.OffendingSelectors = audit.offendingSelectors
	rec.Passed = audit.passed
	rec.AuditSHA256 = audit.sha256Hex
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = now

	updatedRow, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, rec.ID, req.ExpectedVersion, rec)
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updatedRow.Version
	w.Header().Set("Cache-Control", "no-store")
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
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, strings.TrimSpace(id)); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "glyph audit not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": strings.TrimSpace(id), "deleted": true})
}

type auditResult struct {
	detectedScripts    []string
	missingCodepoints  []string
	missingGlyphCount  int
	fallbackWarnings   []string
	offendingSelectors []string
	passed             bool
	sha256Hex          string
}

func runGlyphAudit(documentRef string, requestedFonts []string, sampleText, selector string, strictGlyphs bool) auditResult {
	scriptSet := make(map[string]bool)
	missingSet := make(map[string]bool)
	missingCount := 0

	for _, r := range sampleText {
		if isMissingOrNotdef(r) {
			missingSet[fmt.Sprintf("U+%04X", r)] = true
			missingCount++
		}
		if script := detectScript(r); script != "" {
			scriptSet[script] = true
		}
	}

	detectedScripts := sortedKeys(scriptSet)
	missingCodepoints := sortedKeys(missingSet)

	fallbackWarnings := make([]string, 0)
	for _, script := range detectedScripts {
		if script == "latin" {
			continue
		}
		if !fontsCoverScript(requestedFonts, script) {
			fallbackWarnings = append(fallbackWarnings, fmt.Sprintf("script %s detected without matching font coverage in requested_fonts", script))
		}
	}
	sort.Strings(fallbackWarnings)

	offendingSelectors := make([]string, 0)
	if len(missingCodepoints) > 0 || len(fallbackWarnings) > 0 {
		offendingSelectors = append(offendingSelectors, selector)
	}

	passed := len(missingCodepoints) == 0 && (!strictGlyphs || len(fallbackWarnings) == 0)

	canonical, _ := json.Marshal(struct {
		DocumentRef        string   `json:"document_ref"`
		RequestedFonts     []string `json:"requested_fonts"`
		SampleText         string   `json:"sample_text"`
		Selector           string   `json:"selector"`
		StrictGlyphs       bool     `json:"strict_glyphs"`
		DetectedScripts    []string `json:"detected_scripts"`
		MissingCodepoints  []string `json:"missing_codepoints"`
		MissingGlyphCount  int      `json:"missing_glyph_count"`
		FallbackWarnings   []string `json:"fallback_warnings"`
		OffendingSelectors []string `json:"offending_selectors"`
		Passed             bool     `json:"passed"`
	}{
		DocumentRef:        documentRef,
		RequestedFonts:     requestedFonts,
		SampleText:         sampleText,
		Selector:           selector,
		StrictGlyphs:       strictGlyphs,
		DetectedScripts:    detectedScripts,
		MissingCodepoints:  missingCodepoints,
		MissingGlyphCount:  missingCount,
		FallbackWarnings:   fallbackWarnings,
		OffendingSelectors: offendingSelectors,
		Passed:             passed,
	})
	sum := sha256.Sum256(canonical)

	return auditResult{
		detectedScripts:    detectedScripts,
		missingCodepoints:  missingCodepoints,
		missingGlyphCount:  missingCount,
		fallbackWarnings:   fallbackWarnings,
		offendingSelectors: offendingSelectors,
		passed:             passed,
		sha256Hex:          hex.EncodeToString(sum[:]),
	}
}

func isMissingOrNotdef(r rune) bool {
	if r == '\uFFFD' || r == '\u25A1' || r == '\u25AF' {
		return true
	}
	return r >= 0xE000 && r <= 0xF8FF
}

func detectScript(r rune) string {
	switch {
	case (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= 0x00C0 && r <= 0x024F):
		return "latin"
	case r >= 0x0400 && r <= 0x04FF:
		return "cyrillic"
	case r >= 0x0590 && r <= 0x05FF:
		return "hebrew"
	case r >= 0x0600 && r <= 0x06FF:
		return "arabic"
	case r >= 0x0900 && r <= 0x097F:
		return "devanagari"
	case r >= 0x4E00 && r <= 0x9FFF:
		return "cjk"
	case r >= 0xAC00 && r <= 0xD7AF:
		return "hangul"
	default:
		return ""
	}
}

func fontsCoverScript(fonts []string, script string) bool {
	var markers []string
	switch script {
	case "arabic":
		markers = []string{"arabic", "naskh", "kufi", "amiri", "cairo", "tajawal", "scheherazade", "vazirmatn"}
	case "devanagari":
		markers = []string{"devanagari", "indic", "hindi", "mukta", "hind", "kohinoor", "mangal", "lohit"}
	case "cjk":
		markers = []string{"cjk", "source han", "noto sans sc", "noto sans tc", "noto sans jp", "noto sans kr", "noto serif sc", "noto serif tc", "noto serif jp", "noto serif kr", "chinese", "japanese", "pingfang", "hiragino", "meiryo", "simsun", "simhei", "yahei", "heiti", "droid sans fallback"}
	case "hangul":
		markers = []string{"hangul", "korean", "noto sans kr", "noto serif kr", "malgun", "nanum", "apple sd gothic", "pretendard"}
	case "cyrillic":
		markers = []string{"cyrillic", "noto sans", "noto serif", "dejavu", "liberation", "roboto", "inter", "open sans", "source sans", "pt sans", "pt serif"}
	case "hebrew":
		markers = []string{"hebrew", "heebo", "assistant", "rubik", "frank ruhl", "david", "miriam"}
	default:
		return true
	}

	for _, f := range fonts {
		lower := strings.ToLower(strings.TrimSpace(f))
		for _, m := range markers {
			if strings.Contains(lower, m) {
				return true
			}
		}
	}
	return false
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func normalizeCreate(req CreateRequest) (CreateRequest, error) {
	req.DocumentRef = strings.TrimSpace(req.DocumentRef)
	if req.DocumentRef == "" {
		return req, fmt.Errorf("document_ref is required")
	}
	fonts, err := validateFonts(req.RequestedFonts)
	if err != nil {
		return req, err
	}
	req.RequestedFonts = fonts
	if !utf8.ValidString(req.SampleText) || strings.TrimSpace(req.SampleText) == "" {
		return req, fmt.Errorf("sample_text is required and must be valid UTF-8")
	}
	req.Selector = strings.TrimSpace(req.Selector)
	if req.Selector == "" {
		req.Selector = defaultSelector
	}
	return req, nil
}

func validateFonts(fonts []string) ([]string, error) {
	if len(fonts) == 0 || len(fonts) > maxFonts {
		return nil, fmt.Errorf("requested_fonts must contain between 1 and %d font names", maxFonts)
	}
	out := make([]string, 0, len(fonts))
	for i, f := range fonts {
		trimmed := strings.TrimSpace(f)
		if trimmed == "" {
			return nil, fmt.Errorf("requested_fonts[%d] must be non-empty", i)
		}
		out = append(out, trimmed)
	}
	return out, nil
}
