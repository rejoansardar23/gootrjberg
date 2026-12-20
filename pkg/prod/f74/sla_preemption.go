// Package f74 implements the production Gootrjberg feature module.
package f74

import (
	"encoding/json"
	"errors"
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
	TableName = "gootrjberg_sla_preemptions_f74"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.predictive_sla_congestion_priority_preemption.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/sla-preemption"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F74"

	defaultSLATargetMS        = 500.0
	defaultEWMAAlpha          = 0.3
	congestionThresholdFactor = 0.85
	normalBatchCPUWeight      = 100
	throttledBatchCPUWeight   = 20
	interactiveCPUWeight      = 100
)

// CreateRequest defines a Predictive SLA Congestion & Priority Preemption evaluation request.
type CreateRequest struct {
	PoolName           string    `json:"pool_name"`
	SLATargetMS        float64   `json:"sla_target_ms,omitempty"`
	EWMAAlpha          float64   `json:"ewma_alpha,omitempty"`
	RecentP99SamplesMS []float64 `json:"recent_p99_samples_ms"`
	ActiveBatchJobs    []string  `json:"active_batch_jobs,omitempty"`
}

// UpdateRequest updates SLA preemption parameters with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion    int64     `json:"expected_version"`
	SLATargetMS        *float64  `json:"sla_target_ms,omitempty"`
	RecentP99SamplesMS []float64 `json:"recent_p99_samples_ms,omitempty"`
}

// Record persists an EWMA SLA congestion evaluation and preemption decision.
type Record struct {
	ID                   string    `json:"id"`
	TenantID             string    `json:"tenant_id"`
	ActorID              string    `json:"actor_id"`
	Version              int64     `json:"version"`
	PoolName             string    `json:"pool_name"`
	SLATargetMS          float64   `json:"sla_target_ms"`
	EWMAAlpha            float64   `json:"ewma_alpha"`
	PredictedP99MS       float64   `json:"predicted_p99_ms"`
	CongestionDetected   bool      `json:"congestion_detected"`
	CheckpointedJobs     []string  `json:"checkpointed_jobs"`
	DroppedJobs          int       `json:"dropped_jobs"`
	BatchCgroupCPUWeight int       `json:"batch_cgroup_cpu_weight"`
	InteractiveCPUWeight int       `json:"interactive_cpu_weight"`
	DegradedMode         bool      `json:"degraded_mode"`
	LatencyMS            float64   `json:"latency_ms"`
	CreatedAt            time.Time `json:"created_at"`
	UpdatedAt            time.Time `json:"updated_at"`
}

// Handler serves R01-F74 Predictive SLA Congestion & Priority Preemption routes.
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

	req.PoolName = strings.TrimSpace(req.PoolName)
	if req.PoolName == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "pool_name is required")
		return
	}

	if req.SLATargetMS == 0 {
		req.SLATargetMS = defaultSLATargetMS
	}
	if !isValidSLATarget(req.SLATargetMS) {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "sla_target_ms must be between 50 and 10000")
		return
	}

	if req.EWMAAlpha == 0 {
		req.EWMAAlpha = defaultEWMAAlpha
	}
	if !isValidEWMAAlpha(req.EWMAAlpha) {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "ewma_alpha must be between 0.05 and 0.95")
		return
	}

	if msg := validateSamples(req.RecentP99SamplesMS); msg != "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", msg)
		return
	}

	activeBatchJobs := normalizeJobs(req.ActiveBatchJobs)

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
	predicted := computeEWMA(req.RecentP99SamplesMS, req.EWMAAlpha)
	congested, checkpointed, batchWeight, interactiveWeight := evaluatePreemption(predicted, req.SLATargetMS, activeBatchJobs)
	h.res.RecordSuccess(p.TenantID)

	now := time.Now().UTC()
	id := "f74-" + uuid.NewString()
	rec := Record{
		ID:                   id,
		TenantID:             p.TenantID,
		ActorID:              p.ActorID,
		Version:              1,
		PoolName:             req.PoolName,
		SLATargetMS:          req.SLATargetMS,
		EWMAAlpha:            req.EWMAAlpha,
		PredictedP99MS:       predicted,
		CongestionDetected:   congested,
		CheckpointedJobs:     checkpointed,
		DroppedJobs:          0,
		BatchCgroupCPUWeight: batchWeight,
		InteractiveCPUWeight: interactiveWeight,
		DegradedMode:         degraded,
		LatencyMS:            float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:            now,
		UpdatedAt:            now,
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, rec)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = row.Version

	units := int64(len(req.RecentP99SamplesMS))
	if units < 1 {
		units = 1
	}
	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      units,
		CostMicros: units * 100,
		TraceID:    id,
		CreatedAt:  now,
	})

	action := "sla_preemption.nominal"
	if rec.CongestionDetected {
		action = "sla_preemption.triggered"
	}
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"action":                  action,
		"pool_name":               rec.PoolName,
		"sla_target_ms":           rec.SLATargetMS,
		"ewma_alpha":              rec.EWMAAlpha,
		"predicted_p99_ms":        rec.PredictedP99MS,
		"congestion_detected":     rec.CongestionDetected,
		"checkpointed_jobs_count": len(rec.CheckpointedJobs),
		"dropped_jobs":            rec.DroppedJobs,
		"batch_cgroup_cpu_weight": rec.BatchCgroupCPUWeight,
		"interactive_cpu_weight":  rec.InteractiveCPUWeight,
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "sla preemption record not found")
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
	if _, err := prodruntime.DecodeStrictJSON(r.Body, 2<<20, &req); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	if req.ExpectedVersion <= 0 {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "expected_version must be >= 1")
		return
	}
	if req.SLATargetMS != nil && !isValidSLATarget(*req.SLATargetMS) {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "sla_target_ms must be between 50 and 10000")
		return
	}
	if req.RecentP99SamplesMS != nil {
		if msg := validateSamples(req.RecentP99SamplesMS); msg != "" {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", msg)
			return
		}
	}

	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, strings.TrimSpace(id))
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "sla preemption record not found")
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

	if req.SLATargetMS != nil {
		rec.SLATargetMS = *req.SLATargetMS
	}
	if req.RecentP99SamplesMS != nil {
		rec.PredictedP99MS = computeEWMA(req.RecentP99SamplesMS, rec.EWMAAlpha)
	}

	congested, checkpointed, batchWeight, interactiveWeight := evaluatePreemption(rec.PredictedP99MS, rec.SLATargetMS, rec.CheckpointedJobs)
	rec.CongestionDetected = congested
	rec.CheckpointedJobs = checkpointed
	rec.DroppedJobs = 0
	rec.BatchCgroupCPUWeight = batchWeight
	rec.InteractiveCPUWeight = interactiveWeight

	now := time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "sla preemption record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": strings.TrimSpace(id), "deleted": true})
}

func isValidSLATarget(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 50 && v <= 10000
}

func isValidEWMAAlpha(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0.05 && v <= 0.95
}

func validateSamples(samples []float64) string {
	if len(samples) < 1 || len(samples) > 200 {
		return "recent_p99_samples_ms must contain between 1 and 200 positive values"
	}
	for _, s := range samples {
		if math.IsNaN(s) || math.IsInf(s, 0) || s <= 0 {
			return "recent_p99_samples_ms must contain only positive finite values"
		}
	}
	return ""
}

func normalizeJobs(jobs []string) []string {
	if len(jobs) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(jobs))
	for _, job := range jobs {
		t := strings.TrimSpace(job)
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}

func computeEWMA(samples []float64, alpha float64) float64 {
	ewma := samples[0]
	for _, s := range samples[1:] {
		ewma = alpha*s + (1.0-alpha)*ewma
	}
	return math.Round(ewma*100) / 100
}

func evaluatePreemption(predictedP99MS, slaTargetMS float64, activeBatchJobs []string) (bool, []string, int, int) {
	congested := predictedP99MS >= slaTargetMS*congestionThresholdFactor
	if congested {
		checkpointed := make([]string, len(activeBatchJobs))
		copy(checkpointed, activeBatchJobs)
		return true, checkpointed, throttledBatchCPUWeight, interactiveCPUWeight
	}
	return false, []string{}, normalBatchCPUWeight, interactiveCPUWeight
}
