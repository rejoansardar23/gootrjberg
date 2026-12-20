// Package f39 implements the production Gootrjberg feature module.
package f39

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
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
	TableName = "gootrjberg_desktop_agents_f39"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.standalone_desktop_application.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/standalone-desktop"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F39"
)

var allowedOSTargets = map[string]bool{
	"windows": true,
	"macos":   true,
	"linux":   true,
}

var allowedArches = map[string]bool{
	"amd64": true,
	"arm64": true,
}

var allowedKeychainBackends = map[string]bool{
	"macos_keychain":  true,
	"windows_credman": true,
	"linux_libsecret": true,
}

// CreateRequest defines the strict schema for registering a standalone desktop agent.
type CreateRequest struct {
	OSTarget        string   `json:"os_target"`
	Arch            string   `json:"arch"`
	WatchedFolders  []string `json:"watched_folders"`
	AirGapped       bool     `json:"air_gapped"`
	KeychainBackend string   `json:"keychain_backend"`
	SyncCursor      int64    `json:"sync_cursor"`
}

// UpdateRequest updates a standalone desktop agent record with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64    `json:"expected_version"`
	WatchedFolders  []string `json:"watched_folders,omitempty"`
	AirGapped       *bool    `json:"air_gapped,omitempty"`
	SyncCursor      int64    `json:"sync_cursor,omitempty"`
}

// Record persists standalone desktop application configuration and signed manifest metadata.
type Record struct {
	ID               string    `json:"id"`
	TenantID         string    `json:"tenant_id"`
	ActorID          string    `json:"actor_id"`
	Version          int64     `json:"version"`
	OSTarget         string    `json:"os_target"`
	Arch             string    `json:"arch"`
	WatchedFolders   []string  `json:"watched_folders"`
	AirGapped        bool      `json:"air_gapped"`
	CloudSyncEnabled bool      `json:"cloud_sync_enabled"`
	KeychainBackend  string    `json:"keychain_backend"`
	SyncCursor       int64     `json:"sync_cursor"`
	ManifestSHA256   string    `json:"manifest_sha256"`
	UpdaterSigHMAC   string    `json:"updater_sig_hmac"`
	DegradedMode     bool      `json:"degraded_mode"`
	LatencyMS        float64   `json:"latency_ms"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// Handler serves R01-F39 Standalone Desktop Application routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F39 with durable storage, auth guard, resilience, and CloudEvents.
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
	folders, err := validateCreateRequest(req)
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
	airGapped := req.AirGapped
	cloudSyncEnabled := !airGapped
	if degraded {
		airGapped = true
		cloudSyncEnabled = false
	}

	osTarget := strings.TrimSpace(req.OSTarget)
	arch := strings.TrimSpace(req.Arch)
	keychainBackend := strings.TrimSpace(req.KeychainBackend)

	manifestDigest := computeManifestSHA256(p.TenantID, osTarget, arch, keychainBackend, folders, airGapped, req.SyncCursor)
	updaterSig := signUpdaterHMAC(manifestDigest)

	now := time.Now().UTC()
	id := "f39-" + uuid.NewString()
	rec := Record{
		ID:               id,
		TenantID:         p.TenantID,
		ActorID:          p.ActorID,
		Version:          1,
		OSTarget:         osTarget,
		Arch:             arch,
		WatchedFolders:   folders,
		AirGapped:        airGapped,
		CloudSyncEnabled: cloudSyncEnabled,
		KeychainBackend:  keychainBackend,
		SyncCursor:       req.SyncCursor,
		ManifestSHA256:   manifestDigest,
		UpdaterSigHMAC:   updaterSig,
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
		Units:      int64(len(folders)),
		CostMicros: int64(len(folders)) * 2000,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"os_target":          rec.OSTarget,
		"arch":               rec.Arch,
		"air_gapped":         rec.AirGapped,
		"cloud_sync_enabled": rec.CloudSyncEnabled,
		"manifest_sha256":    rec.ManifestSHA256,
		"degraded_mode":      rec.DegradedMode,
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
	w.Header().Set("Cache-Control", "no-store")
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "desktop agent entry not found")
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
	w.Header().Set("Cache-Control", "no-store")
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
	if req.SyncCursor < 0 {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "sync_cursor must be >= 0")
		return
	}

	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "desktop agent entry not found")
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

	if req.WatchedFolders != nil {
		folders, err := validateWatchedFolders(req.WatchedFolders)
		if err != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
			return
		}
		rec.WatchedFolders = folders
	}
	if req.AirGapped != nil {
		rec.AirGapped = *req.AirGapped
		rec.CloudSyncEnabled = !rec.AirGapped
	}
	if req.SyncCursor > 0 {
		rec.SyncCursor = req.SyncCursor
	}

	degraded := h.res.IsDegraded(p.TenantID) || h.res.IsCircuitOpen(p.TenantID)
	rec.DegradedMode = degraded
	if degraded {
		rec.AirGapped = true
		rec.CloudSyncEnabled = false
	}

	rec.ManifestSHA256 = computeManifestSHA256(p.TenantID, rec.OSTarget, rec.Arch, rec.KeychainBackend, rec.WatchedFolders, rec.AirGapped, rec.SyncCursor)
	rec.UpdaterSigHMAC = signUpdaterHMAC(rec.ManifestSHA256)
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", "optimistic lock conflict")
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "desktop agent entry not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updated.Version
	w.Header().Set("Cache-Control", "no-store")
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "desktop agent entry not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func validateCreateRequest(req CreateRequest) ([]string, error) {
	osTarget := strings.TrimSpace(req.OSTarget)
	arch := strings.TrimSpace(req.Arch)
	keychain := strings.TrimSpace(req.KeychainBackend)

	if !allowedOSTargets[osTarget] {
		return nil, fmt.Errorf("os_target must be windows, macos, or linux")
	}
	if !allowedArches[arch] {
		return nil, fmt.Errorf("arch must be amd64 or arm64")
	}
	if !allowedKeychainBackends[keychain] {
		return nil, fmt.Errorf("keychain_backend must be macos_keychain, windows_credman, or linux_libsecret")
	}
	if req.SyncCursor < 0 {
		return nil, errors.New("sync_cursor must be >= 0")
	}
	return validateWatchedFolders(req.WatchedFolders)
}

func validateWatchedFolders(folders []string) ([]string, error) {
	if len(folders) == 0 {
		return nil, errors.New("watched_folders must contain at least one folder")
	}
	seen := make(map[string]bool, len(folders))
	out := make([]string, 0, len(folders))
	for _, raw := range folders {
		f := strings.TrimSpace(raw)
		if f == "" {
			return nil, errors.New("watched_folders entries must not be empty")
		}
		if strings.Contains(f, "..") {
			return nil, fmt.Errorf("watched_folders entry %q must not contain '..'", f)
		}
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	sort.Strings(out)
	return out, nil
}

func computeManifestSHA256(tenantID, osTarget, arch, keychain string, folders []string, airGapped bool, syncCursor int64) string {
	h := sha256.New()
	h.Write([]byte(tenantID + "|" + osTarget + "|" + arch + "|" + keychain + "|" + strconv.FormatBool(airGapped) + "|" + strconv.FormatInt(syncCursor, 10)))
	for _, f := range folders {
		h.Write([]byte("|"))
		h.Write([]byte(f))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func signUpdaterHMAC(manifestDigest string) string {
	secret, err := auth.LoadSigningSecretFromEnv()
	if err != nil {
		sum := sha256.Sum256([]byte("desktop-updater-ephemeral:" + manifestDigest))
		return prodruntime.SignHMACSHA256(sum[:], []byte(manifestDigest))
	}
	return prodruntime.SignHMACSHA256(secret, []byte(manifestDigest))
}
