// Package f11 implements the production Gootrjberg feature module.
package f11

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName is the durable storage table for Feature 11 telemetry SLO windows.
	TableName = "gootrjberg_telemetry_slo_windows_f11"
	// EventType is the CloudEvents v1.0 type emitted by Feature 11.
	EventType = "com.signet.r01.r07_telemetry_error_usage_metering_hook.v1"
	// FeatureID identifies Feature 11 in usage ledgers and event streams.
	FeatureID = "R01-F11"

	// DefaultBaseSampleRate is the default head-sampling rate for healthy low-latency spans.
	DefaultBaseSampleRate = 0.10
	// HighLatencyThresholdMs is the tail-sampling threshold preserving 100% of high-latency traces.
	HighLatencyThresholdMs = 250.0
	// CostAnomalyThresholdMicros is the tail-sampling threshold preserving 100% of cost anomalies.
	CostAnomalyThresholdMicros int64 = 100000

	defaultWindowSeconds int64   = 60
	defaultSLOTargetPct  float64 = 99.9
	maxRequestBodyBytes  int64   = 1 << 20
	eventSource                  = "/prod/f11/telemetry"
)

// Handler serves tenant-isolated CRUD endpoints for Feature 11 telemetry, adaptive sampling, and usage metering.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler constructs a Feature 11 Handler wired to durable storage, auth guard, resilience, and event ring.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{
		store:  store,
		guard:  guard,
		res:    res,
		events: events,
	}
}

// CreateRequest is the strict JSON input payload for creating a telemetry SLO window record.
type CreateRequest struct {
	ID             string            `json:"id,omitempty"`
	ServiceName    string            `json:"service_name"`
	TraceID        string            `json:"trace_id,omitempty"`
	WindowSeconds  int64             `json:"window_seconds,omitempty"`
	RequestCount   int64             `json:"request_count,omitempty"`
	ErrorCount     int64             `json:"error_count,omitempty"`
	ErrorRate      float64           `json:"error_rate,omitempty"`
	P50LatencyMs   float64           `json:"p50_latency_ms,omitempty"`
	P95LatencyMs   float64           `json:"p95_latency_ms,omitempty"`
	P99LatencyMs   float64           `json:"p99_latency_ms,omitempty"`
	SLOTargetPct   float64           `json:"slo_target_pct,omitempty"`
	CostMicros     int64             `json:"cost_micros,omitempty"`
	CostAnomaly    bool              `json:"cost_anomaly,omitempty"`
	BaseSampleRate *float64          `json:"base_sample_rate,omitempty"`
	Labels         map[string]string `json:"labels,omitempty"`
}

// UpdateRequest is the strict JSON input payload for updating a telemetry SLO window with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64             `json:"expected_version"`
	ServiceName     string            `json:"service_name,omitempty"`
	WindowSeconds   *int64            `json:"window_seconds,omitempty"`
	RequestCount    *int64            `json:"request_count,omitempty"`
	ErrorCount      *int64            `json:"error_count,omitempty"`
	ErrorRate       *float64          `json:"error_rate,omitempty"`
	P50LatencyMs    *float64          `json:"p50_latency_ms,omitempty"`
	P95LatencyMs    *float64          `json:"p95_latency_ms,omitempty"`
	P99LatencyMs    *float64          `json:"p99_latency_ms,omitempty"`
	SLOTargetPct    *float64          `json:"slo_target_pct,omitempty"`
	CostMicros      *int64            `json:"cost_micros,omitempty"`
	CostAnomaly     *bool             `json:"cost_anomaly,omitempty"`
	BaseSampleRate  *float64          `json:"base_sample_rate,omitempty"`
	Labels          map[string]string `json:"labels,omitempty"`
}

// SamplingDecision captures the deterministic head + tail adaptive sampling outcome.
type SamplingDecision struct {
	Sampled       bool    `json:"sampled"`
	Reason        string  `json:"reason"`
	EffectiveRate float64 `json:"effective_rate"`
	BaseRate      float64 `json:"base_rate"`
	HashHex       string  `json:"hash_hex"`
}

// TelemetryRecord is the persisted domain payload stored inside EntityRow.Payload.
type TelemetryRecord struct {
	ID                        string            `json:"id"`
	TenantID                  string            `json:"tenant_id"`
	ActorID                   string            `json:"actor_id"`
	FeatureID                 string            `json:"feature_id"`
	ServiceName               string            `json:"service_name"`
	TraceID                   string            `json:"trace_id"`
	WindowSeconds             int64             `json:"window_seconds"`
	RequestCount              int64             `json:"request_count"`
	ErrorCount                int64             `json:"error_count"`
	ErrorRate                 float64           `json:"error_rate"`
	AvailabilityPct           float64           `json:"availability_pct"`
	SLOTargetPct              float64           `json:"slo_target_pct"`
	SLOBreached               bool              `json:"slo_breached"`
	P50LatencyMs              float64           `json:"p50_latency_ms"`
	P95LatencyMs              float64           `json:"p95_latency_ms"`
	P99LatencyMs              float64           `json:"p99_latency_ms"`
	CostMicros                int64             `json:"cost_micros"`
	CostAnomaly               bool              `json:"cost_anomaly"`
	BaseSampleRate            float64           `json:"base_sample_rate"`
	EffectiveSampleRate       float64           `json:"effective_sample_rate"`
	Sampled                   bool              `json:"sampled"`
	SampleReason              string            `json:"sample_reason"`
	SampleHashHex             string            `json:"sample_hash_hex"`
	ServerProcessingLatencyUs int64             `json:"server_processing_latency_us"`
	Labels                    map[string]string `json:"labels,omitempty"`
}

// RowResponse is the JSON envelope returned for single-row operations.
type RowResponse struct {
	ID        string          `json:"id"`
	TenantID  string          `json:"tenant_id"`
	Version   int64           `json:"version"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
	Record    TelemetryRecord `json:"record"`
}

// ListResponse is the JSON envelope returned by ServeList including immutable usage totals.
type ListResponse struct {
	FeatureID       string        `json:"feature_id"`
	TenantID        string        `json:"tenant_id"`
	Count           int           `json:"count"`
	TotalUsageUnits int64         `json:"total_usage_units"`
	TotalCostMicros int64         `json:"total_cost_micros"`
	Items           []RowResponse `json:"items"`
}

// EvaluateAdaptiveSampling applies head + tail adaptive sampling:
// 100% preservation for errors, high-latency traces (>= 250ms), and cost anomalies (>= 100000 micros or flagged),
// and deterministic SHA-256 hash-based base sampling for healthy low-latency spans.
func EvaluateAdaptiveSampling(
	tenantID, traceID string,
	errorCount int64,
	errorRate, p99LatencyMs float64,
	costMicros int64,
	costAnomaly bool,
	baseSampleRate float64,
) SamplingDecision {
	if math.IsNaN(baseSampleRate) || math.IsInf(baseSampleRate, 0) {
		baseSampleRate = DefaultBaseSampleRate
	}
	if baseSampleRate < 0 {
		baseSampleRate = 0
	}
	if baseSampleRate > 1 {
		baseSampleRate = 1
	}

	sum := sha256.Sum256([]byte(tenantID + "\x00" + traceID))
	hashHex := hex.EncodeToString(sum[:])

	if errorCount > 0 || errorRate > 0 {
		return SamplingDecision{
			Sampled:       true,
			Reason:        "tail_error",
			EffectiveRate: 1.0,
			BaseRate:      baseSampleRate,
			HashHex:       hashHex,
		}
	}
	if p99LatencyMs >= HighLatencyThresholdMs {
		return SamplingDecision{
			Sampled:       true,
			Reason:        "tail_high_latency",
			EffectiveRate: 1.0,
			BaseRate:      baseSampleRate,
			HashHex:       hashHex,
		}
	}
	if costMicros >= CostAnomalyThresholdMicros || costAnomaly {
		return SamplingDecision{
			Sampled:       true,
			Reason:        "tail_cost_anomaly",
			EffectiveRate: 1.0,
			BaseRate:      baseSampleRate,
			HashHex:       hashHex,
		}
	}

	if baseSampleRate >= 1.0 {
		return SamplingDecision{
			Sampled:       true,
			Reason:        "head_base_rate",
			EffectiveRate: baseSampleRate,
			BaseRate:      baseSampleRate,
			HashHex:       hashHex,
		}
	}
	if baseSampleRate <= 0.0 {
		return SamplingDecision{
			Sampled:       false,
			Reason:        "dropped_base_rate",
			EffectiveRate: baseSampleRate,
			BaseRate:      baseSampleRate,
			HashHex:       hashHex,
		}
	}

	raw := binary.BigEndian.Uint64(sum[:8])
	unit := float64(raw>>11) / float64(uint64(1)<<53)
	if unit < baseSampleRate {
		return SamplingDecision{
			Sampled:       true,
			Reason:        "head_base_rate",
			EffectiveRate: baseSampleRate,
			BaseRate:      baseSampleRate,
			HashHex:       hashHex,
		}
	}
	return SamplingDecision{
		Sampled:       false,
		Reason:        "dropped_base_rate",
		EffectiveRate: baseSampleRate,
		BaseRate:      baseSampleRate,
		HashHex:       hashHex,
	}
}

// ServeCreate authenticates an operator, enforces per-tenant rate limits and idempotency,
// evaluates adaptive sampling and SLO windows, persists the row, appends immutable usage, and publishes a CloudEvent.
func (h *Handler) ServeCreate(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	ctx := r.Context()

	p, gErr := h.guard.Authenticate(ctx, r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if h.res != nil && !h.res.AllowRate(p.TenantID) {
		prodruntime.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "tenant rate limit exceeded")
		return
	}

	var req CreateRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, maxRequestBodyBytes, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	reqHash := prodruntime.ComputeRequestHash(rawBody)
	idemScope := FeatureID + ":create"
	if idemKey != "" {
		existing, err := h.store.CheckIdempotency(ctx, p.TenantID, idemScope, idemKey, reqHash)
		if err != nil {
			if errors.Is(err, db.ErrConflict) {
				prodruntime.WriteError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", err.Error())
				return
			}
			prodruntime.WriteError(w, http.StatusInternalServerError, "IDEMPOTENCY_ERROR", "failed to check idempotency key")
			return
		}
		if existing != nil {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Idempotency-Replay", "true")
			w.WriteHeader(http.StatusOK)
			prodruntime.WriteJSONReplay(w, http.StatusOK, existing.ResponseJSON)
			return
		}
	}

	rec, err := buildRecordFromCreate(p, req, start)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
		return
	}

	row, err := h.store.CreateRow(ctx, TableName, p.TenantID, rec.ID, rec)
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "CONFLICT", err.Error())
			return
		}
		if errors.Is(err, db.ErrInvalidInput) {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORAGE_ERROR", "failed to persist telemetry record")
		return
	}

	usageEntry := db.UsageLedgerEntry{
		EntryID:    newID("use"),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      1,
		CostMicros: rec.CostMicros,
		TraceID:    rec.TraceID,
		CreatedAt:  row.CreatedAt,
	}
	if err := h.store.AppendUsage(ctx, usageEntry); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "USAGE_METERING_ERROR", "failed to append usage ledger entry")
		return
	}

	resp := RowResponse{
		ID:        row.ID,
		TenantID:  row.TenantID,
		Version:   row.Version,
		CreatedAt: row.CreatedAt,
		UpdatedAt: row.UpdatedAt,
		Record:    rec,
	}

	if idemKey != "" {
		respBytes, err := json.Marshal(resp)
		if err == nil {
			_ = h.store.SaveIdempotency(ctx, db.IdempotencyRecord{
				TenantID:     p.TenantID,
				Scope:        idemScope,
				Key:          idemKey,
				RequestHash:  reqHash,
				StatusCode:   http.StatusCreated,
				ResponseJSON: respBytes,
				CreatedAt:    row.CreatedAt,
			})
		}
	}

	h.publishEvent(p.TenantID, row.ID, "created", rec, row.Version)
	prodruntime.WriteJSON(w, http.StatusCreated, resp)
}

// ServeList authenticates a viewer or operator and returns tenant-scoped telemetry rows alongside immutable usage totals.
func (h *Handler) ServeList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	p, gErr := h.guard.Authenticate(ctx, r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if h.res != nil && !h.res.AllowRate(p.TenantID) {
		prodruntime.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "tenant rate limit exceeded")
		return
	}

	rows, err := h.store.ListRows(ctx, TableName, p.TenantID)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORAGE_ERROR", "failed to list telemetry records")
		return
	}

	items := make([]RowResponse, 0, len(rows))
	for _, row := range rows {
		var rec TelemetryRecord
		if err := json.Unmarshal(row.Payload, &rec); err != nil {
			continue
		}
		items = append(items, RowResponse{
			ID:        row.ID,
			TenantID:  row.TenantID,
			Version:   row.Version,
			CreatedAt: row.CreatedAt,
			UpdatedAt: row.UpdatedAt,
			Record:    rec,
		})
	}

	totalUnits, totalCost := h.store.TotalUsage(ctx, p.TenantID, FeatureID)
	prodruntime.WriteJSON(w, http.StatusOK, ListResponse{
		FeatureID:       FeatureID,
		TenantID:        p.TenantID,
		Count:           len(items),
		TotalUsageUnits: totalUnits,
		TotalCostMicros: totalCost,
		Items:           items,
	})
}

// ServeGet authenticates a viewer or operator and fetches a single tenant-scoped telemetry row by ID.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()

	p, gErr := h.guard.Authenticate(ctx, r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if h.res != nil && !h.res.AllowRate(p.TenantID) {
		prodruntime.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "tenant rate limit exceeded")
		return
	}

	trimmedID := strings.TrimSpace(id)
	if trimmedID == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_ID", "record id is required")
		return
	}

	row, err := h.store.GetRow(ctx, TableName, p.TenantID, trimmedID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "telemetry record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORAGE_ERROR", "failed to fetch telemetry record")
		return
	}

	var rec TelemetryRecord
	if err := json.Unmarshal(row.Payload, &rec); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "DECODE_ERROR", "stored telemetry record is malformed")
		return
	}

	prodruntime.WriteJSON(w, http.StatusOK, RowResponse{
		ID:        row.ID,
		TenantID:  row.TenantID,
		Version:   row.Version,
		CreatedAt: row.CreatedAt,
		UpdatedAt: row.UpdatedAt,
		Record:    rec,
	})
}

// ServeUpdate authenticates an operator and applies an optimistic-locked update to a tenant-scoped telemetry row.
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request, id string) {
	start := time.Now()
	ctx := r.Context()

	p, gErr := h.guard.Authenticate(ctx, r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if h.res != nil && !h.res.AllowRate(p.TenantID) {
		prodruntime.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "tenant rate limit exceeded")
		return
	}

	trimmedID := strings.TrimSpace(id)
	if trimmedID == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_ID", "record id is required")
		return
	}

	var req UpdateRequest
	if _, err := prodruntime.DecodeStrictJSON(r.Body, maxRequestBodyBytes, &req); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	if req.ExpectedVersion <= 0 {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_VERSION", "expected_version must be greater than 0")
		return
	}

	existingRow, err := h.store.GetRow(ctx, TableName, p.TenantID, trimmedID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "telemetry record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORAGE_ERROR", "failed to load telemetry record")
		return
	}

	var rec TelemetryRecord
	if err := json.Unmarshal(existingRow.Payload, &rec); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "DECODE_ERROR", "stored telemetry record is malformed")
		return
	}

	updatedRec, err := applyUpdate(rec, req, start)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
		return
	}

	row, err := h.store.UpdateRow(ctx, TableName, p.TenantID, trimmedID, req.ExpectedVersion, updatedRec)
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
			return
		}
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "telemetry record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORAGE_ERROR", "failed to update telemetry record")
		return
	}

	h.publishEvent(p.TenantID, row.ID, "updated", updatedRec, row.Version)
	prodruntime.WriteJSON(w, http.StatusOK, RowResponse{
		ID:        row.ID,
		TenantID:  row.TenantID,
		Version:   row.Version,
		CreatedAt: row.CreatedAt,
		UpdatedAt: row.UpdatedAt,
		Record:    updatedRec,
	})
}

// ServeDelete authenticates an operator and soft-deletes a tenant-scoped telemetry row without refunding usage.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request, id string) {
	ctx := r.Context()

	p, gErr := h.guard.Authenticate(ctx, r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if h.res != nil && !h.res.AllowRate(p.TenantID) {
		prodruntime.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "tenant rate limit exceeded")
		return
	}

	trimmedID := strings.TrimSpace(id)
	if trimmedID == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_ID", "record id is required")
		return
	}

	if err := h.store.SoftDeleteRow(ctx, TableName, p.TenantID, trimmedID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "telemetry record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORAGE_ERROR", "failed to delete telemetry record")
		return
	}

	if h.events != nil {
		ev := prodruntime.NewCloudEvent(
			newID("evt"),
			eventSource,
			EventType,
			trimmedID,
			p.TenantID,
			map[string]any{
				"action":                 "deleted",
				"feature_id":             FeatureID,
				"id":                     trimmedID,
				"usage_ledger_preserved": true,
			},
		)
		h.events.Publish(p.TenantID, FeatureID, ev)
	}

	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"deleted":                true,
		"id":                     trimmedID,
		"usage_ledger_preserved": true,
	})
}

func (h *Handler) publishEvent(tenantID, subjectID, action string, rec TelemetryRecord, version int64) {
	if h.events == nil {
		return
	}
	ev := prodruntime.NewCloudEvent(
		newID("evt"),
		eventSource,
		EventType,
		subjectID,
		tenantID,
		map[string]any{
			"action":                       action,
			"feature_id":                   FeatureID,
			"id":                           rec.ID,
			"version":                      version,
			"service_name":                 rec.ServiceName,
			"trace_id":                     rec.TraceID,
			"sampled":                      rec.Sampled,
			"sample_reason":                rec.SampleReason,
			"slo_breached":                 rec.SLOBreached,
			"cost_micros":                  rec.CostMicros,
			"server_processing_latency_us": rec.ServerProcessingLatencyUs,
		},
	)
	h.events.Publish(tenantID, FeatureID, ev)
}

func buildRecordFromCreate(p auth.Principal, req CreateRequest, start time.Time) (TelemetryRecord, error) {
	serviceName := strings.TrimSpace(req.ServiceName)
	if !isValidServiceName(serviceName) {
		return TelemetryRecord{}, errors.New("service_name must be a non-empty printable string up to 128 characters")
	}

	baseSampleRate := DefaultBaseSampleRate
	if req.BaseSampleRate != nil {
		baseSampleRate = *req.BaseSampleRate
	}

	windowSeconds := req.WindowSeconds
	if windowSeconds == 0 {
		windowSeconds = defaultWindowSeconds
	}
	sloTargetPct := req.SLOTargetPct
	if sloTargetPct == 0 {
		sloTargetPct = defaultSLOTargetPct
	}

	errorRate := req.ErrorRate
	if errorRate == 0 && req.RequestCount > 0 && req.ErrorCount > 0 {
		errorRate = float64(req.ErrorCount) / float64(req.RequestCount)
	}

	if err := validateMetrics(
		windowSeconds,
		req.RequestCount,
		req.ErrorCount,
		errorRate,
		req.P50LatencyMs,
		req.P95LatencyMs,
		req.P99LatencyMs,
		sloTargetPct,
		req.CostMicros,
		baseSampleRate,
	); err != nil {
		return TelemetryRecord{}, err
	}

	id := strings.TrimSpace(req.ID)
	if id == "" {
		id = newID("f11")
	}
	traceID := strings.TrimSpace(req.TraceID)
	if traceID == "" {
		traceID = newID("trc")
	}

	rec := TelemetryRecord{
		ID:            id,
		TenantID:      p.TenantID,
		ActorID:       p.ActorID,
		FeatureID:     FeatureID,
		ServiceName:   serviceName,
		TraceID:       traceID,
		WindowSeconds: windowSeconds,
		RequestCount:  req.RequestCount,
		ErrorCount:    req.ErrorCount,
		ErrorRate:     errorRate,
		SLOTargetPct:  sloTargetPct,
		P50LatencyMs:  req.P50LatencyMs,
		P95LatencyMs:  req.P95LatencyMs,
		P99LatencyMs:  req.P99LatencyMs,
		CostMicros:    req.CostMicros,
		CostAnomaly:   req.CostAnomaly || req.CostMicros >= CostAnomalyThresholdMicros,
		Labels:        cloneLabels(req.Labels),
	}
	recomputeDerived(&rec, baseSampleRate, start)
	return rec, nil
}

func applyUpdate(rec TelemetryRecord, req UpdateRequest, start time.Time) (TelemetryRecord, error) {
	if req.ServiceName != "" {
		serviceName := strings.TrimSpace(req.ServiceName)
		if !isValidServiceName(serviceName) {
			return TelemetryRecord{}, errors.New("service_name must be a non-empty printable string up to 128 characters")
		}
		rec.ServiceName = serviceName
	}
	if req.WindowSeconds != nil {
		rec.WindowSeconds = *req.WindowSeconds
	}
	if req.RequestCount != nil {
		rec.RequestCount = *req.RequestCount
	}
	if req.ErrorCount != nil {
		rec.ErrorCount = *req.ErrorCount
	}
	if req.ErrorRate != nil {
		rec.ErrorRate = *req.ErrorRate
	} else if (req.RequestCount != nil || req.ErrorCount != nil) && rec.RequestCount > 0 {
		rec.ErrorRate = float64(rec.ErrorCount) / float64(rec.RequestCount)
	}
	if req.P50LatencyMs != nil {
		rec.P50LatencyMs = *req.P50LatencyMs
	}
	if req.P95LatencyMs != nil {
		rec.P95LatencyMs = *req.P95LatencyMs
	}
	if req.P99LatencyMs != nil {
		rec.P99LatencyMs = *req.P99LatencyMs
	}
	if req.SLOTargetPct != nil {
		rec.SLOTargetPct = *req.SLOTargetPct
	}
	if req.CostMicros != nil {
		rec.CostMicros = *req.CostMicros
	}
	if req.CostAnomaly != nil {
		rec.CostAnomaly = *req.CostAnomaly
	}
	baseSampleRate := rec.BaseSampleRate
	if req.BaseSampleRate != nil {
		baseSampleRate = *req.BaseSampleRate
	}
	if req.Labels != nil {
		rec.Labels = cloneLabels(req.Labels)
	}

	if err := validateMetrics(
		rec.WindowSeconds,
		rec.RequestCount,
		rec.ErrorCount,
		rec.ErrorRate,
		rec.P50LatencyMs,
		rec.P95LatencyMs,
		rec.P99LatencyMs,
		rec.SLOTargetPct,
		rec.CostMicros,
		baseSampleRate,
	); err != nil {
		return TelemetryRecord{}, err
	}

	rec.CostAnomaly = rec.CostAnomaly || rec.CostMicros >= CostAnomalyThresholdMicros
	recomputeDerived(&rec, baseSampleRate, start)
	return rec, nil
}

func recomputeDerived(rec *TelemetryRecord, baseSampleRate float64, start time.Time) {
	decision := EvaluateAdaptiveSampling(
		rec.TenantID,
		rec.TraceID,
		rec.ErrorCount,
		rec.ErrorRate,
		rec.P99LatencyMs,
		rec.CostMicros,
		rec.CostAnomaly,
		baseSampleRate,
	)
	rec.BaseSampleRate = decision.BaseRate
	rec.EffectiveSampleRate = decision.EffectiveRate
	rec.Sampled = decision.Sampled
	rec.SampleReason = decision.Reason
	rec.SampleHashHex = decision.HashHex

	availability := (1.0 - rec.ErrorRate) * 100.0
	if availability < 0 {
		availability = 0
	}
	if availability > 100 {
		availability = 100
	}
	rec.AvailabilityPct = availability
	rec.SLOBreached = availability < rec.SLOTargetPct || rec.P99LatencyMs >= HighLatencyThresholdMs

	// Measure server processing overhead strictly on the server via time.Since(start).
	elapsedUs := time.Since(start).Microseconds()
	if elapsedUs < 0 {
		elapsedUs = 0
	}
	rec.ServerProcessingLatencyUs = elapsedUs
}

func validateMetrics(
	windowSeconds, requestCount, errorCount int64,
	errorRate, p50, p95, p99, sloTargetPct float64,
	costMicros int64,
	baseSampleRate float64,
) error {
	if windowSeconds <= 0 {
		return errors.New("window_seconds must be positive")
	}
	if requestCount < 0 {
		return errors.New("request_count must be non-negative")
	}
	if errorCount < 0 {
		return errors.New("error_count must be non-negative")
	}
	if requestCount > 0 && errorCount > requestCount {
		return errors.New("error_count cannot exceed request_count")
	}
	if isInvalidFloat(errorRate) || errorRate < 0 || errorRate > 1 {
		return errors.New("error_rate must be between 0.0 and 1.0")
	}
	if isInvalidFloat(p50) || p50 < 0 {
		return errors.New("p50_latency_ms must be non-negative")
	}
	if isInvalidFloat(p95) || p95 < 0 {
		return errors.New("p95_latency_ms must be non-negative")
	}
	if isInvalidFloat(p99) || p99 < 0 {
		return errors.New("p99_latency_ms must be non-negative")
	}
	if isInvalidFloat(sloTargetPct) || sloTargetPct <= 0 || sloTargetPct > 100 {
		return errors.New("slo_target_pct must be between 0 and 100")
	}
	if costMicros < 0 {
		return errors.New("cost_micros must be non-negative")
	}
	if isInvalidFloat(baseSampleRate) || baseSampleRate < 0 || baseSampleRate > 1 {
		return errors.New("base_sample_rate must be between 0.0 and 1.0")
	}
	return nil
}

func isInvalidFloat(v float64) bool {
	return math.IsNaN(v) || math.IsInf(v, 0)
}

func isValidServiceName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

func cloneLabels(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func newID(prefix string) string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s_%d", prefix, time.Now().UTC().UnixNano())
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}
