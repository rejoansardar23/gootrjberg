// Package f26 implements the production Gootrjberg feature module.
package f26

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName is the durable SQL table for branded email edge delivery logs.
	TableName = "gootrjberg_comms_delivery_log_f26"
	// EventType is the CloudEvents v1.0 type emitted on mutations.
	EventType = "com.signet.r01.r25_branded_email_edge_inbound_reply_pipe.v1"
	// FeatureID identifies Feature 26.
	FeatureID = "R01-F26"

	signingSecretEnv = "GOOTRJBERG_PROD_SIGNING_SECRET" //#nosec G101 -- env var name, not a secret
	eventSource      = "/api/v2/gootrjberg/email-edge"
)

var validMTASTSModes = map[string]bool{
	"enforce": true,
	"testing": true,
}

// DeliveryRecord represents a tenant-scoped branded email edge dispatch and inbound reply pipe record.
type DeliveryRecord struct {
	ID             string    `json:"id"`
	TenantID       string    `json:"tenant_id"`
	ActorID        string    `json:"actor_id"`
	FromDomain     string    `json:"from_domain"`
	Recipient      string    `json:"recipient"`
	Subject        string    `json:"subject"`
	MTASTSMode     string    `json:"mta_sts_mode"`
	DKIMSigHex     string    `json:"dkim_sig_hex"`
	ReplyPipeToken string    `json:"reply_pipe_token"`
	Status         string    `json:"status"`
	DegradedMode   bool      `json:"degraded_mode"`
	LatencyMS      float64   `json:"latency_ms"`
	Version        int64     `json:"version"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// CreateDeliveryRequest validates a branded email delivery creation payload.
type CreateDeliveryRequest struct {
	FromDomain string `json:"from_domain"`
	Recipient  string `json:"recipient"`
	Subject    string `json:"subject"`
	MTASTSMode string `json:"mta_sts_mode,omitempty"`
	Status     string `json:"status,omitempty"`
}

// UpdateDeliveryRequest validates a delivery record update payload with optimistic locking.
type UpdateDeliveryRequest struct {
	ExpectedVersion int64  `json:"expected_version"`
	FromDomain      string `json:"from_domain,omitempty"`
	Recipient       string `json:"recipient,omitempty"`
	Subject         string `json:"subject,omitempty"`
	MTASTSMode      string `json:"mta_sts_mode,omitempty"`
	Status          string `json:"status,omitempty"`
}

// Handler serves R01-F26 branded email edge and inbound reply pipe CRUD endpoints.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler constructs a production-wired R01-F26 handler.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

func validateFromDomain(raw string) (string, bool) {
	d := strings.TrimSpace(raw)
	if d == "" || !strings.Contains(d, ".") || strings.Contains(d, "..") || strings.ContainsAny(d, " \t\r\n") {
		return "", false
	}
	return d, true
}

func validateRecipient(raw string) (string, bool) {
	addr := strings.TrimSpace(raw)
	if addr == "" || !strings.Contains(addr, "@") || strings.ContainsAny(addr, " \t\r\n") {
		return "", false
	}
	return addr, true
}

func validateMTASTSMode(raw string) (string, bool) {
	mode := strings.ToLower(strings.TrimSpace(raw))
	if mode == "" {
		return "enforce", true
	}
	if !validMTASTSModes[mode] {
		return "", false
	}
	return mode, true
}

func signEnvelope(secret []byte, tenantID, fromDomain, recipient, subject string) (sigHex, replyToken string) {
	canonical := tenantID + "|" + fromDomain + "|" + recipient + "|" + subject
	sigHex = prodruntime.SignHMACSHA256(secret, []byte(canonical))
	replyToken = "reply_" + sigHex[:16]
	return sigHex, replyToken
}

func loadSigningSecret() (string, bool) {
	secret := strings.TrimSpace(os.Getenv(signingSecretEnv))
	if secret == "" {
		return "", false
	}
	return secret, true
}

// ServeCreate validates, signs, and persists a branded email edge delivery log record.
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

	var req CreateDeliveryRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	fromDomain, ok := validateFromDomain(req.FromDomain)
	if !ok {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_FROM_DOMAIN", "from_domain must be non-empty, contain ., and exclude .. or whitespace")
		return
	}
	recipient, ok := validateRecipient(req.Recipient)
	if !ok {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_RECIPIENT", "recipient must contain @ and exclude whitespace")
		return
	}
	subject := strings.TrimSpace(req.Subject)
	if subject == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_SUBJECT", "subject is required")
		return
	}
	mtaSTSMode, ok := validateMTASTSMode(req.MTASTSMode)
	if !ok {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_MTA_STS_MODE", "mta_sts_mode must be enforce or testing")
		return
	}
	status := strings.ToLower(strings.TrimSpace(req.Status))
	if status == "" {
		status = "queued"
	}
	if status != "queued" && status != "delivered" && status != "bounced" && status != "replied" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_STATUS", "status must be queued, delivered, bounced, or replied")
		return
	}

	secret, ok := loadSigningSecret()
	if !ok {
		prodruntime.WriteError(w, http.StatusServiceUnavailable, "SIGNING_SECRET_UNSET", signingSecretEnv+" must be configured")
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

	dkimSigHex, replyPipeToken := signEnvelope([]byte(secret), p.TenantID, fromDomain, recipient, subject)
	id := "f26-" + uuid.NewString()
	now := time.Now().UTC()
	rec := DeliveryRecord{
		ID:             id,
		TenantID:       p.TenantID,
		ActorID:        p.ActorID,
		FromDomain:     fromDomain,
		Recipient:      recipient,
		Subject:        subject,
		MTASTSMode:     mtaSTSMode,
		DKIMSigHex:     dkimSigHex,
		ReplyPipeToken: replyPipeToken,
		Status:         status,
		DegradedMode:   h.res.IsCircuitOpen(p.TenantID) || h.res.IsDegraded(p.TenantID),
		LatencyMS:      float64(time.Since(start).Microseconds()) / 1000.0,
		Version:        1,
		CreatedAt:      now,
		UpdatedAt:      now,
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
		CostMicros: 25,
		TraceID:    id,
		CreatedAt:  now,
	})
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), eventSource, EventType, id, p.TenantID, map[string]any{
		"id":               rec.ID,
		"from_domain":      rec.FromDomain,
		"recipient":        rec.Recipient,
		"mta_sts_mode":     rec.MTASTSMode,
		"reply_pipe_token": rec.ReplyPipeToken,
		"status":           rec.Status,
		"version":          rec.Version,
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

// ServeList lists tenant-scoped branded email delivery records.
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
	items := make([]DeliveryRecord, 0, len(rows))
	for _, row := range rows {
		var rec DeliveryRecord
		if json.Unmarshal(row.Payload, &rec) == nil {
			rec.Version = row.Version
			items = append(items, rec)
		}
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"feature_id": FeatureID,
		"tenant_id":  p.TenantID,
		"count":      len(items),
		"items":      items,
	})
}

// ServeGet returns a single tenant-scoped branded email delivery record.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "delivery record not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var rec DeliveryRecord
	_ = json.Unmarshal(row.Payload, &rec)
	rec.Version = row.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeUpdate updates a delivery record with optimistic version locking and re-signs changed envelopes.
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request, id string) {
	start := time.Now()
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	var req UpdateDeliveryRequest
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "delivery record not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var rec DeliveryRecord
	_ = json.Unmarshal(existing.Payload, &rec)

	envelopeChanged := false
	if req.FromDomain != "" {
		fromDomain, ok := validateFromDomain(req.FromDomain)
		if !ok {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_FROM_DOMAIN", "from_domain must be non-empty, contain ., and exclude .. or whitespace")
			return
		}
		rec.FromDomain = fromDomain
		envelopeChanged = true
	}
	if req.Recipient != "" {
		recipient, ok := validateRecipient(req.Recipient)
		if !ok {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_RECIPIENT", "recipient must contain @ and exclude whitespace")
			return
		}
		rec.Recipient = recipient
		envelopeChanged = true
	}
	if req.Subject != "" {
		subject := strings.TrimSpace(req.Subject)
		if subject == "" {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_SUBJECT", "subject must not be empty")
			return
		}
		rec.Subject = subject
		envelopeChanged = true
	}
	if req.MTASTSMode != "" {
		mode, ok := validateMTASTSMode(req.MTASTSMode)
		if !ok {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_MTA_STS_MODE", "mta_sts_mode must be enforce or testing")
			return
		}
		rec.MTASTSMode = mode
	}
	if req.Status != "" {
		s := strings.ToLower(strings.TrimSpace(req.Status))
		if s != "queued" && s != "delivered" && s != "bounced" && s != "replied" {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_STATUS", "status must be queued, delivered, bounced, or replied")
			return
		}
		rec.Status = s
	}
	if envelopeChanged {
		secret, ok := loadSigningSecret()
		if !ok {
			prodruntime.WriteError(w, http.StatusServiceUnavailable, "SIGNING_SECRET_UNSET", signingSecretEnv+" must be configured")
			return
		}
		rec.DKIMSigHex, rec.ReplyPipeToken = signEnvelope([]byte(secret), p.TenantID, rec.FromDomain, rec.Recipient, rec.Subject)
	}

	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()
	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "delivery record not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "UPDATE_FAILED", err.Error())
		return
	}
	rec.Version = updated.Version
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), eventSource, EventType, id, p.TenantID, map[string]any{
		"id":               rec.ID,
		"from_domain":      rec.FromDomain,
		"recipient":        rec.Recipient,
		"mta_sts_mode":     rec.MTASTSMode,
		"reply_pipe_token": rec.ReplyPipeToken,
		"status":           rec.Status,
		"version":          rec.Version,
	}))
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeDelete soft-deletes a branded email delivery record.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "delivery record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "DELETE_FAILED", err.Error())
		return
	}
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), eventSource, EventType, id, p.TenantID, map[string]any{
		"id":      id,
		"deleted": true,
	}))
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": id, "deleted": true})
}
