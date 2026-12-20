// Package f33 implements the production Gootrjberg feature module.
package f33

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName is the durable SQL table for i18n override bundles.
	TableName = "gootrjberg_i18n_override_bundles_f33"
	// EventType is the CloudEvents v1.0 type emitted on mutations.
	EventType = "com.signet.r01.full_i18n_rtl_regional_compliance_pack.v1"
	// FeatureID identifies Feature 33.
	FeatureID = "R01-F33"
	// MaxGzipBytes enforces the 15KB compressed bundle SLA.
	MaxGzipBytes = 15360
)

const eventSource = "/api/v2/gootrjberg/i18n-pack"

var allowedComplianceRegions = map[string]bool{
	"GDPR":      true,
	"DPDP":      true,
	"CCPA":      true,
	"HIPAA":     true,
	"SOVEREIGN": true,
}

// I18nBundle represents a tenant-scoped i18n override bundle with RTL and compliance metadata.
type I18nBundle struct {
	ID               string            `json:"id"`
	TenantID         string            `json:"tenant_id"`
	ActorID          string            `json:"actor_id"`
	Locale           string            `json:"locale"`
	EffectiveLocale  string            `json:"effective_locale"`
	Direction        string            `json:"direction"`
	ComplianceRegion string            `json:"compliance_region"`
	Messages         map[string]string `json:"messages"`
	GzipBytes        int               `json:"gzip_bytes"`
	BundleSHA256     string            `json:"bundle_sha256"`
	DegradedMode     bool              `json:"degraded_mode"`
	LatencyMS        int64             `json:"latency_ms"`
	Version          int64             `json:"version"`
	CreatedAt        time.Time         `json:"created_at"`
	UpdatedAt        time.Time         `json:"updated_at"`
}

// CreateRequest validates an i18n override bundle creation payload.
type CreateRequest struct {
	Locale           string            `json:"locale"`
	ComplianceRegion string            `json:"compliance_region"`
	Messages         map[string]string `json:"messages"`
}

// UpdateRequest validates an i18n override bundle update payload with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion  int64             `json:"expected_version"`
	ComplianceRegion string            `json:"compliance_region,omitempty"`
	Messages         map[string]string `json:"messages,omitempty"`
}

// Handler serves R01-F33 CRUD endpoints for full i18n, RTL, and regional compliance packs.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler constructs a production-wired R01-F33 handler.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

func newRandomID(prefix string) string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return prefix + "-" + hex.EncodeToString(b[:])
}

func detectDirection(locale string) string {
	lower := strings.ToLower(strings.TrimSpace(locale))
	if strings.HasPrefix(lower, "ar") || strings.HasPrefix(lower, "he") || strings.HasPrefix(lower, "fa") || strings.HasPrefix(lower, "ur") {
		return "rtl"
	}
	return "ltr"
}

func hasBalancedICUBraces(s string) bool {
	depth := 0
	for _, ch := range s {
		switch ch {
		case '{':
			depth++
		case '}':
			depth--
			if depth < 0 {
				return false
			}
		}
	}
	return depth == 0
}

func validateMessages(msgs map[string]string) (string, string) {
	if len(msgs) == 0 {
		return "INVALID_MESSAGES", "messages must be a non-empty object"
	}
	for k, v := range msgs {
		if strings.TrimSpace(k) == "" {
			return "INVALID_MESSAGE_KEY", "message keys must be non-empty"
		}
		if !hasBalancedICUBraces(v) {
			return "UNBALANCED_ICU_BRACES", "unbalanced ICU braces in message for key " + k
		}
	}
	return "", ""
}

func canonicalMessagesJSON(msgs map[string]string) ([]byte, error) {
	keys := make([]string, 0, len(msgs))
	for k := range msgs {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		kb, err := json.Marshal(k)
		if err != nil {
			return nil, err
		}
		vb, err := json.Marshal(msgs[k])
		if err != nil {
			return nil, err
		}
		buf.Write(kb)
		buf.WriteByte(':')
		buf.Write(vb)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

func computeBundleMetrics(msgs map[string]string) (int, string, error) {
	canonical, err := canonicalMessagesJSON(msgs)
	if err != nil {
		return 0, "", err
	}
	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	if _, err := gw.Write(canonical); err != nil {
		_ = gw.Close()
		return 0, "", err
	}
	if err := gw.Close(); err != nil {
		return 0, "", err
	}
	sum := sha256.Sum256(canonical)
	return len(gzBuf.Bytes()), hex.EncodeToString(sum[:]), nil
}

func resolveEffectiveLocale(locale string, degraded bool) (string, string) {
	if degraded {
		return "en-US", "ltr"
	}
	return locale, detectDirection(locale)
}

func isValidComplianceRegion(region string) bool {
	return allowedComplianceRegions[region]
}

// ServeCreate creates a tenant-scoped i18n override bundle.
func (h *Handler) ServeCreate(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	w.Header().Set("Cache-Control", "no-store")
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
	locale := strings.TrimSpace(req.Locale)
	if locale == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_LOCALE", "locale is required")
		return
	}
	region := strings.ToUpper(strings.TrimSpace(req.ComplianceRegion))
	if !isValidComplianceRegion(region) {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_COMPLIANCE_REGION", "compliance_region must be one of GDPR, DPDP, CCPA, HIPAA, SOVEREIGN")
		return
	}
	if code, msg := validateMessages(req.Messages); code != "" {
		prodruntime.WriteError(w, http.StatusBadRequest, code, msg)
		return
	}

	gzipBytes, bundleSHA, err := computeBundleMetrics(req.Messages)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "COMPRESSION_FAILED", err.Error())
		return
	}
	if gzipBytes > MaxGzipBytes {
		prodruntime.WriteError(w, http.StatusBadRequest, "BUNDLE_TOO_LARGE", "compressed messages exceed 15KB SLA limit")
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

	id := newRandomID("f33")
	now := time.Now().UTC()
	degraded := h.res.IsCircuitOpen(p.TenantID) || h.res.IsDegraded(p.TenantID)
	effectiveLocale, direction := resolveEffectiveLocale(locale, degraded)
	bundle := I18nBundle{
		ID:               id,
		TenantID:         p.TenantID,
		ActorID:          p.ActorID,
		Locale:           locale,
		EffectiveLocale:  effectiveLocale,
		Direction:        direction,
		ComplianceRegion: region,
		Messages:         req.Messages,
		GzipBytes:        gzipBytes,
		BundleSHA256:     bundleSHA,
		DegradedMode:     degraded,
		LatencyMS:        time.Since(start).Milliseconds(),
		Version:          1,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, bundle)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "PERSIST_FAILED", err.Error())
		return
	}
	bundle.Version = row.Version
	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    newRandomID("use"),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      1,
		CostMicros: 10,
		TraceID:    id,
		CreatedAt:  now,
	})
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent(newRandomID("ev"), eventSource, EventType, id, p.TenantID, map[string]any{
		"id":                bundle.ID,
		"locale":            bundle.Locale,
		"effective_locale":  bundle.EffectiveLocale,
		"direction":         bundle.Direction,
		"compliance_region": bundle.ComplianceRegion,
		"gzip_bytes":        bundle.GzipBytes,
		"bundle_sha256":     bundle.BundleSHA256,
		"degraded_mode":     bundle.DegradedMode,
		"version":           bundle.Version,
	}))
	respBytes, _ := json.Marshal(bundle)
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
	prodruntime.WriteJSON(w, http.StatusCreated, bundle)
}

// ServeList lists tenant-scoped i18n override bundles.
func (h *Handler) ServeList(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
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
	items := make([]I18nBundle, 0, len(rows))
	for _, row := range rows {
		var bundle I18nBundle
		if json.Unmarshal(row.Payload, &bundle) == nil {
			bundle.Version = row.Version
			items = append(items, bundle)
		}
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"feature_id": FeatureID,
		"tenant_id":  p.TenantID,
		"count":      len(items),
		"items":      items,
	})
}

// ServeGet returns a single tenant-scoped i18n override bundle.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Cache-Control", "no-store")
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "i18n bundle not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var bundle I18nBundle
	_ = json.Unmarshal(row.Payload, &bundle)
	bundle.Version = row.Version
	prodruntime.WriteJSON(w, http.StatusOK, bundle)
}

// ServeUpdate updates an i18n override bundle with optimistic version locking.
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request, id string) {
	start := time.Now()
	w.Header().Set("Cache-Control", "no-store")
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	var req UpdateRequest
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "i18n bundle not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var bundle I18nBundle
	_ = json.Unmarshal(existing.Payload, &bundle)

	if strings.TrimSpace(req.ComplianceRegion) != "" {
		region := strings.ToUpper(strings.TrimSpace(req.ComplianceRegion))
		if !isValidComplianceRegion(region) {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_COMPLIANCE_REGION", "compliance_region must be one of GDPR, DPDP, CCPA, HIPAA, SOVEREIGN")
			return
		}
		bundle.ComplianceRegion = region
	}
	if req.Messages != nil {
		if code, msg := validateMessages(req.Messages); code != "" {
			prodruntime.WriteError(w, http.StatusBadRequest, code, msg)
			return
		}
		gzipBytes, bundleSHA, err := computeBundleMetrics(req.Messages)
		if err != nil {
			prodruntime.WriteError(w, http.StatusInternalServerError, "COMPRESSION_FAILED", err.Error())
			return
		}
		if gzipBytes > MaxGzipBytes {
			prodruntime.WriteError(w, http.StatusBadRequest, "BUNDLE_TOO_LARGE", "compressed messages exceed 15KB SLA limit")
			return
		}
		bundle.Messages = req.Messages
		bundle.GzipBytes = gzipBytes
		bundle.BundleSHA256 = bundleSHA
	}

	degraded := h.res.IsCircuitOpen(p.TenantID) || h.res.IsDegraded(p.TenantID)
	effectiveLocale, direction := resolveEffectiveLocale(bundle.Locale, degraded)
	bundle.EffectiveLocale = effectiveLocale
	bundle.Direction = direction
	bundle.DegradedMode = degraded
	bundle.LatencyMS = time.Since(start).Milliseconds()
	bundle.UpdatedAt = time.Now().UTC()

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, bundle)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "i18n bundle not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "UPDATE_FAILED", err.Error())
		return
	}
	bundle.Version = updated.Version
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent(newRandomID("ev"), eventSource, EventType, id, p.TenantID, map[string]any{
		"id":                bundle.ID,
		"locale":            bundle.Locale,
		"effective_locale":  bundle.EffectiveLocale,
		"direction":         bundle.Direction,
		"compliance_region": bundle.ComplianceRegion,
		"gzip_bytes":        bundle.GzipBytes,
		"bundle_sha256":     bundle.BundleSHA256,
		"degraded_mode":     bundle.DegradedMode,
		"version":           bundle.Version,
	}))
	prodruntime.WriteJSON(w, http.StatusOK, bundle)
}

// ServeDelete soft-deletes a tenant-scoped i18n override bundle.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Cache-Control", "no-store")
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "i18n bundle not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "DELETE_FAILED", err.Error())
		return
	}
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent(newRandomID("ev"), eventSource, EventType, id, p.TenantID, map[string]any{"id": id, "deleted": true}))
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": id, "deleted": true})
}
