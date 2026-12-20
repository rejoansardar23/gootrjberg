// Package f20 implements the production Gootrjberg feature module.
package f20

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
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
	// TableName is the durable SQL table for billing entitlements.
	TableName = "gootrjberg_billing_entitlements_f20"
	// EventType is the CloudEvents v1.0 type emitted on mutations.
	EventType = "com.signet.r01.stripe_usage_metering_self_serve_billing.v1"
	// FeatureID identifies Feature 20.
	FeatureID = "R01-F20"
)

var validPlanQuotas = map[string]int64{
	"free":       1000,
	"pro":        100000,
	"enterprise": 10000000,
}

// Entitlement represents a tenant-scoped billing plan and windowed usage snapshot.
type Entitlement struct {
	ID              string    `json:"id"`
	TenantID        string    `json:"tenant_id"`
	ActorID         string    `json:"actor_id"`
	PlanTier        string    `json:"plan_tier"`
	BillingWindow   string    `json:"billing_window"`
	MonthlyQuota    int64     `json:"monthly_quota"`
	ConsumedUnits   int64     `json:"consumed_units"`
	TotalCostMicros int64     `json:"total_cost_micros"`
	RemainingUnits  int64     `json:"remaining_units"`
	QuotaExceeded   bool      `json:"quota_exceeded"`
	Status          string    `json:"status"`
	DegradedMode    bool      `json:"degraded_mode"`
	LatencyMS       float64   `json:"latency_ms"`
	Version         int64     `json:"version"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// CreateEntitlementRequest validates a billing entitlement creation payload.
type CreateEntitlementRequest struct {
	PlanTier      string `json:"plan_tier"`
	BillingWindow string `json:"billing_window"`
	MonthlyQuota  int64  `json:"monthly_quota,omitempty"`
	Status        string `json:"status,omitempty"`
}

// UpdateEntitlementRequest validates an entitlement update payload with optimistic locking.
type UpdateEntitlementRequest struct {
	ExpectedVersion int64  `json:"expected_version"`
	PlanTier        string `json:"plan_tier,omitempty"`
	BillingWindow   string `json:"billing_window,omitempty"`
	MonthlyQuota    int64  `json:"monthly_quota,omitempty"`
	Status          string `json:"status,omitempty"`
}

// Handler serves R01-F20 CRUD and immutable usage aggregation endpoints.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler constructs a production-wired R01-F20 handler.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

// VerifyStripeSignature verifies an HMAC-SHA256 webhook signature in constant time.
func VerifyStripeSignature(secret string, payload []byte, signatureHex string) bool {
	if secret == "" || len(signatureHex) == 0 {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	expected := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(expected), []byte(strings.ToLower(strings.TrimSpace(signatureHex))))
}

// ServeCreate creates a billing entitlement and appends an immutable usage ledger entry.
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

	var req CreateEntitlementRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	tier := strings.ToLower(strings.TrimSpace(req.PlanTier))
	defaultQuota, valid := validPlanQuotas[tier]
	if !valid {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PLAN_TIER", "plan_tier must be free, pro, or enterprise")
		return
	}
	window := strings.TrimSpace(req.BillingWindow)
	if window == "" || strings.Contains(window, "..") {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_BILLING_WINDOW", "billing_window is required and must not contain ..")
		return
	}
	quota := req.MonthlyQuota
	if quota <= 0 {
		quota = defaultQuota
	}
	status := strings.ToLower(strings.TrimSpace(req.Status))
	if status == "" {
		status = "active"
	}
	if status != "active" && status != "paused" && status != "canceled" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_STATUS", "status must be active, paused, or canceled")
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

	id := "f20-" + uuid.NewString()
	now := time.Now().UTC()
	units, costMicros := h.store.TotalUsage(r.Context(), p.TenantID, "")
	remaining := quota - units
	if remaining < 0 {
		remaining = 0
	}
	ent := Entitlement{
		ID:              id,
		TenantID:        p.TenantID,
		ActorID:         p.ActorID,
		PlanTier:        tier,
		BillingWindow:   window,
		MonthlyQuota:    quota,
		ConsumedUnits:   units,
		TotalCostMicros: costMicros,
		RemainingUnits:  remaining,
		QuotaExceeded:   units > quota,
		Status:          status,
		DegradedMode:    h.res.IsCircuitOpen(p.TenantID) || h.res.IsDegraded(p.TenantID),
		LatencyMS:       float64(time.Since(start).Microseconds()) / 1000.0,
		Version:         1,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, ent)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "PERSIST_FAILED", err.Error())
		return
	}
	ent.Version = row.Version
	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      1,
		CostMicros: 25,
		TraceID:    id,
		CreatedAt:  now,
	})
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), "/api/v2/gootrjberg/billing", EventType, id, p.TenantID, map[string]any{"id": ent.ID, "plan_tier": ent.PlanTier, "billing_window": ent.BillingWindow, "monthly_quota": ent.MonthlyQuota, "version": ent.Version}))
	respBytes, _ := json.Marshal(ent)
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
	prodruntime.WriteJSON(w, http.StatusCreated, ent)
}

// ServeList lists tenant-scoped entitlements with live immutable usage totals.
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
	units, costMicros := h.store.TotalUsage(r.Context(), p.TenantID, "")
	items := make([]Entitlement, 0, len(rows))
	for _, row := range rows {
		var ent Entitlement
		if json.Unmarshal(row.Payload, &ent) == nil {
			ent.Version = row.Version
			ent.ConsumedUnits = units
			ent.TotalCostMicros = costMicros
			rem := ent.MonthlyQuota - units
			if rem < 0 {
				rem = 0
			}
			ent.RemainingUnits = rem
			ent.QuotaExceeded = units > ent.MonthlyQuota
			items = append(items, ent)
		}
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"feature_id":        FeatureID,
		"tenant_id":         p.TenantID,
		"consumed_units":    units,
		"total_cost_micros": costMicros,
		"count":             len(items),
		"items":             items,
	})
}

// ServeGet returns a single tenant-scoped billing entitlement.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "entitlement not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var ent Entitlement
	_ = json.Unmarshal(row.Payload, &ent)
	units, costMicros := h.store.TotalUsage(r.Context(), p.TenantID, "")
	ent.Version = row.Version
	ent.ConsumedUnits = units
	ent.TotalCostMicros = costMicros
	rem := ent.MonthlyQuota - units
	if rem < 0 {
		rem = 0
	}
	ent.RemainingUnits = rem
	ent.QuotaExceeded = units > ent.MonthlyQuota
	prodruntime.WriteJSON(w, http.StatusOK, ent)
}

// ServeUpdate updates an entitlement with optimistic version locking.
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request, id string) {
	start := time.Now()
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	var req UpdateEntitlementRequest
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "entitlement not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var ent Entitlement
	_ = json.Unmarshal(existing.Payload, &ent)
	if req.PlanTier != "" {
		tier := strings.ToLower(strings.TrimSpace(req.PlanTier))
		defQ, valid := validPlanQuotas[tier]
		if !valid {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PLAN_TIER", "plan_tier must be free, pro, or enterprise")
			return
		}
		ent.PlanTier = tier
		if req.MonthlyQuota <= 0 {
			ent.MonthlyQuota = defQ
		}
	}
	if req.MonthlyQuota > 0 {
		ent.MonthlyQuota = req.MonthlyQuota
	}
	if req.BillingWindow != "" {
		if strings.Contains(req.BillingWindow, "..") {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_BILLING_WINDOW", "billing_window must not contain ..")
			return
		}
		ent.BillingWindow = strings.TrimSpace(req.BillingWindow)
	}
	if req.Status != "" {
		s := strings.ToLower(strings.TrimSpace(req.Status))
		if s != "active" && s != "paused" && s != "canceled" {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_STATUS", "status must be active, paused, or canceled")
			return
		}
		ent.Status = s
	}
	ent.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	ent.UpdatedAt = time.Now().UTC()
	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, ent)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "entitlement not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "UPDATE_FAILED", err.Error())
		return
	}
	ent.Version = updated.Version
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), "/api/v2/gootrjberg/billing", EventType, id, p.TenantID, map[string]any{"id": ent.ID, "plan_tier": ent.PlanTier, "billing_window": ent.BillingWindow, "monthly_quota": ent.MonthlyQuota, "version": ent.Version}))
	prodruntime.WriteJSON(w, http.StatusOK, ent)
}

// ServeDelete soft-deletes an entitlement without refunding consumed usage units.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "entitlement not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "DELETE_FAILED", err.Error())
		return
	}
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), "/api/v2/gootrjberg/billing", EventType, id, p.TenantID, map[string]any{"id": id, "deleted": true}))
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": id, "deleted": true})
}
