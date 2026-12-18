package chromium

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

const (
	// ContractName identifies the HTTP PDF render contract version.
	ContractName = "contracts.pdf.render.http.v1"
	// OwnerID identifies the owning service boundary for this feature.
	OwnerID = "OWN-01"
	// FeatureID identifies the Chromium PDF/A-2b feature.
	FeatureID = "R01-F01"
	// SchemaVersionV2 is the supported render request schema version.
	SchemaVersionV2 = "2026-01-v2"
	// EventTypeV1 is the CloudEvents type emitted over SSE for R01-F01.
	EventTypeV1 = "com.signet.r01.chromium_pdf_a_2b.v1"
	// TableNameState is the persistence table name for job state records.
	TableNameState = "gootrjberg_core_f01_state_f01"
	// PDFProfilePDFA2b is the canonical ISO 19005-2 PDF/A-2b profile identifier.
	PDFProfilePDFA2b = "PDF/A-2b"

	// ErrorCodeProviderUnavailable indicates the Chromium rendering provider is unavailable.
	ErrorCodeProviderUnavailable = "OWN01_PROVIDER_UNAVAILABLE"
	// ErrorCodeValidationFailed indicates request schema or parameter validation failed.
	ErrorCodeValidationFailed = "OWN01_VALIDATION_FAILED"
	// ErrorCodeUnauthorized indicates missing or invalid authentication credentials.
	ErrorCodeUnauthorized = "OWN01_UNAUTHORIZED"
	// ErrorCodeForbidden indicates the authenticated caller lacks permission.
	ErrorCodeForbidden = "OWN01_FORBIDDEN"
	// ErrorCodeNotFound indicates the requested render job or resource does not exist.
	ErrorCodeNotFound = "OWN01_NOT_FOUND"
	// ErrorCodeConflict indicates an idempotency key was reused with a different payload.
	ErrorCodeConflict = "OWN01_IDEMPOTENCY_CONFLICT"

	// MaxPipelineNodes is the maximum number of nodes permitted in a pipeline DAG.
	MaxPipelineNodes = 32
	// MaxPipelineDepth is the maximum longest-path depth permitted in a pipeline DAG.
	MaxPipelineDepth = 8
	// MaxHTMLBytes is the maximum size of an inline HTML payload in bytes.
	MaxHTMLBytes = 4 << 20
	// MaxPayloadBytes is the maximum size of a serialized request payload in bytes.
	MaxPayloadBytes = 8 << 20
	// MaxIdempotencyKeyLen is the maximum length of an idempotency key.
	MaxIdempotencyKeyLen = 128
	// MaxTenantIDLen is the maximum length of a tenant identifier.
	MaxTenantIDLen = 128

	maxPaperDimensionInches = 200.0
	maxMarginInches         = 50.0
	maxWaitDelay            = 25 * time.Second
	maxMetadataKeys         = 32
	maxMetadataKeyLen       = 64
	maxMetadataValueLen     = 512
)

var (
	// ErrInvalidSchema indicates that a render request or identifier failed schema validation.
	ErrInvalidSchema = errors.New("invalid render request schema")
	// ErrPipelineCycle indicates that a pipeline DAG contains a dependency cycle.
	ErrPipelineCycle = errors.New("pipeline contains a dependency cycle")
	// ErrPipelineTooComplex indicates that a pipeline exceeds node count or depth bounds.
	ErrPipelineTooComplex = errors.New("pipeline exceeds maximum allowed complexity")
	// ErrInvalidTransition indicates that a requested job state transition is not permitted.
	ErrInvalidTransition = errors.New("invalid job status transition")
	// ErrAuditChecksumMismatch indicates that a state record failed audit chain verification.
	ErrAuditChecksumMismatch = errors.New("audit checksum mismatch")
	// ErrIdempotencyConflict indicates that an idempotency key was reused with a mismatched payload.
	ErrIdempotencyConflict = errors.New("idempotency key conflict")
	// ErrUnauthorized indicates that authentication failed for the request.
	ErrUnauthorized = errors.New("unauthorized request")
	// ErrForbidden indicates that the caller is not authorized to access the resource.
	ErrForbidden = errors.New("forbidden request")
	// ErrNotFound indicates that the requested job or resource was not found.
	ErrNotFound = errors.New("resource not found")
	// ErrCircuitOpen indicates that the provider circuit breaker is open.
	ErrCircuitOpen = errors.New("provider circuit breaker is open")
)

// JobStatus represents the lifecycle state of a Chromium PDF/A-2b render job.
type JobStatus string

const (
	// StatusPending indicates the job has been accepted and awaits validation.
	StatusPending JobStatus = "pending"
	// StatusValidated indicates the request passed schema and pipeline validation.
	StatusValidated JobStatus = "validated"
	// StatusRendering indicates Chromium is actively rendering the source.
	StatusRendering JobStatus = "rendering"
	// StatusRemediating indicates the rendered PDF is undergoing PDF/A-2b remediation.
	StatusRemediating JobStatus = "remediating"
	// StatusCompleted indicates the job completed with a full PDF/A-2b output.
	StatusCompleted JobStatus = "completed"
	// StatusDegradedFallback indicates the job completed using the deterministic fallback PDF/A-2b generator.
	StatusDegradedFallback JobStatus = "degraded_fallback"
	// StatusFailed indicates the job terminated with an unrecoverable error.
	StatusFailed JobStatus = "failed"
)

// ErrorEnvelope carries structured error details for failed or degraded jobs.
type ErrorEnvelope struct {
	Code                 string `json:"code"`
	Message              string `json:"message"`
	Retryable            bool   `json:"retryable"`
	DegradedFallbackUsed bool   `json:"degraded_fallback_used"`
	CorrelationID        string `json:"correlation_id"`
}

// RenderOptions configures page geometry and print behavior for Chromium rendering.
type RenderOptions struct {
	PaperWidth        float64 `json:"paper_width,omitempty"`
	PaperHeight       float64 `json:"paper_height,omitempty"`
	MarginTop         float64 `json:"margin_top,omitempty"`
	MarginBottom      float64 `json:"margin_bottom,omitempty"`
	MarginLeft        float64 `json:"margin_left,omitempty"`
	MarginRight       float64 `json:"margin_right,omitempty"`
	Landscape         bool    `json:"landscape,omitempty"`
	PrintBackground   bool    `json:"print_background,omitempty"`
	PreferCSSPageSize bool    `json:"prefer_css_page_size,omitempty"`
	WaitDelay         string  `json:"wait_delay,omitempty"`
}

// PipelineNode defines a single execution stage in a render pipeline DAG.
type PipelineNode struct {
	ID        string         `json:"id"`
	Op        string         `json:"op"`
	DependsOn []string       `json:"depends_on,omitempty"`
	Params    map[string]any `json:"params,omitempty"`
}

// RenderRequest is the versioned input contract for Chromium PDF/A-2b rendering.
type RenderRequest struct {
	SchemaVersion string            `json:"schema_version"`
	SourceType    string            `json:"source_type"`
	HTML          string            `json:"html,omitempty"`
	URL           string            `json:"url,omitempty"`
	PDFProfile    string            `json:"pdf_profile"`
	Options       RenderOptions     `json:"options"`
	Pipeline      []PipelineNode    `json:"pipeline,omitempty"`
	Async         bool              `json:"async,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
}

// StateCheckpoint records a single validated transition in a job audit chain.
type StateCheckpoint struct {
	Sequence  int       `json:"sequence"`
	From      JobStatus `json:"from"`
	To        JobStatus `json:"to"`
	Timestamp time.Time `json:"timestamp"`
	Checksum  string    `json:"checksum"`
	Detail    string    `json:"detail,omitempty"`
}

// StateRecord persists the authoritative state and audit chain for a render job
// in table gootrjberg_core_f01_state_f01.
type StateRecord struct {
	// Ephemeral acceleration for exact HTTP retries. Restored records always
	// take the full canonical schema and idempotency path.
	wireDigest           [32]byte
	ID                   string            `json:"id"`
	TenantID             string            `json:"tenant_id"`
	IdempotencyKey       string            `json:"idempotency_key"`
	Status               JobStatus         `json:"status"`
	PayloadJSON          json.RawMessage   `json:"payload_json"`
	PayloadSHA256        string            `json:"payload_sha256"`
	AuditChecksum        string            `json:"audit_checksum"`
	PrevChecksum         string            `json:"prev_checksum"`
	StepCount            int               `json:"step_count"`
	DegradedFallbackUsed bool              `json:"degraded_fallback_used"`
	PDFBase64            string            `json:"pdf_base64,omitempty"`
	PDFSHA256            string            `json:"pdf_sha256,omitempty"`
	PDFBytes             int               `json:"pdf_bytes,omitempty"`
	PDFProfile           string            `json:"pdf_profile"`
	CorrelationID        string            `json:"correlation_id"`
	Error                *ErrorEnvelope    `json:"error,omitempty"`
	Checkpoints          []StateCheckpoint `json:"checkpoints,omitempty"`
	CreatedAt            time.Time         `json:"created_at"`
	UpdatedAt            time.Time         `json:"updated_at"`
}

// CloudEvent represents a CloudEvents 1.0 envelope emitted over SSE for
// event type com.signet.r01.chromium_pdf_a_2b.v1.
type CloudEvent struct {
	SpecVersion          string         `json:"specversion"`
	Type                 string         `json:"type"`
	Source               string         `json:"source"`
	ID                   string         `json:"id"`
	Time                 time.Time      `json:"time"`
	Subject              string         `json:"subject"`
	TenantID             string         `json:"tenant_id"`
	CorrelationID        string         `json:"correlation_id"`
	Status               JobStatus      `json:"status"`
	Progress             int            `json:"progress"`
	AuditChecksum        string         `json:"audit_checksum"`
	DegradedFallbackUsed bool           `json:"degraded_fallback_used"`
	Data                 map[string]any `json:"data,omitempty"`
}

// NormalizeAndValidate applies schema defaults and validates all fields of a
// [RenderRequest].
func (r *RenderRequest) NormalizeAndValidate() error {
	if r == nil {
		return fmt.Errorf("%w: render request is nil", ErrInvalidSchema)
	}

	r.SchemaVersion = strings.TrimSpace(r.SchemaVersion)
	if r.SchemaVersion == "" {
		r.SchemaVersion = SchemaVersionV2
	}
	if r.SchemaVersion != SchemaVersionV2 {
		return fmt.Errorf("%w: unsupported schema_version %q, expected %q", ErrInvalidSchema, r.SchemaVersion, SchemaVersionV2)
	}

	r.PDFProfile = strings.TrimSpace(r.PDFProfile)
	if r.PDFProfile == "" {
		r.PDFProfile = PDFProfilePDFA2b
	}
	if r.PDFProfile != PDFProfilePDFA2b {
		return fmt.Errorf("%w: unsupported pdf_profile %q, expected %q", ErrInvalidSchema, r.PDFProfile, PDFProfilePDFA2b)
	}

	r.SourceType = strings.ToLower(strings.TrimSpace(r.SourceType))
	switch r.SourceType {
	case "html":
		if strings.TrimSpace(r.HTML) == "" {
			return fmt.Errorf("%w: html source must not be empty", ErrInvalidSchema)
		}
		if len(r.HTML) > MaxHTMLBytes {
			return fmt.Errorf("%w: html source exceeds maximum size of %d bytes", ErrInvalidSchema, MaxHTMLBytes)
		}
	case "url":
		trimmed, err := validateSourceURL(r.URL)
		if err != nil {
			return err
		}
		r.URL = trimmed
	default:
		return fmt.Errorf("%w: unsupported source_type %q, expected \"html\" or \"url\"", ErrInvalidSchema, r.SourceType)
	}

	if err := validateRenderOptions(&r.Options); err != nil {
		return err
	}

	if err := validateMetadata(r.Metadata); err != nil {
		return err
	}

	return nil
}

// ValidateTenantID verifies that tenantID is non-empty, within [MaxTenantIDLen],
// and uses only safe identifier characters [A-Za-z0-9._:-].
func ValidateTenantID(tenantID string) error {
	return validateSafeIdentifier("tenant_id", tenantID, MaxTenantIDLen)
}

// ValidateIdempotencyKey verifies that key is non-empty, within
// [MaxIdempotencyKeyLen], and uses only safe identifier characters [A-Za-z0-9._:-].
func ValidateIdempotencyKey(key string) error {
	return validateSafeIdentifier("idempotency_key", key, MaxIdempotencyKeyLen)
}

func validateSafeIdentifier(field, value string, maxLen int) error {
	if value == "" {
		return fmt.Errorf("%w: %s must not be empty", ErrInvalidSchema, field)
	}
	if len(value) > maxLen {
		return fmt.Errorf("%w: %s exceeds maximum length of %d", ErrInvalidSchema, field, maxLen)
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if !isSafeIdentifierByte(c) {
			return fmt.Errorf("%w: %s contains disallowed character %q", ErrInvalidSchema, field, c)
		}
	}
	return nil
}

func isSafeIdentifierByte(c byte) bool {
	if c >= 'A' && c <= 'Z' {
		return true
	}
	if c >= 'a' && c <= 'z' {
		return true
	}
	if c >= '0' && c <= '9' {
		return true
	}
	return c == '.' || c == '_' || c == ':' || c == '-'
}

func validateSourceURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: url source must not be empty", ErrInvalidSchema)
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x20 || raw[i] == 0x7f {
			return "", fmt.Errorf("%w: url contains control characters", ErrInvalidSchema)
		}
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: invalid url: %v", ErrInvalidSchema, err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("%w: unsupported url scheme %q, only http and https are allowed", ErrInvalidSchema, parsed.Scheme)
	}
	if parsed.User != nil {
		return "", fmt.Errorf("%w: url must not include userinfo", ErrInvalidSchema)
	}
	host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
	if host == "" {
		return "", fmt.Errorf("%w: url must include a host", ErrInvalidSchema)
	}
	if isDisallowedHost(host) {
		return "", fmt.Errorf("%w: url host is not allowed", ErrInvalidSchema)
	}
	return trimmed, nil
}

func isDisallowedHost(host string) bool {
	if host == "localhost" ||
		strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".internal") {
		return true
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		unmapped := addr.Unmap()
		if unmapped.IsLoopback() ||
			unmapped.IsPrivate() ||
			unmapped.IsLinkLocalUnicast() ||
			unmapped.IsLinkLocalMulticast() ||
			unmapped.IsMulticast() ||
			unmapped.IsUnspecified() {
			return true
		}
	}
	return false
}

func validateRenderOptions(opts *RenderOptions) error {
	if err := validateFloatRange("paper_width", opts.PaperWidth, 0, maxPaperDimensionInches); err != nil {
		return err
	}
	if err := validateFloatRange("paper_height", opts.PaperHeight, 0, maxPaperDimensionInches); err != nil {
		return err
	}
	if err := validateFloatRange("margin_top", opts.MarginTop, 0, maxMarginInches); err != nil {
		return err
	}
	if err := validateFloatRange("margin_bottom", opts.MarginBottom, 0, maxMarginInches); err != nil {
		return err
	}
	if err := validateFloatRange("margin_left", opts.MarginLeft, 0, maxMarginInches); err != nil {
		return err
	}
	if err := validateFloatRange("margin_right", opts.MarginRight, 0, maxMarginInches); err != nil {
		return err
	}

	opts.WaitDelay = strings.TrimSpace(opts.WaitDelay)
	if opts.WaitDelay != "" {
		d, err := time.ParseDuration(opts.WaitDelay)
		if err != nil {
			return fmt.Errorf("%w: invalid wait_delay %q: %v", ErrInvalidSchema, opts.WaitDelay, err)
		}
		if d < 0 || d > maxWaitDelay {
			return fmt.Errorf("%w: wait_delay %s must be between 0s and %s", ErrInvalidSchema, d, maxWaitDelay)
		}
	}
	return nil
}

func validateFloatRange(field string, val, minVal, maxVal float64) error {
	if math.IsNaN(val) || math.IsInf(val, 0) {
		return fmt.Errorf("%w: %s must be a finite number", ErrInvalidSchema, field)
	}
	if val < minVal || val > maxVal {
		return fmt.Errorf("%w: %s must be between %.0f and %.0f", ErrInvalidSchema, field, minVal, maxVal)
	}
	return nil
}

func validateMetadata(meta map[string]string) error {
	if len(meta) > maxMetadataKeys {
		return fmt.Errorf("%w: metadata has %d keys, maximum is %d", ErrInvalidSchema, len(meta), maxMetadataKeys)
	}
	for k, v := range meta {
		if k == "" {
			return fmt.Errorf("%w: metadata key must not be empty", ErrInvalidSchema)
		}
		if len(k) > maxMetadataKeyLen {
			return fmt.Errorf("%w: metadata key %q exceeds maximum length of %d", ErrInvalidSchema, k, maxMetadataKeyLen)
		}
		if len(v) > maxMetadataValueLen {
			return fmt.Errorf("%w: metadata value for key %q exceeds maximum length of %d", ErrInvalidSchema, k, maxMetadataValueLen)
		}
	}
	return nil
}
