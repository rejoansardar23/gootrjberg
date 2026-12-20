// Package f38 implements the production Gootrjberg feature module.
package f38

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
	TableName = "gootrjberg_standalone_web_workspaces_f38"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.standalone_web_application.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/standalone-web"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F38"
)

var allowedRoutes = map[string]bool{
	"/studio":    true,
	"/templates": true,
	"/jobs":      true,
	"/webhooks":  true,
	"/metrics":   true,
}

var allowedAuthModes = map[string]bool{
	"oidc":     true,
	"saml":     true,
	"passkeys": true,
	"api_key":  true,
}

var allowedWCAGProfiles = map[string]bool{
	"AA":  true,
	"AAA": true,
}

// CreateRequest defines the strict schema for creating a standalone web application workspace.
type CreateRequest struct {
	WorkspaceName string            `json:"workspace_name"`
	EnabledRoutes []string          `json:"enabled_routes"`
	AuthModes     []string          `json:"auth_modes"`
	WCAGProfile   string            `json:"wcag_profile,omitempty"`
	ThemeTokens   map[string]string `json:"theme_tokens,omitempty"`
}

// UpdateRequest defines the strict optimistic-locking update schema for a standalone web workspace.
type UpdateRequest struct {
	ExpectedVersion int64             `json:"expected_version"`
	WorkspaceName   string            `json:"workspace_name,omitempty"`
	EnabledRoutes   []string          `json:"enabled_routes,omitempty"`
	AuthModes       []string          `json:"auth_modes,omitempty"`
	WCAGProfile     string            `json:"wcag_profile,omitempty"`
	ThemeTokens     map[string]string `json:"theme_tokens,omitempty"`
}

// Record represents a durable standalone web application workspace configuration.
type Record struct {
	ID                  string            `json:"id"`
	TenantID            string            `json:"tenant_id"`
	ActorID             string            `json:"actor_id"`
	Version             int64             `json:"version"`
	WorkspaceName       string            `json:"workspace_name"`
	EnabledRoutes       []string          `json:"enabled_routes"`
	AuthModes           []string          `json:"auth_modes"`
	WCAGProfile         string            `json:"wcag_profile"`
	ThemeTokens         map[string]string `json:"theme_tokens,omitempty"`
	ShellManifestSHA256 string            `json:"shell_manifest_sha256"`
	OptimisticMutations bool              `json:"optimistic_mutations"`
	DegradedBanner      bool              `json:"degraded_banner"`
	DegradedMode        bool              `json:"degraded_mode"`
	LatencyMS           float64           `json:"latency_ms"`
	CreatedAt           time.Time         `json:"created_at"`
	UpdatedAt           time.Time         `json:"updated_at"`
}

// Handler serves R01-F38 Standalone Web Application endpoints.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F38 with durable persistence, centralized auth, resilience, and CloudEvents.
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
	workspaceName := strings.TrimSpace(req.WorkspaceName)
	wcagProfile := normalizeWCAGProfile(req.WCAGProfile)
	if err := validateWorkspace(workspaceName, req.EnabledRoutes, req.AuthModes, wcagProfile); err != nil {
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
	normRoutes := normalizeStrings(req.EnabledRoutes)
	normAuthModes := normalizeStrings(req.AuthModes)
	normTokens := normalizeThemeTokens(req.ThemeTokens)
	manifestDigest := computeShellManifestSHA256(p.TenantID, workspaceName, normRoutes, normAuthModes, wcagProfile, normTokens)

	now := time.Now().UTC()
	id := "f38-" + uuid.NewString()
	rec := Record{
		ID:                  id,
		TenantID:            p.TenantID,
		ActorID:             p.ActorID,
		Version:             1,
		WorkspaceName:       workspaceName,
		EnabledRoutes:       normRoutes,
		AuthModes:           normAuthModes,
		WCAGProfile:         wcagProfile,
		ThemeTokens:         normTokens,
		ShellManifestSHA256: manifestDigest,
		OptimisticMutations: !degraded,
		DegradedBanner:      degraded,
		DegradedMode:        degraded,
		LatencyMS:           float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:           now,
		UpdatedAt:           now,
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

	units := int64(len(normRoutes) + len(normAuthModes))
	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      units,
		CostMicros: units * 1000,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"workspace_name":        rec.WorkspaceName,
		"wcag_profile":          rec.WCAGProfile,
		"enabled_routes":        rec.EnabledRoutes,
		"auth_modes":            rec.AuthModes,
		"shell_manifest_sha256": rec.ShellManifestSHA256,
		"degraded_mode":         rec.DegradedMode,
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "standalone web workspace not found")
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "standalone web workspace not found")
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

	if strings.TrimSpace(req.WorkspaceName) != "" {
		rec.WorkspaceName = strings.TrimSpace(req.WorkspaceName)
	}
	if len(req.EnabledRoutes) > 0 {
		rec.EnabledRoutes = normalizeStrings(req.EnabledRoutes)
	}
	if len(req.AuthModes) > 0 {
		rec.AuthModes = normalizeStrings(req.AuthModes)
	}
	if strings.TrimSpace(req.WCAGProfile) != "" {
		rec.WCAGProfile = normalizeWCAGProfile(req.WCAGProfile)
	}
	if req.ThemeTokens != nil {
		rec.ThemeTokens = normalizeThemeTokens(req.ThemeTokens)
	}

	if err := validateWorkspace(rec.WorkspaceName, rec.EnabledRoutes, rec.AuthModes, rec.WCAGProfile); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}

	degraded := h.res.IsDegraded(p.TenantID) || h.res.IsCircuitOpen(p.TenantID)
	rec.ShellManifestSHA256 = computeShellManifestSHA256(p.TenantID, rec.WorkspaceName, rec.EnabledRoutes, rec.AuthModes, rec.WCAGProfile, rec.ThemeTokens)
	rec.OptimisticMutations = !degraded
	rec.DegradedBanner = degraded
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "standalone web workspace not found")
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "standalone web workspace not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func normalizeWCAGProfile(profile string) string {
	trimmed := strings.TrimSpace(profile)
	if trimmed == "" {
		return "AA"
	}
	return trimmed
}

func validateWorkspace(workspaceName string, routes, authModes []string, wcagProfile string) error {
	if strings.TrimSpace(workspaceName) == "" {
		return errors.New("workspace_name is required")
	}
	if len(routes) == 0 {
		return errors.New("enabled_routes must include at least one allowed route")
	}
	for _, route := range routes {
		trimmed := strings.TrimSpace(route)
		if !allowedRoutes[trimmed] {
			return fmt.Errorf("route %q is not allowed in standalone web application", trimmed)
		}
	}
	if len(authModes) == 0 {
		return errors.New("auth_modes must include at least one allowed auth mode")
	}
	for _, mode := range authModes {
		trimmed := strings.TrimSpace(mode)
		if !allowedAuthModes[trimmed] {
			return fmt.Errorf("auth_mode %q is not allowed in standalone web application", trimmed)
		}
	}
	if !allowedWCAGProfiles[wcagProfile] {
		return fmt.Errorf("wcag_profile %q must be AA or AAA", wcagProfile)
	}
	return nil
}

func normalizeStrings(vals []string) []string {
	seen := make(map[string]struct{}, len(vals))
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		t := strings.TrimSpace(v)
		if _, ok := seen[t]; !ok {
			seen[t] = struct{}{}
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

func normalizeThemeTokens(tokens map[string]string) map[string]string {
	if len(tokens) == 0 {
		return nil
	}
	out := make(map[string]string, len(tokens))
	for k, v := range tokens {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		out[key] = strings.TrimSpace(v)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func computeShellManifestSHA256(tenantID, workspaceName string, routes, authModes []string, wcagProfile string, tokens map[string]string) string {
	h := sha256.New()
	h.Write([]byte(tenantID + "|" + strings.TrimSpace(workspaceName) + "|" + wcagProfile))
	h.Write([]byte("|routes:"))
	for _, route := range routes {
		h.Write([]byte(route))
		h.Write([]byte(","))
	}
	h.Write([]byte("|auth:"))
	for _, mode := range authModes {
		h.Write([]byte(mode))
		h.Write([]byte(","))
	}
	if len(tokens) > 0 {
		keys := make([]string, 0, len(tokens))
		for k := range tokens {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		h.Write([]byte("|tokens:"))
		for _, k := range keys {
			h.Write([]byte(k))
			h.Write([]byte("="))
			h.Write([]byte(tokens[k]))
			h.Write([]byte(";"))
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}
