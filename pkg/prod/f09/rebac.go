// Package f09 implements the production Gootrjberg feature module.
package f09

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName is the normalized SQL table for R01-F09.
	TableName = "gootrjberg_reliability_incidents_f09"
	// EventType is the CloudEvents v1.0 type for R01-F09.
	EventType = "com.signet.r01.r22_authzed_rebac_tenant_isolation.v1"
	// FeatureID identifies Feature 09.
	FeatureID = "R01-F09"
)

// CreateTupleRequest validates a ReBAC tuple/incident evaluation request.
type CreateTupleRequest struct {
	Subject         string            `json:"subject"`
	Relation        string            `json:"relation"`
	ObjectRef       string            `json:"object_ref"`
	Action          string            `json:"action"`
	SimulateFailure bool              `json:"simulate_failure,omitempty"`
	Metadata        map[string]string `json:"metadata,omitempty"`
}

// UpdateTupleRequest validates an optimistic-locked ReBAC record update.
type UpdateTupleRequest struct {
	ExpectedVersion int64  `json:"expected_version"`
	Relation        string `json:"relation"`
	Decision        string `json:"decision"`
}

// ReBACRecord represents a persisted R01-F09 tenant-isolated authorization/reliability record.
type ReBACRecord struct {
	ID             string            `json:"id"`
	TenantID       string            `json:"tenant_id"`
	ActorID        string            `json:"actor_id"`
	Subject        string            `json:"subject"`
	Relation       string            `json:"relation"`
	ObjectRef      string            `json:"object_ref"`
	Action         string            `json:"action"`
	Decision       string            `json:"decision"`
	DegradedMode   bool              `json:"degraded_mode"`
	OutboxChecksum string            `json:"outbox_checksum"`
	LatencyMs      float64           `json:"latency_ms"`
	Version        int64             `json:"version"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
}

// Handler serves R01-F09 ReBAC & Tenant Isolation routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F09 to durable storage, centralized auth guard, resilience, and SSE broker.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

// ServeCreate evaluates a ReBAC relation check with per-tenant rate limiting, circuit breaking, and durable outbox replay.
func (h *Handler) ServeCreate(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if !h.res.AllowRate(p.TenantID) {
		prodruntime.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "tenant adaptive token bucket exhausted")
		return
	}

	var req CreateTupleRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	if strings.TrimSpace(req.Subject) == "" || strings.TrimSpace(req.Relation) == "" || strings.TrimSpace(req.ObjectRef) == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_FAILED", "subject, relation, and object_ref are required")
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
	decision := evaluateReBAC(req.Relation, req.Action)
	switch {
	case req.SimulateFailure:
		tripped := h.res.RecordFailure(p.TenantID)
		degraded = tripped || h.res.IsDegraded(p.TenantID)
		decision = "deny_fail_closed_degraded"
	case degraded:
		decision = "deny_fail_closed_degraded"
	default:
		h.res.RecordSuccess(p.TenantID)
	}

	id := "f09-" + uuid.NewString()
	now := time.Now().UTC()
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%s|%s", p.TenantID, id, req.Subject, req.Relation, req.ObjectRef)))
	rec := ReBACRecord{
		ID:             id,
		TenantID:       p.TenantID,
		ActorID:        p.ActorID,
		Subject:        strings.TrimSpace(req.Subject),
		Relation:       strings.TrimSpace(req.Relation),
		ObjectRef:      strings.TrimSpace(req.ObjectRef),
		Action:         strings.TrimSpace(req.Action),
		Decision:       decision,
		DegradedMode:   degraded,
		OutboxChecksum: hex.EncodeToString(sum[:]),
		LatencyMs:      float64(time.Since(start).Microseconds()) / 1000.0,
		Version:        1,
		Metadata:       req.Metadata,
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
		CostMicros: 100,
		TraceID:    id,
		CreatedAt:  now,
	})

	ev := prodruntime.NewCloudEvent("ev-"+uuid.NewString(), "/api/v2/gootrjberg/rebac", EventType, id, p.TenantID, map[string]any{
		"decision":      rec.Decision,
		"degraded_mode": rec.DegradedMode,
		"object_ref":    rec.ObjectRef,
	})
	h.events.Publish(p.TenantID, id, ev)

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

// ServeList lists all active ReBAC records strictly scoped to the authenticated tenant.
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
	items := make([]ReBACRecord, 0, len(rows))
	for _, row := range rows {
		var rec ReBACRecord
		if err := json.Unmarshal(row.Payload, &rec); err == nil {
			rec.Version = row.Version
			items = append(items, rec)
		}
	}
	units, cost := h.store.TotalUsage(r.Context(), p.TenantID, FeatureID)
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"tenant_id":      p.TenantID,
		"degraded_mode":  h.res.IsDegraded(p.TenantID),
		"usage_units":    units,
		"usage_cost_usd": float64(cost) / 1_000_000.0,
		"items":          items,
	})
}

// ServeGet retrieves a single tenant-scoped ReBAC record.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "rebac record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var rec ReBACRecord
	if err := json.Unmarshal(row.Payload, &rec); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "DECODE_FAILED", err.Error())
		return
	}
	rec.Version = row.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeUpdate updates a ReBAC record with optimistic version locking (409 on conflict).
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	var req UpdateTupleRequest
	if _, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	if req.ExpectedVersion <= 0 || strings.TrimSpace(req.Relation) == "" || strings.TrimSpace(req.Decision) == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_FAILED", "expected_version > 0, relation, and decision are required")
		return
	}
	existingRow, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "rebac record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var rec ReBACRecord
	if err := json.Unmarshal(existingRow.Payload, &rec); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "DECODE_FAILED", err.Error())
		return
	}
	rec.Relation = strings.TrimSpace(req.Relation)
	rec.Decision = strings.TrimSpace(req.Decision)
	rec.UpdatedAt = time.Now().UTC()

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
			return
		}
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "rebac record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "UPDATE_FAILED", err.Error())
		return
	}
	rec.Version = updated.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeDelete soft-deletes a ReBAC record without refunding immutable usage ledger entries.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "rebac record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "DELETE_FAILED", err.Error())
		return
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"deleted":                true,
		"id":                     id,
		"usage_ledger_preserved": true,
	})
}

// ServeEvents streams CloudEvents 1.0 SSE updates for a tenant-scoped ReBAC record.
func (h *Handler) ServeEvents(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if _, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "rebac record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	evs := h.events.List(p.TenantID, id, strings.TrimSpace(r.Header.Get("Last-Event-ID")))
	prodruntime.WriteSSE(w, evs)
}

func evaluateReBAC(relation, action string) string {
	rel := strings.ToLower(strings.TrimSpace(relation))
	act := strings.ToLower(strings.TrimSpace(action))
	switch rel {
	case "owner", "admin":
		return "allow"
	case "editor", "operator":
		if act == "delete_tenant" {
			return "deny"
		}
		return "allow"
	case "viewer":
		if act == "" || act == "read" || act == "list" {
			return "allow"
		}
		return "deny"
	default:
		return "deny"
	}
}
