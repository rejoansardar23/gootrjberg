// Package f37 implements the production Gootrjberg feature module.
package f37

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
	TableName = "gootrjberg_ecosystem_federation_links_f37"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.cross_org_federated_sharing_data_marketplace.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/federation-sharing"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID         = "R01-F37"
	defaultTTLSeconds = int64(3600)
	minTTLSeconds     = int64(60)
	maxTTLSeconds     = int64(86400)
)

var allowedNegotiatedCaps = map[string]bool{
	"read:manifest":    true,
	"read:artifact":    true,
	"verify:signature": true,
	"subscribe:events": true,
}

// CreateRequest defines the strict schema for establishing a cross-org federation link.
type CreateRequest struct {
	PartnerOrgID   string   `json:"partner_org_id"`
	DatasetRef     string   `json:"dataset_ref"`
	NegotiatedCaps []string `json:"negotiated_caps"`
	TTLSeconds     int64    `json:"ttl_seconds"`
}

// UpdateRequest defines the strict optimistic-locking update schema for a federation link.
type UpdateRequest struct {
	ExpectedVersion int64    `json:"expected_version"`
	NegotiatedCaps  []string `json:"negotiated_caps,omitempty"`
	TTLSeconds      int64    `json:"ttl_seconds,omitempty"`
}

// Record represents a durable cross-org federated sharing link.
type Record struct {
	ID                  string    `json:"id"`
	TenantID            string    `json:"tenant_id"`
	ActorID             string    `json:"actor_id"`
	Version             int64     `json:"version"`
	PartnerOrgID        string    `json:"partner_org_id"`
	DatasetRef          string    `json:"dataset_ref"`
	NegotiatedCaps      []string  `json:"negotiated_caps"`
	EffectiveCaps       []string  `json:"effective_caps"`
	TTLSeconds          int64     `json:"ttl_seconds"`
	ExpiresAt           time.Time `json:"expires_at"`
	HandshakeSHA256     string    `json:"handshake_sha256"`
	FederationTokenHMAC string    `json:"federation_token_hmac"`
	DegradedMode        bool      `json:"degraded_mode"`
	CreatedAt           time.Time `json:"created_at"`
	UpdatedAt           time.Time `json:"updated_at"`
}

// Handler serves R01-F37 Cross-Org Federated Sharing & Data Marketplace endpoints.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F37 with durable persistence, centralized auth, resilience, and CloudEvents.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

// ServeCreate implements the ServeCreate contract for this production package.
func (h *Handler) ServeCreate(w http.ResponseWriter, r *http.Request) {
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
	partnerOrgID := strings.TrimSpace(req.PartnerOrgID)
	datasetRef := strings.TrimSpace(req.DatasetRef)
	ttlSeconds := req.TTLSeconds
	if ttlSeconds == 0 {
		ttlSeconds = defaultTTLSeconds
	}
	if err := validateCreate(p.TenantID, partnerOrgID, datasetRef, req.NegotiatedCaps, ttlSeconds); err != nil {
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

	normCaps := normalizeCaps(req.NegotiatedCaps)
	degraded := h.res.IsDegraded(p.TenantID) || h.res.IsCircuitOpen(p.TenantID)
	effectiveCaps := normCaps
	if degraded {
		effectiveCaps = []string{"verify:signature"}
	}

	now := time.Now().UTC()
	expiresAt := now.Add(time.Duration(ttlSeconds) * time.Second)
	handshakeDigest := computeHandshakeSHA256(p.TenantID, partnerOrgID, datasetRef, effectiveCaps, ttlSeconds)
	tokenHMAC := signFederationTokenHMAC(handshakeDigest)

	id := "f37-" + uuid.NewString()
	rec := Record{
		ID:                  id,
		TenantID:            p.TenantID,
		ActorID:             p.ActorID,
		Version:             1,
		PartnerOrgID:        partnerOrgID,
		DatasetRef:          datasetRef,
		NegotiatedCaps:      normCaps,
		EffectiveCaps:       effectiveCaps,
		TTLSeconds:          ttlSeconds,
		ExpiresAt:           expiresAt,
		HandshakeSHA256:     handshakeDigest,
		FederationTokenHMAC: tokenHMAC,
		DegradedMode:        degraded,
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

	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      int64(len(effectiveCaps)),
		CostMicros: int64(len(effectiveCaps)) * 1200,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"partner_org_id":   rec.PartnerOrgID,
		"dataset_ref":      rec.DatasetRef,
		"effective_caps":   rec.EffectiveCaps,
		"ttl_seconds":      rec.TTLSeconds,
		"handshake_sha256": rec.HandshakeSHA256,
		"degraded_mode":    rec.DegradedMode,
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "federation link not found")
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "federation link not found")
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
	if len(req.NegotiatedCaps) > 0 {
		if err := validateCaps(req.NegotiatedCaps); err != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
			return
		}
		rec.NegotiatedCaps = normalizeCaps(req.NegotiatedCaps)
	}
	if req.TTLSeconds != 0 {
		if err := validateTTL(req.TTLSeconds); err != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
			return
		}
		rec.TTLSeconds = req.TTLSeconds
	}

	degraded := h.res.IsDegraded(p.TenantID) || h.res.IsCircuitOpen(p.TenantID)
	rec.DegradedMode = degraded
	if degraded {
		rec.EffectiveCaps = []string{"verify:signature"}
	} else {
		rec.EffectiveCaps = rec.NegotiatedCaps
	}

	now := time.Now().UTC()
	rec.ExpiresAt = now.Add(time.Duration(rec.TTLSeconds) * time.Second)
	rec.HandshakeSHA256 = computeHandshakeSHA256(p.TenantID, rec.PartnerOrgID, rec.DatasetRef, rec.EffectiveCaps, rec.TTLSeconds)
	rec.FederationTokenHMAC = signFederationTokenHMAC(rec.HandshakeSHA256)
	rec.UpdatedAt = now
	rec.Version = req.ExpectedVersion + 1

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", "optimistic lock conflict")
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "federation link not found")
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "federation link not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func validateCreate(tenantID, partnerOrgID, datasetRef string, caps []string, ttlSeconds int64) error {
	if partnerOrgID == "" {
		return errors.New("partner_org_id is required")
	}
	if partnerOrgID == strings.TrimSpace(tenantID) {
		return errors.New("partner_org_id must not equal caller tenant_id (self-federation is forbidden)")
	}
	if datasetRef == "" {
		return errors.New("dataset_ref is required")
	}
	if err := validateCaps(caps); err != nil {
		return err
	}
	return validateTTL(ttlSeconds)
}

func validateCaps(caps []string) error {
	if len(caps) == 0 {
		return errors.New("negotiated_caps must include at least one allowed capability")
	}
	for _, c := range caps {
		trimmed := strings.TrimSpace(c)
		if !allowedNegotiatedCaps[trimmed] {
			return fmt.Errorf("capability %q is not allowed for federated sharing", trimmed)
		}
	}
	return nil
}

func validateTTL(ttlSeconds int64) error {
	if ttlSeconds < minTTLSeconds || ttlSeconds > maxTTLSeconds {
		return fmt.Errorf("ttl_seconds must be between %d and %d", minTTLSeconds, maxTTLSeconds)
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

func computeHandshakeSHA256(tenantID, partnerOrgID, datasetRef string, caps []string, ttlSeconds int64) string {
	h := sha256.New()
	h.Write([]byte(strings.TrimSpace(tenantID) + "|" + strings.TrimSpace(partnerOrgID) + "|" + strings.TrimSpace(datasetRef) + "|" + strconv.FormatInt(ttlSeconds, 10)))
	for _, c := range caps {
		h.Write([]byte("|"))
		h.Write([]byte(c))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func signFederationTokenHMAC(handshakeDigest string) string {
	secret, err := auth.LoadSigningSecretFromEnv()
	if err != nil {
		sum := sha256.Sum256([]byte("federation-ephemeral:" + handshakeDigest))
		return prodruntime.SignHMACSHA256(sum[:], []byte(handshakeDigest))
	}
	return prodruntime.SignHMACSHA256(secret, []byte(handshakeDigest))
}
