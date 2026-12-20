// Package f32 implements the production Gootrjberg feature module.
package f32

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
	TableName = "gootrjberg_installed_extensions_f32"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.sandboxed_plugin_marketplace_hook_runtime.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/plugin-runtime"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F32"
)

var allowedHookStages = map[string]bool{
	"pre_render":  true,
	"post_render": true,
	"pre_export":  true,
	"audit_sink":  true,
}

var allowedCapabilities = map[string]bool{
	"read:doc":       true,
	"write:metadata": true,
	"emit:event":     true,
	"transform:html": true,
}

// CreateRequest defines the strict schema for registering a sandboxed marketplace plugin hook.
type CreateRequest struct {
	PluginID     string              `json:"plugin_id"`
	PluginVer    string              `json:"plugin_version"`
	HookStage    string              `json:"hook_stage"`
	Capabilities []string            `json:"capabilities"`
	HookDAG      map[string][]string `json:"hook_dag,omitempty"`
}

// UpdateRequest defines the strict optimistic-locking update schema.
type UpdateRequest struct {
	ExpectedVersion int64               `json:"expected_version"`
	PluginVer       string              `json:"plugin_version,omitempty"`
	HookStage       string              `json:"hook_stage,omitempty"`
	Capabilities    []string            `json:"capabilities,omitempty"`
	HookDAG         map[string][]string `json:"hook_dag,omitempty"`
}

// Record represents a durable installed extension with capability-manifest sandboxing.
type Record struct {
	ID             string              `json:"id"`
	TenantID       string              `json:"tenant_id"`
	ActorID        string              `json:"actor_id"`
	Version        int64               `json:"version"`
	PluginID       string              `json:"plugin_id"`
	PluginVer      string              `json:"plugin_version"`
	HookStage      string              `json:"hook_stage"`
	Capabilities   []string            `json:"capabilities"`
	HookDAG        map[string][]string `json:"hook_dag,omitempty"`
	ExecutionOrder []string            `json:"execution_order,omitempty"`
	ManifestSHA256 string              `json:"manifest_sha256"`
	SandboxAttest  string              `json:"sandbox_attestation"`
	SandboxMode    string              `json:"sandbox_mode"`
	DegradedMode   bool                `json:"degraded_mode"`
	ColdStartMS    float64             `json:"cold_start_ms"`
	CreatedAt      time.Time           `json:"created_at"`
	UpdatedAt      time.Time           `json:"updated_at"`
}

// Handler serves R01-F32 Sandboxed Plugin & Marketplace Hook Runtime endpoints.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F32 with durable persistence, centralized auth, resilience, and CloudEvents.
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
	if err := validatePlugin(req.PluginID, req.PluginVer, req.HookStage, req.Capabilities); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}

	var execOrder []string
	if len(req.HookDAG) > 0 {
		execOrder, err = prodruntime.ValidateDAG(req.HookDAG)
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
	normCaps := normalizeCaps(req.Capabilities)
	sandboxMode := "isolated_wasm_enforced"
	if degraded {
		sandboxMode = "degraded_readonly_dryrun"
	}
	digest := computePluginDigest(p.TenantID, req.PluginID, req.PluginVer, req.HookStage, normCaps)
	attest := signSandboxAttestation(digest)

	now := time.Now().UTC()
	id := "f32-" + uuid.NewString()
	rec := Record{
		ID:             id,
		TenantID:       p.TenantID,
		ActorID:        p.ActorID,
		Version:        1,
		PluginID:       strings.TrimSpace(req.PluginID),
		PluginVer:      strings.TrimSpace(req.PluginVer),
		HookStage:      strings.TrimSpace(req.HookStage),
		Capabilities:   normCaps,
		HookDAG:        req.HookDAG,
		ExecutionOrder: execOrder,
		ManifestSHA256: digest,
		SandboxAttest:  attest,
		SandboxMode:    sandboxMode,
		DegradedMode:   degraded,
		ColdStartMS:    float64(time.Since(start).Microseconds()) / 1000.0,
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
		Units:      int64(len(normCaps)),
		CostMicros: int64(len(normCaps)) * 1200,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"plugin_id":       rec.PluginID,
		"hook_stage":      rec.HookStage,
		"sandbox_mode":    rec.SandboxMode,
		"manifest_sha256": rec.ManifestSHA256,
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "plugin extension not found")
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "plugin extension not found")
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
	if strings.TrimSpace(req.PluginVer) != "" {
		rec.PluginVer = strings.TrimSpace(req.PluginVer)
	}
	if strings.TrimSpace(req.HookStage) != "" {
		rec.HookStage = strings.TrimSpace(req.HookStage)
	}
	if len(req.Capabilities) > 0 {
		rec.Capabilities = normalizeCaps(req.Capabilities)
	}
	if err := validatePlugin(rec.PluginID, rec.PluginVer, rec.HookStage, rec.Capabilities); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	if len(req.HookDAG) > 0 {
		order, dagErr := prodruntime.ValidateDAG(req.HookDAG)
		if dagErr != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "DAG_CYCLE_DETECTED", dagErr.Error())
			return
		}
		rec.HookDAG = req.HookDAG
		rec.ExecutionOrder = order
	}

	rec.ManifestSHA256 = computePluginDigest(p.TenantID, rec.PluginID, rec.PluginVer, rec.HookStage, rec.Capabilities)
	rec.SandboxAttest = signSandboxAttestation(rec.ManifestSHA256)
	rec.ColdStartMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", "optimistic lock conflict")
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "plugin extension not found")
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "plugin extension not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func validatePlugin(pluginID, pluginVer, hookStage string, caps []string) error {
	if strings.TrimSpace(pluginID) == "" || strings.TrimSpace(pluginVer) == "" {
		return errors.New("plugin_id and plugin_version are required")
	}
	if !allowedHookStages[strings.TrimSpace(hookStage)] {
		return errors.New("hook_stage must be pre_render, post_render, pre_export, or audit_sink")
	}
	if len(caps) == 0 {
		return errors.New("capabilities must include at least one allowed sandbox capability")
	}
	for _, c := range caps {
		trimmed := strings.TrimSpace(c)
		if !allowedCapabilities[trimmed] {
			return fmt.Errorf("capability %q is forbidden in sandboxed plugin runtime", trimmed)
		}
	}
	return nil
}

func normalizeCaps(caps []string) []string {
	seen := make(map[string]struct{}, len(caps))
	out := make([]string, 0, len(caps))
	for _, c := range caps {
		t := strings.TrimSpace(c)
		if _, ok := seen[t]; !ok {
			seen[t] = struct{}{}
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

func computePluginDigest(tenantID, pluginID, pluginVer, hookStage string, caps []string) string {
	h := sha256.New()
	h.Write([]byte(tenantID + "|" + strings.TrimSpace(pluginID) + "|" + strings.TrimSpace(pluginVer) + "|" + strings.TrimSpace(hookStage)))
	for _, c := range caps {
		h.Write([]byte("|"))
		h.Write([]byte(c))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func signSandboxAttestation(digest string) string {
	secret, err := auth.LoadSigningSecretFromEnv()
	if err != nil {
		sum := sha256.Sum256([]byte("plugin-ephemeral:" + digest))
		return prodruntime.SignHMACSHA256(sum[:], []byte(digest))
	}
	return prodruntime.SignHMACSHA256(secret, []byte(digest))
}
