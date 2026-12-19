package template

import (
	"bytes"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Module, contract, protocol, and transport constants for R01-F05.
const (
	// ModuleID identifies the template merge engine module.
	ModuleID = "template_merge_engine"
	// SchemaVersionV2 is the canonical schema version for R01-F05 manifests and checks.
	SchemaVersionV2 = "2026-01-v2"
	// EventTypeV1 is the CloudEvents type emitted by the template merge engine.
	EventTypeV1 = "com.signet.r01.template_merge_engine.v1"
	// EntityName is the persisted state entity name for F05 records.
	EntityName = "gootrjberg_core_f05_state_f05"
	// GRPCCodecName is the wire codec name used by the internal verification service.
	GRPCCodecName = "json"
	// GRPCServiceName is the fully qualified gRPC service name for verification checks.
	GRPCServiceName = "gootrjberg.template.v2.TemplateMergeCheckService"
	// BaseRoute is the HTTP v2 base path for the template merge engine.
	BaseRoute = "/api/v2/gootrjberg/template-merge-engine"
	// HeaderIdempotencyKey is the HTTP request header carrying the idempotency key.
	HeaderIdempotencyKey = "Idempotency-Key"
	// HeaderIdempotencyReplayed is the HTTP response header indicating a replayed response.
	HeaderIdempotencyReplayed = "X-Idempotency-Replayed"
	// HeaderTenantID is the HTTP header carrying the tenant identifier.
	HeaderTenantID = "X-Tenant-ID"
	// HeaderCorrelationID is the HTTP header carrying the correlation identifier.
	HeaderCorrelationID = "X-Correlation-ID"
	// EventBufferSize is the default channel buffer size for event subscribers.
	EventBufferSize = 1000
	// CloudEventsSpecVersion is the CloudEvents specification version.
	CloudEventsSpecVersion = "1.0"
)

// Operational limits, cache bounds, timeouts, and resilience defaults.
const (
	// MaxPayloadBytes is the maximum aggregate payload size (16 MiB).
	MaxPayloadBytes = 16 << 20
	// MaxPDFBytes is the maximum size of a single input PDF document (12 MiB).
	MaxPDFBytes = 12 << 20
	// MaxSources is the maximum number of source PDFs in a merge manifest.
	MaxSources = 16
	// MaxDAGNodes is the maximum number of nodes allowed in a policy DAG.
	MaxDAGNodes = 128
	// MaxDAGDepth is the maximum longest-path depth allowed in a policy DAG.
	MaxDAGDepth = 16
	// MaxVerifyCacheEntries is the maximum number of entries in the verification cache.
	MaxVerifyCacheEntries = 4096
	// DefaultVerifyCacheTTL is the default time-to-live for cached verification decisions.
	DefaultVerifyCacheTTL = 5 * time.Minute
	// DefaultConnectTimeout is the default connection timeout for downstream backends.
	DefaultConnectTimeout = 1500 * time.Millisecond
	// DefaultSyncTimeout is the default timeout for synchronous verification calls.
	DefaultSyncTimeout = 5000 * time.Millisecond
	// DefaultMediaTimeout is the default timeout for PDF media processing calls.
	DefaultMediaTimeout = 30000 * time.Millisecond
	// DefaultFallbackTimeout is the deterministic offline fallback timeout budget (< 500ms).
	DefaultFallbackTimeout = 400 * time.Millisecond
	// DefaultMaxRetries is the default maximum retry count for retryable operations.
	DefaultMaxRetries = 3
	// DefaultBreakerFailures is the consecutive failure threshold to trip a circuit breaker.
	DefaultBreakerFailures = 5
	// DefaultBreakerWindow is the sliding window for circuit breaker failure counting.
	DefaultBreakerWindow = 30 * time.Second
	// DefaultBreakerProbeInterval is the half-open probe interval for a tripped circuit breaker.
	DefaultBreakerProbeInterval = 15 * time.Second
	// MaxVariables is the maximum number of template variables permitted per manifest.
	MaxVariables = 64
	// MaxMetadataEntries is the maximum number of metadata entries permitted per manifest.
	MaxMetadataEntries = 64
	// MaxIdentifierLength is the maximum length of identifiers and map keys.
	MaxIdentifierLength = 128
	// MaxValueLength is the maximum length of variable and metadata values.
	MaxValueLength = 4096
	// MaxPDFObjStmCount is the maximum number of /ObjStm markers permitted per input PDF.
	MaxPDFObjStmCount = 64
	// MaxPDFDictDepth is the maximum nested dictionary depth permitted per input PDF.
	MaxPDFDictDepth = 64
	// pdfEOFTailWindow is the trailing byte window inspected for %%EOF.
	pdfEOFTailWindow = 1024
)

// Structured error codes defined under the OWN-01 contract.
const (
	// ErrCodeValidation indicates request or payload validation failed.
	ErrCodeValidation = "OWN01_VALIDATION_FAILED"
	// ErrCodeUnauthorized indicates missing or invalid authentication credentials.
	ErrCodeUnauthorized = "OWN01_UNAUTHORIZED"
	// ErrCodeForbidden indicates an authorization or tenant isolation violation.
	ErrCodeForbidden = "OWN01_FORBIDDEN"
	// ErrCodeNotFound indicates a requested resource was not found.
	ErrCodeNotFound = "OWN01_NOT_FOUND"
	// ErrCodeIdempotencyConflict indicates an idempotency key was reused with a different payload.
	ErrCodeIdempotencyConflict = "OWN01_IDEMPOTENCY_CONFLICT"
	// ErrCodePolicyDenied indicates policy DAG evaluation denied the request.
	ErrCodePolicyDenied = "OWN01_POLICY_DENIED"
	// ErrCodeSignatureInvalid indicates Ed25519 signature verification failed.
	ErrCodeSignatureInvalid = "OWN01_SIGNATURE_INVALID"
	// ErrCodeTamperDetected indicates an audit chain or digest integrity check failed.
	ErrCodeTamperDetected = "OWN01_TAMPER_DETECTED"
	// ErrCodeProviderUnavailable indicates a required backend provider is unavailable.
	ErrCodeProviderUnavailable = "OWN01_PROVIDER_UNAVAILABLE"
	// ErrCodeBackpressure indicates the service rejected the request due to load shedding.
	ErrCodeBackpressure = "OWN01_BACKPRESSURE_LIMIT"
)

// Sentinel errors returned by the template merge engine.
var (
	// ErrValidation indicates malformed or out-of-bounds input.
	ErrValidation = errors.New("validation failed")
	// ErrUnauthorized indicates authentication failed.
	ErrUnauthorized = errors.New("unauthorized")
	// ErrForbidden indicates access or tenant isolation was denied.
	ErrForbidden = errors.New("forbidden")
	// ErrNotFound indicates the target record, key, or policy does not exist.
	ErrNotFound = errors.New("not found")
	// ErrIdempotencyConflict indicates an idempotency key payload mismatch.
	ErrIdempotencyConflict = errors.New("idempotency conflict")
	// ErrPolicyDenied indicates the policy DAG denied execution.
	ErrPolicyDenied = errors.New("policy denied")
	// ErrDAGCycle indicates a policy DAG contains a dependency cycle.
	ErrDAGCycle = errors.New("policy DAG cycle detected")
	// ErrDAGLimitExceeded indicates a policy DAG exceeded node or depth limits.
	ErrDAGLimitExceeded = errors.New("policy DAG limit exceeded")
	// ErrSignatureInvalid indicates a cryptographic signature failed verification.
	ErrSignatureInvalid = errors.New("signature invalid")
	// ErrKeyNotFound indicates a trusted signing key was not found for the tenant.
	ErrKeyNotFound = errors.New("trusted key not found")
	// ErrKeyRevoked indicates a trusted signing key has been revoked or expired.
	ErrKeyRevoked = errors.New("trusted key revoked or expired")
	// ErrDigestMismatch indicates a computed SHA-256 digest did not match the expected value.
	ErrDigestMismatch = errors.New("digest mismatch")
	// ErrAuditTampered indicates tamper-evident audit chain verification failed.
	ErrAuditTampered = errors.New("audit chain tampered")
	// ErrProviderUnavailable indicates the downstream rendering or merge provider is unavailable.
	ErrProviderUnavailable = errors.New("provider unavailable")
	// ErrBackpressure indicates concurrency or queue limits were exceeded.
	ErrBackpressure = errors.New("backpressure limit exceeded")
	// ErrPathTraversal indicates an identifier or filename contains path traversal sequences.
	ErrPathTraversal = errors.New("path traversal detected")
)

// ErrorEnvelope is the structured error payload returned by the engine and API.
type ErrorEnvelope struct {
	Code                 string         `json:"code"`
	Message              string         `json:"message"`
	Retryable            bool           `json:"retryable"`
	DegradedFallbackUsed bool           `json:"degraded_fallback_used"`
	CorrelationID        string         `json:"correlation_id,omitempty"`
	Details              map[string]any `json:"details,omitempty"`
}

// JobStatus represents the finite-state machine status of a merge job.
type JobStatus string

// JobStatus values for the merge job finite-state machine.
const (
	// JobStatusQueued indicates the job has been accepted and queued.
	JobStatusQueued JobStatus = "queued"
	// JobStatusVerifying indicates signature and policy verification is in progress.
	JobStatusVerifying JobStatus = "verifying"
	// JobStatusMerging indicates PDF template merging is in progress.
	JobStatusMerging JobStatus = "merging"
	// JobStatusCompleted indicates the merge completed through the primary backend.
	JobStatusCompleted JobStatus = "completed"
	// JobStatusDenied indicates governance verification denied the job.
	JobStatusDenied JobStatus = "denied"
	// JobStatusFailed indicates execution failed with an error.
	JobStatusFailed JobStatus = "failed"
	// JobStatusDegradedCompleted indicates the merge completed via the deterministic offline fallback.
	JobStatusDegradedCompleted JobStatus = "degraded_completed"
)

// IsTerminalStatus reports whether status is a terminal job state.
func IsTerminalStatus(status JobStatus) bool {
	switch status {
	case JobStatusCompleted, JobStatusDenied, JobStatusFailed, JobStatusDegradedCompleted:
		return true
	case JobStatusQueued, JobStatusVerifying, JobStatusMerging:
		return false
	default:
		return false
	}
}

// IsValidTransition reports whether transitioning from one job status to another is permitted.
func IsValidTransition(from, to JobStatus) bool {
	switch from {
	case "":
		return to == JobStatusQueued
	case JobStatusQueued:
		return to == JobStatusVerifying || to == JobStatusDenied || to == JobStatusFailed
	case JobStatusVerifying:
		return to == JobStatusMerging || to == JobStatusDenied || to == JobStatusFailed
	case JobStatusMerging:
		return to == JobStatusCompleted || to == JobStatusDegradedCompleted || to == JobStatusFailed
	case JobStatusCompleted, JobStatusDenied, JobStatusFailed, JobStatusDegradedCompleted:
		return false
	default:
		return false
	}
}

// KeyStatus represents the lifecycle state of a tenant signing key.
type KeyStatus string

// KeyStatus values for tenant Ed25519 keys.
const (
	// KeyStatusActive indicates the key is active for signing and verification.
	KeyStatusActive KeyStatus = "active"
	// KeyStatusVerifyOnly indicates a rotated key that remains valid for verification only.
	KeyStatusVerifyOnly KeyStatus = "verify_only"
	// KeyStatusRevoked indicates the key has been revoked and must be rejected.
	KeyStatusRevoked KeyStatus = "revoked"
)

// TrustedKey describes a tenant-scoped Ed25519 public key managed by [KeyRegistry].
type TrustedKey struct {
	KeyID           string     `json:"key_id"`
	TenantID        string     `json:"tenant_id"`
	PublicKeyBase64 string     `json:"public_key_base64"`
	Status          KeyStatus  `json:"status"`
	CreatedAt       time.Time  `json:"created_at"`
	RotatedAt       time.Time  `json:"rotated_at,omitempty"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
}

// PolicyRuleKind identifies the rule evaluated by a [PolicyNode].
type PolicyRuleKind string

// PolicyRuleKind values supported by [EvaluatePolicyDAG].
const (
	// PolicyRuleRequireSignature requires a verified Ed25519 manifest signature.
	PolicyRuleRequireSignature PolicyRuleKind = "require_signature"
	// PolicyRuleMaxSources caps the number of input PDF sources.
	PolicyRuleMaxSources PolicyRuleKind = "max_sources"
	// PolicyRuleMaxTotalBytes caps the aggregate input payload size in bytes.
	PolicyRuleMaxTotalBytes PolicyRuleKind = "max_total_bytes"
	// PolicyRuleAllowedTemplatePrefix restricts template IDs to configured prefixes.
	PolicyRuleAllowedTemplatePrefix PolicyRuleKind = "allowed_template_prefix"
	// PolicyRuleRequireMetadataKeys requires configured metadata keys to be non-empty.
	PolicyRuleRequireMetadataKeys PolicyRuleKind = "require_metadata_keys"
	// PolicyRuleDenyUntrustedVariables blocks disallowed variable keys or injection tokens.
	PolicyRuleDenyUntrustedVariables PolicyRuleKind = "deny_untrusted_variables"
	// PolicyRuleRequireTenantMatch enforces tenant identity matching against the policy.
	PolicyRuleRequireTenantMatch PolicyRuleKind = "require_tenant_match"
)

// PolicyNode is a single rule node within a [PolicyDAG].
type PolicyNode struct {
	ID         string            `json:"id"`
	DependsOn  []string          `json:"depends_on,omitempty"`
	Kind       PolicyRuleKind    `json:"kind"`
	Params     map[string]string `json:"params,omitempty"`
	FailClosed bool              `json:"fail_closed"`
}

// PolicyDAG defines a directed acyclic graph of governance rules.
type PolicyDAG struct {
	PolicyID string       `json:"policy_id"`
	Version  string       `json:"version"`
	TenantID string       `json:"tenant_id"`
	Nodes    []PolicyNode `json:"nodes"`
}

// PolicyNodeResult records the outcome of evaluating a single [PolicyNode].
type PolicyNodeResult struct {
	NodeID     string         `json:"node_id"`
	Kind       PolicyRuleKind `json:"kind"`
	Allowed    bool           `json:"allowed"`
	Reason     string         `json:"reason,omitempty"`
	DurationUs int64          `json:"duration_us"`
}

// PolicyDecision records the aggregate result of evaluating a [PolicyDAG].
type PolicyDecision struct {
	PolicyID        string             `json:"policy_id"`
	Allowed         bool               `json:"allowed"`
	EvaluationOrder []string           `json:"evaluation_order"`
	Results         []PolicyNodeResult `json:"results"`
	DenyReason      string             `json:"deny_reason,omitempty"`
	EvaluatedAt     time.Time          `json:"evaluated_at"`
	DurationUs      int64              `json:"duration_us"`
}

// TemplateSource describes a single base64-encoded PDF input in a [MergeManifest].
type TemplateSource struct {
	Name           string `json:"name"`
	PDFBase64      string `json:"pdf_base64"`
	ExpectedSHA256 string `json:"expected_sha256,omitempty"`
}

// MergeManifest is the request payload describing a template PDF merge operation.
type MergeManifest struct {
	SchemaVersion   string            `json:"schema_version"`
	TemplateID      string            `json:"template_id"`
	TenantID        string            `json:"tenant_id"`
	Sources         []TemplateSource  `json:"sources"`
	Variables       map[string]string `json:"variables,omitempty"`
	Metadata        map[string]string `json:"metadata,omitempty"`
	PolicyID        string            `json:"policy_id,omitempty"`
	InlinePolicy    *PolicyDAG        `json:"inline_policy,omitempty"`
	SignatureKeyID  string            `json:"signature_key_id,omitempty"`
	SignatureBase64 string            `json:"signature_base64,omitempty"`
	Async           bool              `json:"async,omitempty"`
	ForceFallback   bool              `json:"force_fallback,omitempty"`
}

// AuditCheckpoint records a single tamper-evident state transition in a [StateRecord].
type AuditCheckpoint struct {
	ResultSHA256   string    `json:"result_sha256,omitempty"`
	DecisionSHA256 string    `json:"decision_sha256,omitempty"`
	Seq            int       `json:"seq"`
	From           JobStatus `json:"from"`
	To             JobStatus `json:"to"`
	Timestamp      time.Time `json:"timestamp"`
	Detail         string    `json:"detail,omitempty"`
	PrevChecksum   string    `json:"prev_checksum"`
	Checksum       string    `json:"checksum"`
}

// StateRecord is the persisted state entity for gootrjberg_core_f05_state_f05.
type StateRecord struct {
	ID                   string            `json:"id"`
	Entity               string            `json:"entity"`
	TenantID             string            `json:"tenant_id"`
	IdempotencyKey       string            `json:"idempotency_key,omitempty"`
	PayloadSHA256        string            `json:"payload_sha256"`
	Status               JobStatus         `json:"status"`
	PayloadJSON          string            `json:"payload_json,omitempty"`
	ManifestSHA256       string            `json:"manifest_sha256"`
	ArtifactSHA256       string            `json:"artifact_sha256,omitempty"`
	ArtifactSizeBytes    int64             `json:"artifact_size_bytes,omitempty"`
	PageCount            int               `json:"page_count,omitempty"`
	SignatureKeyID       string            `json:"signature_key_id,omitempty"`
	SignatureVerified    bool              `json:"signature_verified"`
	PolicyDecision       *PolicyDecision   `json:"policy_decision,omitempty"`
	BackendUsed          string            `json:"backend_used,omitempty"`
	DegradedFallbackUsed bool              `json:"degraded_fallback_used"`
	AuditChecksum        string            `json:"audit_checksum"`
	StepCount            int               `json:"step_count"`
	Checkpoints          []AuditCheckpoint `json:"checkpoints,omitempty"`
	Error                *ErrorEnvelope    `json:"error,omitempty"`
	CreatedAt            time.Time         `json:"created_at"`
	UpdatedAt            time.Time         `json:"updated_at"`
	CompletedAt          *time.Time        `json:"completed_at,omitempty"`
}

// CreateMergeResponse is returned when a merge job is created or replayed.
type CreateMergeResponse struct {
	Record              *StateRecord `json:"record"`
	ReportURL           string       `json:"report_url"`
	EventsURL           string       `json:"events_url"`
	ArtifactURL         string       `json:"artifact_url"`
	IdempotencyReplayed bool         `json:"idempotency_replayed"`
}

// VerifyCheckRequest is the request payload for cryptographic and policy verification.
type VerifyCheckRequest struct {
	SchemaVersion   string            `json:"schema_version"`
	TenantID        string            `json:"tenant_id"`
	TemplateID      string            `json:"template_id"`
	ManifestSHA256  string            `json:"manifest_sha256"`
	SourcesCount    int               `json:"sources_count"`
	TotalBytes      int64             `json:"total_bytes"`
	Metadata        map[string]string `json:"metadata,omitempty"`
	Variables       map[string]string `json:"variables,omitempty"`
	PolicyID        string            `json:"policy_id,omitempty"`
	InlinePolicy    *PolicyDAG        `json:"inline_policy,omitempty"`
	SignatureKeyID  string            `json:"signature_key_id,omitempty"`
	SignatureBase64 string            `json:"signature_base64,omitempty"`
	BypassCache     bool              `json:"bypass_cache,omitempty"`
}

// VerifyCheckResponse is the decision payload returned by [GovernanceEngine.VerifyCheck].
type VerifyCheckResponse struct {
	Allowed           bool            `json:"allowed"`
	SignatureVerified bool            `json:"signature_verified"`
	DigestVerified    bool            `json:"digest_verified"`
	CacheHit          bool            `json:"cache_hit"`
	PolicyDecision    *PolicyDecision `json:"policy_decision,omitempty"`
	ErrorCode         string          `json:"error_code,omitempty"`
	Reason            string          `json:"reason,omitempty"`
	LatencyUs         int64           `json:"latency_us"`
	CheckedAt         time.Time       `json:"checked_at"`
	AuditDigest       string          `json:"audit_digest"`
}

// HealthCheckRequest is the request payload for internal health probes.
type HealthCheckRequest struct {
	Service string `json:"service,omitempty"`
}

// HealthCheckResponse reports the health, active backend, and circuit breaker state.
type HealthCheckResponse struct {
	Status       string    `json:"status"`
	Backend      string    `json:"backend"`
	CircuitState string    `json:"circuit_state"`
	LatencyUs    int64     `json:"latency_us"`
	CheckedAt    time.Time `json:"checked_at"`
}

// CloudEvent is a CloudEvents 1.0 envelope emitted for merge lifecycle transitions.
type CloudEvent struct {
	SpecVersion     string    `json:"specversion"`
	ID              string    `json:"id"`
	Source          string    `json:"source"`
	Type            string    `json:"type"`
	Subject         string    `json:"subject,omitempty"`
	Time            time.Time `json:"time"`
	DataContentType string    `json:"datacontenttype"`
	Data            any       `json:"data"`
}

// HasPathTraversal reports whether p contains path traversal markers or path separators.
func HasPathTraversal(p string) bool {
	if p == "" {
		return false
	}
	lower := strings.ToLower(p)
	if strings.Contains(p, "..") ||
		strings.Contains(p, "/") ||
		strings.Contains(p, `\`) ||
		strings.ContainsRune(p, '\x00') ||
		strings.Contains(lower, "%2e") ||
		strings.Contains(lower, "%2f") ||
		strings.Contains(lower, "%5c") {
		return true
	}
	return false
}

// ValidateSafeIdentifier verifies that id uses only [a-zA-Z0-9._:-], has length 1..128,
// and contains no path traversal sequences.
func ValidateSafeIdentifier(id string) error {
	if id == "" || len(id) > MaxIdentifierLength {
		return fmt.Errorf("identifier length must be between 1 and %d: %w", MaxIdentifierLength, ErrValidation)
	}
	if HasPathTraversal(id) {
		return fmt.Errorf("identifier %q contains path traversal sequence: %w", id, ErrPathTraversal)
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		isAllowedPunct := c == '.' || c == '_' || c == ':' || c == '-'
		if !isAlphaNum && !isAllowedPunct {
			return fmt.Errorf("identifier %q contains invalid character %q: %w", id, c, ErrValidation)
		}
	}
	return nil
}

// ValidateTenantID verifies that id is a valid tenant identifier.
func ValidateTenantID(id string) error {
	if err := ValidateSafeIdentifier(id); err != nil {
		return fmt.Errorf("invalid tenant_id: %w", err)
	}
	return nil
}

// ValidatePDFBytes validates basic PDF framing, size bounds, %%EOF presence,
// /ObjStm count, and nested dictionary depth.
func ValidatePDFBytes(raw []byte) error {
	if len(raw) == 0 {
		return fmt.Errorf("PDF payload is empty: %w", ErrValidation)
	}
	if len(raw) > MaxPDFBytes {
		return fmt.Errorf("PDF size %d exceeds limit %d: %w", len(raw), MaxPDFBytes, ErrValidation)
	}
	if !bytes.HasPrefix(raw, []byte("%PDF-")) {
		return fmt.Errorf("PDF payload missing %%PDF- header: %w", ErrValidation)
	}
	tailStart := 0
	if len(raw) > pdfEOFTailWindow {
		tailStart = len(raw) - pdfEOFTailWindow
	}
	if !bytes.Contains(raw[tailStart:], []byte("%%EOF")) {
		return fmt.Errorf("PDF payload missing %%%%EOF trailer within trailing %d bytes: %w", pdfEOFTailWindow, ErrValidation)
	}
	if bytes.Count(raw, []byte("/ObjStm")) > MaxPDFObjStmCount {
		return fmt.Errorf("PDF /ObjStm count exceeds limit %d: %w", MaxPDFObjStmCount, ErrValidation)
	}
	if err := checkPDFDictDepth(raw, MaxPDFDictDepth); err != nil {
		return err
	}
	return nil
}

func checkPDFDictDepth(raw []byte, maxDepth int) error {
	depth := 0
	inStream := false
	streamStart := []byte("stream")
	streamEnd := []byte("endstream")

	for i := 0; i < len(raw); i++ {
		if inStream {
			if bytes.HasPrefix(raw[i:], streamEnd) {
				inStream = false
				i += len(streamEnd) - 1
			}
			continue
		}
		if bytes.HasPrefix(raw[i:], streamStart) && isStreamKeyword(raw, i) {
			inStream = true
			i += len(streamStart) - 1
			continue
		}
		if i+1 < len(raw) && raw[i] == '<' && raw[i+1] == '<' {
			depth++
			if depth > maxDepth {
				return fmt.Errorf("PDF dictionary nesting depth exceeds limit %d: %w", maxDepth, ErrValidation)
			}
			i++
			continue
		}
		if i+1 < len(raw) && raw[i] == '>' && raw[i+1] == '>' {
			if depth > 0 {
				depth--
			}
			i++
		}
	}
	return nil
}

func isStreamKeyword(raw []byte, idx int) bool {
	if idx > 0 {
		prev := raw[idx-1]
		if prev != '\n' && prev != '\r' && prev != ' ' && prev != '\t' && prev != '>' {
			return false
		}
	}
	after := idx + len("stream")
	if after >= len(raw) {
		return false
	}
	return raw[after] == '\n' || raw[after] == '\r'
}

// CanonicalManifestDigest computes the deterministic canonical JSON representation
// and hex SHA-256 digest of req, excluding SignatureBase64 so signatures cover the
// canonical manifest itself.
func CanonicalManifestDigest(req *MergeManifest) (string, []byte, error) {
	if req == nil {
		return "", nil, fmt.Errorf("merge manifest is nil: %w", ErrValidation)
	}
	clone := *req
	clone.SignatureBase64 = ""
	raw, err := json.Marshal(clone)
	if err != nil {
		return "", nil, fmt.Errorf("marshal canonical manifest: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), raw, nil
}

// CanonicalPayloadDigest computes the deterministic canonical JSON representation
// and hex SHA-256 digest of the complete MergeManifest, including SignatureBase64,
// for idempotency deduplication.
func CanonicalPayloadDigest(req *MergeManifest) (string, []byte, error) {
	if req == nil {
		return "", nil, fmt.Errorf("merge manifest is nil: %w", ErrValidation)
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return "", nil, fmt.Errorf("marshal canonical payload: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), raw, nil
}

// SignManifestEd25519 signs the canonical manifest SHA-256 digest of req using
// an Ed25519 private key and returns the manifest hex digest and base64 signature.
func SignManifestEd25519(priv ed25519.PrivateKey, req *MergeManifest) (string, string, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return "", "", fmt.Errorf("invalid Ed25519 private key length %d: %w", len(priv), ErrSignatureInvalid)
	}
	manifestSHA, _, err := CanonicalManifestDigest(req)
	if err != nil {
		return "", "", fmt.Errorf("compute manifest digest for signing: %w", err)
	}
	sig := ed25519.Sign(priv, []byte(manifestSHA))
	return manifestSHA, base64.StdEncoding.EncodeToString(sig), nil
}

// NormalizeAndValidate normalizes default fields, validates tenant isolation,
// identifiers, source PDF payloads, optional per-source SHA-256 digests, and
// variable/metadata safety bounds, returning the decoded PDF byte slices.
func (req *MergeManifest) NormalizeAndValidate(tenantID string) ([][]byte, error) {
	if req == nil {
		return nil, fmt.Errorf("merge manifest is nil: %w", ErrValidation)
	}
	if err := ValidateTenantID(tenantID); err != nil {
		return nil, err
	}
	if req.SchemaVersion == "" {
		req.SchemaVersion = SchemaVersionV2
	}
	if req.SchemaVersion != SchemaVersionV2 {
		return nil, fmt.Errorf("unsupported schema_version %q, expected %q: %w", req.SchemaVersion, SchemaVersionV2, ErrValidation)
	}
	if req.TenantID == "" {
		req.TenantID = tenantID
	} else if req.TenantID != tenantID {
		return nil, fmt.Errorf("manifest tenant_id %q does not match caller tenant %q: %w", req.TenantID, tenantID, ErrForbidden)
	}
	if err := ValidateSafeIdentifier(req.TemplateID); err != nil {
		return nil, fmt.Errorf("invalid template_id: %w", err)
	}
	if req.PolicyID != "" {
		if err := ValidateSafeIdentifier(req.PolicyID); err != nil {
			return nil, fmt.Errorf("invalid policy_id: %w", err)
		}
	}
	if req.SignatureKeyID != "" {
		if err := ValidateSafeIdentifier(req.SignatureKeyID); err != nil {
			return nil, fmt.Errorf("invalid signature_key_id: %w", err)
		}
	}
	if len(req.Sources) == 0 || len(req.Sources) > MaxSources {
		return nil, fmt.Errorf("sources count %d must be between 1 and %d: %w", len(req.Sources), MaxSources, ErrValidation)
	}

	if err := validateStringMap("variables", req.Variables, MaxVariables); err != nil {
		return nil, err
	}
	if err := validateStringMap("metadata", req.Metadata, MaxMetadataEntries); err != nil {
		return nil, err
	}

	decoded := make([][]byte, 0, len(req.Sources))
	var totalBytes int64
	for i := range req.Sources {
		src := &req.Sources[i]
		if src.Name == "" {
			src.Name = fmt.Sprintf("source-%d.pdf", i+1)
		} else if err := ValidateSafeIdentifier(src.Name); err != nil {
			return nil, fmt.Errorf("invalid source[%d].name: %w", i, err)
		}
		if src.PDFBase64 == "" {
			return nil, fmt.Errorf("source[%d].pdf_base64 is empty: %w", i, ErrValidation)
		}
		raw, err := base64.StdEncoding.DecodeString(src.PDFBase64)
		if err != nil {
			return nil, fmt.Errorf("decode source[%d].pdf_base64: %w", i, ErrValidation)
		}
		if err := ValidatePDFBytes(raw); err != nil {
			return nil, fmt.Errorf("validate source[%d] (%s): %w", i, src.Name, err)
		}
		totalBytes += int64(len(raw))
		if totalBytes > MaxPayloadBytes {
			return nil, fmt.Errorf("aggregate PDF payload size %d exceeds limit %d: %w", totalBytes, MaxPayloadBytes, ErrValidation)
		}
		if src.ExpectedSHA256 != "" {
			expected := strings.ToLower(strings.TrimSpace(src.ExpectedSHA256))
			if !isHexSHA256(expected) {
				return nil, fmt.Errorf("source[%d].expected_sha256 is not a valid hex SHA-256: %w", i, ErrValidation)
			}
			actualSum := sha256.Sum256(raw)
			actualHex := hex.EncodeToString(actualSum[:])
			if !hmac.Equal([]byte(actualHex), []byte(expected)) {
				return nil, fmt.Errorf("source[%d] (%s) SHA-256 mismatch: %w", i, src.Name, ErrDigestMismatch)
			}
			src.ExpectedSHA256 = expected
		}
		decoded = append(decoded, raw)
	}

	return decoded, nil
}

func validateStringMap(field string, m map[string]string, maxEntries int) error {
	if len(m) > maxEntries {
		return fmt.Errorf("%s entry count %d exceeds limit %d: %w", field, len(m), maxEntries, ErrValidation)
	}
	for k, v := range m {
		if err := ValidateSafeIdentifier(k); err != nil {
			return fmt.Errorf("invalid %s key %q: %w", field, k, err)
		}
		if len(v) > MaxValueLength {
			return fmt.Errorf("%s[%q] value length %d exceeds limit %d: %w", field, k, len(v), MaxValueLength, ErrValidation)
		}
		if hasControlOrInjectionChars(v) {
			return fmt.Errorf("%s[%q] contains disallowed control or template-injection sequence: %w", field, k, ErrValidation)
		}
	}
	return nil
}

func hasControlOrInjectionChars(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b < 0x20 || b == 0x7f {
			return true
		}
	}
	if strings.Contains(s, "{{") ||
		strings.Contains(s, "}}") ||
		strings.Contains(s, "${") ||
		strings.Contains(s, "<%") ||
		strings.Contains(s, "%>") {
		return true
	}
	return false
}

func isHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}
