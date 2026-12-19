package grpc

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"time"
)

// JobStatus represents the lifecycle state of a gRPC streaming delivery job.
type JobStatus string

// ErrorEnvelope is the structured error payload returned by gRPC streaming HTTP handlers.
type ErrorEnvelope struct {
	Code                 string `json:"code"`
	Message              string `json:"message"`
	CorrelationID        string `json:"correlation_id,omitempty"`
	Retryable            bool   `json:"retryable"`
	DegradedFallbackUsed bool   `json:"degraded_fallback_used"`
	RetryAfterSeconds    int    `json:"retry_after_seconds,omitempty"`
}

// StreamChunk represents an ordered payload chunk within a streaming submission.
type StreamChunk struct {
	Sequence       int    `json:"sequence"`
	ContentType    string `json:"content_type,omitempty"`
	PayloadBase64  string `json:"payload_base64"`
	ChecksumSHA256 string `json:"checksum_sha256,omitempty"`
	Final          bool   `json:"final"`
}

// SubmitStreamRequest captures the client input for creating a gRPC streaming job.
type SubmitStreamRequest struct {
	SchemaVersion string            `json:"schema_version,omitempty"`
	TenantID      string            `json:"tenant_id,omitempty"`
	StreamTopic   string            `json:"stream_topic"`
	TargetURL     string            `json:"target_url"`
	HealthzURL    string            `json:"healthz_url,omitempty"`
	WebhookSecret string            `json:"webhook_secret,omitempty"` //nolint:gosec // User-supplied per-request HMAC signing secret.
	ScheduleAt    string            `json:"schedule_at,omitempty"`
	DelayMs       int64             `json:"delay_ms,omitempty"`
	Priority      int               `json:"priority,omitempty"`
	Payload       json.RawMessage   `json:"payload,omitempty"`
	Chunks        []StreamChunk     `json:"chunks,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
	Async         bool              `json:"async,omitempty"`
	ForceFallback bool              `json:"force_fallback,omitempty"`
}

// DeliveryAttempt records the outcome and timing of a single outbound delivery attempt.
type DeliveryAttempt struct {
	Attempt      int       `json:"attempt"`
	TargetURL    string    `json:"target_url"`
	StatusCode   int       `json:"status_code,omitempty"`
	DurationMs   int64     `json:"duration_ms"`
	Error        string    `json:"error,omitempty"`
	Timestamp    time.Time `json:"timestamp"`
	CircuitState string    `json:"circuit_state,omitempty"`
}

// AuditCheckpoint records a single hash-chained state transition on a job record.
type AuditCheckpoint struct {
	Seq          int       `json:"seq"`
	FromStatus   JobStatus `json:"from_status,omitempty"`
	ToStatus     JobStatus `json:"to_status"`
	Timestamp    time.Time `json:"timestamp"`
	Detail       string    `json:"detail,omitempty"`
	PrevChecksum string    `json:"prev_checksum,omitempty"`
	Checksum     string    `json:"checksum"`
}

// OfflineReceipt is the deterministic fallback receipt issued when live delivery is unavailable.
type OfflineReceipt struct {
	ReceiptID     string    `json:"receipt_id"`
	JobID         string    `json:"job_id"`
	TenantID      string    `json:"tenant_id"`
	TargetURL     string    `json:"target_url"`
	PayloadSHA256 string    `json:"payload_sha256"`
	Checksum      string    `json:"checksum"`
	IssuedAt      time.Time `json:"issued_at"`
	Reason        string    `json:"reason"`
	LatencyUs     int64     `json:"latency_us"`
}

// StateRecord is the durable state representation of a gRPC streaming job.
type StateRecord struct {
	ID             string            `json:"id"`
	TenantID       string            `json:"tenant_id"`
	IdempotencyKey string            `json:"idempotency_key,omitempty"`
	PayloadSHA256  string            `json:"payload_sha256"`
	PayloadJSON    string            `json:"payload_json,omitempty"`
	SchemaVersion  string            `json:"schema_version"`
	StreamTopic    string            `json:"stream_topic"`
	TargetURL      string            `json:"target_url"`
	HealthzURL     string            `json:"healthz_url,omitempty"`
	Status         JobStatus         `json:"status"`
	ScheduledFor   *time.Time        `json:"scheduled_for,omitempty"`
	DispatchedAt   *time.Time        `json:"dispatched_at,omitempty"`
	DispatchLagMs  int64             `json:"dispatch_lag_ms,omitempty"`
	Priority       int               `json:"priority"`
	DeliveryCount  int               `json:"delivery_count"`
	FallbackUsed   bool              `json:"fallback_used"`
	ForceFallback  bool              `json:"force_fallback,omitempty"`
	OfflineReceipt *OfflineReceipt   `json:"offline_receipt,omitempty"`
	Attempts       []DeliveryAttempt `json:"attempts,omitempty"`
	Checkpoints    []AuditCheckpoint `json:"checkpoints,omitempty"`
	HeadChecksum   string            `json:"head_checksum,omitempty"`
	LastError      string            `json:"last_error,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
	Chunks         []StreamChunk     `json:"chunks,omitempty"`
}

// SubmitStreamResponse is returned after accepting or replaying a streaming submission.
type SubmitStreamResponse struct {
	Record              *StateRecord `json:"record"`
	EventsURL           string       `json:"events_url,omitempty"`
	StreamURL           string       `json:"stream_url,omitempty"`
	CancelURL           string       `json:"cancel_url,omitempty"`
	ReplayURL           string       `json:"replay_url,omitempty"`
	IdempotencyReplayed bool         `json:"idempotency_replayed"`
}

// CloudEvent is the CloudEvents 1.0 envelope emitted for outbound gRPC streaming deliveries.
type CloudEvent struct {
	SpecVersion     string         `json:"specversion"`
	ID              string         `json:"id"`
	Source          string         `json:"source"`
	Type            string         `json:"type"`
	Subject         string         `json:"subject,omitempty"`
	DataContentType string         `json:"datacontenttype,omitempty"`
	Time            time.Time      `json:"time"`
	Data            map[string]any `json:"data,omitempty"`
}

// TargetCircuitStatus summarizes the health and circuit state of a downstream target.
type TargetCircuitStatus struct {
	TargetURL           string     `json:"target_url"`
	State               string     `json:"state"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	OpenedAt            *time.Time `json:"opened_at,omitempty"`
	LastProbeAt         *time.Time `json:"last_probe_at,omitempty"`
	LastProbeOK         bool       `json:"last_probe_ok"`
	RetryAfterSeconds   int        `json:"retry_after_seconds,omitempty"`
}

// DLQSnapshot captures dead-lettered records and circuit states for a tenant.
type DLQSnapshot struct {
	TenantID string                `json:"tenant_id"`
	Count    int                   `json:"count"`
	Records  []*StateRecord        `json:"records"`
	Targets  []TargetCircuitStatus `json:"targets,omitempty"`
}

// GRPCStreamFrame is the JSON payload carried inside a length-prefixed gRPC stream frame.
type GRPCStreamFrame struct {
	StreamID      string          `json:"stream_id"`
	Sequence      int             `json:"sequence"`
	Topic         string          `json:"topic"`
	Status        string          `json:"status"`
	PayloadSHA256 string          `json:"payload_sha256,omitempty"`
	Payload       json.RawMessage `json:"payload,omitempty"`
	Final         bool            `json:"final"`
	Timestamp     time.Time       `json:"timestamp"`
}

// canonicalSubmitPayload defines the deterministic projection hashed for idempotency checks.
type canonicalSubmitPayload struct {
	SchemaVersion string            `json:"schema_version"`
	TenantID      string            `json:"tenant_id"`
	StreamTopic   string            `json:"stream_topic"`
	TargetURL     string            `json:"target_url"`
	HealthzURL    string            `json:"healthz_url,omitempty"`
	ScheduleAt    string            `json:"schedule_at,omitempty"`
	DelayMs       int64             `json:"delay_ms,omitempty"`
	Priority      int               `json:"priority,omitempty"`
	Payload       any               `json:"payload,omitempty"`
	Chunks        []StreamChunk     `json:"chunks,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
	Async         bool              `json:"async,omitempty"`
	ForceFallback bool              `json:"force_fallback,omitempty"`
}

const (
	// ModuleID identifies the gRPC streaming module.
	ModuleID = "grpc-streaming"
	// SchemaVersionV2 is the supported v2 wire schema version.
	SchemaVersionV2 = "2026-01-v2"
	// CloudEventsSpecVersion is the CloudEvents specification version.
	CloudEventsSpecVersion = "1.0"
	// CloudEventType is the CloudEvents type emitted by this feature.
	CloudEventType = "com.signet.r01.grpc_streaming.v1"
	// CloudEventSource is the CloudEvents source URI for this feature.
	CloudEventSource = "/api/v2/gootrjberg/grpc-streaming"
	// EntityName is the durable state entity identifier for F07.
	EntityName = "gootrjberg_core_f07_state_f07"
	// RouteBase is the base HTTP route for gRPC streaming operations.
	RouteBase = "/api/v2/gootrjberg/grpc-streaming"
	// RouteJobByID is the HTTP route for fetching a job by identifier.
	RouteJobByID = "/api/v2/gootrjberg/grpc-streaming/:id"
	// RouteJobEvents is the HTTP route for streaming job SSE events.
	RouteJobEvents = "/api/v2/gootrjberg/grpc-streaming/:id/events"
	// RouteJobCancel is the HTTP route for canceling a queued or scheduled job.
	RouteJobCancel = "/api/v2/gootrjberg/grpc-streaming/:id/cancel"
	// RouteJobReplay is the HTTP route for replaying a dead-lettered or fallback job.
	RouteJobReplay = "/api/v2/gootrjberg/grpc-streaming/:id/replay"
	// RouteDLQ is the HTTP route for inspecting dead-lettered jobs.
	RouteDLQ = "/api/v2/gootrjberg/grpc-streaming/dlq"
	// RouteStream is the HTTP route for length-prefixed gRPC streaming frames.
	RouteStream = "/api/v2/gootrjberg/grpc-streaming/stream"
	// GRPCStreamContentType is the media type for length-prefixed gRPC stream responses.
	GRPCStreamContentType = "application/vnd.gootrjberg.grpc-stream.v1"

	// HeaderIdempotencyKey is the request header carrying a client idempotency key.
	HeaderIdempotencyKey = "Idempotency-Key"
	// HeaderIdempotencyReplayed indicates a response was served from an idempotent replay.
	HeaderIdempotencyReplayed = "X-Idempotency-Replayed"
	// HeaderTenantID is the HTTP header identifying the caller tenant.
	HeaderTenantID = "X-Tenant-ID"
	// HeaderAPIVersion is the HTTP header carrying the API schema version.
	HeaderAPIVersion = "X-API-Version"
	// HeaderCorrelationID is the HTTP header propagating request correlation identifiers.
	HeaderCorrelationID = "X-Correlation-ID"
	// HeaderFallbackUsed indicates whether degraded offline fallback was triggered.
	HeaderFallbackUsed = "X-Fallback-Used"
	// HeaderAuditChecksum carries the head SHA-256 checksum of the audit chain.
	HeaderAuditChecksum = "X-Audit-Checksum"
	// HeaderWebhookSignature carries the HMAC-SHA256 signature of a CloudEvent payload.
	HeaderWebhookSignature = "X-Gootrjberg-Signature-256" //nolint:gosec // HTTP header name, not a credential.
	// HeaderLastEventID carries the SSE resume cursor from the client.
	HeaderLastEventID = "Last-Event-ID"
	// HeaderRetryAfter conveys the retry delay in seconds when a circuit is open.
	HeaderRetryAfter = "Retry-After"

	// ConnectTimeout is the maximum TCP/TLS connection establishment timeout.
	ConnectTimeout = 1500 * time.Millisecond
	// SyncReadTimeout is the synchronous read SLA timeout.
	SyncReadTimeout = 5000 * time.Millisecond
	// MediaPDFTimeout is the extended timeout for media and PDF operations.
	MediaPDFTimeout = 30000 * time.Millisecond
	// AttemptTimeout is the per-attempt outbound delivery timeout.
	AttemptTimeout = 400 * time.Millisecond
	// MaxRetries is the maximum number of delivery attempts before fallback or DLQ.
	MaxRetries = 3
	// RetryBaseBackoff is the initial exponential backoff delay between retries.
	RetryBaseBackoff = 25 * time.Millisecond
	// RetryMaxBackoff is the upper cap on exponential backoff delay between retries.
	RetryMaxBackoff = 250 * time.Millisecond
	// CircuitBreakerFailureThreshold is the consecutive failure count that opens a circuit.
	CircuitBreakerFailureThreshold = 5
	// CircuitBreakerOpenWindow is the duration a circuit remains open before probing.
	CircuitBreakerOpenWindow = 30 * time.Second
	// CircuitBreakerProbeWindow is the minimum spacing between half-open health probes.
	CircuitBreakerProbeWindow = 15 * time.Second
	// EventBufferSize is the default ring buffer capacity for job event streams.
	EventBufferSize = 1000
	// MaxStateFileBytes is the upper size limit for persisted state files.
	MaxStateFileBytes = 64 << 20
	// MaxPayloadBytes is the maximum permitted payload size per submission or frame.
	MaxPayloadBytes = 4 << 20
	// MaxConcurrentDispatchesDefault is the default worker pool size for the scheduler.
	MaxConcurrentDispatchesDefault = 64
	// MaxQueueDepthDefault is the default maximum number of pending queued jobs.
	MaxQueueDepthDefault = 20000
	// OfflineFallbackBudget is the target latency ceiling for issuing offline receipts.
	OfflineFallbackBudget = 500 * time.Millisecond

	// AuthModeLocalRBAC enforces local role-based access control.
	AuthModeLocalRBAC = "local-rbac"
	// AuthModeOIDC enforces OpenID Connect token validation.
	AuthModeOIDC = "oidc"
	// AuthModePermissiveDev allows unauthenticated local development access.
	AuthModePermissiveDev = "permissive-dev"

	// CodeAuthRequired is returned when authentication credentials are missing or invalid.
	CodeAuthRequired = "OWN01_AUTH_REQUIRED"
	// CodeTenantForbidden is returned when a caller accesses a different tenant's resource.
	CodeTenantForbidden = "OWN01_TENANT_FORBIDDEN"
	// CodeValidationFailed is returned when request validation fails.
	CodeValidationFailed = "OWN01_VALIDATION_FAILED"
	// CodeIdempotencyConflict is returned when an idempotency key is reused with different input.
	CodeIdempotencyConflict = "OWN01_IDEMPOTENCY_CONFLICT"
	// CodeNotFound is returned when a requested job or resource does not exist.
	CodeNotFound = "OWN01_NOT_FOUND"
	// CodeSSRFBlocked is returned when a target URL violates SSRF protections.
	CodeSSRFBlocked = "OWN01_SSRF_BLOCKED"
	// CodeProviderUnavailable is returned when a downstream provider is unavailable.
	CodeProviderUnavailable = "OWN01_PROVIDER_UNAVAILABLE"
	// CodeQueueFull is returned when the scheduler queue has reached capacity.
	CodeQueueFull = "OWN01_QUEUE_FULL"
	// CodeInvalidState is returned when a requested state transition is not permitted.
	CodeInvalidState = "OWN01_INVALID_STATE"
	// CodeInternalError is returned on unexpected internal failures.
	CodeInternalError = "OWN01_INTERNAL_ERROR"

	// JobStatusQueued indicates the job is accepted and awaiting immediate dispatch.
	JobStatusQueued JobStatus = "queued"
	// JobStatusScheduled indicates the job is queued for a future dispatch time.
	JobStatusScheduled JobStatus = "scheduled"
	// JobStatusDispatching indicates a worker is actively delivering the job.
	JobStatusDispatching JobStatus = "dispatching"
	// JobStatusDelivered indicates the job was delivered to its downstream target.
	JobStatusDelivered JobStatus = "delivered"
	// JobStatusDegradedFallback indicates an offline fallback receipt was issued.
	JobStatusDegradedFallback JobStatus = "degraded_fallback"
	// JobStatusDeadLettered indicates delivery failed permanently and moved to DLQ.
	JobStatusDeadLettered JobStatus = "dead_lettered"
	// JobStatusCanceled indicates the job was canceled before completion.
	JobStatusCanceled JobStatus = "canceled"

	// CircuitStateClosed indicates normal traffic flow to a downstream target.
	CircuitStateClosed = "closed"
	// CircuitStateOpen indicates traffic to a downstream target is temporarily blocked.
	CircuitStateOpen = "open"
	// CircuitStateHalfOpen indicates a single probe request is permitted to test recovery.
	CircuitStateHalfOpen = "half_open"

	grpcFrameHeaderLen = 5
	maxIdentifierLen   = 128
	maxTenantIDLen     = 64
)

var (
	// ErrAuthRequired indicates missing or invalid authentication.
	ErrAuthRequired = errors.New("authentication required")
	// ErrForbidden indicates the caller is not authorized for the requested tenant or action.
	ErrForbidden = errors.New("forbidden")
	// ErrValidation indicates invalid request parameters or payload structure.
	ErrValidation = errors.New("validation failed")
	// ErrIdempotencyConflict indicates an idempotency key collision with a different payload digest.
	ErrIdempotencyConflict = errors.New("idempotency key conflict")
	// ErrNotFound indicates the requested streaming record does not exist.
	ErrNotFound = errors.New("not found")
	// ErrSSRFBlocked indicates a target URL was blocked by SSRF protection rules.
	ErrSSRFBlocked = errors.New("target URL blocked by SSRF policy")
	// ErrProviderUnavailable indicates a downstream target could not be reached.
	ErrProviderUnavailable = errors.New("downstream provider unavailable")
	// ErrQueueFull indicates the durable scheduler queue is at capacity.
	ErrQueueFull = errors.New("scheduler queue full")
	// ErrInvalidTransition indicates an unsupported job lifecycle state transition.
	ErrInvalidTransition = errors.New("invalid state transition")
	// ErrAuditTampered indicates an audit chain checksum verification failure.
	ErrAuditTampered = errors.New("audit chain integrity check failed")
	// ErrPathTraversal indicates a path traversal sequence was detected in an input.
	ErrPathTraversal = errors.New("path traversal detected")
	// ErrCircuitOpen indicates the downstream target circuit breaker is open.
	ErrCircuitOpen = errors.New("target circuit breaker is open")

	cgnatPrefix    = netip.MustParsePrefix("100.64.0.0/10")
	thisNetPrefix  = netip.MustParsePrefix("0.0.0.0/8")
	linkLocalV4    = netip.MustParsePrefix("169.254.0.0/16")
	linkLocalV6    = netip.MustParsePrefix("fe80::/10")
	uniqueLocalV6  = netip.MustParsePrefix("fc00::/7")
	multicastV4Net = netip.MustParsePrefix("224.0.0.0/4")
)

// IsTerminalStatus reports whether status represents a completed delivery lifecycle state.
func IsTerminalStatus(status JobStatus) bool {
	switch status {
	case JobStatusDelivered, JobStatusDegradedFallback, JobStatusDeadLettered, JobStatusCanceled:
		return true
	case JobStatusQueued, JobStatusScheduled, JobStatusDispatching:
		return false
	default:
		return false
	}
}

// IsValidTransition reports whether a job may transition from one status to another.
func IsValidTransition(from, to JobStatus) bool {
	switch from {
	case "":
		return to == JobStatusQueued || to == JobStatusScheduled
	case JobStatusQueued:
		return to == JobStatusScheduled ||
			to == JobStatusDispatching ||
			to == JobStatusDegradedFallback ||
			to == JobStatusDeadLettered ||
			to == JobStatusCanceled
	case JobStatusScheduled:
		return to == JobStatusQueued ||
			to == JobStatusDispatching ||
			to == JobStatusDegradedFallback ||
			to == JobStatusDeadLettered ||
			to == JobStatusCanceled
	case JobStatusDispatching:
		return to == JobStatusDelivered ||
			to == JobStatusDegradedFallback ||
			to == JobStatusDeadLettered ||
			to == JobStatusCanceled ||
			to == JobStatusQueued
	case JobStatusDeadLettered, JobStatusDegradedFallback:
		return to == JobStatusQueued || to == JobStatusScheduled
	case JobStatusDelivered, JobStatusCanceled:
		return false
	default:
		return false
	}
}

// HasPathTraversal reports whether p contains directory traversal sequences or unsafe separators.
func HasPathTraversal(p string) bool {
	if p == "" {
		return false
	}
	if strings.ContainsRune(p, '\x00') || strings.Contains(p, "\\") {
		return true
	}

	lower := strings.ToLower(p)
	if strings.Contains(lower, "%2e") || strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") {
		return true
	}
	if strings.Contains(p, "..") {
		return true
	}

	cleaned := path.Clean("/" + p)
	return strings.Contains(cleaned, "..")
}

// ValidateSafeIdentifier validates that id is non-empty, free of traversal, and uses safe characters.
func ValidateSafeIdentifier(id string) error {
	if id == "" {
		return fmt.Errorf("%w: identifier is required", ErrValidation)
	}
	if len(id) > maxIdentifierLen {
		return fmt.Errorf("%w: identifier exceeds %d characters", ErrValidation, maxIdentifierLen)
	}
	if HasPathTraversal(id) {
		return fmt.Errorf("%w: identifier contains path traversal", ErrPathTraversal)
	}
	for _, r := range id {
		if !isSafeIDRune(r, true) {
			return fmt.Errorf("%w: identifier contains invalid character %q", ErrValidation, r)
		}
	}
	return nil
}

// ValidateTenantID validates that id is a safe tenant identifier.
func ValidateTenantID(id string) error {
	if id == "" {
		return fmt.Errorf("%w: tenant_id is required", ErrValidation)
	}
	if len(id) > maxTenantIDLen {
		return fmt.Errorf("%w: tenant_id exceeds %d characters", ErrValidation, maxTenantIDLen)
	}
	if HasPathTraversal(id) {
		return fmt.Errorf("%w: tenant_id contains path traversal", ErrPathTraversal)
	}
	for _, r := range id {
		if !isSafeIDRune(r, false) {
			return fmt.Errorf("%w: tenant_id contains invalid character %q", ErrValidation, r)
		}
	}
	return nil
}

// ValidateWebhookTargetURL parses rawURL and enforces SSRF restrictions unless allowPrivate is true.
func ValidateWebhookTargetURL(rawURL string, allowPrivate bool) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: target URL is required", ErrValidation)
	}

	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid target URL: %w", ErrValidation, err)
	}

	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("%w: unsupported URL scheme %q", ErrSSRFBlocked, parsed.Scheme)
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("%w: URL userinfo is not permitted", ErrSSRFBlocked)
	}

	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if host == "" {
		return nil, fmt.Errorf("%w: target URL host is required", ErrValidation)
	}
	if allowPrivate {
		return parsed, nil
	}

	if isBlockedHostname(host) {
		return nil, fmt.Errorf("%w: host %q is not permitted", ErrSSRFBlocked, host)
	}

	if addr, parseErr := parseHostAddr(host); parseErr == nil {
		if isBlockedAddr(addr) {
			return nil, fmt.Errorf("%w: address %q is not permitted", ErrSSRFBlocked, addr.String())
		}
	}

	return parsed, nil
}

// NormalizeAndValidate normalizes fields on r, validates inputs, and returns any scheduled dispatch time.
func (r *SubmitStreamRequest) NormalizeAndValidate(tenantID string, allowPrivateTargets bool) (*time.Time, error) {
	if r == nil {
		return nil, fmt.Errorf("%w: request body is required", ErrValidation)
	}

	r.SchemaVersion = strings.TrimSpace(r.SchemaVersion)
	r.TenantID = strings.TrimSpace(r.TenantID)
	r.StreamTopic = strings.TrimSpace(r.StreamTopic)
	r.TargetURL = strings.TrimSpace(r.TargetURL)
	r.HealthzURL = strings.TrimSpace(r.HealthzURL)
	r.ScheduleAt = strings.TrimSpace(r.ScheduleAt)

	if r.SchemaVersion == "" {
		r.SchemaVersion = SchemaVersionV2
	}
	if r.SchemaVersion != SchemaVersionV2 {
		return nil, fmt.Errorf("%w: unsupported schema_version %q", ErrValidation, r.SchemaVersion)
	}

	callerTenant := strings.TrimSpace(tenantID)
	if callerTenant != "" && r.TenantID != "" && r.TenantID != callerTenant {
		return nil, fmt.Errorf("%w: request tenant does not match authenticated tenant", ErrForbidden)
	}
	if r.TenantID == "" {
		r.TenantID = callerTenant
	}
	if err := ValidateTenantID(r.TenantID); err != nil {
		return nil, err
	}

	if err := ValidateSafeIdentifier(r.StreamTopic); err != nil {
		return nil, fmt.Errorf("invalid stream_topic: %w", err)
	}

	if _, err := ValidateWebhookTargetURL(r.TargetURL, allowPrivateTargets); err != nil {
		return nil, err
	}
	if r.HealthzURL != "" {
		if _, err := ValidateWebhookTargetURL(r.HealthzURL, allowPrivateTargets); err != nil {
			return nil, fmt.Errorf("invalid healthz_url: %w", err)
		}
	}

	if r.DelayMs > int64((1<<63-1)/time.Millisecond) {
		return nil, fmt.Errorf("%w: delay_ms overflows duration", ErrValidation)
	}
	if r.DelayMs < 0 {
		return nil, fmt.Errorf("%w: delay_ms must be non-negative", ErrValidation)
	}

	var scheduledFor *time.Time
	if r.ScheduleAt != "" {
		parsedTime, err := time.Parse(time.RFC3339Nano, r.ScheduleAt)
		if err != nil {
			return nil, fmt.Errorf("%w: schedule_at must be RFC3339: %w", ErrValidation, err)
		}
		utc := parsedTime.UTC()
		r.ScheduleAt = utc.Format(time.RFC3339Nano)
		scheduledFor = &utc
	} else if r.DelayMs > 0 {
		utc := time.Now().UTC().Add(time.Duration(r.DelayMs) * time.Millisecond)
		scheduledFor = &utc
	}

	if len(r.Payload) > MaxPayloadBytes {
		return nil, fmt.Errorf("%w: payload exceeds %d bytes", ErrValidation, MaxPayloadBytes)
	}
	if len(r.Payload) > 0 && !json.Valid(r.Payload) {
		return nil, fmt.Errorf("%w: payload must be valid JSON", ErrValidation)
	}

	if err := validateAndNormalizeChunks(r.Chunks, len(r.Payload)); err != nil {
		return nil, err
	}

	return scheduledFor, nil
}

// Keep numeric identifiers exact across admission, persistence and delivery.
// UseNumber alone would accept a second value after the first JSON document.
func decodePayloadJSON(raw []byte, dst *any) error {
	if !json.Valid(raw) {
		return fmt.Errorf("%w: invalid JSON payload", ErrValidation)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("decode JSON payload: %w", err)
	}
	return nil
}

// CanonicalRequestDigest computes a deterministic SHA-256 hex digest and canonical JSON bytes for r.
func CanonicalRequestDigest(r *SubmitStreamRequest) (string, []byte, error) {
	if r == nil {
		return "", nil, fmt.Errorf("%w: request is nil", ErrValidation)
	}

	var decodedPayload any
	if len(r.Payload) > 0 {
		if err := decodePayloadJSON(r.Payload, &decodedPayload); err != nil {
			return "", nil, fmt.Errorf("%w: invalid payload JSON: %w", ErrValidation, err)
		}
	}

	canonical := canonicalSubmitPayload{
		SchemaVersion: r.SchemaVersion,
		TenantID:      r.TenantID,
		StreamTopic:   r.StreamTopic,
		TargetURL:     r.TargetURL,
		HealthzURL:    r.HealthzURL,
		ScheduleAt:    r.ScheduleAt,
		DelayMs:       r.DelayMs,
		Priority:      r.Priority,
		Payload:       decodedPayload,
		Chunks:        r.Chunks,
		Metadata:      r.Metadata,
		Async:         r.Async,
		ForceFallback: r.ForceFallback,
	}

	raw, err := json.Marshal(canonical)
	if err != nil {
		return "", nil, fmt.Errorf("marshal canonical request: %w", err)
	}

	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), raw, nil
}

// ComputeStepChecksum calculates the SHA-256 hex checksum for a single audit chain checkpoint.
func ComputeStepChecksum(
	recordID, tenantID, payloadSHA256, prevChecksum string,
	seq int,
	from, to JobStatus,
	ts time.Time,
	detail string,
) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(
		h,
		"%s|%s|%s|%s|%d|%s|%s|%s|%s",
		recordID,
		tenantID,
		payloadSHA256,
		prevChecksum,
		seq,
		from,
		to,
		ts.UTC().Format(time.RFC3339Nano),
		detail,
	)
	return hex.EncodeToString(h.Sum(nil))
}

// TransitionState validates and applies a status transition on rec, appending a hash-chained checkpoint.
func TransitionState(rec *StateRecord, to JobStatus, detail string, now time.Time) error {
	if rec == nil {
		return fmt.Errorf("%w: state record is nil", ErrValidation)
	}
	if !IsValidTransition(rec.Status, to) {
		return fmt.Errorf("%w: cannot transition from %q to %q", ErrInvalidTransition, rec.Status, to)
	}

	ts := now.UTC()
	seq := len(rec.Checkpoints) + 1
	prev := rec.HeadChecksum
	checksum := ComputeStepChecksum(
		rec.ID,
		rec.TenantID,
		rec.PayloadSHA256,
		prev,
		seq,
		rec.Status,
		to,
		ts,
		detail,
	)

	rec.Checkpoints = append(rec.Checkpoints, AuditCheckpoint{
		Seq:          seq,
		FromStatus:   rec.Status,
		ToStatus:     to,
		Timestamp:    ts,
		Detail:       detail,
		PrevChecksum: prev,
		Checksum:     checksum,
	})
	rec.Status = to
	rec.HeadChecksum = checksum
	rec.UpdatedAt = ts

	return nil
}

// VerifyAuditChain recomputes every checkpoint in rec and returns ErrAuditTampered on any mismatch.
func VerifyAuditChain(rec *StateRecord) error {
	if rec == nil {
		return fmt.Errorf("%w: state record is nil", ErrValidation)
	}

	prev := ""
	for i, cp := range rec.Checkpoints {
		expectedSeq := i + 1
		if cp.Seq != expectedSeq {
			return fmt.Errorf("%w: checkpoint %d has sequence %d", ErrAuditTampered, expectedSeq, cp.Seq)
		}
		if cp.PrevChecksum != prev {
			return fmt.Errorf("%w: checkpoint %d previous checksum mismatch", ErrAuditTampered, expectedSeq)
		}

		expected := ComputeStepChecksum(
			rec.ID,
			rec.TenantID,
			rec.PayloadSHA256,
			prev,
			cp.Seq,
			cp.FromStatus,
			cp.ToStatus,
			cp.Timestamp,
			cp.Detail,
		)
		if cp.Checksum != expected {
			return fmt.Errorf("%w: checkpoint %d checksum mismatch", ErrAuditTampered, expectedSeq)
		}
		prev = cp.Checksum
	}

	if len(rec.Checkpoints) > 0 && rec.HeadChecksum != prev {
		return fmt.Errorf("%w: head checksum does not match latest checkpoint", ErrAuditTampered)
	}

	return nil
}

// SignCloudEventPayload returns an HMAC-SHA256 signature formatted as "sha256=<hex>".
func SignCloudEventPayload(secret string, payload []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(payload)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifyCloudEventSignature validates an HMAC-SHA256 signature in constant time.
func VerifyCloudEventSignature(secret string, payload []byte, sig string) bool {
	if secret == "" || sig == "" {
		return false
	}
	expected := SignCloudEventPayload(secret, payload)
	return hmac.Equal([]byte(expected), []byte(sig))
}

// EncodeGRPCFrame writes a 5-byte gRPC length-prefixed frame header followed by payload to w.
func EncodeGRPCFrame(w io.Writer, payload []byte) error {
	if w == nil {
		return fmt.Errorf("%w: writer is nil", ErrValidation)
	}
	if len(payload) > MaxPayloadBytes {
		return fmt.Errorf("%w: frame payload exceeds %d bytes", ErrValidation, MaxPayloadBytes)
	}

	var header [grpcFrameHeaderLen]byte
	header[0] = 0x00
	binary.BigEndian.PutUint32(header[1:], uint32(len(payload))) //nolint:gosec // Bounded by MaxPayloadBytes (4 MiB).

	if _, err := w.Write(header[:]); err != nil {
		return fmt.Errorf("write gRPC frame header: %w", err)
	}
	if len(payload) > 0 {
		if _, err := w.Write(payload); err != nil {
			return fmt.Errorf("write gRPC frame payload: %w", err)
		}
	}

	return nil
}

// DecodeGRPCFrame reads a single 5-byte length-prefixed gRPC frame from r up to maxBytes.
func DecodeGRPCFrame(r io.Reader, maxBytes int) ([]byte, error) {
	if r == nil {
		return nil, fmt.Errorf("%w: reader is nil", ErrValidation)
	}
	if maxBytes <= 0 || maxBytes > MaxPayloadBytes {
		maxBytes = MaxPayloadBytes
	}

	var header [grpcFrameHeaderLen]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, fmt.Errorf("read gRPC frame header: %w", err)
	}
	if header[0] != 0x00 {
		return nil, fmt.Errorf("%w: unsupported gRPC compression flag %d", ErrValidation, header[0])
	}

	frameLen := binary.BigEndian.Uint32(header[1:])
	if uint64(frameLen) > uint64(maxBytes) {
		return nil, fmt.Errorf("%w: gRPC frame length %d exceeds limit %d", ErrValidation, frameLen, maxBytes)
	}

	payload := make([]byte, frameLen)
	if frameLen > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			return nil, fmt.Errorf("read gRPC frame payload: %w", err)
		}
	}

	return payload, nil
}

func isSafeIDRune(r rune, allowColon bool) bool {
	if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
		return true
	}
	if r == '.' || r == '_' || r == '-' {
		return true
	}
	return allowColon && r == ':'
}

func isBlockedHostname(host string) bool {
	cleaned := strings.TrimSuffix(host, ".")
	if cleaned == "localhost" || cleaned == "metadata" || cleaned == "instance-data" {
		return true
	}
	if strings.HasSuffix(cleaned, ".localhost") ||
		strings.HasSuffix(cleaned, ".local") ||
		strings.HasSuffix(cleaned, ".internal") {
		return true
	}
	return false
}

func parseHostAddr(host string) (netip.Addr, error) {
	unbracketed := strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	if zoneIdx := strings.IndexByte(unbracketed, '%'); zoneIdx >= 0 {
		unbracketed = unbracketed[:zoneIdx]
	}
	addr, err := netip.ParseAddr(unbracketed)
	if err != nil {
		return netip.Addr{}, err
	}
	return addr.Unmap(), nil
}

func isBlockedAddr(addr netip.Addr) bool {
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() {
		return true
	}
	if cgnatPrefix.Contains(addr) ||
		thisNetPrefix.Contains(addr) ||
		linkLocalV4.Contains(addr) ||
		linkLocalV6.Contains(addr) ||
		uniqueLocalV6.Contains(addr) ||
		multicastV4Net.Contains(addr) {
		return true
	}
	return false
}

func validateAndNormalizeChunks(chunks []StreamChunk, payloadBytes int) error {
	totalBytes := payloadBytes
	for i := range chunks {
		if chunks[i].Sequence < 0 {
			return fmt.Errorf("%w: chunk %d sequence must be non-negative", ErrValidation, i)
		}
		if chunks[i].PayloadBase64 == "" {
			continue
		}
		decoded, err := base64.StdEncoding.DecodeString(chunks[i].PayloadBase64)
		if err != nil {
			return fmt.Errorf("%w: chunk %d invalid base64 payload: %w", ErrValidation, i, err)
		}
		totalBytes += len(decoded)
		if totalBytes > MaxPayloadBytes {
			return fmt.Errorf("%w: combined payload and chunks exceed %d bytes", ErrValidation, MaxPayloadBytes)
		}

		sum := sha256.Sum256(decoded)
		computed := hex.EncodeToString(sum[:])
		if chunks[i].ChecksumSHA256 == "" {
			chunks[i].ChecksumSHA256 = computed
		} else if !strings.EqualFold(chunks[i].ChecksumSHA256, computed) {
			return fmt.Errorf("%w: chunk %d checksum mismatch", ErrValidation, i)
		}
	}
	return nil
}
