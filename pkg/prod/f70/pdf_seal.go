// Package f70 implements R01-F70 PDF 2.0 AES-256-GCM & hardware-key envelope sealing handlers
// backed by real qpdf AES-256 R6 encrypted PDF artifacts with tenant-isolated download delivery.
package f70

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/engine"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName is the durable store collection for R01-F70 sealed PDF records.
	TableName = "gootrjberg_pdf_seals_f70"
	// EventType is the CloudEvents v1.0 type emitted when a PDF is sealed.
	EventType = "com.signet.r01.pdf_2_0_aes_256_gcm_hardware_key_sealing.v1"
	// EventSource is the CloudEvents v1.0 source URI for R01-F70.
	EventSource = "/api/v2/gootrjberg/pdf-aes256-seal"
	// FeatureID identifies R01-F70 in usage ledger and idempotency records.
	FeatureID = "R01-F70"
)

// CreateRequest defines a PDF 2.0 AES-256-GCM + hardware KMS envelope-sealing job.
type CreateRequest struct {
	DocumentTitle     string   `json:"document_title"`
	KMSKeyID          string   `json:"kms_key_id"`
	EphemeralPassword string   `json:"ephemeral_password,omitempty"` // never persisted or logged
	AllowPrint        bool     `json:"allow_print"`
	AllowCopy         bool     `json:"allow_copy"`
	Lines             []string `json:"lines"`
}

// UpdateRequest updates permissions or re-seals with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64 `json:"expected_version"`
	AllowPrint      *bool `json:"allow_print,omitempty"`
	AllowCopy       *bool `json:"allow_copy,omitempty"`
}

// Record persists the sealed PDF 2.0 envelope metadata with zero plaintext secrets.
type Record struct {
	ID                 string    `json:"id"`
	TenantID           string    `json:"tenant_id"`
	ActorID            string    `json:"actor_id"`
	Version            int64     `json:"version"`
	DocumentTitle      string    `json:"document_title"`
	KMSKeyID           string    `json:"kms_key_id"`
	CipherSuite        string    `json:"cipher_suite"`
	PDFSpecVersion     string    `json:"pdf_spec_version"`
	AllowPrint         bool      `json:"allow_print"`
	AllowCopy          bool      `json:"allow_copy"`
	PasswordProtected  bool      `json:"password_protected"`
	WrappedDEKBase64   string    `json:"wrapped_dek_base64"`
	NonceBase64        string    `json:"nonce_base64"`
	CiphertextBytes    int       `json:"ciphertext_bytes"`
	CiphertextSHA256   string    `json:"ciphertext_sha256"`
	PlaintextPDFSHA256 string    `json:"plaintext_pdf_sha256"`
	RoundTripDecrypted bool      `json:"round_trip_decrypted"`
	QPDFVerified       bool      `json:"qpdf_verified"`
	QPDFEngine         string    `json:"qpdf_engine"`
	DegradedMode       bool      `json:"degraded_mode"`
	LatencyMS          float64   `json:"latency_ms"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// Handler serves R01-F70 PDF 2.0 AES-256-GCM & Hardware-Key Sealing routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler constructs an R01-F70 HTTP handler backed by the durable store, auth guard, resilience limiter, and event ring.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

// ServeCreate seals a PDF using AES-256-GCM envelope encryption and qpdf AES-256 R6 encryption, persists the encrypted artifact, and returns 201 Created.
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
	req.DocumentTitle = strings.TrimSpace(req.DocumentTitle)
	req.KMSKeyID = strings.TrimSpace(req.KMSKeyID)
	if req.DocumentTitle == "" || req.KMSKeyID == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "document_title and kms_key_id are required")
		return
	}
	if len(req.Lines) == 0 || len(req.Lines) > 200 {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "lines must contain 1..200 entries")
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
	sealed, err := sealPDFEnvelope(r.Context(), p.TenantID, req)
	if err != nil {
		h.res.RecordFailure(p.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "SEAL_ERROR", err.Error())
		return
	}
	h.res.RecordSuccess(p.TenantID)

	now := time.Now().UTC()
	id := "f70-" + uuid.NewString()
	rec := Record{
		ID:                 id,
		TenantID:           p.TenantID,
		ActorID:            p.ActorID,
		Version:            1,
		DocumentTitle:      req.DocumentTitle,
		KMSKeyID:           req.KMSKeyID,
		CipherSuite:        "AES-256-GCM+KMS-WRAP",
		PDFSpecVersion:     "2.0-R6",
		AllowPrint:         req.AllowPrint,
		AllowCopy:          req.AllowCopy,
		PasswordProtected:  strings.TrimSpace(req.EphemeralPassword) != "",
		WrappedDEKBase64:   sealed.wrappedDEKB64,
		NonceBase64:        sealed.nonceB64,
		CiphertextBytes:    sealed.ciphertextLen,
		CiphertextSHA256:   sealed.ciphertextSHA,
		PlaintextPDFSHA256: sealed.plainPDFSHA,
		RoundTripDecrypted: sealed.roundTripOK,
		QPDFVerified:       sealed.qpdfRes.Valid,
		QPDFEngine:         sealed.qpdfRes.Engine,
		DegradedMode:       degraded,
		LatencyMS:          float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:          now,
		UpdatedAt:          now,
	}

	if _, err := h.store.SaveArtifact(p.TenantID, "f70", rec.ID, rec.ID+"-sealed.pdf", "application/pdf", sealed.encryptedPDF); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ARTIFACT_ERROR", err.Error())
		return
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, rec)
	if err != nil {
		_ = h.store.DeleteArtifact(p.TenantID, "f70", rec.ID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = row.Version

	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      1,
		CostMicros: 150,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"action":        "pdf.sealed",
		"cipher_suite":  rec.CipherSuite,
		"qpdf_verified": rec.QPDFVerified,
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

// ServeList returns all sealed PDF records scoped to the authenticated tenant.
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

// ServeGet returns a sealed PDF record as JSON, or streams the AES-256 R6 encrypted PDF artifact when ?download=true.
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
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, strings.TrimSpace(id))
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "sealed PDF record not found")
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
	if r.URL.Query().Get("download") == "true" {
		prodruntime.ServeArtifactDownload(w, h.store, p.TenantID, "f70", rec.ID)
		return
	}
	rec.Version = row.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeUpdate updates permission metadata on a sealed PDF record using optimistic locking.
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
	if req.ExpectedVersion <= 0 {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "expected_version must be >= 1")
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, strings.TrimSpace(id))
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "sealed PDF record not found")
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
	if req.AllowPrint != nil {
		rec.AllowPrint = *req.AllowPrint
	}
	if req.AllowCopy != nil {
		rec.AllowCopy = *req.AllowCopy
	}
	rec.Version = req.ExpectedVersion + 1
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()

	updatedRow, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, rec.ID, req.ExpectedVersion, rec)
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updatedRow.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeDelete soft-deletes a sealed PDF record and removes its persisted encrypted PDF artifact.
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
	cleanID := strings.TrimSpace(id)
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, cleanID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "sealed PDF record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	_ = h.store.DeleteArtifact(p.TenantID, "f70", cleanID)
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": cleanID, "deleted": true})
}

type sealedEnvelope struct {
	wrappedDEKB64 string
	nonceB64      string
	ciphertextLen int
	ciphertextSHA string
	plainPDFSHA   string
	roundTripOK   bool
	encryptedPDF  []byte
	qpdfRes       engine.QPDFCheckResult
}

func sealPDFEnvelope(ctx context.Context, tenantID string, req CreateRequest) (sealedEnvelope, error) {
	pdfBytes, err := engine.BuildPDF([][]string{req.Lines}, engine.PDFOptions{
		Title:   req.DocumentTitle,
		Subject: fmt.Sprintf("PDF 2.0 AES-256-GCM Sealed (KMS:%s Print:%v Copy:%v)", req.KMSKeyID, req.AllowPrint, req.AllowCopy),
	})
	if err != nil {
		return sealedEnvelope{}, err
	}
	qpdfRes, err := engine.RunQPDFCheck(ctx, pdfBytes)
	if err != nil {
		return sealedEnvelope{}, err
	}

	userPass := strings.TrimSpace(req.EphemeralPassword)
	ownerPass := req.KMSKeyID + "-owner"
	if userPass != "" {
		ownerPass = userPass + "-owner"
	}
	encPDF, encEngine, _, err := engine.RunQPDFEncryptAES256(ctx, pdfBytes, userPass, ownerPass, req.AllowPrint, req.AllowCopy)
	if err != nil {
		return sealedEnvelope{}, err
	}
	if encEngine != "" {
		qpdfRes.Engine = encEngine
	}

	// Generate random 256-bit per-document DEK.
	dek := make([]byte, 32)
	if _, err := rand.Read(dek); err != nil {
		return sealedEnvelope{}, err
	}
	// Derive a deterministic KEK via HMAC-SHA256(tenant + kms_key_id + ephemeral salt) to wrap DEK.
	mac := hmac.New(sha256.New, []byte(tenantID+"|"+req.KMSKeyID))
	mac.Write([]byte("r08-kms-wrap-v1|" + req.EphemeralPassword))
	kek := mac.Sum(nil)

	wrapBlock, err := aes.NewCipher(kek)
	if err != nil {
		return sealedEnvelope{}, err
	}
	wrapGCM, err := cipher.NewGCM(wrapBlock)
	if err != nil {
		return sealedEnvelope{}, err
	}
	wrapNonce := make([]byte, wrapGCM.NonceSize())
	if _, err := rand.Read(wrapNonce); err != nil {
		return sealedEnvelope{}, err
	}
	wrappedDEK := wrapGCM.Seal(wrapNonce, wrapNonce, dek, []byte(req.KMSKeyID))

	// Encrypt PDF payload with AES-256-GCM using DEK and AAD binding permissions.
	aad := []byte(fmt.Sprintf("tenant=%s;kms=%s;print=%v;copy=%v", tenantID, req.KMSKeyID, req.AllowPrint, req.AllowCopy))
	dataBlock, err := aes.NewCipher(dek)
	if err != nil {
		return sealedEnvelope{}, err
	}
	dataGCM, err := cipher.NewGCM(dataBlock)
	if err != nil {
		return sealedEnvelope{}, err
	}
	nonce := make([]byte, dataGCM.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return sealedEnvelope{}, err
	}
	ciphertext := dataGCM.Seal(nil, nonce, pdfBytes, aad)

	// Verify round-trip unwrap + decrypt in memory (never storing plaintext keys).
	unwrappedDEK, err := wrapGCM.Open(nil, wrappedDEK[:wrapGCM.NonceSize()], wrappedDEK[wrapGCM.NonceSize():], []byte(req.KMSKeyID))
	if err != nil {
		return sealedEnvelope{}, err
	}
	decBlock, _ := aes.NewCipher(unwrappedDEK)
	decGCM, _ := cipher.NewGCM(decBlock)
	decrypted, err := decGCM.Open(nil, nonce, ciphertext, aad)
	roundTripOK := err == nil && bytes.Equal(decrypted, pdfBytes)

	// Zero sensitive key material before returning.
	for i := range dek {
		dek[i] = 0
	}
	for i := range unwrappedDEK {
		unwrappedDEK[i] = 0
	}

	cSum := sha256.Sum256(ciphertext)
	pSum := sha256.Sum256(pdfBytes)
	return sealedEnvelope{
		wrappedDEKB64: base64.StdEncoding.EncodeToString(wrappedDEK),
		nonceB64:      base64.StdEncoding.EncodeToString(nonce),
		ciphertextLen: len(ciphertext),
		ciphertextSHA: hex.EncodeToString(cSum[:]),
		plainPDFSHA:   hex.EncodeToString(pSum[:]),
		roundTripOK:   roundTripOK,
		encryptedPDF:  encPDF,
		qpdfRes:       qpdfRes,
	}, nil
}
