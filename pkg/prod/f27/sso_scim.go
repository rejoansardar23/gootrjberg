// Package f27 implements the production Gootrjberg feature module.
package f27

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	// TableName is the durable SQL table for R01-F27 SCIM sync & audit entries.
	TableName = "gootrjberg_enterprise_scim_sync_f27"
	// EventType is the CloudEvents v1.0 type for R01-F27.
	EventType = "com.signet.r01.sso_saml_oidc_scim_immutable_audit_log.v1"
	// FeatureID identifies Feature 27.
	FeatureID = "R01-F27"
)

var validProtocols = map[string]bool{
	"saml": true,
	"oidc": true,
	"scim": true,
}

var validRelations = map[string]bool{
	"viewer":   true,
	"operator": true,
	"owner":    true,
	"auditor":  true,
}

// ReBACTuple represents a mapped authorization tuple generated from a SCIM group sync.
type ReBACTuple struct {
	Subject  string `json:"subject"`
	Relation string `json:"relation"`
	Object   string `json:"object"`
}

// CreateSCIMSyncRequest validates an SSO/SCIM group-to-ReBAC sync payload.
type CreateSCIMSyncRequest struct {
	Protocol      string   `json:"protocol"`
	SCIMGroup     string   `json:"scim_group"`
	ReBACRelation string   `json:"rebac_relation"`
	TargetObject  string   `json:"target_object,omitempty"`
	Members       []string `json:"members"`
}

// UpdateSCIMSyncRequest updates a SCIM sync mapping with optimistic version locking.
type UpdateSCIMSyncRequest struct {
	ExpectedVersion int64    `json:"expected_version"`
	ReBACRelation   string   `json:"rebac_relation,omitempty"`
	TargetObject    string   `json:"target_object,omitempty"`
	Members         []string `json:"members,omitempty"`
}

// SCIMSyncRecord is persisted in gootrjberg_enterprise_scim_sync_f27 with hash-chained audit integrity.
type SCIMSyncRecord struct {
	ID            string       `json:"id"`
	TenantID      string       `json:"tenant_id"`
	ActorID       string       `json:"actor_id"`
	Protocol      string       `json:"protocol"`
	SCIMGroup     string       `json:"scim_group"`
	ReBACRelation string       `json:"rebac_relation"`
	TargetObject  string       `json:"target_object"`
	Members       []string     `json:"members"`
	Tuples        []ReBACTuple `json:"tuples"`
	PrevHash      string       `json:"prev_hash"`
	EntryHash     string       `json:"entry_hash"`
	DegradedMode  bool         `json:"degraded_mode"`
	LatencyMS     float64      `json:"latency_ms"`
	Version       int64        `json:"version"`
	CreatedAt     time.Time    `json:"created_at"`
	UpdatedAt     time.Time    `json:"updated_at"`
}

// Handler serves R01-F27 SSO (SAML/OIDC), SCIM & Immutable Audit Log routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F27 to durable storage, auth guard, resilience, and SSE ring.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

func normalizeMembers(members []string) []string {
	seen := make(map[string]bool, len(members))
	out := make([]string, 0, len(members))
	for _, m := range members {
		v := strings.ToLower(strings.TrimSpace(m))
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

func mapSCIMTuples(tenantID, relation, targetObj string, members []string) []ReBACTuple {
	if targetObj == "" {
		targetObj = "tenant:" + tenantID
	}
	tuples := make([]ReBACTuple, 0, len(members))
	for _, m := range members {
		tuples = append(tuples, ReBACTuple{
			Subject:  "user:" + m,
			Relation: relation,
			Object:   targetObj,
		})
	}
	return tuples
}

func computeAuditHash(prevHash, tenantID, id, protocol, group, relation string, members []string) string {
	raw := prevHash + "|" + tenantID + "|" + id + "|" + protocol + "|" + group + "|" + relation + "|" + strings.Join(members, ",")
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// ServeCreate maps SCIM group members to ReBAC tuples and appends a hash-chained audit entry.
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

	var req CreateSCIMSyncRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	proto := strings.ToLower(strings.TrimSpace(req.Protocol))
	if proto == "" {
		proto = "oidc"
	}
	if !validProtocols[proto] {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PROTOCOL", "protocol must be saml, oidc, or scim")
		return
	}
	group := strings.TrimSpace(req.SCIMGroup)
	if group == "" || strings.Contains(group, "..") {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_SCIM_GROUP", "scim_group is required and must not contain ..")
		return
	}
	rel := strings.ToLower(strings.TrimSpace(req.ReBACRelation))
	if !validRelations[rel] {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_RELATION", "rebac_relation must be viewer, operator, owner, or auditor")
		return
	}
	members := normalizeMembers(req.Members)
	if len(members) == 0 {
		prodruntime.WriteError(w, http.StatusBadRequest, "EMPTY_MEMBERS", "members must contain at least one principal")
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

	prevHash := "genesis"
	if existingRows, err := h.store.ListRows(r.Context(), TableName, p.TenantID); err == nil && len(existingRows) > 0 {
		var latest SCIMSyncRecord
		if json.Unmarshal(existingRows[0].Payload, &latest) == nil && latest.EntryHash != "" {
			prevHash = latest.EntryHash
		}
	}

	id := "f27-" + uuid.NewString()
	now := time.Now().UTC()
	targetObj := strings.TrimSpace(req.TargetObject)
	if targetObj == "" {
		targetObj = "tenant:" + p.TenantID
	}
	entryHash := computeAuditHash(prevHash, p.TenantID, id, proto, group, rel, members)
	rec := SCIMSyncRecord{
		ID:            id,
		TenantID:      p.TenantID,
		ActorID:       p.ActorID,
		Protocol:      proto,
		SCIMGroup:     group,
		ReBACRelation: rel,
		TargetObject:  targetObj,
		Members:       members,
		Tuples:        mapSCIMTuples(p.TenantID, rel, targetObj, members),
		PrevHash:      prevHash,
		EntryHash:     entryHash,
		DegradedMode:  h.res.IsCircuitOpen(p.TenantID) || h.res.IsDegraded(p.TenantID),
		LatencyMS:     float64(time.Since(start).Microseconds()) / 1000.0,
		Version:       1,
		CreatedAt:     now,
		UpdatedAt:     now,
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
		Units:      int64(len(members)),
		CostMicros: int64(len(members)) * 40,
		TraceID:    id,
		CreatedAt:  now,
	})
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), "/api/v2/gootrjberg/sso-scim", EventType, id, p.TenantID, map[string]any{
		"id":          rec.ID,
		"protocol":    rec.Protocol,
		"scim_group":  rec.SCIMGroup,
		"entry_hash":  rec.EntryHash,
		"tuple_count": len(rec.Tuples),
		"version":     rec.Version,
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

// ServeList lists tenant-scoped SCIM sync audit records.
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
	items := make([]SCIMSyncRecord, 0, len(rows))
	for _, row := range rows {
		var rec SCIMSyncRecord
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

// ServeGet returns a single tenant-scoped SCIM sync audit record.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "scim sync record not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var rec SCIMSyncRecord
	_ = json.Unmarshal(row.Payload, &rec)
	rec.Version = row.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeUpdate updates SCIM membership and advances the audit hash chain under optimistic locking.
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request, id string) {
	start := time.Now()
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	var req UpdateSCIMSyncRequest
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "scim sync record not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var rec SCIMSyncRecord
	_ = json.Unmarshal(existing.Payload, &rec)
	if req.ReBACRelation != "" {
		rel := strings.ToLower(strings.TrimSpace(req.ReBACRelation))
		if !validRelations[rel] {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_RELATION", "invalid rebac_relation")
			return
		}
		rec.ReBACRelation = rel
	}
	if req.TargetObject != "" {
		rec.TargetObject = strings.TrimSpace(req.TargetObject)
	}
	if req.Members != nil {
		members := normalizeMembers(req.Members)
		if len(members) == 0 {
			prodruntime.WriteError(w, http.StatusBadRequest, "EMPTY_MEMBERS", "members cannot be empty")
			return
		}
		rec.Members = members
	}
	rec.Tuples = mapSCIMTuples(p.TenantID, rec.ReBACRelation, rec.TargetObject, rec.Members)
	rec.PrevHash = rec.EntryHash
	rec.EntryHash = computeAuditHash(rec.PrevHash, p.TenantID, rec.ID, rec.Protocol, rec.SCIMGroup, rec.ReBACRelation, rec.Members)
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "scim sync record not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "UPDATE_FAILED", err.Error())
		return
	}
	rec.Version = updated.Version
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), "/api/v2/gootrjberg/sso-scim", EventType, id, p.TenantID, map[string]any{
		"id":         rec.ID,
		"entry_hash": rec.EntryHash,
		"version":    rec.Version,
	}))
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeDelete soft-deletes a SCIM sync record without refunding usage.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "scim sync record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "DELETE_FAILED", err.Error())
		return
	}
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), "/api/v2/gootrjberg/sso-scim", EventType, id, p.TenantID, map[string]any{"id": id, "deleted": true}))
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": id, "deleted": true})
}

// ServeEvents streams tenant-scoped CloudEvents v1.0 SCIM audit events over SSE.
func (h *Handler) ServeEvents(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if _, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "scim sync record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	evs := h.events.List(p.TenantID, id, strings.TrimSpace(r.Header.Get("Last-Event-ID")))
	prodruntime.WriteSSE(w, evs)
}
