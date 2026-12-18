package signed

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// PipelineStatus represents the lifecycle state of a signed webhook pipeline.
type PipelineStatus string

// ErrorEnvelope carries structured error metadata returned to callers and
// persisted on failed or degraded pipeline records.
type ErrorEnvelope struct {
	Code                 string `json:"code"`
	Message              string `json:"message"`
	Retryable            bool   `json:"retryable"`
	DegradedFallbackUsed bool   `json:"degraded_fallback_used"`
	CorrelationID        string `json:"correlation_id,omitempty"`
}

// PipelineRequest defines the validated input payload for creating or
// dispatching a signed webhook pipeline.
type PipelineRequest struct {
	SchemaVersion string            `json:"schema_version"`
	WebhookURL    string            `json:"webhook_url"`
	Method        string            `json:"method"`
	KeyID         string            `json:"key_id,omitempty"`
	EventPayload  json.RawMessage   `json:"event_payload"`
	ExtraHeaders  map[string]string `json:"extra_headers,omitempty"`
	Async         bool              `json:"async,omitempty"`
	NodeID        string            `json:"node_id,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
}

// VectorClock maps participating node identifiers to monotonically increasing
// logical counters.
type VectorClock map[string]uint64

// StateDelta records a single causal state transition and attribute update for
// a signed webhook pipeline.
type StateDelta struct {
	PreviousChecksum string            `json:"previous_checksum,omitempty"`
	SigningKeyID     string            `json:"signing_key_id,omitempty"`
	Degraded         bool              `json:"degraded,omitempty"`
	AuditVersion     int               `json:"audit_version,omitempty"`
	Sequence         uint64            `json:"sequence"`
	Lamport          uint64            `json:"lamport"`
	NodeID           string            `json:"node_id"`
	VectorClock      VectorClock       `json:"vector_clock"`
	From             PipelineStatus    `json:"from"`
	To               PipelineStatus    `json:"to"`
	Detail           string            `json:"detail"`
	Timestamp        time.Time         `json:"timestamp"`
	Checksum         string            `json:"checksum"`
	Attributes       map[string]string `json:"attributes,omitempty"`
}

// CompactedSnapshot holds the deterministic compacted state derived from
// ordered pipeline deltas.
type CompactedSnapshot struct {
	PipelineID     string            `json:"pipeline_id"`
	TenantID       string            `json:"tenant_id"`
	Version        uint64            `json:"version"`
	Lamport        uint64            `json:"lamport"`
	VectorClock    VectorClock       `json:"vector_clock"`
	Status         PipelineStatus    `json:"status"`
	CompactedCount int               `json:"compacted_count"`
	SnapshotSHA256 string            `json:"snapshot_sha256"`
	Attributes     map[string]string `json:"attributes,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
}

// OfflineReceipt captures a deterministic, HMAC-signed local fallback artifact
// generated when downstream delivery is unavailable.
type OfflineReceipt struct {
	ReceiptID     string    `json:"receipt_id"`
	PipelineID    string    `json:"pipeline_id"`
	TenantID      string    `json:"tenant_id"`
	TargetHost    string    `json:"target_host"`
	PayloadSHA256 string    `json:"payload_sha256"`
	KeyID         string    `json:"key_id"`
	Signature     string    `json:"signature"`
	Timestamp     int64     `json:"timestamp"`
	Lamport       uint64    `json:"lamport"`
	QueuedAt      time.Time `json:"queued_at"`
	Reason        string    `json:"reason"`
}

// StateRecord persists the authoritative state of a signed webhook pipeline in
// the gootrjberg_core_f03_state_f03 entity table.
type StateRecord struct {
	DeliveryBinding      string             `json:"delivery_binding,omitempty"`
	TransitionSHA256     string             `json:"transition_sha256,omitempty"`
	ID                   string             `json:"id"`
	TenantID             string             `json:"tenant_id"`
	IdempotencyKey       string             `json:"idempotency_key"`
	Status               PipelineStatus     `json:"status"`
	WebhookURLRedacted   string             `json:"webhook_url_redacted"`
	Method               string             `json:"method"`
	KeyID                string             `json:"key_id"`
	PayloadJSON          json.RawMessage    `json:"payload_json"`
	PayloadSHA256        string             `json:"payload_sha256"`
	AuditChecksum        string             `json:"audit_checksum"`
	PrevChecksum         string             `json:"prev_checksum"`
	Lamport              uint64             `json:"lamport"`
	VectorClock          VectorClock        `json:"vector_clock"`
	StepCount            int                `json:"step_count"`
	DegradedFallbackUsed bool               `json:"degraded_fallback_used"`
	DeliveryHTTPStatus   int                `json:"delivery_http_status,omitempty"`
	Signature            string             `json:"signature,omitempty"`
	SignatureTimestamp   int64              `json:"signature_timestamp,omitempty"`
	OfflineReceipt       *OfflineReceipt    `json:"offline_receipt,omitempty"`
	Snapshot             *CompactedSnapshot `json:"snapshot,omitempty"`
	Deltas               []StateDelta       `json:"deltas,omitempty"`
	CorrelationID        string             `json:"correlation_id"`
	Error                *ErrorEnvelope     `json:"error,omitempty"`
	CreatedAt            time.Time          `json:"created_at"`
	UpdatedAt            time.Time          `json:"updated_at"`
}

// CloudEvent represents a CloudEvents 1.0 notification emitted for signed
// webhook pipeline state transitions.
type CloudEvent struct {
	SpecVersion          string             `json:"specversion"`
	Type                 string             `json:"type"`
	Source               string             `json:"source"`
	ID                   string             `json:"id"`
	Time                 time.Time          `json:"time"`
	Subject              string             `json:"subject"`
	TenantID             string             `json:"tenant_id"`
	CorrelationID        string             `json:"correlation_id"`
	Status               PipelineStatus     `json:"status"`
	Lamport              uint64             `json:"lamport"`
	VectorClock          VectorClock        `json:"vector_clock"`
	AuditChecksum        string             `json:"audit_checksum"`
	DegradedFallbackUsed bool               `json:"degraded_fallback_used"`
	Delta                *StateDelta        `json:"delta,omitempty"`
	Snapshot             *CompactedSnapshot `json:"snapshot,omitempty"`
}

// WSMessage defines the envelope serialized inside RFC 6455 binary frames for
// real-time pipeline streaming and reconnect synchronization.
type WSMessage struct {
	Kind         string             `json:"kind"`
	PipelineID   string             `json:"pipeline_id,omitempty"`
	TenantID     string             `json:"tenant_id,omitempty"`
	SinceLamport uint64             `json:"since_lamport,omitempty"`
	Event        *CloudEvent        `json:"event,omitempty"`
	Snapshot     *CompactedSnapshot `json:"snapshot,omitempty"`
	Deltas       []StateDelta       `json:"deltas,omitempty"`
	Error        *ErrorEnvelope     `json:"error,omitempty"`
}

const (
	// ContractName identifies the HTTP contract governing this feature.
	ContractName = "contracts.pdf.render.http.v1"

	// OwnerID identifies the owning engineering group for R01-F03.
	OwnerID = "OWN-01"

	// FeatureID identifies Feature 03 (Signed Webhook Pipelines).
	FeatureID = "R01-F03"

	// SchemaVersionV2 is the supported schema version for pipeline requests.
	SchemaVersionV2 = "2026-01-v2"

	// EventTypeV1 is the CloudEvents type emitted by signed webhook pipelines.
	EventTypeV1 = "com.signet.r01.signed_webhook_pipelines.v1"

	// TableNameState is the backing storage table for pipeline state records.
	TableNameState = "gootrjberg_core_f03_state_f03"

	// SignatureHeader carries the HMAC-SHA256 webhook signature.
	SignatureHeader = "X-Gootrjberg-Signature"

	// TimestampHeader carries the Unix timestamp covered by the signature.
	TimestampHeader = "X-Gootrjberg-Timestamp"

	// KeyIDHeader carries the signing key identifier used to compute the signature.
	KeyIDHeader = "X-Gootrjberg-Key-ID"

	// ErrorCodeProviderUnavailable indicates a downstream delivery failure.
	ErrorCodeProviderUnavailable = "OWN01_PROVIDER_UNAVAILABLE"

	// ErrorCodeValidationFailed indicates a malformed or rejected request payload.
	ErrorCodeValidationFailed = "OWN01_VALIDATION_FAILED"

	// ErrorCodeUnauthorized indicates missing or invalid caller credentials.
	ErrorCodeUnauthorized = "OWN01_UNAUTHORIZED"

	// ErrorCodeForbidden indicates insufficient caller permissions.
	ErrorCodeForbidden = "OWN01_FORBIDDEN"

	// ErrorCodeNotFound indicates a missing pipeline record.
	ErrorCodeNotFound = "OWN01_NOT_FOUND"

	// ErrorCodeConflict indicates an idempotency key collision with differing input.
	ErrorCodeConflict = "OWN01_IDEMPOTENCY_CONFLICT"

	// ErrorCodeBackpressure indicates concurrency or queue saturation.
	ErrorCodeBackpressure = "OWN01_BACKPRESSURE_LIMIT"

	// ErrorCodeSSRFBlocked indicates a webhook destination rejected by SSRF checks.
	ErrorCodeSSRFBlocked = "OWN01_SSRF_BLOCKED"

	// MaxPayloadBytes limits the total HTTP request body size to 4 MiB.
	MaxPayloadBytes = 4 << 20

	// MaxWSFrameBytes limits a single WebSocket binary frame to 1 MiB.
	MaxWSFrameBytes = 1 << 20

	// MaxIdempotencyKeyLen caps idempotency key length.
	MaxIdempotencyKeyLen = 128

	// MaxTenantIDLen caps tenant identifier length.
	MaxTenantIDLen = 128

	// MaxPipelineNameLen caps pipeline, node, and key identifier length.
	MaxPipelineNameLen = 128

	// MaxExtraHeaders caps the number of custom outbound webhook headers.
	MaxExtraHeaders = 16

	// MaxDeltaHistory caps the number of retained recent state deltas per record.
	MaxDeltaHistory = 256

	// DefaultReplayWindow is the default allowed clock skew for HMAC verification.
	DefaultReplayWindow = 5 * time.Minute

	// StatusPending indicates a newly created pipeline awaiting validation.
	StatusPending PipelineStatus = "pending"

	// StatusValidated indicates a pipeline whose payload and target passed checks.
	StatusValidated PipelineStatus = "validated"

	// StatusDelivering indicates an active outbound webhook delivery attempt.
	StatusDelivering PipelineStatus = "delivering"

	// StatusReconciling indicates causal delta reconciliation or retry recovery.
	StatusReconciling PipelineStatus = "reconciling"

	// StatusDelivered indicates confirmed downstream webhook delivery.
	StatusDelivered PipelineStatus = "delivered"

	// StatusDegradedFallback indicates local deterministic offline receipt fallback.
	StatusDegradedFallback PipelineStatus = "degraded_fallback"

	// StatusFailed indicates a terminal unrecoverable pipeline failure.
	StatusFailed PipelineStatus = "failed"

	maxWebhookURLLen   = 2048
	maxMetadataEntries = 32
	maxMetadataKeyLen  = 64
	maxMetadataValLen  = 512
	maxHeaderKeyLen    = 128
	maxHeaderValLen    = 1024
	defaultNodeID      = "coordinator"
)

var (
	// ErrInvalidSchema signals a request or record failing schema validation.
	ErrInvalidSchema = errors.New("invalid signed webhook pipeline schema")

	// ErrSSRFBlocked signals a webhook URL rejected by SSRF defenses.
	ErrSSRFBlocked = errors.New("webhook target blocked by SSRF policy")

	// ErrInvalidSignature signals a failed HMAC-SHA256 signature verification.
	ErrInvalidSignature = errors.New("invalid webhook HMAC signature")

	// ErrReplayWindowExceeded signals a signature timestamp outside the allowed window.
	ErrReplayWindowExceeded = errors.New("webhook signature timestamp outside replay window")

	// ErrUnknownSigningKey signals a signing key identifier not registered in the signer.
	ErrUnknownSigningKey = errors.New("unknown webhook signing key")

	// ErrInvalidTransition signals a disallowed pipeline state machine transition.
	ErrInvalidTransition = errors.New("invalid signed webhook pipeline state transition")

	// ErrAuditChecksumMismatch signals a broken or tampered audit checksum chain.
	ErrAuditChecksumMismatch = errors.New("audit checksum mismatch")

	// ErrIdempotencyConflict signals reuse of an idempotency key with a different payload.
	ErrIdempotencyConflict = errors.New("idempotency key conflict")

	// ErrUnauthorized signals missing or invalid authentication context.
	ErrUnauthorized = errors.New("unauthorized request")

	// ErrForbidden signals a tenant or policy authorization denial.
	ErrForbidden = errors.New("forbidden request")

	// ErrNotFound signals that the requested pipeline record does not exist.
	ErrNotFound = errors.New("signed webhook pipeline record not found")

	// ErrCircuitOpen signals that the outbound delivery circuit breaker is open.
	ErrCircuitOpen = errors.New("webhook delivery circuit breaker open")

	// ErrBackpressureSaturated signals that pipeline capacity limits are saturated.
	ErrBackpressureSaturated = errors.New("webhook pipeline backpressure limit reached")

	reservedHeaders = map[string]struct{}{
		"host":                   {},
		"content-length":         {},
		"transfer-encoding":      {},
		"x-gootrjberg-signature": {},
		"x-gootrjberg-timestamp": {},
		"x-gootrjberg-key-id":    {},
		"gotenberg-version":      {},
		"authorization":          {},
	}
)

// NormalizeAndValidate applies default values and enforces schema, header,
// payload, and URL safety rules on a [PipelineRequest].
func (r *PipelineRequest) NormalizeAndValidate() error {
	if r == nil {
		return fmt.Errorf("pipeline request is nil: %w", ErrInvalidSchema)
	}

	r.SchemaVersion = strings.TrimSpace(r.SchemaVersion)
	if r.SchemaVersion == "" {
		r.SchemaVersion = SchemaVersionV2
	}
	if r.SchemaVersion != SchemaVersionV2 {
		return fmt.Errorf("unsupported schema_version %q: %w", r.SchemaVersion, ErrInvalidSchema)
	}

	r.Method = strings.ToUpper(strings.TrimSpace(r.Method))
	if r.Method == "" {
		r.Method = "POST"
	}
	switch r.Method {
	case "POST", "PUT", "PATCH":
	default:
		return fmt.Errorf("unsupported method %q: %w", r.Method, ErrInvalidSchema)
	}

	r.NodeID = strings.TrimSpace(r.NodeID)
	if r.NodeID == "" {
		r.NodeID = defaultNodeID
	}
	if err := ValidateSafeIdentifier("node_id", r.NodeID, MaxPipelineNameLen); err != nil {
		return err
	}

	r.KeyID = strings.TrimSpace(r.KeyID)
	if r.KeyID != "" {
		if err := ValidateSafeIdentifier("key_id", r.KeyID, MaxPipelineNameLen); err != nil {
			return err
		}
	}

	if err := validateWebhookURL(r); err != nil {
		return err
	}

	trimmedPayload := bytes.TrimSpace(r.EventPayload)
	if len(trimmedPayload) == 0 {
		return fmt.Errorf("event_payload must not be empty: %w", ErrInvalidSchema)
	}
	if len(trimmedPayload) > MaxPayloadBytes/2 {
		return fmt.Errorf("event_payload exceeds maximum size of %d bytes: %w", MaxPayloadBytes/2, ErrInvalidSchema)
	}
	if !json.Valid(trimmedPayload) {
		return fmt.Errorf("event_payload must be valid JSON: %w", ErrInvalidSchema)
	}
	r.EventPayload = trimmedPayload

	if err := validateExtraHeaders(r.ExtraHeaders); err != nil {
		return err
	}

	if err := validateMetadata(r.Metadata); err != nil {
		return err
	}

	return nil
}

// ValidateTenantID validates a tenant identifier against length and safe
// character constraints.
func ValidateTenantID(tenantID string) error {
	return ValidateSafeIdentifier("tenant_id", tenantID, MaxTenantIDLen)
}

// ValidateIdempotencyKey validates an idempotency key against length and safe
// character constraints.
func ValidateIdempotencyKey(key string) error {
	return ValidateSafeIdentifier("idempotency_key", key, MaxIdempotencyKeyLen)
}

// ValidateSafeIdentifier checks that value is non-empty, within maxLen bytes,
// free of path traversal sequences, and composed exclusively of safe ASCII
// identifier characters.
func ValidateSafeIdentifier(field, value string, maxLen int) error {
	if value == "" {
		return fmt.Errorf("%s must not be empty: %w", field, ErrInvalidSchema)
	}
	if maxLen <= 0 || len(value) > maxLen {
		return fmt.Errorf("%s exceeds maximum length of %d: %w", field, maxLen, ErrInvalidSchema)
	}
	if strings.Contains(value, "..") {
		return fmt.Errorf("%s contains disallowed sequence: %w", field, ErrInvalidSchema)
	}
	for i := 0; i < len(value); i++ {
		if !isSafeIdentChar(value[i]) {
			return fmt.Errorf("%s contains invalid character: %w", field, ErrInvalidSchema)
		}
	}
	return nil
}

func validateWebhookURL(r *PipelineRequest) error {
	r.WebhookURL = strings.TrimSpace(r.WebhookURL)
	if r.WebhookURL == "" {
		return fmt.Errorf("webhook_url must not be empty: %w", ErrInvalidSchema)
	}
	if len(r.WebhookURL) > maxWebhookURLLen {
		return fmt.Errorf("webhook_url exceeds maximum length of %d: %w", maxWebhookURLLen, ErrInvalidSchema)
	}
	if hasControlCRLFNul(r.WebhookURL) {
		return fmt.Errorf("webhook_url contains control characters: %w", ErrInvalidSchema)
	}
	u, err := url.Parse(r.WebhookURL)
	if err != nil {
		return fmt.Errorf("parse webhook_url: %w", ErrInvalidSchema)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("webhook_url scheme %q must be http or https: %w", u.Scheme, ErrInvalidSchema)
	}
	if u.User != nil {
		return fmt.Errorf("webhook_url must not embed userinfo: %w", ErrSSRFBlocked)
	}
	if strings.TrimSpace(u.Hostname()) == "" {
		return fmt.Errorf("webhook_url must specify a host: %w", ErrInvalidSchema)
	}
	return nil
}

func validateExtraHeaders(headers map[string]string) error {
	if len(headers) > MaxExtraHeaders {
		return fmt.Errorf("extra_headers exceeds maximum of %d entries: %w", MaxExtraHeaders, ErrInvalidSchema)
	}
	seen := make(map[string]bool, len(headers))
	for k, v := range headers {
		if hasControlCRLFNul(k) || hasControlCRLFNul(v) {
			return fmt.Errorf("extra_headers contains disallowed control characters: %w", ErrInvalidSchema)
		}
		trimmedKey := strings.TrimSpace(k)
		if trimmedKey == "" || len(trimmedKey) > maxHeaderKeyLen {
			return fmt.Errorf("extra_headers key length invalid: %w", ErrInvalidSchema)
		}
		canonical := strings.ToLower(trimmedKey)
		if seen[canonical] || trimmedKey != k {
			return fmt.Errorf("duplicate or padded header name: %w", ErrInvalidSchema)
		}
		seen[canonical] = true
		if !isValidHeaderName(trimmedKey) {
			return fmt.Errorf("extra_headers key %q is invalid: %w", trimmedKey, ErrInvalidSchema)
		}
		if len(v) > maxHeaderValLen {
			return fmt.Errorf("extra_headers value for %q exceeds maximum length: %w", trimmedKey, ErrInvalidSchema)
		}
		if _, reserved := reservedHeaders[strings.ToLower(trimmedKey)]; reserved {
			return fmt.Errorf("extra_headers key %q is reserved: %w", trimmedKey, ErrInvalidSchema)
		}
	}
	return nil
}

func validateMetadata(metadata map[string]string) error {
	if len(metadata) > maxMetadataEntries {
		return fmt.Errorf("metadata exceeds maximum of %d entries: %w", maxMetadataEntries, ErrInvalidSchema)
	}
	for k, v := range metadata {
		if k == "" || len(k) > maxMetadataKeyLen {
			return fmt.Errorf("metadata key length invalid: %w", ErrInvalidSchema)
		}
		if len(v) > maxMetadataValLen {
			return fmt.Errorf("metadata value for %q exceeds maximum length: %w", k, ErrInvalidSchema)
		}
		if hasControlCRLFNul(k) || hasControlCRLFNul(v) {
			return fmt.Errorf("metadata contains disallowed control characters: %w", ErrInvalidSchema)
		}
	}
	return nil
}

func isSafeIdentChar(c byte) bool {
	return (c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9') ||
		c == '.' || c == '_' || c == '-' || c == ':'
}

func isValidHeaderName(name string) bool {
	for i := 0; i < len(name); i++ {
		c := name[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		isSymbol := c == '-' || c == '_' || c == '.'
		if !isAlphaNum && !isSymbol {
			return false
		}
	}
	return true
}

func hasControlCRLFNul(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == '\r' || s[i] == '\n' || s[i] == 0 {
			return true
		}
	}
	return false
}
