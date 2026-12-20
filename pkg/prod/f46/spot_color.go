// Package f46 implements the production Gootrjberg feature module.
package f46

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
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
	TableName = "gootrjberg_spot_color_jobs_f46"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.spot_color_pantone_hks_overprint_previewer.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/spot-color"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F46"

	defaultPlateDPI  = 300
	degradedPlateDPI = 150
	minPlateDPI      = 150
	maxPlateDPI      = 1200
)

var allowedSpotLibraries = map[string]bool{
	"PANTONE": true,
	"HKS":     true,
	"CUSTOM":  true,
}

// SpotInk describes a single spot-color separation ink definition.
type SpotInk struct {
	Name      string  `json:"name"`
	Library   string  `json:"library"`
	C         float64 `json:"c"`
	M         float64 `json:"m"`
	Y         float64 `json:"y"`
	K         float64 `json:"k"`
	Overprint bool    `json:"overprint"`
}

// CreateRequest defines the spot-color separation and overprint preview request.
type CreateRequest struct {
	DocumentRef string    `json:"document_ref"`
	SpotInks    []SpotInk `json:"spot_inks"`
	PlateDPI    int       `json:"plate_dpi"`
}

// UpdateRequest updates a spot-color job record with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64     `json:"expected_version"`
	SpotInks        []SpotInk `json:"spot_inks,omitempty"`
	PlateDPI        int       `json:"plate_dpi,omitempty"`
}

// Record persists a spot-color Pantone/HKS separation and overprint preview result.
type Record struct {
	ID                 string                   `json:"id"`
	TenantID           string                   `json:"tenant_id"`
	ActorID            string                   `json:"actor_id"`
	Version            int64                    `json:"version"`
	DocumentRef        string                   `json:"document_ref"`
	SpotInks           []SpotInk                `json:"spot_inks"`
	PlateDPI           int                      `json:"plate_dpi"`
	EffectivePlateDPI  int                      `json:"effective_plate_dpi"`
	SeparationChannels []string                 `json:"separation_channels"`
	OverprintInkCount  int                      `json:"overprint_ink_count"`
	SeparationSHA256   string                   `json:"separation_sha256"`
	RenderedPlates     []engine.SeparationPlate `json:"rendered_plates"`
	GSEngine           string                   `json:"gs_engine"`
	PlateCount         int                      `json:"plate_count"`
	DegradedMode       bool                     `json:"degraded_mode"`
	LatencyMS          float64                  `json:"latency_ms"`
	CreatedAt          time.Time                `json:"created_at"`
	UpdatedAt          time.Time                `json:"updated_at"`
}

// Handler serves R01-F46 Spot-Color Pantone/HKS & Overprint Previewer routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F46 with durable storage, auth guard, resilience, and CloudEvents.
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
	if req.PlateDPI == 0 {
		req.PlateDPI = defaultPlateDPI
	}
	normalizedInks, err := validateCreateInput(req.DocumentRef, req.SpotInks, req.PlateDPI)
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
	effectiveDPI := computeEffectivePlateDPI(req.PlateDPI, degraded)
	channels, overprintCount := computeSeparations(normalizedInks)
	docRef := strings.TrimSpace(req.DocumentRef)
	sepSHA := computeSeparationDigest(p.TenantID, docRef, effectiveDPI, channels, overprintCount, normalizedInks)

	plates, gsEngine, err := renderSpotColorPlates(r.Context(), docRef, normalizedInks, effectiveDPI)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "SEPARATION_ERROR", err.Error())
		return
	}

	now := time.Now().UTC()
	id := "f46-" + uuid.NewString()
	rec := Record{
		ID:                 id,
		TenantID:           p.TenantID,
		ActorID:            p.ActorID,
		Version:            1,
		DocumentRef:        docRef,
		SpotInks:           normalizedInks,
		PlateDPI:           req.PlateDPI,
		EffectivePlateDPI:  effectiveDPI,
		SeparationChannels: channels,
		OverprintInkCount:  overprintCount,
		SeparationSHA256:   sepSHA,
		RenderedPlates:     plates,
		GSEngine:           gsEngine,
		PlateCount:         len(plates),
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

	units := int64(len(channels))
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
		"overprint_ink_count": rec.OverprintInkCount,
		"effective_plate_dpi": rec.EffectivePlateDPI,
		"separation_sha256":   rec.SeparationSHA256,
		"gs_engine":           rec.GSEngine,
		"plate_count":         rec.PlateCount,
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "spot-color job not found")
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "spot-color job not found")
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
	if req.SpotInks != nil {
		rec.SpotInks = req.SpotInks
	}
	if req.PlateDPI != 0 {
		rec.PlateDPI = req.PlateDPI
	}
	normalizedInks, err := validateCreateInput(rec.DocumentRef, rec.SpotInks, rec.PlateDPI)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}

	degraded := h.res.IsDegraded(p.TenantID) || h.res.IsCircuitOpen(p.TenantID)
	effectiveDPI := computeEffectivePlateDPI(rec.PlateDPI, degraded)
	plates, gsEngine, err := renderSpotColorPlates(r.Context(), rec.DocumentRef, normalizedInks, effectiveDPI)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "SEPARATION_ERROR", err.Error())
		return
	}

	rec.SpotInks = normalizedInks
	rec.DegradedMode = degraded
	rec.EffectivePlateDPI = effectiveDPI
	rec.SeparationChannels, rec.OverprintInkCount = computeSeparations(normalizedInks)
	rec.SeparationSHA256 = computeSeparationDigest(p.TenantID, rec.DocumentRef, rec.EffectivePlateDPI, rec.SeparationChannels, rec.OverprintInkCount, normalizedInks)
	rec.RenderedPlates = plates
	rec.GSEngine = gsEngine
	rec.PlateCount = len(plates)
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", "optimistic lock conflict")
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "spot-color job not found")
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "spot-color job not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func validateCreateInput(docRef string, inks []SpotInk, plateDPI int) ([]SpotInk, error) {
	if strings.TrimSpace(docRef) == "" || strings.Contains(docRef, "..") {
		return nil, errors.New("document_ref is required and must not contain parent traversal")
	}
	if len(inks) == 0 {
		return nil, errors.New("spot_inks must contain at least one ink")
	}
	if plateDPI < minPlateDPI || plateDPI > maxPlateDPI {
		return nil, fmt.Errorf("plate_dpi must be between %d and %d", minPlateDPI, maxPlateDPI)
	}
	normalized := make([]SpotInk, 0, len(inks))
	for i, ink := range inks {
		name := strings.TrimSpace(ink.Name)
		if name == "" {
			return nil, fmt.Errorf("spot_inks[%d].name is required", i)
		}
		lib := strings.TrimSpace(ink.Library)
		if !allowedSpotLibraries[lib] {
			return nil, fmt.Errorf("spot_inks[%d].library %q must be PANTONE, HKS, or CUSTOM", i, ink.Library)
		}
		if !isUnitChannel(ink.C) || !isUnitChannel(ink.M) || !isUnitChannel(ink.Y) || !isUnitChannel(ink.K) {
			return nil, fmt.Errorf("spot_inks[%d] CMYK channels must be between 0.0 and 1.0", i)
		}
		normalized = append(normalized, SpotInk{
			Name:      name,
			Library:   lib,
			C:         ink.C,
			M:         ink.M,
			Y:         ink.Y,
			K:         ink.K,
			Overprint: ink.Overprint,
		})
	}
	return normalized, nil
}

func isUnitChannel(v float64) bool {
	return v >= 0.0 && v <= 1.0
}

func computeEffectivePlateDPI(plateDPI int, degraded bool) int {
	if degraded {
		return degradedPlateDPI
	}
	return plateDPI
}

func computeSeparations(inks []SpotInk) ([]string, int) {
	spotNames := make([]string, 0, len(inks))
	overprintCount := 0
	for _, ink := range inks {
		spotNames = append(spotNames, ink.Name)
		if ink.Overprint {
			overprintCount++
		}
	}
	sort.Strings(spotNames)
	channels := make([]string, 0, 4+len(spotNames))
	channels = append(channels, "Cyan", "Magenta", "Yellow", "Black")
	channels = append(channels, spotNames...)
	return channels, overprintCount
}

func renderSpotColorPlates(ctx context.Context, docRef string, inks []SpotInk, effectiveDPI int) ([]engine.SeparationPlate, string, error) {
	spotNames := make([]string, 0, len(inks))
	lines := make([]string, 0, len(inks)+2)
	lines = append(lines, fmt.Sprintf("Document: %s", docRef))
	lines = append(lines, fmt.Sprintf("Effective DPI: %d", effectiveDPI))
	for _, ink := range inks {
		spotNames = append(spotNames, ink.Name)
		lines = append(lines, fmt.Sprintf("Ink: %s (%s) C=%.2f M=%.2f Y=%.2f K=%.2f Overprint=%t",
			ink.Name, ink.Library, ink.C, ink.M, ink.Y, ink.K, ink.Overprint))
	}
	pdfBytes, err := engine.BuildPDF([][]string{lines}, engine.PDFOptions{
		Title:    "Spot-Color Separation Preview: " + docRef,
		Subject:  "R01-F46 Pantone/HKS Spot-Color Separation",
		SpotInks: spotNames,
	})
	if err != nil {
		return nil, "", fmt.Errorf("build spot-color pdf: %w", err)
	}
	plates, gsEngine, err := engine.RunGhostscriptSeparations(ctx, pdfBytes, effectiveDPI)
	if err != nil {
		return nil, gsEngine, fmt.Errorf("render ghostscript separations: %w", err)
	}
	return plates, gsEngine, nil
}

func computeSeparationDigest(tenantID, docRef string, effectiveDPI int, channels []string, overprintCount int, inks []SpotInk) string {
	inkParts := make([]string, 0, len(inks))
	for _, ink := range inks {
		inkParts = append(inkParts, fmt.Sprintf("%s:%s:%.4f,%.4f,%.4f,%.4f:%t",
			ink.Name, ink.Library, ink.C, ink.M, ink.Y, ink.K, ink.Overprint))
	}
	sort.Strings(inkParts)
	raw := fmt.Sprintf("%s|%s|%d|%s|%d|%s",
		tenantID,
		strings.TrimSpace(docRef),
		effectiveDPI,
		strings.Join(channels, ","),
		overprintCount,
		strings.Join(inkParts, ";"),
	)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}
