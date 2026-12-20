// Package f40 implements the production Gootrjberg feature module.
package f40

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
	TableName = "gootrjberg_platform_integrations_f40"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.final_platform_integration_p2_signet_document_cl.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/platform-integration"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F40"
)

var allowedSiblings = map[string]bool{
	"R01": true,
	"R24": true,
	"R33": true,
	"R34": true,
	"R35": true,
	"R43": true,
}

// CreateRequest defines the strict schema for P2 Signet Document Cloud integration contracts.
type CreateRequest struct {
	PlatformID             string              `json:"platform_id"`
	SDKVersion             string              `json:"sdk_version"`
	SiblingRepos           []string            `json:"sibling_repos"`
	StandaloneModeVerified bool                `json:"standalone_mode_verified"`
	PipelineDAG            map[string][]string `json:"pipeline_dag,omitempty"`
}

// UpdateRequest updates a platform integration record with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion        int64               `json:"expected_version"`
	SDKVersion             string              `json:"sdk_version,omitempty"`
	SiblingRepos           []string            `json:"sibling_repos,omitempty"`
	StandaloneModeVerified *bool               `json:"standalone_mode_verified,omitempty"`
	PipelineDAG            map[string][]string `json:"pipeline_dag,omitempty"`
}

// Record persists an R01 platform integration contract with guaranteed standalone independence.
type Record struct {
	ID                     string              `json:"id"`
	TenantID               string              `json:"tenant_id"`
	ActorID                string              `json:"actor_id"`
	Version                int64               `json:"version"`
	PlatformID             string              `json:"platform_id"`
	SDKVersion             string              `json:"sdk_version"`
	SiblingRepos           []string            `json:"sibling_repos"`
	StandaloneModeVerified bool                `json:"standalone_mode_verified"`
	StandaloneR01Only      bool                `json:"standalone_r01_only"`
	PipelineDAG            map[string][]string `json:"pipeline_dag,omitempty"`
	ExecutionOrder         []string            `json:"execution_order,omitempty"`
	ContractSHA256         string              `json:"contract_sha256"`
	BootstrapHMAC          string              `json:"bootstrap_hmac"`
	DegradedMode           bool                `json:"degraded_mode"`
	LatencyMS              float64             `json:"latency_ms"`
	CreatedAt              time.Time           `json:"created_at"`
	UpdatedAt              time.Time           `json:"updated_at"`
}

// Handler serves R01-F40 Final Platform Integration routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F40 with durable storage, auth guard, resilience, and SSE events.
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
	siblings, err := validatePlatformConfig(req.PlatformID, req.SDKVersion, req.SiblingRepos, req.StandaloneModeVerified)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}

	var order []string
	if len(req.PipelineDAG) > 0 {
		order, err = prodruntime.ValidateDAG(req.PipelineDAG)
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
	digest := computeContractDigest(p.TenantID, req.PlatformID, req.SDKVersion, siblings, order)
	sig := signBootstrap(digest)

	now := time.Now().UTC()
	id := "f40-" + uuid.NewString()
	rec := Record{
		ID:                     id,
		TenantID:               p.TenantID,
		ActorID:                p.ActorID,
		Version:                1,
		PlatformID:             strings.TrimSpace(req.PlatformID),
		SDKVersion:             strings.TrimSpace(req.SDKVersion),
		SiblingRepos:           siblings,
		StandaloneModeVerified: req.StandaloneModeVerified,
		StandaloneR01Only:      degraded,
		PipelineDAG:            req.PipelineDAG,
		ExecutionOrder:         order,
		ContractSHA256:         digest,
		BootstrapHMAC:          sig,
		DegradedMode:           degraded,
		LatencyMS:              float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:              now,
		UpdatedAt:              now,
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
		Units:      int64(len(siblings)),
		CostMicros: int64(len(siblings)) * 2000,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"platform_id":     rec.PlatformID,
		"sdk_version":     rec.SDKVersion,
		"contract_sha256": rec.ContractSHA256,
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "platform integration not found")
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "platform integration not found")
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
	if strings.TrimSpace(req.SDKVersion) != "" {
		rec.SDKVersion = strings.TrimSpace(req.SDKVersion)
	}
	if len(req.SiblingRepos) > 0 {
		rec.SiblingRepos = req.SiblingRepos
	}
	if req.StandaloneModeVerified != nil {
		rec.StandaloneModeVerified = *req.StandaloneModeVerified
	}
	siblings, err := validatePlatformConfig(rec.PlatformID, rec.SDKVersion, rec.SiblingRepos, rec.StandaloneModeVerified)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	rec.SiblingRepos = siblings
	if len(req.PipelineDAG) > 0 {
		order, dagErr := prodruntime.ValidateDAG(req.PipelineDAG)
		if dagErr != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "DAG_CYCLE_DETECTED", dagErr.Error())
			return
		}
		rec.PipelineDAG = req.PipelineDAG
		rec.ExecutionOrder = order
	}
	rec.ContractSHA256 = computeContractDigest(p.TenantID, rec.PlatformID, rec.SDKVersion, rec.SiblingRepos, rec.ExecutionOrder)
	rec.BootstrapHMAC = signBootstrap(rec.ContractSHA256)
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", "optimistic lock conflict")
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "platform integration not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updated.Version
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"version":     rec.Version,
		"sdk_version": rec.SDKVersion,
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "platform integration not found")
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "platform integration not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	evs := h.events.List(p.TenantID, id, strings.TrimSpace(r.Header.Get("Last-Event-ID")))
	prodruntime.WriteSSE(w, evs)
}

func validatePlatformConfig(platformID, sdkVersion string, siblings []string, standalone bool) ([]string, error) {
	if strings.TrimSpace(platformID) != "P2-Signet-Document-Cloud" {
		return nil, errors.New("platform_id must be P2-Signet-Document-Cloud")
	}
	if strings.TrimSpace(sdkVersion) == "" {
		return nil, errors.New("sdk_version is required")
	}
	if !standalone {
		return nil, errors.New("standalone_mode_verified must be true to satisfy R01-F40-FR04")
	}
	if len(siblings) == 0 {
		return nil, errors.New("sibling_repos must include at least one participating repository")
	}
	seen := make(map[string]bool, len(siblings))
	out := make([]string, 0, len(siblings))
	for _, s := range siblings {
		repo := strings.ToUpper(strings.TrimSpace(s))
		if !allowedSiblings[repo] {
			return nil, fmt.Errorf("sibling repo %q is not in P2 allowed list", repo)
		}
		if !seen[repo] {
			seen[repo] = true
			out = append(out, repo)
		}
	}
	sort.Strings(out)
	return out, nil
}

func computeContractDigest(tenantID, platformID, sdkVersion string, siblings, order []string) string {
	h := sha256.New()
	h.Write([]byte(tenantID + "|" + strings.TrimSpace(platformID) + "|" + strings.TrimSpace(sdkVersion)))
	for _, s := range siblings {
		h.Write([]byte("|"))
		h.Write([]byte(s))
	}
	for _, step := range order {
		h.Write([]byte(">"))
		h.Write([]byte(step))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func signBootstrap(digest string) string {
	secret, err := auth.LoadSigningSecretFromEnv()
	if err != nil {
		sum := sha256.Sum256([]byte("platform-ephemeral:" + digest))
		return prodruntime.SignHMACSHA256(sum[:], []byte(digest))
	}
	return prodruntime.SignHMACSHA256(secret, []byte(digest))
}
