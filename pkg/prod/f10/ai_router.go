// Package f10 implements the production Gootrjberg feature module.
package f10

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName is the normalized SQL table for R01-F10.
	TableName = "gootrjberg_ai_routing_traces_f10"
	// EventType is the CloudEvents v1.0 type for R01-F10.
	EventType = "com.signet.r01.r38_unified_ai_router_dlp_guardrails.v1"
	// FeatureID identifies Feature 10.
	FeatureID = "R01-F10"
)

var (
	emailPattern = regexp.MustCompile(`[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}`)
	ssnPattern   = regexp.MustCompile(`\b\d{3}-\d{2}-\d{4}\b`)
	keyPattern   = regexp.MustCompile(`\b(?:sk-[a-zA-Z0-9]{16,}|ghp_[a-zA-Z0-9]{20,})\b`)
)

// RoutePromptRequest validates an R38 Unified AI Router & DLP Guardrails request.
type RoutePromptRequest struct {
	Prompt         string  `json:"prompt"`
	MaxLatencyMs   float64 `json:"max_latency_ms,omitempty"`
	MaxCostMicros  int64   `json:"max_cost_micros,omitempty"`
	MinQualityTier string  `json:"min_quality_tier,omitempty"`
	EstimatedToken int64   `json:"estimated_tokens,omitempty"`
}

// UpdateTraceRequest updates an AI routing trace annotation with optimistic locking.
type UpdateTraceRequest struct {
	ExpectedVersion int64  `json:"expected_version"`
	ReviewStatus    string `json:"review_status"`
}

// RoutingTraceRecord is persisted in gootrjberg_ai_routing_traces_f10.
type RoutingTraceRecord struct {
	ID              string    `json:"id"`
	TenantID        string    `json:"tenant_id"`
	ActorID         string    `json:"actor_id"`
	ModelSelected   string    `json:"model_selected"`
	SanitizedPrompt string    `json:"sanitized_prompt"`
	DLPRedactions   int       `json:"dlp_redactions"`
	TokensUsed      int64     `json:"tokens_used"`
	CostMicros      int64     `json:"cost_micros"`
	RouterOverhead  float64   `json:"router_overhead_ms"`
	ReviewStatus    string    `json:"review_status"`
	Version         int64     `json:"version"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// Handler serves R01-F10 Unified AI Router & DLP Guardrails endpoints.
type Handler struct {
	store          *db.DurableStore
	guard          *auth.Guard
	res            *prodruntime.TenantResilience
	events         *prodruntime.EventRing
	maxTokenBudget int64
}

// NewHandler creates an R01-F10 handler backed by durable storage and an immutable token budget ledger.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{
		store:          store,
		guard:          guard,
		res:            res,
		events:         events,
		maxTokenBudget: 1_000_000,
	}
}

// ServeCreate executes DLP redaction, Pareto cost-latency-quality routing, immutable usage ledger append, and durable trace persistence.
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

	var req RoutePromptRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	if strings.TrimSpace(req.Prompt) == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_FAILED", "prompt is required")
		return
	}
	if req.EstimatedToken < 0 || req.MaxCostMicros < 0 || req.MaxLatencyMs < 0 {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_FAILED", "numeric bounds must be non-negative")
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

	tokens := req.EstimatedToken
	if tokens == 0 {
		tokens = int64(len(strings.Fields(req.Prompt))*2 + 16)
	}
	usedTokens, _ := h.store.TotalUsage(r.Context(), p.TenantID, FeatureID)
	if usedTokens+tokens > h.maxTokenBudget {
		prodruntime.WriteError(w, http.StatusTooManyRequests, "TOKEN_BUDGET_EXCEEDED", "tenant immutable token budget exhausted")
		return
	}

	sanitized, redactions := redactDLP(req.Prompt)
	model, costPer1K := selectParetoModel(req.MinQualityTier, req.MaxLatencyMs, req.MaxCostMicros)
	costMicros := (tokens * costPer1K) / 1000
	if costMicros < 1 {
		costMicros = 1
	}

	id := "f10-" + uuid.NewString()
	now := time.Now().UTC()
	rec := RoutingTraceRecord{
		ID:              id,
		TenantID:        p.TenantID,
		ActorID:         p.ActorID,
		ModelSelected:   model,
		SanitizedPrompt: sanitized,
		DLPRedactions:   redactions,
		TokensUsed:      tokens,
		CostMicros:      costMicros,
		RouterOverhead:  float64(time.Since(start).Microseconds()) / 1000.0,
		ReviewStatus:    "completed",
		Version:         1,
		CreatedAt:       now,
		UpdatedAt:       now,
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
		Units:      tokens,
		CostMicros: costMicros,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), "/api/v2/gootrjberg/ai-router", EventType, id, p.TenantID, map[string]any{
		"model_selected": rec.ModelSelected,
		"dlp_redactions": rec.DLPRedactions,
		"tokens_used":    rec.TokensUsed,
	}))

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

// ServeList lists active AI routing traces for the tenant along with immutable consumed token budget totals.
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
	items := make([]RoutingTraceRecord, 0, len(rows))
	for _, row := range rows {
		var rec RoutingTraceRecord
		if err := json.Unmarshal(row.Payload, &rec); err == nil {
			rec.Version = row.Version
			items = append(items, rec)
		}
	}
	usedTokens, costMicros := h.store.TotalUsage(r.Context(), p.TenantID, FeatureID)
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"tenant_id":          p.TenantID,
		"tokens_consumed":    usedTokens,
		"token_budget_limit": h.maxTokenBudget,
		"total_cost_micros":  costMicros,
		"items":              items,
	})
}

// ServeGet returns a single tenant-scoped AI routing trace.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "ai routing trace not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var rec RoutingTraceRecord
	if err := json.Unmarshal(row.Payload, &rec); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "DECODE_FAILED", err.Error())
		return
	}
	rec.Version = row.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeUpdate updates review_status with optimistic locking.
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	var req UpdateTraceRequest
	if _, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	if req.ExpectedVersion <= 0 || strings.TrimSpace(req.ReviewStatus) == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_FAILED", "expected_version > 0 and review_status are required")
		return
	}
	existingRow, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "ai routing trace not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var rec RoutingTraceRecord
	if err := json.Unmarshal(existingRow.Payload, &rec); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "DECODE_FAILED", err.Error())
		return
	}
	rec.ReviewStatus = strings.TrimSpace(req.ReviewStatus)
	rec.UpdatedAt = time.Now().UTC()
	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "UPDATE_FAILED", err.Error())
		return
	}
	rec.Version = updated.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeDelete soft-deletes a routing trace ONLY and NEVER refunds immutable consumed token budgets.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "ai routing trace not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "DELETE_FAILED", err.Error())
		return
	}
	usedTokens, _ := h.store.TotalUsage(r.Context(), p.TenantID, FeatureID)
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"deleted":                true,
		"id":                     id,
		"tokens_consumed_locked": usedTokens,
	})
}

func redactDLP(input string) (string, int) {
	count := 0
	out := emailPattern.ReplaceAllStringFunc(input, func(string) string {
		count++
		return "[REDACTED_EMAIL]"
	})
	out = ssnPattern.ReplaceAllStringFunc(out, func(string) string {
		count++
		return "[REDACTED_SSN]"
	})
	out = keyPattern.ReplaceAllStringFunc(out, func(string) string {
		count++
		return "[REDACTED_SECRET]"
	})
	return out, count
}

func selectParetoModel(minQuality string, maxLatencyMs float64, maxCostMicros int64) (string, int64) {
	tier := strings.ToLower(strings.TrimSpace(minQuality))
	if tier == "high" && (maxLatencyMs == 0 || maxLatencyMs >= 400) && (maxCostMicros == 0 || maxCostMicros >= 3000) {
		return "r38-pareto-quality-pro", 3000
	}
	if maxLatencyMs > 0 && maxLatencyMs < 150 {
		return "r38-pareto-edge-flash", 400
	}
	return "r38-pareto-balanced-v1", 1200
}
