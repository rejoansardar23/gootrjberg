// Package f25 implements the production Gootrjberg feature module.
package f25

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName is the durable SQL table for experiment assignments.
	TableName = "gootrjberg_experiment_assignments_f25"
	// EventType is the CloudEvents v1.0 type emitted on mutations.
	EventType = "com.signet.r01.r16_feature_flags_controlled_rollout_sdk.v1"
	// FeatureID identifies Feature 25.
	FeatureID = "R01-F25"
)

const eventSource = "/api/v2/gootrjberg/feature-flags"

// ExperimentAssignment represents a tenant-scoped deterministic feature flag assignment.
type ExperimentAssignment struct {
	ID           string    `json:"id"`
	TenantID     string    `json:"tenant_id"`
	ActorID      string    `json:"actor_id"`
	FlagKey      string    `json:"flag_key"`
	SubjectKey   string    `json:"subject_key"`
	RolloutPct   int       `json:"rollout_pct"`
	Bucket       int       `json:"bucket"`
	Enabled      bool      `json:"enabled"`
	Variant      string    `json:"variant"`
	Status       string    `json:"status"`
	DegradedMode bool      `json:"degraded_mode"`
	LatencyMS    float64   `json:"latency_ms"`
	Version      int64     `json:"version"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// CreateAssignmentRequest validates a feature flag assignment creation payload.
type CreateAssignmentRequest struct {
	FlagKey    string `json:"flag_key"`
	SubjectKey string `json:"subject_key"`
	RolloutPct int    `json:"rollout_pct"`
	Status     string `json:"status,omitempty"`
}

// UpdateAssignmentRequest validates a feature flag assignment update payload with optimistic locking.
type UpdateAssignmentRequest struct {
	ExpectedVersion int64  `json:"expected_version"`
	FlagKey         string `json:"flag_key,omitempty"`
	SubjectKey      string `json:"subject_key,omitempty"`
	RolloutPct      *int   `json:"rollout_pct,omitempty"`
	Status          string `json:"status,omitempty"`
}

// Handler serves R01-F25 CRUD endpoints for feature flags and controlled rollouts.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler constructs a production-wired R01-F25 handler.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

// EvaluateBucket returns a deterministic SHA-256 rollout bucket in [0, 99].
func EvaluateBucket(tenantID, flagKey, subjectKey string) int {
	sum := sha256.Sum256([]byte(tenantID + ":" + flagKey + ":" + subjectKey))
	return int(binary.BigEndian.Uint32(sum[:4]) % 100)
}

func evaluateVariant(bucket, rolloutPct int, degraded bool) (bool, string) {
	if degraded {
		return false, "control"
	}
	if bucket < rolloutPct {
		return true, "treatment"
	}
	return false, "control"
}

// ServeCreate creates a deterministic feature flag assignment for a tenant subject.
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

	var req CreateAssignmentRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	flagKey := strings.TrimSpace(req.FlagKey)
	if flagKey == "" || strings.Contains(flagKey, "..") {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_FLAG_KEY", "flag_key is required and must not contain ..")
		return
	}
	subjectKey := strings.TrimSpace(req.SubjectKey)
	if subjectKey == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_SUBJECT_KEY", "subject_key is required")
		return
	}
	if req.RolloutPct < 0 || req.RolloutPct > 100 {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_ROLLOUT_PCT", "rollout_pct must be between 0 and 100")
		return
	}
	status := strings.ToLower(strings.TrimSpace(req.Status))
	if status == "" {
		status = "active"
	}
	if status != "active" && status != "paused" && status != "archived" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_STATUS", "status must be active, paused, or archived")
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

	id := "f25-" + uuid.NewString()
	now := time.Now().UTC()
	degraded := h.res.IsCircuitOpen(p.TenantID) || h.res.IsDegraded(p.TenantID)
	bucket := EvaluateBucket(p.TenantID, flagKey, subjectKey)
	enabled, variant := evaluateVariant(bucket, req.RolloutPct, degraded)
	assignment := ExperimentAssignment{
		ID:           id,
		TenantID:     p.TenantID,
		ActorID:      p.ActorID,
		FlagKey:      flagKey,
		SubjectKey:   subjectKey,
		RolloutPct:   req.RolloutPct,
		Bucket:       bucket,
		Enabled:      enabled,
		Variant:      variant,
		Status:       status,
		DegradedMode: degraded,
		LatencyMS:    float64(time.Since(start).Microseconds()) / 1000.0,
		Version:      1,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, assignment)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "PERSIST_FAILED", err.Error())
		return
	}
	assignment.Version = row.Version
	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      1,
		CostMicros: 10,
		TraceID:    id,
		CreatedAt:  now,
	})
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), eventSource, EventType, id, p.TenantID, map[string]any{
		"id":          assignment.ID,
		"flag_key":    assignment.FlagKey,
		"subject_key": assignment.SubjectKey,
		"rollout_pct": assignment.RolloutPct,
		"bucket":      assignment.Bucket,
		"enabled":     assignment.Enabled,
		"variant":     assignment.Variant,
		"version":     assignment.Version,
	}))
	respBytes, _ := json.Marshal(assignment)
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
	prodruntime.WriteJSON(w, http.StatusCreated, assignment)
}

// ServeList lists tenant-scoped feature flag assignments.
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
	items := make([]ExperimentAssignment, 0, len(rows))
	for _, row := range rows {
		var assignment ExperimentAssignment
		if json.Unmarshal(row.Payload, &assignment) == nil {
			assignment.Version = row.Version
			items = append(items, assignment)
		}
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"feature_id": FeatureID,
		"tenant_id":  p.TenantID,
		"count":      len(items),
		"items":      items,
	})
}

// ServeGet returns a single tenant-scoped feature flag assignment.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "assignment not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var assignment ExperimentAssignment
	_ = json.Unmarshal(row.Payload, &assignment)
	assignment.Version = row.Version
	prodruntime.WriteJSON(w, http.StatusOK, assignment)
}

// ServeUpdate updates a feature flag assignment with optimistic version locking.
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request, id string) {
	start := time.Now()
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	var req UpdateAssignmentRequest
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "assignment not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var assignment ExperimentAssignment
	_ = json.Unmarshal(existing.Payload, &assignment)
	if req.FlagKey != "" {
		flagKey := strings.TrimSpace(req.FlagKey)
		if flagKey == "" || strings.Contains(flagKey, "..") {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_FLAG_KEY", "flag_key is required and must not contain ..")
			return
		}
		assignment.FlagKey = flagKey
	}
	if req.SubjectKey != "" {
		subjectKey := strings.TrimSpace(req.SubjectKey)
		if subjectKey == "" {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_SUBJECT_KEY", "subject_key is required")
			return
		}
		assignment.SubjectKey = subjectKey
	}
	if req.RolloutPct != nil {
		if *req.RolloutPct < 0 || *req.RolloutPct > 100 {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_ROLLOUT_PCT", "rollout_pct must be between 0 and 100")
			return
		}
		assignment.RolloutPct = *req.RolloutPct
	}
	if req.Status != "" {
		s := strings.ToLower(strings.TrimSpace(req.Status))
		if s != "active" && s != "paused" && s != "archived" {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_STATUS", "status must be active, paused, or archived")
			return
		}
		assignment.Status = s
	}
	degraded := h.res.IsCircuitOpen(p.TenantID) || h.res.IsDegraded(p.TenantID)
	assignment.Bucket = EvaluateBucket(p.TenantID, assignment.FlagKey, assignment.SubjectKey)
	assignment.Enabled, assignment.Variant = evaluateVariant(assignment.Bucket, assignment.RolloutPct, degraded)
	assignment.DegradedMode = degraded
	assignment.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	assignment.UpdatedAt = time.Now().UTC()
	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, assignment)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "assignment not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "UPDATE_FAILED", err.Error())
		return
	}
	assignment.Version = updated.Version
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), eventSource, EventType, id, p.TenantID, map[string]any{
		"id":          assignment.ID,
		"flag_key":    assignment.FlagKey,
		"subject_key": assignment.SubjectKey,
		"rollout_pct": assignment.RolloutPct,
		"bucket":      assignment.Bucket,
		"enabled":     assignment.Enabled,
		"variant":     assignment.Variant,
		"version":     assignment.Version,
	}))
	prodruntime.WriteJSON(w, http.StatusOK, assignment)
}

// ServeDelete soft-deletes a feature flag assignment.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "assignment not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "DELETE_FAILED", err.Error())
		return
	}
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), eventSource, EventType, id, p.TenantID, map[string]any{"id": id, "deleted": true}))
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": id, "deleted": true})
}
