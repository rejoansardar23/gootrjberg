// Package f21 implements the production Gootrjberg feature module.
package f21

import (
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
	// TableName is the normalized SQL table for R01-F21 benchmark runs.
	TableName = "gootrjberg_perf_benchmark_runs_f21"
	// EventType is the CloudEvents v1.0 type for R01-F21.
	EventType = "com.signet.r01.edge_caching_streaming_latency_optimization.v1"
	// FeatureID identifies Feature 21.
	FeatureID = "R01-F21"
)

// CreateBenchmarkRequest validates a new edge cache & latency benchmark run.
type CreateBenchmarkRequest struct {
	RouteKey       string  `json:"route_key"`
	BaselineP95MS  float64 `json:"baseline_p95_ms"`
	OptimizedP95MS float64 `json:"optimized_p95_ms"`
	CacheHitRate   float64 `json:"cache_hit_rate,omitempty"`
}

// UpdateBenchmarkRequest updates a benchmark run with optimistic version locking.
type UpdateBenchmarkRequest struct {
	ExpectedVersion int64   `json:"expected_version"`
	RouteKey        string  `json:"route_key,omitempty"`
	BaselineP95MS   float64 `json:"baseline_p95_ms,omitempty"`
	OptimizedP95MS  float64 `json:"optimized_p95_ms,omitempty"`
	CacheHitRate    float64 `json:"cache_hit_rate,omitempty"`
}

// BenchmarkRecord is persisted in gootrjberg_perf_benchmark_runs_f21.
type BenchmarkRecord struct {
	ID             string    `json:"id"`
	TenantID       string    `json:"tenant_id"`
	ActorID        string    `json:"actor_id"`
	RouteKey       string    `json:"route_key"`
	BaselineP95MS  float64   `json:"baseline_p95_ms"`
	OptimizedP95MS float64   `json:"optimized_p95_ms"`
	ReductionPct   float64   `json:"reduction_pct"`
	MeetsSLA       bool      `json:"meets_sla"`
	CacheHitRate   float64   `json:"cache_hit_rate"`
	DegradedMode   bool      `json:"degraded_mode"`
	LatencyMS      float64   `json:"latency_ms"`
	Version        int64     `json:"version"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// Handler serves R01-F21 Edge Caching, Streaming & Latency Optimization routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F21 to durable storage, auth guard, resilience, and SSE ring.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

func validateRouteKey(rk string) bool {
	rk = strings.TrimSpace(rk)
	return rk != "" && strings.HasPrefix(rk, "/") && !strings.Contains(rk, "..")
}

// ServeCreate computes P95 latency reduction vs baseline and persists the run.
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

	var req CreateBenchmarkRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	if !validateRouteKey(req.RouteKey) {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_ROUTE_KEY", "route_key must start with / and must not contain ..")
		return
	}
	if req.BaselineP95MS <= 0 || req.OptimizedP95MS <= 0 {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_LATENCY", "baseline_p95_ms and optimized_p95_ms must be > 0")
		return
	}
	if req.CacheHitRate < 0 || req.CacheHitRate > 1 {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_HIT_RATE", "cache_hit_rate must be within [0, 1]")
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

	reductionPct := ((req.BaselineP95MS - req.OptimizedP95MS) / req.BaselineP95MS) * 100.0
	id := "f21-" + uuid.NewString()
	now := time.Now().UTC()
	rec := BenchmarkRecord{
		ID:             id,
		TenantID:       p.TenantID,
		ActorID:        p.ActorID,
		RouteKey:       strings.TrimSpace(req.RouteKey),
		BaselineP95MS:  req.BaselineP95MS,
		OptimizedP95MS: req.OptimizedP95MS,
		ReductionPct:   reductionPct,
		MeetsSLA:       reductionPct >= 40.0,
		CacheHitRate:   req.CacheHitRate,
		DegradedMode:   h.res.IsCircuitOpen(p.TenantID) || h.res.IsDegraded(p.TenantID),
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
		CostMicros: 30,
		TraceID:    id,
		CreatedAt:  now,
	})
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), "/api/v2/gootrjberg/perf-cache", EventType, id, p.TenantID, map[string]any{"id": rec.ID, "route_key": rec.RouteKey, "reduction_pct": rec.ReductionPct, "meets_sla": rec.MeetsSLA, "version": rec.Version}))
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

// ServeList lists tenant-scoped benchmark runs.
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
	items := make([]BenchmarkRecord, 0, len(rows))
	for _, row := range rows {
		var rec BenchmarkRecord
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

// ServeGet returns a single tenant-scoped benchmark run.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "benchmark run not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var rec BenchmarkRecord
	_ = json.Unmarshal(row.Payload, &rec)
	rec.Version = row.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeUpdate updates a benchmark run with optimistic version locking.
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request, id string) {
	start := time.Now()
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	var req UpdateBenchmarkRequest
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "benchmark run not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var rec BenchmarkRecord
	_ = json.Unmarshal(existing.Payload, &rec)
	if req.RouteKey != "" {
		if !validateRouteKey(req.RouteKey) {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_ROUTE_KEY", "route_key must start with / and must not contain ..")
			return
		}
		rec.RouteKey = strings.TrimSpace(req.RouteKey)
	}
	if req.BaselineP95MS > 0 {
		rec.BaselineP95MS = req.BaselineP95MS
	}
	if req.OptimizedP95MS > 0 {
		rec.OptimizedP95MS = req.OptimizedP95MS
	}
	if req.CacheHitRate < 0 || req.CacheHitRate > 1 {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_HIT_RATE", "cache_hit_rate must be within [0, 1]")
		return
	}
	if req.CacheHitRate > 0 {
		rec.CacheHitRate = req.CacheHitRate
	}
	rec.ReductionPct = ((rec.BaselineP95MS - rec.OptimizedP95MS) / rec.BaselineP95MS) * 100.0
	rec.MeetsSLA = rec.ReductionPct >= 40.0
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "benchmark run not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "UPDATE_FAILED", err.Error())
		return
	}
	rec.Version = updated.Version
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), "/api/v2/gootrjberg/perf-cache", EventType, id, p.TenantID, map[string]any{"id": rec.ID, "route_key": rec.RouteKey, "reduction_pct": rec.ReductionPct, "meets_sla": rec.MeetsSLA, "version": rec.Version}))
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeDelete soft-deletes a benchmark run without refunding usage.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "benchmark run not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "DELETE_FAILED", err.Error())
		return
	}
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), "/api/v2/gootrjberg/perf-cache", EventType, id, p.TenantID, map[string]any{"id": id, "deleted": true}))
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": id, "deleted": true})
}
