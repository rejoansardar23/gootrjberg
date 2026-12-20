// Package f68 implements the production Gootrjberg feature module.
package f68

import (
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
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName implements the TableName contract for this production package.
	TableName = "gootrjberg_canary_diffs_f68"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.zero_downtime_rolling_engine_canary_shadow_diff.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/canary-shadow-diff"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F68"
)

// CreateRequest defines a rolling engine canary shadow-diff evaluation.
type CreateRequest struct {
	EngineName      string   `json:"engine_name"`
	BaselineVersion string   `json:"baseline_version"`
	CanaryVersion   string   `json:"canary_version"`
	MirrorPercent   float64  `json:"mirror_percent,omitempty"`
	MaxDriftPct     float64  `json:"max_drift_pct,omitempty"`
	BaselineLines   []string `json:"baseline_lines"`
	CanaryLines     []string `json:"canary_lines"`
}

// UpdateRequest updates a canary shadow-diff policy with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64    `json:"expected_version"`
	MirrorPercent   float64  `json:"mirror_percent,omitempty"`
	MaxDriftPct     float64  `json:"max_drift_pct,omitempty"`
	CanaryLines     []string `json:"canary_lines,omitempty"`
}

// Record persists a shadow-diff evaluation with visual/layout drift score and auto-halt decision.
type Record struct {
	ID              string    `json:"id"`
	TenantID        string    `json:"tenant_id"`
	ActorID         string    `json:"actor_id"`
	Version         int64     `json:"version"`
	EngineName      string    `json:"engine_name"`
	BaselineVersion string    `json:"baseline_version"`
	CanaryVersion   string    `json:"canary_version"`
	MirrorPercent   float64   `json:"mirror_percent"`
	MaxDriftPct     float64   `json:"max_drift_pct"`
	BaselineLines   []string  `json:"baseline_lines"`
	CanaryLines     []string  `json:"canary_lines"`
	DriftPercent    float64   `json:"drift_percent"`
	SSIMScore       float64   `json:"ssim_score"`
	MismatchLines   int       `json:"mismatch_lines"`
	AutoHalted      bool      `json:"auto_halted"`
	PromoteEligible bool      `json:"promote_eligible"`
	DiffSHA256      string    `json:"diff_sha256"`
	DegradedMode    bool      `json:"degraded_mode"`
	LatencyMS       float64   `json:"latency_ms"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// Handler serves R01-F68 Zero-Downtime Rolling Engine Canary Shadow-Diff routes.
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
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req)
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
	driftPct, ssim, mismatches := computeShadowDiff(norm.BaselineLines, norm.CanaryLines)
	autoHalted := driftPct > norm.MaxDriftPct
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%.4f|%d", norm.EngineName, norm.BaselineVersion, norm.CanaryVersion, driftPct, mismatches)))

	now := time.Now().UTC()
	id := "f68-" + uuid.NewString()
	rec := Record{
		ID:              id,
		TenantID:        p.TenantID,
		ActorID:         p.ActorID,
		Version:         1,
		EngineName:      norm.EngineName,
		BaselineVersion: norm.BaselineVersion,
		CanaryVersion:   norm.CanaryVersion,
		MirrorPercent:   norm.MirrorPercent,
		MaxDriftPct:     norm.MaxDriftPct,
		BaselineLines:   norm.BaselineLines,
		CanaryLines:     norm.CanaryLines,
		DriftPercent:    driftPct,
		SSIMScore:       ssim,
		MismatchLines:   mismatches,
		AutoHalted:      autoHalted,
		PromoteEligible: !autoHalted,
		DiffSHA256:      hex.EncodeToString(sum[:]),
		DegradedMode:    degraded,
		LatencyMS:       float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:       now,
		UpdatedAt:       now,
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
		Units:      1,
		CostMicros: 120,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"action":           "canary.evaluated",
		"drift_percent":    rec.DriftPercent,
		"ssim_score":       rec.SSIMScore,
		"auto_halted":      rec.AutoHalted,
		"promote_eligible": rec.PromoteEligible,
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
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, strings.TrimSpace(id))
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "canary diff record not found")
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
	if req.ExpectedVersion <= 0 {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "expected_version must be >= 1")
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, strings.TrimSpace(id))
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "canary diff record not found")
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
	if req.MirrorPercent > 0 {
		if req.MirrorPercent > 100 {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "mirror_percent must be <= 100")
			return
		}
		rec.MirrorPercent = req.MirrorPercent
	}
	if req.MaxDriftPct > 0 {
		if req.MaxDriftPct > 100 {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "max_drift_pct must be <= 100")
			return
		}
		rec.MaxDriftPct = req.MaxDriftPct
	}
	if len(req.CanaryLines) > 0 {
		rec.CanaryLines = req.CanaryLines
	}

	driftPct, ssim, mismatches := computeShadowDiff(rec.BaselineLines, rec.CanaryLines)
	rec.Version = req.ExpectedVersion + 1
	rec.DriftPercent = driftPct
	rec.SSIMScore = ssim
	rec.MismatchLines = mismatches
	rec.AutoHalted = driftPct > rec.MaxDriftPct
	rec.PromoteEligible = !rec.AutoHalted
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%.4f|%d", rec.EngineName, rec.BaselineVersion, rec.CanaryVersion, driftPct, mismatches)))
	rec.DiffSHA256 = hex.EncodeToString(sum[:])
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
	rec.Version = updatedRow.Version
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "canary diff record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": strings.TrimSpace(id), "deleted": true})
}

// ServeEvents implements the ServeEvents contract for this production package.
func (h *Handler) ServeEvents(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, strings.TrimSpace(id))
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "canary diff record not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	var rec Record
	_ = json.Unmarshal(row.Payload, &rec)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	ev := prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, rec.ID, p.TenantID, map[string]any{
		"status":           "evaluated",
		"drift_percent":    rec.DriftPercent,
		"ssim_score":       rec.SSIMScore,
		"auto_halted":      rec.AutoHalted,
		"promote_eligible": rec.PromoteEligible,
	})
	raw, _ := json.Marshal(ev)
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", EventType, string(raw))
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func computeShadowDiff(base, canary []string) (driftPct, ssim float64, mismatches int) {
	maxLen := len(base)
	if len(canary) > maxLen {
		maxLen = len(canary)
	}
	if maxLen == 0 {
		return 0, 1.0, 0
	}
	for i := 0; i < maxLen; i++ {
		var b, c string
		if i < len(base) {
			b = strings.TrimSpace(base[i])
		}
		if i < len(canary) {
			c = strings.TrimSpace(canary[i])
		}
		if b != c {
			mismatches++
		}
	}
	driftPct = math.Round((float64(mismatches)/float64(maxLen))*10000.0) / 100.0
	ssim = math.Round((1.0-driftPct/100.0)*10000.0) / 10000.0
	return driftPct, ssim, mismatches
}

func normalizeCreate(req CreateRequest) (CreateRequest, error) {
	req.EngineName = strings.ToLower(strings.TrimSpace(req.EngineName))
	req.BaselineVersion = strings.TrimSpace(req.BaselineVersion)
	req.CanaryVersion = strings.TrimSpace(req.CanaryVersion)
	if req.EngineName == "" || req.BaselineVersion == "" || req.CanaryVersion == "" {
		return req, fmt.Errorf("engine_name, baseline_version, and canary_version are required")
	}
	if req.MirrorPercent == 0 {
		req.MirrorPercent = 1.0
	}
	if req.MirrorPercent < 0 || req.MirrorPercent > 100 {
		return req, fmt.Errorf("mirror_percent must be between 0 and 100")
	}
	if req.MaxDriftPct == 0 {
		req.MaxDriftPct = 0.2
	}
	if req.MaxDriftPct < 0 || req.MaxDriftPct > 100 {
		return req, fmt.Errorf("max_drift_pct must be between 0 and 100")
	}
	if len(req.BaselineLines) == 0 || len(req.CanaryLines) == 0 {
		return req, fmt.Errorf("baseline_lines and canary_lines must not be empty")
	}
	return req, nil
}
