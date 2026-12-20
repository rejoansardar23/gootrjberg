// Package f19 implements the production Gootrjberg feature module.
package f19

import (
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName is the normalized SQL table for R01-F19 onboarding progress.
	TableName = "gootrjberg_onboarding_progress_f19"
	// EventType is the CloudEvents v1.0 type for R01-F19.
	EventType = "com.signet.r01.zero_friction_importer_interactive_templates.v1"
	// FeatureID identifies Feature 19.
	FeatureID = "R01-F19"

	totalOnboardingSteps = 5
)

var validStages = map[string]bool{
	"draft": true, "imported": true, "configured": true, "verified": true, "live": true,
}

var validTemplates = map[string]bool{
	"starter": true, "invoice": true, "report": true, "contract": true, "compliance": true,
}

// CreateOnboardingRequest validates a new onboarding progress entry.
type CreateOnboardingRequest struct {
	TemplateID     string   `json:"template_id"`
	Stage          string   `json:"stage,omitempty"`
	CompletedSteps []string `json:"completed_steps,omitempty"`
}

// UpdateOnboardingRequest updates onboarding progress with optimistic version locking.
type UpdateOnboardingRequest struct {
	ExpectedVersion int64    `json:"expected_version"`
	TemplateID      string   `json:"template_id,omitempty"`
	Stage           string   `json:"stage,omitempty"`
	CompletedSteps  []string `json:"completed_steps,omitempty"`
}

// OnboardingRecord is persisted in gootrjberg_onboarding_progress_f19.
type OnboardingRecord struct {
	ID             string    `json:"id"`
	TenantID       string    `json:"tenant_id"`
	ActorID        string    `json:"actor_id"`
	TemplateID     string    `json:"template_id"`
	Stage          string    `json:"stage"`
	CompletedSteps []string  `json:"completed_steps"`
	ProgressPct    int       `json:"progress_pct"`
	DegradedMode   bool      `json:"degraded_mode"`
	LatencyMS      float64   `json:"latency_ms"`
	Version        int64     `json:"version"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// Handler serves R01-F19 Zero-Friction Importer & Interactive Templates routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F19 to durable storage, auth guard, resilience, and SSE ring.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

func normalizeSteps(steps []string) []string {
	seen := make(map[string]bool, len(steps))
	out := make([]string, 0, len(steps))
	for _, s := range steps {
		v := strings.ToLower(strings.TrimSpace(s))
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

func computeProgress(steps []string) int {
	if len(steps) == 0 {
		return 0
	}
	pct := (len(steps) * 100) / totalOnboardingSteps
	if pct > 100 {
		return 100
	}
	return pct
}

// ServeCreate creates a tenant-scoped onboarding progress record with starter fallback when degraded.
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

	var req CreateOnboardingRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	tpl := strings.ToLower(strings.TrimSpace(req.TemplateID))
	if tpl == "" {
		tpl = "starter"
	}
	if !validTemplates[tpl] {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_TEMPLATE", "template_id must be starter, invoice, report, contract, or compliance")
		return
	}
	stage := strings.ToLower(strings.TrimSpace(req.Stage))
	if stage == "" {
		stage = "draft"
	}
	if !validStages[stage] {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_STAGE", "stage must be draft, imported, configured, verified, or live")
		return
	}

	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	reqHash := prodruntime.ComputeRequestHash(rawBody)
	if idemKey != "" {
		existing, err := h.store.CheckIdempotency(r.Context(), p.TenantID, FeatureID, idemKey, reqHash)
		if err != nil {
			if errors.Is(err, db.ErrConflict) {
				prodruntime.WriteError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", err.Error())
				return
			}
			prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
			return
		}
		if existing != nil {
			prodruntime.WriteJSONReplay(w, http.StatusOK, existing.ResponseJSON)
			return
		}
	}

	degraded := h.res.IsCircuitOpen(p.TenantID) || h.res.IsDegraded(p.TenantID)
	if degraded {
		tpl = "starter"
	}
	steps := normalizeSteps(req.CompletedSteps)
	id := "f19-" + uuid.NewString()
	now := time.Now().UTC()
	rec := OnboardingRecord{
		ID:             id,
		TenantID:       p.TenantID,
		ActorID:        p.ActorID,
		TemplateID:     tpl,
		Stage:          stage,
		CompletedSteps: steps,
		ProgressPct:    computeProgress(steps),
		DegradedMode:   degraded,
		LatencyMS:      float64(time.Since(start).Microseconds()) / 1000.0,
		Version:        1,
		CreatedAt:      now,
		UpdatedAt:      now,
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, rec)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "PERSIST_FAILED", err.Error())
		return
	}
	rec.Version = row.Version
	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      1,
		CostMicros: 50,
		TraceID:    id,
		CreatedAt:  now,
	})
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), "/api/v2/gootrjberg/onboarding", EventType, id, p.TenantID, map[string]any{"id": rec.ID, "stage": rec.Stage, "template_id": rec.TemplateID, "progress_pct": rec.ProgressPct, "version": rec.Version}))
	respBytes, _ := json.Marshal(rec)
	if idemKey != "" {
		_ = h.store.SaveIdempotency(r.Context(), db.IdempotencyRecord{
			TenantID:     p.TenantID,
			Scope:        FeatureID,
			Key:          idemKey,
			RequestHash:  reqHash,
			StatusCode:   http.StatusCreated,
			ResponseJSON: respBytes,
			CreatedAt:    now,
		})
	}
	prodruntime.WriteJSON(w, http.StatusCreated, rec)
}

// ServeList lists tenant-scoped onboarding progress entries.
func (h *Handler) ServeList(w http.ResponseWriter, r *http.Request) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	rows, err := h.store.ListRows(r.Context(), TableName, p.TenantID)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "LIST_FAILED", err.Error())
		return
	}
	items := make([]OnboardingRecord, 0, len(rows))
	for _, row := range rows {
		var rec OnboardingRecord
		if json.Unmarshal(row.Payload, &rec) == nil {
			rec.Version = row.Version
			items = append(items, rec)
		}
	}
	units, cost := h.store.TotalUsage(r.Context(), p.TenantID, FeatureID)
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"feature_id":        FeatureID,
		"tenant_id":         p.TenantID,
		"count":             len(items),
		"total_units":       units,
		"total_cost_micros": cost,
		"items":             items,
	})
}

// ServeGet returns a single tenant-scoped onboarding record.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "onboarding record not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var rec OnboardingRecord
	_ = json.Unmarshal(row.Payload, &rec)
	rec.Version = row.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeUpdate updates an onboarding record using optimistic version locking.
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request, id string) {
	start := time.Now()
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	var req UpdateOnboardingRequest
	if _, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	if req.ExpectedVersion < 1 {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_FAILED", "expected_version must be >= 1")
		return
	}
	existing, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "onboarding record not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var rec OnboardingRecord
	_ = json.Unmarshal(existing.Payload, &rec)
	if req.TemplateID != "" {
		tpl := strings.ToLower(strings.TrimSpace(req.TemplateID))
		if !validTemplates[tpl] {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_TEMPLATE", "invalid template_id")
			return
		}
		rec.TemplateID = tpl
	}
	if req.Stage != "" {
		st := strings.ToLower(strings.TrimSpace(req.Stage))
		if !validStages[st] {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_STAGE", "invalid stage")
			return
		}
		rec.Stage = st
	}
	if req.CompletedSteps != nil {
		rec.CompletedSteps = normalizeSteps(req.CompletedSteps)
		rec.ProgressPct = computeProgress(rec.CompletedSteps)
	}
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "onboarding record not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "UPDATE_FAILED", err.Error())
		return
	}
	rec.Version = updated.Version
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), "/api/v2/gootrjberg/onboarding", EventType, id, p.TenantID, map[string]any{"id": rec.ID, "stage": rec.Stage, "template_id": rec.TemplateID, "progress_pct": rec.ProgressPct, "version": rec.Version}))
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeDelete soft-deletes an onboarding record without refunding usage.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "onboarding record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "DELETE_FAILED", err.Error())
		return
	}
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), "/api/v2/gootrjberg/onboarding", EventType, id, p.TenantID, map[string]any{"id": id, "deleted": true}))
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": id, "deleted": true})
}
