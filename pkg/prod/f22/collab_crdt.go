// Package f22 implements the production Gootrjberg feature module.
package f22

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
	// TableName is the durable SQL table for CRDT snapshots.
	TableName = "gootrjberg_collab_crdt_snapshots_f22"
	// EventType is the CloudEvents v1.0 type emitted on CRDT updates.
	EventType = "com.signet.r01.r11_crdt_multiplayer_co_editing_presence.v1"
	// FeatureID identifies Feature 22.
	FeatureID = "R01-F22"
)

// CRDTSnapshot represents a merged, tenant-scoped Lamport state-vector snapshot.
type CRDTSnapshot struct {
	ID             string           `json:"id"`
	TenantID       string           `json:"tenant_id"`
	ActorID        string           `json:"actor_id"`
	DocKey         string           `json:"doc_key"`
	StateVector    map[string]int64 `json:"state_vector"`
	SnapshotSHA256 string           `json:"snapshot_sha256"`
	ActiveEditors  int              `json:"active_editors"`
	DegradedMode   bool             `json:"degraded_mode"`
	LatencyMS      float64          `json:"latency_ms"`
	Version        int64            `json:"version"`
	CreatedAt      time.Time        `json:"created_at"`
	UpdatedAt      time.Time        `json:"updated_at"`
}

// CreateSnapshotRequest validates a CRDT snapshot creation request.
type CreateSnapshotRequest struct {
	DocKey        string           `json:"doc_key"`
	StateVector   map[string]int64 `json:"state_vector"`
	ActiveEditors int              `json:"active_editors,omitempty"`
}

// UpdateSnapshotRequest validates a CRDT delta merge request with optimistic locking.
type UpdateSnapshotRequest struct {
	ExpectedVersion int64            `json:"expected_version"`
	DeltaVector     map[string]int64 `json:"delta_vector"`
	ActiveEditors   int              `json:"active_editors,omitempty"`
}

// Handler serves R01-F22 CRDT snapshot CRUD and SSE presence streaming.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler constructs a production-wired R01-F22 handler.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

// MergeStateVectors merges two Lamport state vectors by taking the element-wise maximum.
func MergeStateVectors(base, delta map[string]int64) map[string]int64 {
	out := make(map[string]int64, len(base)+len(delta))
	for k, v := range base {
		if v >= 0 {
			out[k] = v
		}
	}
	for k, v := range delta {
		key := strings.TrimSpace(k)
		if key == "" || v < 0 {
			continue
		}
		if cur, exists := out[key]; !exists || v > cur {
			out[key] = v
		}
	}
	return out
}

// DigestStateVector computes a deterministic SHA-256 digest of a doc key and sorted state vector.
func DigestStateVector(docKey string, sv map[string]int64) string {
	keys := make([]string, 0, len(sv))
	for k := range sv {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	h.Write([]byte(docKey))
	h.Write([]byte{0})
	for _, k := range keys {
		fmt.Fprintf(h, "%s=%d;", k, sv[k])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ServeCreate creates a tenant-scoped CRDT snapshot and publishes a CloudEvent.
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

	var req CreateSnapshotRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	docKey := strings.TrimSpace(req.DocKey)
	if docKey == "" || strings.Contains(docKey, "..") {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_DOC_KEY", "doc_key is required and must not contain ..")
		return
	}
	if len(req.StateVector) == 0 {
		prodruntime.WriteError(w, http.StatusBadRequest, "EMPTY_STATE_VECTOR", "state_vector must contain at least one clock")
		return
	}
	for actor, clock := range req.StateVector {
		if strings.TrimSpace(actor) == "" || clock < 0 {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_CLOCK", "state_vector clocks must have non-empty actor and value >= 0")
			return
		}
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

	merged := MergeStateVectors(nil, req.StateVector)
	editors := req.ActiveEditors
	if editors <= 0 {
		editors = len(merged)
	}
	id := "f22-" + uuid.NewString()
	now := time.Now().UTC()
	snap := CRDTSnapshot{
		ID:             id,
		TenantID:       p.TenantID,
		ActorID:        p.ActorID,
		DocKey:         docKey,
		StateVector:    merged,
		SnapshotSHA256: DigestStateVector(docKey, merged),
		ActiveEditors:  editors,
		DegradedMode:   h.res.IsCircuitOpen(p.TenantID) || h.res.IsDegraded(p.TenantID),
		LatencyMS:      float64(time.Since(start).Microseconds()) / 1000.0,
		Version:        1,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, snap)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "PERSIST_FAILED", err.Error())
		return
	}
	snap.Version = row.Version
	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      1,
		CostMicros: 15,
		TraceID:    id,
		CreatedAt:  now,
	})
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), "/api/v2/gootrjberg/collab-crdt", EventType, id, p.TenantID, map[string]any{"id": snap.ID, "doc_key": snap.DocKey, "snapshot_sha256": snap.SnapshotSHA256, "active_editors": snap.ActiveEditors, "version": snap.Version}))
	respBytes, _ := json.Marshal(snap)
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
	prodruntime.WriteJSON(w, http.StatusCreated, snap)
}

// ServeList lists tenant-scoped CRDT snapshots.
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
	items := make([]CRDTSnapshot, 0, len(rows))
	for _, row := range rows {
		var s CRDTSnapshot
		if json.Unmarshal(row.Payload, &s) == nil {
			s.Version = row.Version
			items = append(items, s)
		}
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"feature_id": FeatureID,
		"tenant_id":  p.TenantID,
		"count":      len(items),
		"items":      items,
	})
}

// ServeGet returns a single tenant-scoped CRDT snapshot.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "snapshot not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var s CRDTSnapshot
	_ = json.Unmarshal(row.Payload, &s)
	s.Version = row.Version
	prodruntime.WriteJSON(w, http.StatusOK, s)
}

// ServeUpdate merges a delta state vector into an existing snapshot with optimistic locking.
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request, id string) {
	start := time.Now()
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	var req UpdateSnapshotRequest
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "snapshot not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var snap CRDTSnapshot
	_ = json.Unmarshal(existing.Payload, &snap)
	snap.StateVector = MergeStateVectors(snap.StateVector, req.DeltaVector)
	snap.SnapshotSHA256 = DigestStateVector(snap.DocKey, snap.StateVector)
	if req.ActiveEditors > 0 {
		snap.ActiveEditors = req.ActiveEditors
	} else {
		snap.ActiveEditors = len(snap.StateVector)
	}
	snap.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	snap.UpdatedAt = time.Now().UTC()
	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, snap)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "snapshot not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "UPDATE_FAILED", err.Error())
		return
	}
	snap.Version = updated.Version
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), "/api/v2/gootrjberg/collab-crdt", EventType, id, p.TenantID, map[string]any{"id": snap.ID, "doc_key": snap.DocKey, "snapshot_sha256": snap.SnapshotSHA256, "active_editors": snap.ActiveEditors, "version": snap.Version}))
	prodruntime.WriteJSON(w, http.StatusOK, snap)
}

// ServeDelete soft-deletes a CRDT snapshot without refunding usage.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "snapshot not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "DELETE_FAILED", err.Error())
		return
	}
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), "/api/v2/gootrjberg/collab-crdt", EventType, id, p.TenantID, map[string]any{"id": id, "deleted": true}))
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": id, "deleted": true})
}

// ServeEvents streams CloudEvents v1.0 CRDT deltas for a tenant-scoped snapshot over SSE.
func (h *Handler) ServeEvents(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if _, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "snapshot not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	evs := h.events.List(p.TenantID, id, strings.TrimSpace(r.Header.Get("Last-Event-ID")))
	prodruntime.WriteSSE(w, evs)
}
