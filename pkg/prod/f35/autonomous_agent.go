// Package f35 implements the production Gootrjberg feature module.
package f35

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

	"github.com/google/uuid"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName implements the TableName contract for this production package.
	TableName = "gootrjberg_autonomous_agent_runs_f35"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.self_optimizing_autonomous_domain_agent_v2.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/autonomous-agent"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F35"
)

var allowedAgentTools = map[string]bool{
	"pdf.render":    true,
	"ocr.extract":   true,
	"search.hybrid": true,
	"audit.verify":  true,
}

// CreateRequest defines the strict schema for a bounded autonomous ReAct agent run.
type CreateRequest struct {
	Objective    string              `json:"objective"`
	MaxSteps     int                 `json:"max_steps"`
	BudgetMicros int64               `json:"budget_micros"`
	AllowedTools []string            `json:"allowed_tools"`
	PlanDAG      map[string][]string `json:"plan_dag,omitempty"`
}

// UpdateRequest updates a bounded agent run with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64               `json:"expected_version"`
	Objective       string              `json:"objective,omitempty"`
	MaxSteps        int                 `json:"max_steps,omitempty"`
	BudgetMicros    int64               `json:"budget_micros,omitempty"`
	AllowedTools    []string            `json:"allowed_tools,omitempty"`
	PlanDAG         map[string][]string `json:"plan_dag,omitempty"`
}

// Record persists an autonomous agent execution plan and bounded state graph.
type Record struct {
	ID                string              `json:"id"`
	TenantID          string              `json:"tenant_id"`
	ActorID           string              `json:"actor_id"`
	Version           int64               `json:"version"`
	Objective         string              `json:"objective"`
	MaxSteps          int                 `json:"max_steps"`
	EffectiveMaxSteps int                 `json:"effective_max_steps"`
	BudgetMicros      int64               `json:"budget_micros"`
	AllowedTools      []string            `json:"allowed_tools"`
	PlanDAG           map[string][]string `json:"plan_dag,omitempty"`
	ExecutionOrder    []string            `json:"execution_order,omitempty"`
	PlanSHA256        string              `json:"plan_sha256"`
	Status            string              `json:"status"`
	DegradedMode      bool                `json:"degraded_mode"`
	LatencyMS         float64             `json:"latency_ms"`
	CreatedAt         time.Time           `json:"created_at"`
	UpdatedAt         time.Time           `json:"updated_at"`
}

// Handler serves R01-F35 Self-Optimizing Autonomous Domain Agent v2 routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F35 with durable storage, auth guard, resilience, and SSE events.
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
	if err := validateAgentInput(req.Objective, req.MaxSteps, req.BudgetMicros, req.AllowedTools); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}

	var order []string
	if len(req.PlanDAG) > 0 {
		order, err = prodruntime.ValidateDAG(req.PlanDAG)
		if err != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "DAG_CYCLE_DETECTED", err.Error())
			return
		}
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
	effSteps := req.MaxSteps
	status := "planned"
	if degraded {
		effSteps = 1
		status = "degraded_single_step"
	}
	tools := normalizeList(req.AllowedTools)
	digest := computePlanDigest(p.TenantID, req.Objective, tools, order)

	now := time.Now().UTC()
	id := "f35-" + uuid.NewString()
	rec := Record{
		ID:                id,
		TenantID:          p.TenantID,
		ActorID:           p.ActorID,
		Version:           1,
		Objective:         strings.TrimSpace(req.Objective),
		MaxSteps:          req.MaxSteps,
		EffectiveMaxSteps: effSteps,
		BudgetMicros:      req.BudgetMicros,
		AllowedTools:      tools,
		PlanDAG:           req.PlanDAG,
		ExecutionOrder:    order,
		PlanSHA256:        digest,
		Status:            status,
		DegradedMode:      degraded,
		LatencyMS:         float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:         now,
		UpdatedAt:         now,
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
		Units:      int64(effSteps),
		CostMicros: int64(effSteps) * 1800,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"status":      rec.Status,
		"plan_sha256": rec.PlanSHA256,
		"steps":       rec.EffectiveMaxSteps,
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "agent run not found")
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "agent run not found")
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
	if strings.TrimSpace(req.Objective) != "" {
		rec.Objective = strings.TrimSpace(req.Objective)
	}
	if req.MaxSteps > 0 {
		rec.MaxSteps = req.MaxSteps
		rec.EffectiveMaxSteps = req.MaxSteps
	}
	if req.BudgetMicros > 0 {
		rec.BudgetMicros = req.BudgetMicros
	}
	if len(req.AllowedTools) > 0 {
		rec.AllowedTools = normalizeList(req.AllowedTools)
	}
	if err := validateAgentInput(rec.Objective, rec.MaxSteps, rec.BudgetMicros, rec.AllowedTools); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	if len(req.PlanDAG) > 0 {
		order, dagErr := prodruntime.ValidateDAG(req.PlanDAG)
		if dagErr != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "DAG_CYCLE_DETECTED", dagErr.Error())
			return
		}
		rec.PlanDAG = req.PlanDAG
		rec.ExecutionOrder = order
	}

	rec.PlanSHA256 = computePlanDigest(p.TenantID, rec.Objective, rec.AllowedTools, rec.ExecutionOrder)
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", "optimistic lock conflict")
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "agent run not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updated.Version
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"version":     rec.Version,
		"plan_sha256": rec.PlanSHA256,
	}))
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "agent run not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

// ServeEvents implements the ServeEvents contract for this production package.
func (h *Handler) ServeEvents(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if _, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "agent run not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	evs := h.events.List(p.TenantID, id, strings.TrimSpace(r.Header.Get("Last-Event-ID")))
	prodruntime.WriteSSE(w, evs)
}

func validateAgentInput(objective string, maxSteps int, budgetMicros int64, tools []string) error {
	if strings.TrimSpace(objective) == "" {
		return errors.New("objective is required")
	}
	if maxSteps < 1 || maxSteps > 20 {
		return errors.New("max_steps must be between 1 and 20")
	}
	if budgetMicros <= 0 {
		return errors.New("budget_micros must be > 0")
	}
	if len(tools) == 0 {
		return errors.New("allowed_tools must include at least one permitted tool")
	}
	for _, t := range tools {
		if !allowedAgentTools[strings.TrimSpace(t)] {
			return fmt.Errorf("tool %q is not permitted in autonomous agent sandbox", strings.TrimSpace(t))
		}
	}
	return nil
}

func normalizeList(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		t := strings.TrimSpace(s)
		if t != "" {
			if _, ok := seen[t]; !ok {
				seen[t] = struct{}{}
				out = append(out, t)
			}
		}
	}
	sort.Strings(out)
	return out
}

func computePlanDigest(tenantID, objective string, tools, order []string) string {
	h := sha256.New()
	h.Write([]byte(tenantID + "|" + strings.TrimSpace(objective)))
	for _, t := range tools {
		h.Write([]byte("|"))
		h.Write([]byte(t))
	}
	for _, s := range order {
		h.Write([]byte(">"))
		h.Write([]byte(s))
	}
	return hex.EncodeToString(h.Sum(nil))
}
