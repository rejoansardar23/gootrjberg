// Package f34 implements the production Gootrjberg feature module.
package f34

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName implements the TableName contract for this production package.
	TableName = "gootrjberg_mobile_sync_cursors_f34"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.offline_first_responsive_pwa_push_alerts.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/pwa-sync"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F34"

	// StatusSynced implements the StatusSynced contract for this production package.
	StatusSynced = "synced"
	// StatusDegradedSyncPaused implements the StatusDegradedSyncPaused contract for this production package.
	StatusDegradedSyncPaused = "degraded_sync_paused"
	// DefaultPushChannel implements the DefaultPushChannel contract for this production package.
	DefaultPushChannel = "webpush"
)

var allowedMutationActions = map[string]bool{
	"create": true,
	"update": true,
	"delete": true,
}

var allowedPushChannels = map[string]bool{
	"webpush": true,
	"fcm":     true,
	"apns":    true,
	"none":    true,
}

// MutationOp represents a single offline-queued client mutation operation.
type MutationOp struct {
	OpID     string `json:"op_id"`
	EntityID string `json:"entity_id"`
	Action   string `json:"action"`
}

// CreateRequest defines the strict schema for creating a PWA sync cursor batch.
type CreateRequest struct {
	DeviceID    string       `json:"device_id"`
	SyncCursor  int64        `json:"sync_cursor"`
	Mutations   []MutationOp `json:"mutations"`
	PushChannel string       `json:"push_channel,omitempty"`
}

// UpdateRequest defines the strict optimistic-locking update schema for a PWA sync cursor.
type UpdateRequest struct {
	ExpectedVersion int64        `json:"expected_version"`
	SyncCursor      *int64       `json:"sync_cursor,omitempty"`
	Mutations       []MutationOp `json:"mutations,omitempty"`
	PushChannel     string       `json:"push_channel,omitempty"`
}

// Record represents a durable mobile PWA sync cursor record.
type Record struct {
	ID             string       `json:"id"`
	TenantID       string       `json:"tenant_id"`
	ActorID        string       `json:"actor_id"`
	Version        int64        `json:"version"`
	DeviceID       string       `json:"device_id"`
	SyncCursor     int64        `json:"sync_cursor"`
	NextCursor     int64        `json:"next_cursor"`
	Mutations      []MutationOp `json:"mutations"`
	AppliedOps     []string     `json:"applied_ops"`
	DuplicateOps   []string     `json:"duplicate_ops,omitempty"`
	PushChannel    string       `json:"push_channel"`
	CursorChecksum string       `json:"cursor_checksum"`
	Status         string       `json:"status"`
	DegradedMode   bool         `json:"degraded_mode"`
	LatencyMS      float64      `json:"latency_ms"`
	CreatedAt      time.Time    `json:"created_at"`
	UpdatedAt      time.Time    `json:"updated_at"`
}

// Handler serves R01-F34 Offline-First Responsive PWA & Push Alerts endpoints.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F34 with durable persistence, centralized auth, resilience, and event streaming.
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

	deviceID := strings.TrimSpace(req.DeviceID)
	pushChannel := normalizePushChannel(req.PushChannel)
	if err := validateCreateInputs(deviceID, req.SyncCursor, req.Mutations, pushChannel); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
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

	applied, duplicateIDs := deduplicateMutations(nil, req.Mutations)
	appliedIDs := extractOpIDs(applied)
	nextCursor := req.SyncCursor + int64(len(applied))
	checksum := computeCursorChecksum(p.TenantID, deviceID, req.SyncCursor, nextCursor, pushChannel, applied)
	degraded := h.res.IsDegraded(p.TenantID) || h.res.IsCircuitOpen(p.TenantID)
	status := StatusSynced
	if degraded {
		status = StatusDegradedSyncPaused
	}

	now := time.Now().UTC()
	id := "f34-" + uuid.NewString()
	rec := Record{
		ID:             id,
		TenantID:       p.TenantID,
		ActorID:        p.ActorID,
		Version:        1,
		DeviceID:       deviceID,
		SyncCursor:     req.SyncCursor,
		NextCursor:     nextCursor,
		Mutations:      applied,
		AppliedOps:     appliedIDs,
		DuplicateOps:   duplicateIDs,
		PushChannel:    pushChannel,
		CursorChecksum: checksum,
		Status:         status,
		DegradedMode:   degraded,
		LatencyMS:      float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:      now,
		UpdatedAt:      now,
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, rec.ID, rec)
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "ALREADY_EXISTS", err.Error())
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = row.Version

	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      int64(len(applied)),
		CostMicros: int64(len(applied)) * 1000,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"device_id":       rec.DeviceID,
		"sync_cursor":     rec.SyncCursor,
		"next_cursor":     rec.NextCursor,
		"push_channel":    rec.PushChannel,
		"cursor_checksum": rec.CursorChecksum,
		"status":          rec.Status,
		"degraded_mode":   rec.DegradedMode,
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "pwa sync cursor not found")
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "pwa sync cursor not found")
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

	if req.SyncCursor != nil {
		if *req.SyncCursor < 0 {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "sync_cursor must be >= 0")
			return
		}
		rec.SyncCursor = *req.SyncCursor
	}
	if strings.TrimSpace(req.PushChannel) != "" {
		channel := strings.ToLower(strings.TrimSpace(req.PushChannel))
		if !allowedPushChannels[channel] {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "push_channel must be webpush, fcm, apns, or none")
			return
		}
		rec.PushChannel = channel
	}

	applied := rec.Mutations
	duplicateIDs := rec.DuplicateOps
	if len(req.Mutations) > 0 {
		if err := validateMutations(req.Mutations); err != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
			return
		}
		applied, duplicateIDs = deduplicateMutations(rec.Mutations, req.Mutations)
	}

	degraded := h.res.IsDegraded(p.TenantID) || h.res.IsCircuitOpen(p.TenantID)
	status := StatusSynced
	if degraded {
		status = StatusDegradedSyncPaused
	}

	rec.Mutations = applied
	rec.AppliedOps = extractOpIDs(applied)
	rec.DuplicateOps = duplicateIDs
	rec.NextCursor = rec.SyncCursor + int64(len(applied))
	rec.CursorChecksum = computeCursorChecksum(p.TenantID, rec.DeviceID, rec.SyncCursor, rec.NextCursor, rec.PushChannel, applied)
	rec.Status = status
	rec.DegradedMode = degraded
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", "optimistic lock conflict")
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "pwa sync cursor not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updated.Version

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"device_id":       rec.DeviceID,
		"sync_cursor":     rec.SyncCursor,
		"next_cursor":     rec.NextCursor,
		"push_channel":    rec.PushChannel,
		"cursor_checksum": rec.CursorChecksum,
		"status":          rec.Status,
		"degraded_mode":   rec.DegradedMode,
		"version":         rec.Version,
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "pwa sync cursor not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{"id": id, "deleted": true}))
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "pwa sync cursor not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	evs := h.events.List(p.TenantID, id, strings.TrimSpace(r.Header.Get("Last-Event-ID")))
	prodruntime.WriteSSE(w, evs)
}

func normalizePushChannel(raw string) string {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return DefaultPushChannel
	}
	return trimmed
}

func validateCreateInputs(deviceID string, syncCursor int64, mutations []MutationOp, pushChannel string) error {
	if deviceID == "" {
		return errors.New("device_id is required")
	}
	if syncCursor < 0 {
		return errors.New("sync_cursor must be >= 0")
	}
	if !allowedPushChannels[pushChannel] {
		return errors.New("push_channel must be webpush, fcm, apns, or none")
	}
	if len(mutations) == 0 {
		return errors.New("mutations must contain at least one operation")
	}
	return validateMutations(mutations)
}

func validateMutations(mutations []MutationOp) error {
	for i, op := range mutations {
		if strings.TrimSpace(op.OpID) == "" {
			return fmt.Errorf("mutations[%d].op_id is required", i)
		}
		if strings.TrimSpace(op.EntityID) == "" {
			return fmt.Errorf("mutations[%d].entity_id is required", i)
		}
		action := strings.ToLower(strings.TrimSpace(op.Action))
		if !allowedMutationActions[action] {
			return fmt.Errorf("mutations[%d].action must be create, update, or delete", i)
		}
	}
	return nil
}

func deduplicateMutations(existing, incoming []MutationOp) ([]MutationOp, []string) {
	seen := make(map[string]bool, len(existing)+len(incoming))
	applied := make([]MutationOp, 0, len(existing)+len(incoming))
	var duplicates []string

	for _, op := range existing {
		opID := strings.TrimSpace(op.OpID)
		if opID == "" || seen[opID] {
			continue
		}
		seen[opID] = true
		applied = append(applied, MutationOp{
			OpID:     opID,
			EntityID: strings.TrimSpace(op.EntityID),
			Action:   strings.ToLower(strings.TrimSpace(op.Action)),
		})
	}
	for _, op := range incoming {
		opID := strings.TrimSpace(op.OpID)
		if seen[opID] {
			duplicates = append(duplicates, opID)
			continue
		}
		seen[opID] = true
		applied = append(applied, MutationOp{
			OpID:     opID,
			EntityID: strings.TrimSpace(op.EntityID),
			Action:   strings.ToLower(strings.TrimSpace(op.Action)),
		})
	}
	return applied, duplicates
}

func extractOpIDs(ops []MutationOp) []string {
	ids := make([]string, 0, len(ops))
	for _, op := range ops {
		ids = append(ids, op.OpID)
	}
	return ids
}

func computeCursorChecksum(tenantID, deviceID string, syncCursor, nextCursor int64, pushChannel string, applied []MutationOp) string {
	h := sha256.New()
	h.Write([]byte(tenantID))
	h.Write([]byte("|"))
	h.Write([]byte(deviceID))
	h.Write([]byte("|"))
	h.Write([]byte(strconv.FormatInt(syncCursor, 10)))
	h.Write([]byte("|"))
	h.Write([]byte(strconv.FormatInt(nextCursor, 10)))
	h.Write([]byte("|"))
	h.Write([]byte(pushChannel))
	for _, op := range applied {
		h.Write([]byte("|"))
		h.Write([]byte(op.OpID))
		h.Write([]byte(":"))
		h.Write([]byte(op.EntityID))
		h.Write([]byte(":"))
		h.Write([]byte(op.Action))
	}
	return hex.EncodeToString(h.Sum(nil))
}
