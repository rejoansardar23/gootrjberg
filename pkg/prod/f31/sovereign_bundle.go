// Package f31 implements the production Gootrjberg feature module.
package f31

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
	TableName = "gootrjberg_deployment_release_meta_f31"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.air_gapped_sovereign_docker_helm_bundle.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/sovereign-bundle"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F31"
)

var allowedClusterProfiles = map[string]bool{
	"airgapped-k8s":          true,
	"sovereign-helm":         true,
	"docker-compose-offline": true,
}

// CreateRequest defines the strict schema for creating an air-gapped sovereign deployment bundle.
type CreateRequest struct {
	ReleaseVersion   string              `json:"release_version"`
	ClusterProfile   string              `json:"cluster_profile"`
	Images           []string            `json:"images"`
	HelmDependencies map[string][]string `json:"helm_dependencies,omitempty"`
}

// UpdateRequest defines the strict optimistic-locking update schema.
type UpdateRequest struct {
	ExpectedVersion  int64               `json:"expected_version"`
	ReleaseVersion   string              `json:"release_version,omitempty"`
	ClusterProfile   string              `json:"cluster_profile,omitempty"`
	Images           []string            `json:"images,omitempty"`
	HelmDependencies map[string][]string `json:"helm_dependencies,omitempty"`
}

// Record represents a durable sovereign bundle release record.
type Record struct {
	ID               string              `json:"id"`
	TenantID         string              `json:"tenant_id"`
	ActorID          string              `json:"actor_id"`
	Version          int64               `json:"version"`
	ReleaseVersion   string              `json:"release_version"`
	ClusterProfile   string              `json:"cluster_profile"`
	Images           []string            `json:"images"`
	HelmDependencies map[string][]string `json:"helm_dependencies,omitempty"`
	ReconcileOrder   []string            `json:"reconcile_order,omitempty"`
	ManifestSHA256   string              `json:"manifest_sha256"`
	AttestationHMAC  string              `json:"attestation_hmac"`
	SidecarsEnabled  bool                `json:"sidecars_enabled"`
	DegradedMode     bool                `json:"degraded_mode"`
	LatencyMS        float64             `json:"latency_ms"`
	CreatedAt        time.Time           `json:"created_at"`
	UpdatedAt        time.Time           `json:"updated_at"`
}

// Handler serves R01-F31 Air-Gapped Sovereign Docker/Helm Bundle endpoints.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F31 with durable persistence, centralized auth, resilience, and event streaming.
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
	if err := validateBundleInputs(req.ReleaseVersion, req.ClusterProfile, req.Images); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}

	var order []string
	if len(req.HelmDependencies) > 0 {
		order, err = prodruntime.ValidateDAG(req.HelmDependencies)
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
	manifestDigest := computeManifestDigest(p.TenantID, req.ReleaseVersion, req.ClusterProfile, req.Images, order)
	attestation := signReleaseAttestation(manifestDigest)

	now := time.Now().UTC()
	id := "f31-" + uuid.NewString()
	rec := Record{
		ID:               id,
		TenantID:         p.TenantID,
		ActorID:          p.ActorID,
		Version:          1,
		ReleaseVersion:   strings.TrimSpace(req.ReleaseVersion),
		ClusterProfile:   strings.TrimSpace(req.ClusterProfile),
		Images:           normalizeStrings(req.Images),
		HelmDependencies: req.HelmDependencies,
		ReconcileOrder:   order,
		ManifestSHA256:   manifestDigest,
		AttestationHMAC:  attestation,
		SidecarsEnabled:  !degraded,
		DegradedMode:     degraded,
		LatencyMS:        float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:        now,
		UpdatedAt:        now,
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
		Units:      int64(len(rec.Images)),
		CostMicros: int64(len(rec.Images)) * 2500,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"release_version": rec.ReleaseVersion,
		"cluster_profile": rec.ClusterProfile,
		"manifest_sha256": rec.ManifestSHA256,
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "sovereign bundle not found")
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "sovereign bundle not found")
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
	if strings.TrimSpace(req.ReleaseVersion) != "" {
		rec.ReleaseVersion = strings.TrimSpace(req.ReleaseVersion)
	}
	if strings.TrimSpace(req.ClusterProfile) != "" {
		rec.ClusterProfile = strings.TrimSpace(req.ClusterProfile)
	}
	if len(req.Images) > 0 {
		rec.Images = normalizeStrings(req.Images)
	}
	if err := validateBundleInputs(rec.ReleaseVersion, rec.ClusterProfile, rec.Images); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	if len(req.HelmDependencies) > 0 {
		order, dagErr := prodruntime.ValidateDAG(req.HelmDependencies)
		if dagErr != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "DAG_CYCLE_DETECTED", dagErr.Error())
			return
		}
		rec.HelmDependencies = req.HelmDependencies
		rec.ReconcileOrder = order
	}

	rec.ManifestSHA256 = computeManifestDigest(p.TenantID, rec.ReleaseVersion, rec.ClusterProfile, rec.Images, rec.ReconcileOrder)
	rec.AttestationHMAC = signReleaseAttestation(rec.ManifestSHA256)
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", "optimistic lock conflict")
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "sovereign bundle not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updated.Version
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"release_version": rec.ReleaseVersion,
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "sovereign bundle not found")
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "sovereign bundle not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	evs := h.events.List(p.TenantID, id, strings.TrimSpace(r.Header.Get("Last-Event-ID")))
	prodruntime.WriteSSE(w, evs)
}

func validateBundleInputs(releaseVersion, clusterProfile string, images []string) error {
	if strings.TrimSpace(releaseVersion) == "" {
		return errors.New("release_version is required")
	}
	if !allowedClusterProfiles[strings.TrimSpace(clusterProfile)] {
		return errors.New("cluster_profile must be airgapped-k8s, sovereign-helm, or docker-compose-offline")
	}
	if len(images) == 0 {
		return errors.New("images must contain at least one pinned image reference")
	}
	for _, img := range images {
		trimmed := strings.TrimSpace(img)
		if trimmed == "" {
			return errors.New("images cannot contain empty entries")
		}
		if strings.HasSuffix(strings.ToLower(trimmed), ":latest") {
			return fmt.Errorf("image %q must use an immutable version or sha256 digest, not :latest", trimmed)
		}
	}
	return nil
}

func normalizeStrings(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		out = append(out, strings.TrimSpace(s))
	}
	sort.Strings(out)
	return out
}

func computeManifestDigest(tenantID, releaseVersion, clusterProfile string, images, order []string) string {
	norm := normalizeStrings(images)
	h := sha256.New()
	h.Write([]byte(tenantID))
	h.Write([]byte("|"))
	h.Write([]byte(strings.TrimSpace(releaseVersion)))
	h.Write([]byte("|"))
	h.Write([]byte(strings.TrimSpace(clusterProfile)))
	for _, img := range norm {
		h.Write([]byte("|"))
		h.Write([]byte(img))
	}
	for _, step := range order {
		h.Write([]byte(">"))
		h.Write([]byte(step))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func signReleaseAttestation(manifestDigest string) string {
	secret, err := auth.LoadSigningSecretFromEnv()
	if err != nil {
		sum := sha256.Sum256([]byte("sovereign-ephemeral:" + manifestDigest))
		return prodruntime.SignHMACSHA256(sum[:], []byte(manifestDigest))
	}
	return prodruntime.SignHMACSHA256(secret, []byte(manifestDigest))
}
