// Package f16 implements the production Gootrjberg feature module.
package f16

import (
	"context"
	"crypto/rand"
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
	// TableName is the durable table for R01-F16 API key grants.
	TableName = "gootrjberg_api_key_grants_f16"
	// EventType is the CloudEvents v1.0 type emitted for R01-F16 mutations.
	EventType = "com.signet.r01.frozen_v1_0_openapi_grpc_typed_client_sdks.v1"
	// FeatureID identifies Feature 16 in usage ledgers and event streams.
	FeatureID = "R01-F16"

	eventSource       = "/pkg/prod/f16"
	keyPrefix         = "gtb_"
	rawKeyRandomBytes = 32
	maxBodyBytes      = 1 << 20
	maxNameLength     = 128

	costCreateMicros int64 = 1000
	costUpdateMicros int64 = 250
	costDeleteMicros int64 = 100
)

var (
	readRoles  = []string{"admin", "writer", "operator", "sdk_admin", "reader", "viewer"}
	writeRoles = []string{"admin", "writer", "operator", "sdk_admin"}

	validSDKTargets = map[string]struct{}{
		"go":         {},
		"typescript": {},
		"python":     {},
		"rust":       {},
		"grpc":       {},
	}

	validStatuses = map[string]struct{}{
		"active":  {},
		"revoked": {},
	}
)

// SDKKeyGrant is the durable, secret-free representation stored in gootrjberg_api_key_grants_f16.
// It persists only the SHA-256 lookup_hash and never stores plaintext key material.
type SDKKeyGrant struct {
	ID         string            `json:"id"`
	TenantID   string            `json:"tenant_id"`
	ActorID    string            `json:"actor_id"`
	Name       string            `json:"name"`
	SDKTarget  string            `json:"sdk_target"`
	LookupHash string            `json:"lookup_hash"`
	Roles      []string          `json:"roles"`
	Scopes     []string          `json:"scopes,omitempty"`
	Status     string            `json:"status"`
	Metadata   map[string]string `json:"metadata,omitempty"`
	ExpiresAt  *time.Time        `json:"expires_at,omitempty"`
	RevokedAt  *time.Time        `json:"revoked_at,omitempty"`
	Version    int64             `json:"version"`
	CreatedAt  time.Time         `json:"created_at"`
	UpdatedAt  time.Time         `json:"updated_at"`
}

// CreateGrantRequest defines the strict JSON input for issuing a new SDK API key grant.
type CreateGrantRequest struct {
	Name      string            `json:"name"`
	SDKTarget string            `json:"sdk_target"`
	ActorID   string            `json:"actor_id,omitempty"`
	Roles     []string          `json:"roles,omitempty"`
	Scopes    []string          `json:"scopes,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
	ExpiresAt *time.Time        `json:"expires_at,omitempty"`
}

// CreateGrantResponse is returned strictly on HTTP 201 Created and exposes issued_key_once once.
type CreateGrantResponse struct {
	SDKKeyGrant
	IssuedKeyOnce string `json:"issued_key_once"`
}

// UpdateGrantRequest defines the strict JSON input for optimistic-locked grant updates.
type UpdateGrantRequest struct {
	Version   int64             `json:"version"`
	Name      *string           `json:"name,omitempty"`
	SDKTarget *string           `json:"sdk_target,omitempty"`
	Roles     []string          `json:"roles,omitempty"`
	Scopes    []string          `json:"scopes,omitempty"`
	Status    *string           `json:"status,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
	ExpiresAt *time.Time        `json:"expires_at,omitempty"`
}

// ListGrantsResponse wraps tenant-scoped SDK API key grants without any secret material.
type ListGrantsResponse struct {
	FeatureID  string        `json:"feature_id"`
	Table      string        `json:"table"`
	Items      []SDKKeyGrant `json:"items"`
	Count      int           `json:"count"`
	TotalUnits int64         `json:"total_usage_units"`
}

// DeleteGrantResponse confirms soft-deletion and key revocation.
type DeleteGrantResponse struct {
	ID        string    `json:"id"`
	FeatureID string    `json:"feature_id"`
	Status    string    `json:"status"`
	DeletedAt time.Time `json:"deleted_at"`
}

// Handler serves CRUD endpoints for R01-F16 SDK API key grants.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler constructs a production R01-F16 Handler wired to durable storage, auth, resilience, and events.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{
		store:  store,
		guard:  guard,
		res:    res,
		events: events,
	}
}

// ServeCreate issues a new CSPRNG SDK API key, persists its SHA-256 hash into prod_api_keys and
// gootrjberg_api_key_grants_f16, and returns issued_key_once strictly in the 201 Created response.
func (h *Handler) ServeCreate(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.authenticateAndCheckResilience(w, r, writeRoles...)
	if !ok {
		return
	}

	var req CreateGrantRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, maxBodyBytes, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > maxNameLength {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_NAME", "name is required and must be at most 128 characters")
		return
	}

	sdkTarget, err := validateSDKTarget(req.SDKTarget)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_SDK_TARGET", err.Error())
		return
	}

	roles, err := resolveRoles(req.Roles, principal.Roles)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_ROLES", err.Error())
		return
	}

	now := time.Now().UTC()
	if req.ExpiresAt != nil && !req.ExpiresAt.After(now) {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_EXPIRES_AT", "expires_at must be in the future")
		return
	}

	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	reqHash := prodruntime.ComputeRequestHash(rawBody)
	idemScope := TableName + ":create"
	if replayed, handled := h.checkIdempotency(w, r, principal.TenantID, idemScope, idemKey, reqHash); handled || replayed {
		return
	}

	rawKey, err := generateRawAPIKey()
	if err != nil {
		h.recordFailure(principal.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "KEY_GENERATION_FAILED", "failed to generate api key")
		return
	}
	lookupHash := db.HashAPIKey(rawKey)

	actorID := strings.TrimSpace(req.ActorID)
	if actorID == "" {
		actorID = principal.ActorID
	}

	grantID := "sdkk_" + uuid.NewString()
	apiKeyRec := db.APIKeyRecord{
		ID:         grantID,
		TenantID:   principal.TenantID,
		ActorID:    actorID,
		LookupHash: lookupHash,
		Roles:      roles,
		ExpiresAt:  copyTimePtr(req.ExpiresAt),
		CreatedAt:  now,
	}
	if err := h.store.UpsertAPIKey(r.Context(), apiKeyRec); err != nil {
		h.recordFailure(principal.TenantID)
		h.writeStoreError(w, err)
		return
	}

	grant := SDKKeyGrant{
		ID:         grantID,
		TenantID:   principal.TenantID,
		ActorID:    actorID,
		Name:       name,
		SDKTarget:  sdkTarget,
		LookupHash: lookupHash,
		Roles:      roles,
		Scopes:     sanitizeStringSlice(req.Scopes),
		Status:     "active",
		Metadata:   copyStringMap(req.Metadata),
		ExpiresAt:  copyTimePtr(req.ExpiresAt),
		Version:    1,
		CreatedAt:  now,
		UpdatedAt:  now,
	}

	row, err := h.store.CreateRow(r.Context(), TableName, principal.TenantID, grantID, grant)
	if err != nil {
		h.recordFailure(principal.TenantID)
		h.writeStoreError(w, err)
		return
	}
	grant.Version = row.Version
	grant.CreatedAt = row.CreatedAt
	grant.UpdatedAt = row.UpdatedAt

	traceID := resolveTraceID(r)
	if err := h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    uuid.NewString(),
		TenantID:   principal.TenantID,
		FeatureID:  FeatureID,
		ActorID:    principal.ActorID,
		Units:      1,
		CostMicros: costCreateMicros,
		TraceID:    traceID,
		CreatedAt:  now,
	}); err != nil {
		h.recordFailure(principal.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "USAGE_LEDGER_FAILED", "failed to record usage ledger entry")
		return
	}

	// Store only the secret-free grant in idempotency records so raw keys are never persisted.
	if err := h.saveIdempotency(r.Context(), principal.TenantID, idemScope, idemKey, reqHash, http.StatusCreated, grant); err != nil {
		h.recordFailure(principal.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "IDEMPOTENCY_SAVE_FAILED", "failed to persist idempotency state")
		return
	}

	h.publishEvent(principal.TenantID, grant.ID, map[string]any{
		"feature_id":  FeatureID,
		"action":      "created",
		"grant_id":    grant.ID,
		"sdk_target":  grant.SDKTarget,
		"actor_id":    grant.ActorID,
		"lookup_hash": grant.LookupHash,
		"version":     grant.Version,
		"trace_id":    traceID,
	})
	h.recordSuccess(principal.TenantID)

	prodruntime.WriteJSON(w, http.StatusCreated, CreateGrantResponse{
		SDKKeyGrant:   grant,
		IssuedKeyOnce: rawKey,
	})
}

// ServeList returns all non-deleted SDK API key grants for the authenticated tenant without raw keys.
func (h *Handler) ServeList(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.authenticateAndCheckResilience(w, r, readRoles...)
	if !ok {
		return
	}

	var filterTarget string
	if rawTarget := strings.TrimSpace(r.URL.Query().Get("sdk_target")); rawTarget != "" {
		validated, err := validateSDKTarget(rawTarget)
		if err != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_SDK_TARGET", err.Error())
			return
		}
		filterTarget = validated
	}

	var filterStatus string
	if rawStatus := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("status"))); rawStatus != "" {
		if _, exists := validStatuses[rawStatus]; !exists {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_STATUS", "status must be active or revoked")
			return
		}
		filterStatus = rawStatus
	}

	rows, err := h.store.ListRows(r.Context(), TableName, principal.TenantID)
	if err != nil {
		h.recordFailure(principal.TenantID)
		h.writeStoreError(w, err)
		return
	}

	items := make([]SDKKeyGrant, 0, len(rows))
	for _, row := range rows {
		grant, err := decodeGrantRow(row)
		if err != nil {
			h.recordFailure(principal.TenantID)
			prodruntime.WriteError(w, http.StatusInternalServerError, "DECODE_FAILED", "failed to decode persisted grant")
			return
		}
		if filterTarget != "" && grant.SDKTarget != filterTarget {
			continue
		}
		if filterStatus != "" && grant.Status != filterStatus {
			continue
		}
		items = append(items, grant)
	}

	totalUnits, _ := h.store.TotalUsage(r.Context(), principal.TenantID, FeatureID)
	h.recordSuccess(principal.TenantID)

	prodruntime.WriteJSON(w, http.StatusOK, ListGrantsResponse{
		FeatureID:  FeatureID,
		Table:      TableName,
		Items:      items,
		Count:      len(items),
		TotalUnits: totalUnits,
	})
}

// ServeGet returns a single non-deleted SDK API key grant for the authenticated tenant without raw keys.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.authenticateAndCheckResilience(w, r, readRoles...)
	if !ok {
		return
	}

	id := extractID(r)
	if id == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "MISSING_ID", "grant id is required")
		return
	}

	row, err := h.store.GetRow(r.Context(), TableName, principal.TenantID, id)
	if err != nil {
		if !errors.Is(err, db.ErrNotFound) {
			h.recordFailure(principal.TenantID)
		}
		h.writeStoreError(w, err)
		return
	}

	grant, err := decodeGrantRow(row)
	if err != nil {
		h.recordFailure(principal.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "DECODE_FAILED", "failed to decode persisted grant")
		return
	}

	h.recordSuccess(principal.TenantID)
	prodruntime.WriteJSON(w, http.StatusOK, grant)
}

// ServeUpdate updates an existing SDK API key grant using strict optimistic locking (409 on version conflict).
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.authenticateAndCheckResilience(w, r, writeRoles...)
	if !ok {
		return
	}

	id := extractID(r)
	if id == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "MISSING_ID", "grant id is required")
		return
	}

	var req UpdateGrantRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, maxBodyBytes, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	expectedVersion := req.Version
	if expectedVersion <= 0 {
		if parsed, ok := parseIfMatchVersion(r.Header.Get("If-Match")); ok {
			expectedVersion = parsed
		}
	}
	if expectedVersion <= 0 {
		prodruntime.WriteError(w, http.StatusBadRequest, "VERSION_REQUIRED", "positive version or If-Match header is required for optimistic locking")
		return
	}

	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	reqHash := prodruntime.ComputeRequestHash(rawBody)
	idemScope := TableName + ":update:" + id
	if replayed, handled := h.checkIdempotency(w, r, principal.TenantID, idemScope, idemKey, reqHash); handled || replayed {
		return
	}

	existingRow, err := h.store.GetRow(r.Context(), TableName, principal.TenantID, id)
	if err != nil {
		if !errors.Is(err, db.ErrNotFound) {
			h.recordFailure(principal.TenantID)
		}
		h.writeStoreError(w, err)
		return
	}

	grant, err := decodeGrantRow(existingRow)
	if err != nil {
		h.recordFailure(principal.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "DECODE_FAILED", "failed to decode persisted grant")
		return
	}

	now := time.Now().UTC()
	if req.Name != nil {
		trimmed := strings.TrimSpace(*req.Name)
		if trimmed == "" || len(trimmed) > maxNameLength {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_NAME", "name must be non-empty and at most 128 characters")
			return
		}
		grant.Name = trimmed
	}

	if req.SDKTarget != nil {
		validated, err := validateSDKTarget(*req.SDKTarget)
		if err != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_SDK_TARGET", err.Error())
			return
		}
		grant.SDKTarget = validated
	}

	if req.Roles != nil {
		roles, err := resolveRoles(req.Roles, nil)
		if err != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_ROLES", err.Error())
			return
		}
		grant.Roles = roles
	}

	if req.Scopes != nil {
		grant.Scopes = sanitizeStringSlice(req.Scopes)
	}

	if req.Metadata != nil {
		grant.Metadata = copyStringMap(req.Metadata)
	}

	if req.ExpiresAt != nil {
		if !req.ExpiresAt.After(now) {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_EXPIRES_AT", "expires_at must be in the future")
			return
		}
		grant.ExpiresAt = copyTimePtr(req.ExpiresAt)
	}

	if req.Status != nil {
		status := strings.ToLower(strings.TrimSpace(*req.Status))
		if _, exists := validStatuses[status]; !exists {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_STATUS", "status must be active or revoked")
			return
		}
		grant.Status = status
		if status == "revoked" {
			if grant.RevokedAt == nil {
				ts := now
				grant.RevokedAt = &ts
			}
		} else {
			grant.RevokedAt = nil
		}
	}

	updatedRow, err := h.store.UpdateRow(r.Context(), TableName, principal.TenantID, id, expectedVersion, grant)
	if err != nil {
		if !errors.Is(err, db.ErrConflict) && !errors.Is(err, db.ErrNotFound) {
			h.recordFailure(principal.TenantID)
		}
		h.writeStoreError(w, err)
		return
	}
	grant.Version = updatedRow.Version
	grant.UpdatedAt = updatedRow.UpdatedAt

	if err := h.syncAPIKey(r.Context(), grant); err != nil {
		h.recordFailure(principal.TenantID)
		h.writeStoreError(w, err)
		return
	}

	traceID := resolveTraceID(r)
	if err := h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    uuid.NewString(),
		TenantID:   principal.TenantID,
		FeatureID:  FeatureID,
		ActorID:    principal.ActorID,
		Units:      1,
		CostMicros: costUpdateMicros,
		TraceID:    traceID,
		CreatedAt:  now,
	}); err != nil {
		h.recordFailure(principal.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "USAGE_LEDGER_FAILED", "failed to record usage ledger entry")
		return
	}

	if err := h.saveIdempotency(r.Context(), principal.TenantID, idemScope, idemKey, reqHash, http.StatusOK, grant); err != nil {
		h.recordFailure(principal.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "IDEMPOTENCY_SAVE_FAILED", "failed to persist idempotency state")
		return
	}

	h.publishEvent(principal.TenantID, grant.ID, map[string]any{
		"feature_id":  FeatureID,
		"action":      "updated",
		"grant_id":    grant.ID,
		"sdk_target":  grant.SDKTarget,
		"status":      grant.Status,
		"actor_id":    principal.ActorID,
		"lookup_hash": grant.LookupHash,
		"version":     grant.Version,
		"trace_id":    traceID,
	})
	h.recordSuccess(principal.TenantID)

	prodruntime.WriteJSON(w, http.StatusOK, grant)
}

// ServeDelete revokes the underlying API key and soft-deletes the grant while preserving immutable usage ledger rows.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.authenticateAndCheckResilience(w, r, writeRoles...)
	if !ok {
		return
	}

	id := extractID(r)
	if id == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "MISSING_ID", "grant id is required")
		return
	}

	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	reqHash := prodruntime.ComputeRequestHash([]byte("DELETE:" + principal.TenantID + ":" + id))
	idemScope := TableName + ":delete:" + id
	if replayed, handled := h.checkIdempotency(w, r, principal.TenantID, idemScope, idemKey, reqHash); handled || replayed {
		return
	}

	existingRow, err := h.store.GetRow(r.Context(), TableName, principal.TenantID, id)
	if err != nil {
		if !errors.Is(err, db.ErrNotFound) {
			h.recordFailure(principal.TenantID)
		}
		h.writeStoreError(w, err)
		return
	}

	grant, err := decodeGrantRow(existingRow)
	if err != nil {
		h.recordFailure(principal.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "DECODE_FAILED", "failed to decode persisted grant")
		return
	}

	now := time.Now().UTC()
	grant.Status = "revoked"
	grant.RevokedAt = &now
	if err := h.syncAPIKey(r.Context(), grant); err != nil {
		h.recordFailure(principal.TenantID)
		h.writeStoreError(w, err)
		return
	}

	if err := h.store.SoftDeleteRow(r.Context(), TableName, principal.TenantID, id); err != nil {
		if !errors.Is(err, db.ErrNotFound) {
			h.recordFailure(principal.TenantID)
		}
		h.writeStoreError(w, err)
		return
	}

	traceID := resolveTraceID(r)
	if err := h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    uuid.NewString(),
		TenantID:   principal.TenantID,
		FeatureID:  FeatureID,
		ActorID:    principal.ActorID,
		Units:      1,
		CostMicros: costDeleteMicros,
		TraceID:    traceID,
		CreatedAt:  now,
	}); err != nil {
		h.recordFailure(principal.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "USAGE_LEDGER_FAILED", "failed to record usage ledger entry")
		return
	}

	resp := DeleteGrantResponse{
		ID:        id,
		FeatureID: FeatureID,
		Status:    "deleted",
		DeletedAt: now,
	}

	if err := h.saveIdempotency(r.Context(), principal.TenantID, idemScope, idemKey, reqHash, http.StatusOK, resp); err != nil {
		h.recordFailure(principal.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "IDEMPOTENCY_SAVE_FAILED", "failed to persist idempotency state")
		return
	}

	h.publishEvent(principal.TenantID, id, map[string]any{
		"feature_id":  FeatureID,
		"action":      "deleted",
		"grant_id":    id,
		"sdk_target":  grant.SDKTarget,
		"actor_id":    principal.ActorID,
		"lookup_hash": grant.LookupHash,
		"version":     grant.Version + 1,
		"trace_id":    traceID,
	})
	h.recordSuccess(principal.TenantID)

	prodruntime.WriteJSON(w, http.StatusOK, resp)
}

func (h *Handler) authenticateAndCheckResilience(w http.ResponseWriter, r *http.Request, roles ...string) (auth.Principal, bool) {
	if h.store == nil || h.guard == nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "HANDLER_MISCONFIGURED", "handler store and auth guard must be configured")
		return auth.Principal{}, false
	}

	principal, gErr := h.guard.Authenticate(r.Context(), r, roles...)
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return auth.Principal{}, false
	}

	if h.res != nil {
		if h.res.IsCircuitOpen(principal.TenantID) {
			prodruntime.WriteError(w, http.StatusServiceUnavailable, "CIRCUIT_OPEN", "tenant circuit breaker is open")
			return auth.Principal{}, false
		}
		if !h.res.AllowRate(principal.TenantID) {
			prodruntime.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "tenant rate limit exceeded")
			return auth.Principal{}, false
		}
	}

	return principal, true
}

func (h *Handler) checkIdempotency(w http.ResponseWriter, r *http.Request, tenantID, scope, key, reqHash string) (bool, bool) {
	if key == "" {
		return false, false
	}
	cached, err := h.store.CheckIdempotency(r.Context(), tenantID, scope, key, reqHash)
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", "idempotency key reused with a different request payload")
			return false, true
		}
		h.recordFailure(tenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "IDEMPOTENCY_CHECK_FAILED", "failed to check idempotency key")
		return false, true
	}
	if cached == nil {
		return false, false
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Idempotency-Replayed", "true")
	w.WriteHeader(cached.StatusCode)
	prodruntime.WriteJSONReplay(w, http.StatusOK, cached.ResponseJSON)
	return true, true
}

func (h *Handler) saveIdempotency(ctx context.Context, tenantID, scope, key, reqHash string, status int, payload any) error {
	if key == "" {
		return nil
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal idempotency response: %w", err)
	}
	return h.store.SaveIdempotency(ctx, db.IdempotencyRecord{
		TenantID:     tenantID,
		Scope:        scope,
		Key:          key,
		RequestHash:  reqHash,
		StatusCode:   status,
		ResponseJSON: raw,
		CreatedAt:    time.Now().UTC(),
	})
}

func (h *Handler) syncAPIKey(ctx context.Context, grant SDKKeyGrant) error {
	return h.store.UpsertAPIKey(ctx, db.APIKeyRecord{
		ID:         grant.ID,
		TenantID:   grant.TenantID,
		ActorID:    grant.ActorID,
		LookupHash: grant.LookupHash,
		Roles:      append([]string(nil), grant.Roles...),
		RevokedAt:  copyTimePtr(grant.RevokedAt),
		ExpiresAt:  copyTimePtr(grant.ExpiresAt),
		CreatedAt:  grant.CreatedAt,
	})
}

func (h *Handler) publishEvent(tenantID, subject string, data map[string]any) {
	if h.events == nil {
		return
	}
	ev := prodruntime.NewCloudEvent(uuid.NewString(), eventSource, EventType, subject, tenantID, data)
	h.events.Publish(tenantID, FeatureID, ev)
}

func (h *Handler) recordFailure(tenantID string) {
	if h.res != nil {
		h.res.RecordFailure(tenantID)
	}
}

func (h *Handler) recordSuccess(tenantID string) {
	if h.res != nil {
		h.res.RecordSuccess(tenantID)
	}
}

func (h *Handler) writeStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, db.ErrNotFound):
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "sdk api key grant not found")
	case errors.Is(err, db.ErrConflict):
		prodruntime.WriteError(w, http.StatusConflict, "CONFLICT", err.Error())
	case errors.Is(err, db.ErrInvalidInput):
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
	default:
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORAGE_ERROR", "durable storage operation failed")
	}
}

func generateRawAPIKey() (string, error) {
	buf := make([]byte, rawKeyRandomBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("read random bytes: %w", err)
	}
	return keyPrefix + hex.EncodeToString(buf), nil
}

func validateSDKTarget(raw string) (string, error) {
	target := strings.ToLower(strings.TrimSpace(raw))
	if _, ok := validSDKTargets[target]; !ok {
		return "", fmt.Errorf("sdk_target must be one of: go, typescript, python, rust, grpc")
	}
	return target, nil
}

func resolveRoles(requested, fallback []string) ([]string, error) {
	src := requested
	if len(src) == 0 {
		src = fallback
	}
	cleaned := sanitizeStringSlice(src)
	if len(cleaned) == 0 {
		return nil, errors.New("at least one non-empty role is required")
	}
	return cleaned, nil
}

func sanitizeStringSlice(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func copyStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func copyTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	copied := t.UTC()
	return &copied
}

func decodeGrantRow(row db.EntityRow) (SDKKeyGrant, error) {
	var grant SDKKeyGrant
	if err := json.Unmarshal(row.Payload, &grant); err != nil {
		return SDKKeyGrant{}, fmt.Errorf("unmarshal sdk key grant: %w", err)
	}
	grant.ID = row.ID
	grant.TenantID = row.TenantID
	grant.Version = row.Version
	grant.CreatedAt = row.CreatedAt
	grant.UpdatedAt = row.UpdatedAt
	return grant, nil
}

func extractID(r *http.Request) string {
	if id := strings.TrimSpace(r.PathValue("id")); id != "" {
		return id
	}
	if id := strings.TrimSpace(r.URL.Query().Get("id")); id != "" {
		return id
	}
	trimmed := strings.TrimRight(r.URL.Path, "/")
	if idx := strings.LastIndex(trimmed, "/"); idx >= 0 && idx+1 < len(trimmed) {
		return strings.TrimSpace(trimmed[idx+1:])
	}
	return ""
}

func parseIfMatchVersion(header string) (int64, bool) {
	cleaned := strings.TrimSpace(header)
	cleaned = strings.TrimPrefix(cleaned, "W/")
	cleaned = strings.Trim(cleaned, "\"")
	cleaned = strings.TrimPrefix(cleaned, "v")
	if cleaned == "" {
		return 0, false
	}
	v, err := strconv.ParseInt(cleaned, 10, 64)
	if err != nil || v <= 0 {
		return 0, false
	}
	return v, true
}

func resolveTraceID(r *http.Request) string {
	if traceID := strings.TrimSpace(r.Header.Get("X-Trace-Id")); traceID != "" {
		return traceID
	}
	return uuid.NewString()
}
