// Package f36 implements the production Gootrjberg feature module.
package f36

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
	TableName = "gootrjberg_regional_shard_directory_f36"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.active_active_multi_region_geo_replication.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/geo-replication"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F36"
)

var allowedRegions = map[string]bool{
	"us-east-1":      true,
	"eu-central-1":   true,
	"eu-west-1":      true,
	"ap-south-1":     true,
	"ap-northeast-1": true,
	"me-central-1":   true,
}

var allowedResidency = map[string]bool{
	"strict_sovereign":     true,
	"active_active_global": true,
	"eu_only":              true,
}

var allowedConflictStrategies = map[string]bool{
	"lww_hlc":      true,
	"crdt_merge":   true,
	"primary_wins": true,
}

// CreateRequest defines the strict schema for multi-region geo-replication routing.
type CreateRequest struct {
	HomeRegion       string   `json:"home_region"`
	ReplicaRegions   []string `json:"replica_regions"`
	ResidencyPolicy  string   `json:"residency_policy"`
	ConflictStrategy string   `json:"conflict_strategy"`
}

// UpdateRequest updates a geo-replication shard directory entry with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion  int64    `json:"expected_version"`
	ReplicaRegions   []string `json:"replica_regions,omitempty"`
	ResidencyPolicy  string   `json:"residency_policy,omitempty"`
	ConflictStrategy string   `json:"conflict_strategy,omitempty"`
}

// Record persists tenant home-region and multi-region Geo-DNS routing metadata.
type Record struct {
	ID               string    `json:"id"`
	TenantID         string    `json:"tenant_id"`
	ActorID          string    `json:"actor_id"`
	Version          int64     `json:"version"`
	HomeRegion       string    `json:"home_region"`
	ReplicaRegions   []string  `json:"replica_regions"`
	ResidencyPolicy  string    `json:"residency_policy"`
	ConflictStrategy string    `json:"conflict_strategy"`
	RoutingSHA256    string    `json:"routing_sha256"`
	GeoDNSHMAC       string    `json:"geo_dns_hmac"`
	WriteMode        string    `json:"write_mode"`
	DegradedMode     bool      `json:"degraded_mode"`
	LatencyMS        float64   `json:"latency_ms"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// Handler serves R01-F36 Active-Active Multi-Region Geo-Replication routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F36 with durable storage, auth guard, resilience, and CloudEvents.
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
	replicas, err := validateGeoConfig(req.HomeRegion, req.ReplicaRegions, req.ResidencyPolicy, req.ConflictStrategy)
	if err != nil {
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

	degraded := h.res.IsDegraded(p.TenantID) || h.res.IsCircuitOpen(p.TenantID)
	writeMode := "active_active"
	if degraded {
		writeMode = "home_region_readonly_fallback"
	}
	digest := computeRoutingDigest(p.TenantID, req.HomeRegion, replicas, req.ResidencyPolicy, req.ConflictStrategy)
	sig := signGeoDNS(digest)

	now := time.Now().UTC()
	id := "f36-" + uuid.NewString()
	rec := Record{
		ID:               id,
		TenantID:         p.TenantID,
		ActorID:          p.ActorID,
		Version:          1,
		HomeRegion:       strings.TrimSpace(req.HomeRegion),
		ReplicaRegions:   replicas,
		ResidencyPolicy:  strings.TrimSpace(req.ResidencyPolicy),
		ConflictStrategy: strings.TrimSpace(req.ConflictStrategy),
		RoutingSHA256:    digest,
		GeoDNSHMAC:       sig,
		WriteMode:        writeMode,
		DegradedMode:     degraded,
		LatencyMS:        float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:        now,
		UpdatedAt:        now,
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
		Units:      int64(len(replicas) + 1),
		CostMicros: int64(len(replicas)+1) * 3000,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"home_region":    rec.HomeRegion,
		"routing_sha256": rec.RoutingSHA256,
		"write_mode":     rec.WriteMode,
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "geo-replication entry not found")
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "geo-replication entry not found")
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
	if len(req.ReplicaRegions) > 0 {
		rec.ReplicaRegions = req.ReplicaRegions
	}
	if strings.TrimSpace(req.ResidencyPolicy) != "" {
		rec.ResidencyPolicy = strings.TrimSpace(req.ResidencyPolicy)
	}
	if strings.TrimSpace(req.ConflictStrategy) != "" {
		rec.ConflictStrategy = strings.TrimSpace(req.ConflictStrategy)
	}
	replicas, err := validateGeoConfig(rec.HomeRegion, rec.ReplicaRegions, rec.ResidencyPolicy, rec.ConflictStrategy)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	rec.ReplicaRegions = replicas
	rec.RoutingSHA256 = computeRoutingDigest(p.TenantID, rec.HomeRegion, replicas, rec.ResidencyPolicy, rec.ConflictStrategy)
	rec.GeoDNSHMAC = signGeoDNS(rec.RoutingSHA256)
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", "optimistic lock conflict")
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "geo-replication entry not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updated.Version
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "geo-replication entry not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func validateGeoConfig(home string, replicas []string, policy, strategy string) ([]string, error) {
	home = strings.TrimSpace(home)
	policy = strings.TrimSpace(policy)
	strategy = strings.TrimSpace(strategy)
	if !allowedRegions[home] {
		return nil, fmt.Errorf("unsupported home_region %q", home)
	}
	if !allowedResidency[policy] {
		return nil, errors.New("residency_policy must be strict_sovereign, active_active_global, or eu_only")
	}
	if !allowedConflictStrategies[strategy] {
		return nil, errors.New("conflict_strategy must be lww_hlc, crdt_merge, or primary_wins")
	}
	if len(replicas) == 0 {
		return nil, errors.New("replica_regions must contain at least one region")
	}
	if policy == "eu_only" && !strings.HasPrefix(home, "eu-") {
		return nil, errors.New("eu_only residency requires an eu-* home_region")
	}
	seen := make(map[string]bool, len(replicas))
	out := make([]string, 0, len(replicas))
	for _, r := range replicas {
		reg := strings.TrimSpace(r)
		if !allowedRegions[reg] {
			return nil, fmt.Errorf("unsupported replica region %q", reg)
		}
		if reg == home {
			return nil, fmt.Errorf("replica region %q cannot duplicate home_region", reg)
		}
		if policy == "eu_only" && !strings.HasPrefix(reg, "eu-") {
			return nil, fmt.Errorf("replica region %q violates eu_only residency policy", reg)
		}
		if !seen[reg] {
			seen[reg] = true
			out = append(out, reg)
		}
	}
	sort.Strings(out)
	return out, nil
}

func computeRoutingDigest(tenantID, home string, replicas []string, policy, strategy string) string {
	h := sha256.New()
	h.Write([]byte(tenantID + "|" + home + "|" + policy + "|" + strategy))
	for _, r := range replicas {
		h.Write([]byte("|"))
		h.Write([]byte(r))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func signGeoDNS(digest string) string {
	secret, err := auth.LoadSigningSecretFromEnv()
	if err != nil {
		sum := sha256.Sum256([]byte("geodns-ephemeral:" + digest))
		return prodruntime.SignHMACSHA256(sum[:], []byte(digest))
	}
	return prodruntime.SignHMACSHA256(secret, []byte(digest))
}
