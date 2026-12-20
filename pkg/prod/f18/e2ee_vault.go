// Package f18 implements the production Gootrjberg feature module.
package f18

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName is the normalized SQL table for R01-F18 E2EE vault audit entries.
	TableName = "gootrjberg_security_audit_ledger_f18"
	// EventType is the CloudEvents v1.0 type for R01-F18.
	EventType = "com.signet.r01.r08_zero_knowledge_e2ee_sensitive_vault_mode.v1"
	// FeatureID identifies Feature 18.
	FeatureID = "R01-F18"
)

// CreateVaultEntryRequest stores a sensitive secret payload encrypted via AES-256-GCM.
// Plaintext is NEVER persisted or echoed back in HTTP responses.
type CreateVaultEntryRequest struct {
	VaultLabel string `json:"vault_label"`
	Plaintext  string `json:"plaintext"`
	Relation   string `json:"relation,omitempty"`
}

// UpdateVaultEntryRequest rotates/updates encrypted vault metadata with optimistic locking.
type UpdateVaultEntryRequest struct {
	ExpectedVersion int64  `json:"expected_version"`
	VaultLabel      string `json:"vault_label,omitempty"`
	Plaintext       string `json:"plaintext,omitempty"`
	Relation        string `json:"relation,omitempty"`
}

// VaultAuditRecord is persisted in gootrjberg_security_audit_ledger_f18 (zero plaintext stored).
type VaultAuditRecord struct {
	ID              string    `json:"id"`
	TenantID        string    `json:"tenant_id"`
	ActorID         string    `json:"actor_id"`
	VaultLabel      string    `json:"vault_label"`
	Relation        string    `json:"relation"`
	CipherAlg       string    `json:"cipher_alg"`
	CiphertextB64   string    `json:"ciphertext_b64"`
	PlaintextSHA256 string    `json:"plaintext_sha256"`
	PrevHash        string    `json:"prev_hash"`
	EntryHash       string    `json:"entry_hash"`
	DecisionLatency float64   `json:"decision_latency_ms"`
	Version         int64     `json:"version"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// Handler serves R01-F18 Zero-Knowledge E2EE Sensitive Vault Mode routes.
type Handler struct {
	store     *db.DurableStore
	guard     *auth.Guard
	res       *prodruntime.TenantResilience
	events    *prodruntime.EventRing
	masterKey []byte
}

// NewHandler wires R01-F18 with AES-256-GCM master key bytes derived from validated env secret.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing, masterKey []byte) *Handler {
	return &Handler{
		store:     store,
		guard:     guard,
		res:       res,
		events:    events,
		masterKey: append([]byte(nil), masterKey...),
	}
}

// ServeCreate encrypts the submitted plaintext via AES-256-GCM, chains the SHA-256 audit hash, and discards plaintext.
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

	var req CreateVaultEntryRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	if strings.TrimSpace(req.VaultLabel) == "" || req.Plaintext == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_FAILED", "vault_label and plaintext are required")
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

	tenantKey := deriveTenantKey(h.masterKey, p.TenantID)
	ciphertext, err := prodruntime.EncryptAES256GCM(tenantKey, []byte(req.Plaintext))
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ENCRYPT_FAILED", err.Error())
		return
	}
	ptHashBytes := sha256.Sum256([]byte(req.Plaintext))
	ptHash := hex.EncodeToString(ptHashBytes[:])

	prevHash := "genesis"
	if existingRows, err := h.store.ListRows(r.Context(), TableName, p.TenantID); err == nil && len(existingRows) > 0 {
		var latest VaultAuditRecord
		if json.Unmarshal(existingRows[0].Payload, &latest) == nil && latest.EntryHash != "" {
			prevHash = latest.EntryHash
		}
	}

	rel := strings.TrimSpace(req.Relation)
	if rel == "" {
		rel = "owner"
	}
	id := "f18-" + uuid.NewString()
	now := time.Now().UTC()
	entryHash := computeChainHash(prevHash, p.TenantID, id, ptHash, ciphertext)
	rec := VaultAuditRecord{
		ID:              id,
		TenantID:        p.TenantID,
		ActorID:         p.ActorID,
		VaultLabel:      strings.TrimSpace(req.VaultLabel),
		Relation:        rel,
		CipherAlg:       "AES-256-GCM",
		CiphertextB64:   ciphertext,
		PlaintextSHA256: ptHash,
		PrevHash:        prevHash,
		EntryHash:       entryHash,
		DecisionLatency: float64(time.Since(start).Microseconds()) / 1000.0,
		Version:         1,
		CreatedAt:       now,
		UpdatedAt:       now,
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
		Units:      1,
		CostMicros: 250,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), "/api/v2/gootrjberg/e2ee-vault", EventType, id, p.TenantID, map[string]any{
		"vault_label": rec.VaultLabel,
		"cipher_alg":  rec.CipherAlg,
		"entry_hash":  rec.EntryHash,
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

// ServeList lists tenant-scoped encrypted vault audit entries (never returning plaintext).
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
	items := make([]VaultAuditRecord, 0, len(rows))
	for _, row := range rows {
		var rec VaultAuditRecord
		if err := json.Unmarshal(row.Payload, &rec); err == nil {
			rec.Version = row.Version
			items = append(items, rec)
		}
	}
	units, cost := h.store.TotalUsage(r.Context(), p.TenantID, FeatureID)
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"tenant_id":         p.TenantID,
		"cipher_alg":        "AES-256-GCM",
		"usage_units":       units,
		"total_cost_micros": cost,
		"items":             items,
	})
}

// ServeGet returns a single tenant-scoped encrypted vault audit entry.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "vault entry not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var rec VaultAuditRecord
	if err := json.Unmarshal(row.Payload, &rec); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "DECODE_FAILED", err.Error())
		return
	}
	rec.Version = row.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeUpdate rotates ciphertext or metadata with optimistic locking.
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	var req UpdateVaultEntryRequest
	if _, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	if req.ExpectedVersion <= 0 {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_FAILED", "expected_version > 0 is required")
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "vault entry not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var rec VaultAuditRecord
	if err := json.Unmarshal(row.Payload, &rec); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "DECODE_FAILED", err.Error())
		return
	}
	if strings.TrimSpace(req.VaultLabel) != "" {
		rec.VaultLabel = strings.TrimSpace(req.VaultLabel)
	}
	if strings.TrimSpace(req.Relation) != "" {
		rec.Relation = strings.TrimSpace(req.Relation)
	}
	if req.Plaintext != "" {
		ct, encErr := prodruntime.EncryptAES256GCM(deriveTenantKey(h.masterKey, p.TenantID), []byte(req.Plaintext))
		if encErr != nil {
			prodruntime.WriteError(w, http.StatusInternalServerError, "ENCRYPT_FAILED", encErr.Error())
			return
		}
		ptHashBytes := sha256.Sum256([]byte(req.Plaintext))
		rec.CiphertextB64 = ct
		rec.PlaintextSHA256 = hex.EncodeToString(ptHashBytes[:])
		rec.PrevHash = rec.EntryHash
		rec.EntryHash = computeChainHash(rec.PrevHash, p.TenantID, id, rec.PlaintextSHA256, rec.CiphertextB64)
	}
	rec.UpdatedAt = time.Now().UTC()

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "UPDATE_FAILED", err.Error())
		return
	}
	rec.Version = updated.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeDelete soft-deletes a vault entry without refunding immutable usage ledger entries.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "vault entry not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "DELETE_FAILED", err.Error())
		return
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"deleted":                true,
		"id":                     id,
		"usage_ledger_preserved": true,
	})
}

// ServeEvents streams CloudEvents v1.0 audit events for a tenant-scoped vault entry.
func (h *Handler) ServeEvents(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if _, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "vault entry not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	evs := h.events.List(p.TenantID, id, strings.TrimSpace(r.Header.Get("Last-Event-ID")))
	prodruntime.WriteSSE(w, evs)
}

func deriveTenantKey(masterKey []byte, tenantID string) []byte {
	sum := sha256.Sum256(append(append([]byte(nil), masterKey...), []byte("\x00"+tenantID)...))
	return sum[:]
}

func computeChainHash(prevHash, tenantID, id, ptHash, ciphertext string) string {
	sum := sha256.Sum256([]byte(prevHash + "|" + tenantID + "|" + id + "|" + ptHash + "|" + ciphertext))
	return hex.EncodeToString(sum[:])
}
