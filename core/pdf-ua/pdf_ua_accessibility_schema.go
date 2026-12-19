package pdfua

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"
)

// AnalysisStatus represents the lifecycle state of a PDF/UA analysis job.
type AnalysisStatus string

// Severity represents the impact level of an accessibility finding.
type Severity string

// ErrorEnvelope carries structured, machine-readable error metadata.
type ErrorEnvelope struct {
	Code                 string `json:"code"`
	Message              string `json:"message"`
	Retryable            bool   `json:"retryable"`
	DegradedFallbackUsed bool   `json:"degraded_fallback_used"`
	CorrelationID        string `json:"correlation_id"`
}

// AnalysisOptions configures profile selection, remediation, and scoring behavior.
type AnalysisOptions struct {
	Profile       string  `json:"profile,omitempty"`
	Language      string  `json:"language,omitempty"`
	Remediate     bool    `json:"remediate,omitempty"`
	CheckContrast bool    `json:"check_contrast,omitempty"`
	UseR38Router  bool    `json:"use_r38_router,omitempty"`
	MinConfidence float64 `json:"min_confidence,omitempty"`
}

// AnalysisRequest defines the inbound payload for a PDF/UA accessibility analysis.
type AnalysisRequest struct {
	SchemaVersion string            `json:"schema_version"`
	Filename      string            `json:"filename"`
	PDFBase64     string            `json:"pdf_base64"`
	Options       AnalysisOptions   `json:"options"`
	WebhookURL    string            `json:"webhook_url,omitempty"`
	Async         bool              `json:"async,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
}

// SourceSpan anchors an accessibility finding to verifiable coordinates in a PDF.
type SourceSpan struct {
	Page       int    `json:"page"`
	ObjectRef  string `json:"object_ref"`
	TagPath    string `json:"tag_path"`
	ByteOffset int    `json:"byte_offset"`
	ByteLength int    `json:"byte_length"`
	CharStart  int    `json:"char_start"`
	CharEnd    int    `json:"char_end"`
	Excerpt    string `json:"excerpt"`
}

// AccessibilityFinding records the result of evaluating a single PDF/UA rule.
type AccessibilityFinding struct {
	RuleID         string     `json:"rule_id"`
	Clause         string     `json:"clause"`
	Category       string     `json:"category"`
	Severity       Severity   `json:"severity"`
	Passed         bool       `json:"passed"`
	Message        string     `json:"message"`
	Recommendation string     `json:"recommendation"`
	Confidence     float64    `json:"confidence"`
	SourceSpan     SourceSpan `json:"source_span"`
}

// CalibrationMetrics summarizes score calibration and source-span grounding.
type CalibrationMetrics struct {
	RawScore          float64 `json:"raw_score"`
	CalibratedScore   float64 `json:"calibrated_score"`
	MeanConfidence    float64 `json:"mean_confidence"`
	CalibrationMethod string  `json:"calibration_method"`
	GroundedSpanCount int     `json:"grounded_span_count"`
	TotalChecks       int     `json:"total_checks"`
	PassedChecks      int     `json:"passed_checks"`
	FailedChecks      int     `json:"failed_checks"`
}

// AccessibilityReport is the schema-validated result of a PDF/UA evaluation.
type AccessibilityReport struct {
	SchemaVersion string                 `json:"schema_version"`
	Profile       string                 `json:"profile"`
	Compliant     bool                   `json:"compliant"`
	Score         float64                `json:"score"`
	Confidence    float64                `json:"confidence"`
	ModelSource   string                 `json:"model_source"`
	PageCount     int                    `json:"page_count"`
	Tagged        bool                   `json:"tagged"`
	Language      string                 `json:"language"`
	Title         string                 `json:"title"`
	Findings      []AccessibilityFinding `json:"findings"`
	Calibration   CalibrationMetrics     `json:"calibration"`
	ReportSHA256  string                 `json:"report_sha256"`
	AnalyzedAt    time.Time              `json:"analyzed_at"`
}

// StateCheckpoint records an audited state transition in the analysis FSM.
type StateCheckpoint struct {
	Sequence  int            `json:"sequence"`
	From      AnalysisStatus `json:"from"`
	To        AnalysisStatus `json:"to"`
	Timestamp time.Time      `json:"timestamp"`
	Checksum  string         `json:"checksum"`
	Detail    string         `json:"detail"`
}

// StateRecord persists the state and audit chain for entity gootrjberg_core_f04_state_f04.
type StateRecord struct {
	ID                    string               `json:"id"`
	TenantID              string               `json:"tenant_id"`
	IdempotencyKey        string               `json:"idempotency_key"`
	Status                AnalysisStatus       `json:"status"`
	Filename              string               `json:"filename"`
	Profile               string               `json:"profile"`
	WebhookURLRedacted    string               `json:"webhook_url_redacted,omitempty"`
	PayloadJSON           json.RawMessage      `json:"payload_json,omitempty"`
	PayloadSHA256         string               `json:"payload_sha256"`
	PDFSHA256             string               `json:"pdf_sha256"`
	AuditChecksum         string               `json:"audit_checksum"`
	PrevChecksum          string               `json:"prev_checksum"`
	StepCount             int                  `json:"step_count"`
	DegradedFallbackUsed  bool                 `json:"degraded_fallback_used"`
	HasRemediatedArtifact bool                 `json:"has_remediated_artifact"`
	RemediatedPDFBytes    int                  `json:"remediated_pdf_bytes,omitempty"`
	RemediatedPDFSHA256   string               `json:"remediated_pdf_sha256,omitempty"`
	WebhookDelivered      bool                 `json:"webhook_delivered"`
	WebhookHTTPStatus     int                  `json:"webhook_http_status,omitempty"`
	Report                *AccessibilityReport `json:"report,omitempty"`
	Checkpoints           []StateCheckpoint    `json:"checkpoints,omitempty"`
	CorrelationID         string               `json:"correlation_id"`
	Error                 *ErrorEnvelope       `json:"error,omitempty"`
	CreatedAt             time.Time            `json:"created_at"`
	UpdatedAt             time.Time            `json:"updated_at"`
}

// CloudEvent represents a CloudEvents 1.0 envelope for PDF/UA lifecycle updates.
type CloudEvent struct {
	SpecVersion          string         `json:"specversion"`
	Type                 string         `json:"type"`
	Source               string         `json:"source"`
	ID                   string         `json:"id"`
	Time                 time.Time      `json:"time"`
	Subject              string         `json:"subject"`
	TenantID             string         `json:"tenant_id"`
	CorrelationID        string         `json:"correlation_id"`
	Status               AnalysisStatus `json:"status"`
	Progress             int            `json:"progress"`
	AuditChecksum        string         `json:"audit_checksum"`
	DegradedFallbackUsed bool           `json:"degraded_fallback_used"`
	Score                float64        `json:"score,omitempty"`
	Compliant            bool           `json:"compliant,omitempty"`
	Data                 map[string]any `json:"data,omitempty"`
}

// R38Enrichment carries optional structured findings from the R38 AI router.
type R38Enrichment struct {
	ModelID               string                 `json:"model_id"`
	Summary               string                 `json:"summary"`
	AdditionalFindings    []AccessibilityFinding `json:"additional_findings,omitempty"`
	ConfidenceAdjustments map[string]float64     `json:"confidence_adjustments,omitempty"`
	CalibratedBoost       float64                `json:"calibrated_boost,omitempty"`
}

const (
	// ContractName identifies the HTTP rendering contract for this feature.
	ContractName = "contracts.pdf.render.http.v1"
	// OwnerID identifies the owning service boundary.
	OwnerID = "OWN-01"
	// FeatureID identifies the PDF/UA accessibility feature.
	FeatureID = "R01-F04"
	// SchemaVersionV2 is the supported schema version for requests and reports.
	SchemaVersionV2 = "2026-01-v2"
	// EventTypeV1 is the CloudEvents type emitted by this feature.
	EventTypeV1 = "com.signet.r01.pdf_ua_accessibility.v1"
	// TableNameState is the canonical state table name.
	TableNameState = "gootrjberg_core_f04_state_f04"
	// DefaultProfile is the default PDF/UA conformance profile.
	DefaultProfile = "PDF/UA-1"
	// CallbackSignatureHeader names the HTTP header holding the callback HMAC.
	CallbackSignatureHeader = "X-Gootrjberg-Signature"
	// CallbackTimestampHeader names the HTTP header holding the callback Unix timestamp.
	CallbackTimestampHeader = "X-Gootrjberg-Timestamp"

	// ErrorCodeProviderUnavailable indicates an upstream provider failure.
	ErrorCodeProviderUnavailable = "OWN01_PROVIDER_UNAVAILABLE"
	// ErrorCodeValidationFailed indicates request or report schema validation failure.
	ErrorCodeValidationFailed = "OWN01_VALIDATION_FAILED"
	// ErrorCodeUnauthorized indicates missing or invalid authentication credentials.
	ErrorCodeUnauthorized = "OWN01_UNAUTHORIZED"
	// ErrorCodeForbidden indicates insufficient permissions for the requested resource.
	ErrorCodeForbidden = "OWN01_FORBIDDEN"
	// ErrorCodeNotFound indicates the requested analysis record does not exist.
	ErrorCodeNotFound = "OWN01_NOT_FOUND"
	// ErrorCodeConflict indicates an idempotency key payload mismatch.
	ErrorCodeConflict = "OWN01_IDEMPOTENCY_CONFLICT"
	// ErrorCodeBackpressure indicates the worker queue or concurrency limit is saturated.
	ErrorCodeBackpressure = "OWN01_BACKPRESSURE_LIMIT"
	// ErrorCodeSSRFBlocked indicates an outbound webhook URL violated SSRF policy.
	ErrorCodeSSRFBlocked = "OWN01_SSRF_BLOCKED"

	// MaxPayloadBytes limits the total inbound request payload size (16 MiB).
	MaxPayloadBytes = 16 << 20
	// MaxPDFBytes limits the decoded PDF byte size (12 MiB).
	MaxPDFBytes = 12 << 20
	// MaxPDFScanBytes limits the byte window scanned by the heuristic analyzer (12 MiB).
	MaxPDFScanBytes = 12 << 20
	// MaxIdempotencyKeyLen limits the length of an idempotency key.
	MaxIdempotencyKeyLen = 128
	// MaxTenantIDLen limits the length of a tenant identifier.
	MaxTenantIDLen = 128
	// MaxFilenameLen limits the length of a sanitized PDF filename.
	MaxFilenameLen = 255
	// EventBufferSize defines the default in-memory CloudEvent buffer capacity.
	EventBufferSize = 1000

	// StatusPending indicates the analysis job has been accepted.
	StatusPending AnalysisStatus = "pending"
	// StatusValidated indicates the request payload and PDF passed validation.
	StatusValidated AnalysisStatus = "validated"
	// StatusAnalyzing indicates accessibility checks are running.
	StatusAnalyzing AnalysisStatus = "analyzing"
	// StatusScoring indicates findings are being scored and calibrated.
	StatusScoring AnalysisStatus = "scoring"
	// StatusCompleted indicates analysis finished normally.
	StatusCompleted AnalysisStatus = "completed"
	// StatusDegradedFallback indicates analysis fell back to offline heuristics.
	StatusDegradedFallback AnalysisStatus = "degraded_fallback"
	// StatusFailed indicates analysis terminated with an unrecoverable error.
	StatusFailed AnalysisStatus = "failed"

	// SeverityCritical indicates a blocking PDF/UA conformance failure.
	SeverityCritical Severity = "critical"
	// SeverityMajor indicates a significant accessibility barrier.
	SeverityMajor Severity = "major"
	// SeverityMinor indicates a minor accessibility deficiency.
	SeverityMinor Severity = "minor"
	// SeverityInfo indicates an informational accessibility observation.
	SeverityInfo Severity = "info"

	maxWebhookURLLen  = 2048
	maxMetadataKeys   = 32
	maxMetadataKeyLen = 64
	maxMetadataValLen = 512
	maxLangLen        = 35
	maxObjStmMarkers  = 2048
	maxDictNestDepth  = 128
	pdfMagicWindow    = 1024
)

var (
	// ErrInvalidSchema indicates a request, identifier, or report violated schema rules.
	ErrInvalidSchema = errors.New("pdfua: invalid schema")
	// ErrInvalidPDF indicates the supplied PDF payload is malformed or unsafe.
	ErrInvalidPDF = errors.New("pdfua: invalid pdf")
	// ErrSSRFBlocked indicates a webhook URL failed SSRF validation.
	ErrSSRFBlocked = errors.New("pdfua: ssrf blocked")
	// ErrInvalidTransition indicates a disallowed FSM state transition.
	ErrInvalidTransition = errors.New("pdfua: invalid state transition")
	// ErrAuditChecksumMismatch indicates an audit chain integrity failure.
	ErrAuditChecksumMismatch = errors.New("pdfua: audit checksum mismatch")
	// ErrIdempotencyConflict indicates an idempotency key was reused with a different payload.
	ErrIdempotencyConflict = errors.New("pdfua: idempotency conflict")
	// ErrUnauthorized indicates authentication is required or failed.
	ErrUnauthorized = errors.New("pdfua: unauthorized")
	// ErrForbidden indicates access to the requested tenant or resource is denied.
	ErrForbidden = errors.New("pdfua: forbidden")
	// ErrNotFound indicates the requested state record was not found.
	ErrNotFound = errors.New("pdfua: not found")
	// ErrCircuitOpen indicates an upstream circuit breaker is open.
	ErrCircuitOpen = errors.New("pdfua: circuit breaker open")
	// ErrBackpressureSaturated indicates the concurrency or queue limit was reached.
	ErrBackpressureSaturated = errors.New("pdfua: backpressure limit reached")
)

// NormalizeAndValidate normalizes defaults, validates all request fields, and
// returns the decoded PDF bytes.
func (r *AnalysisRequest) NormalizeAndValidate() ([]byte, error) {
	if r == nil {
		return nil, fmt.Errorf("request is nil: %w", ErrInvalidSchema)
	}

	r.SchemaVersion = strings.TrimSpace(r.SchemaVersion)
	if r.SchemaVersion == "" {
		r.SchemaVersion = SchemaVersionV2
	}
	if r.SchemaVersion != SchemaVersionV2 {
		return nil, fmt.Errorf("unsupported schema_version %q: %w", r.SchemaVersion, ErrInvalidSchema)
	}

	r.Options.Profile = strings.TrimSpace(r.Options.Profile)
	if r.Options.Profile == "" {
		r.Options.Profile = DefaultProfile
	}
	if !isSupportedProfile(r.Options.Profile) {
		return nil, fmt.Errorf("unsupported profile %q: %w", r.Options.Profile, ErrInvalidSchema)
	}

	r.Options.Language = strings.TrimSpace(r.Options.Language)
	if r.Options.Language != "" {
		if err := validateLanguageTag(r.Options.Language); err != nil {
			return nil, err
		}
	}

	if math.IsNaN(r.Options.MinConfidence) || math.IsInf(r.Options.MinConfidence, 0) ||
		r.Options.MinConfidence < 0 || r.Options.MinConfidence > 1 {
		return nil, fmt.Errorf("options.min_confidence must be in [0, 1]: %w", ErrInvalidSchema)
	}

	sanitizedName, err := SanitizeFilename(r.Filename)
	if err != nil {
		return nil, err
	}
	r.Filename = sanitizedName

	r.WebhookURL = strings.TrimSpace(r.WebhookURL)
	if r.WebhookURL != "" {
		if err := validateWebhookURL(r.WebhookURL); err != nil {
			return nil, err
		}
	}

	if err := validateMetadata(r.Metadata); err != nil {
		return nil, err
	}

	pdfBytes, err := decodeAndValidatePDF(r.PDFBase64)
	if err != nil {
		return nil, err
	}

	return pdfBytes, nil
}

// ValidateTenantID validates a tenant identifier against safety and length rules.
func ValidateTenantID(tenantID string) error {
	return ValidateSafeIdentifier("tenant_id", tenantID, MaxTenantIDLen)
}

// ValidateIdempotencyKey validates an idempotency key against safety and length rules.
func ValidateIdempotencyKey(key string) error {
	return ValidateSafeIdentifier("idempotency_key", key, MaxIdempotencyKeyLen)
}

// ValidateSafeIdentifier verifies that value is a non-empty, bounded identifier
// free of path traversal and control characters.
func ValidateSafeIdentifier(field, value string, maxLen int) error {
	if value == "" {
		return fmt.Errorf("%s must not be empty: %w", field, ErrInvalidSchema)
	}
	if maxLen <= 0 || len(value) > maxLen {
		return fmt.Errorf("%s exceeds max length %d: %w", field, maxLen, ErrInvalidSchema)
	}
	if strings.TrimSpace(value) != value {
		return fmt.Errorf("%s must not have leading or trailing whitespace: %w", field, ErrInvalidSchema)
	}
	if strings.Contains(value, "..") || strings.ContainsAny(value, "/\\") {
		return fmt.Errorf("%s contains disallowed path characters: %w", field, ErrInvalidSchema)
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		isAllowedPunct := c == '-' || c == '_' || c == '.' || c == ':' || c == '@'
		if !isAlphaNum && !isAllowedPunct {
			return fmt.Errorf("%s contains invalid character %q: %w", field, c, ErrInvalidSchema)
		}
	}
	return nil
}

// SanitizeFilename validates and normalizes an uploaded PDF filename.
func SanitizeFilename(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "document.pdf", nil
	}
	if len(trimmed) > MaxFilenameLen {
		return "", fmt.Errorf("filename exceeds max length %d: %w", MaxFilenameLen, ErrInvalidSchema)
	}
	if strings.Contains(trimmed, "..") || strings.ContainsAny(trimmed, "/\\") {
		return "", fmt.Errorf("filename contains path traversal characters: %w", ErrInvalidSchema)
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if c < 0x20 || c == 0x7f {
			return "", fmt.Errorf("filename contains control character: %w", ErrInvalidSchema)
		}
	}
	if !strings.HasSuffix(strings.ToLower(trimmed), ".pdf") {
		return "", fmt.Errorf("filename must end with .pdf: %w", ErrInvalidSchema)
	}
	return trimmed, nil
}

// ValidateReportSchema enforces all JSON-schema invariants on an AccessibilityReport.
func ValidateReportSchema(report *AccessibilityReport) error {
	if report == nil {
		return fmt.Errorf("report is nil: %w", ErrInvalidSchema)
	}
	if report.SchemaVersion != SchemaVersionV2 {
		return fmt.Errorf("report schema_version %q is invalid: %w", report.SchemaVersion, ErrInvalidSchema)
	}
	if !isSupportedProfile(report.Profile) {
		return fmt.Errorf("report profile %q is invalid: %w", report.Profile, ErrInvalidSchema)
	}
	if report.ModelSource != "r38-hybrid" && report.ModelSource != "heuristic-offline" {
		return fmt.Errorf("report model_source %q is invalid: %w", report.ModelSource, ErrInvalidSchema)
	}
	if !isValidFloatRange(report.Score, 0, 100) {
		return fmt.Errorf("report score %v out of [0, 100]: %w", report.Score, ErrInvalidSchema)
	}
	if !isValidFloatRange(report.Confidence, 0, 1) {
		return fmt.Errorf("report confidence %v out of [0, 1]: %w", report.Confidence, ErrInvalidSchema)
	}
	if report.PageCount < 1 {
		return fmt.Errorf("report page_count must be >= 1: %w", ErrInvalidSchema)
	}
	if len(report.Findings) == 0 {
		return fmt.Errorf("report findings must not be empty: %w", ErrInvalidSchema)
	}
	if !isHexSHA256(report.ReportSHA256) {
		return fmt.Errorf("report report_sha256 is invalid: %w", ErrInvalidSchema)
	}
	if report.AnalyzedAt.IsZero() {
		return fmt.Errorf("report analyzed_at must be set: %w", ErrInvalidSchema)
	}

	cal := report.Calibration
	if cal.TotalChecks != len(report.Findings) {
		return fmt.Errorf("calibration total_checks %d != findings count %d: %w", cal.TotalChecks, len(report.Findings), ErrInvalidSchema)
	}
	if cal.PassedChecks+cal.FailedChecks != cal.TotalChecks {
		return fmt.Errorf("calibration passed+failed != total_checks: %w", ErrInvalidSchema)
	}
	if !isValidFloatRange(cal.RawScore, 0, 100) || !isValidFloatRange(cal.CalibratedScore, 0, 100) {
		return fmt.Errorf("calibration scores out of [0, 100]: %w", ErrInvalidSchema)
	}
	if !isValidFloatRange(cal.MeanConfidence, 0, 1) {
		return fmt.Errorf("calibration mean_confidence out of [0, 1]: %w", ErrInvalidSchema)
	}
	if cal.CalibrationMethod == "" {
		return fmt.Errorf("calibration method must not be empty: %w", ErrInvalidSchema)
	}

	seenRules := make(map[string]struct{}, len(report.Findings))
	for i, f := range report.Findings {
		if f.RuleID == "" {
			return fmt.Errorf("finding[%d] rule_id must not be empty: %w", i, ErrInvalidSchema)
		}
		if _, dup := seenRules[f.RuleID]; dup {
			return fmt.Errorf("finding[%d] duplicate rule_id %q: %w", i, f.RuleID, ErrInvalidSchema)
		}
		seenRules[f.RuleID] = struct{}{}

		if f.Category == "" {
			return fmt.Errorf("finding[%d] category must not be empty: %w", i, ErrInvalidSchema)
		}
		if !isValidSeverity(f.Severity) {
			return fmt.Errorf("finding[%d] severity %q is invalid: %w", i, f.Severity, ErrInvalidSchema)
		}
		if f.Message == "" {
			return fmt.Errorf("finding[%d] message must not be empty: %w", i, ErrInvalidSchema)
		}
		if !isValidFloatRange(f.Confidence, 0, 1) {
			return fmt.Errorf("finding[%d] confidence %v out of [0, 1]: %w", i, f.Confidence, ErrInvalidSchema)
		}
		if f.SourceSpan.Page < 1 {
			return fmt.Errorf("finding[%d] source_span.page must be >= 1: %w", i, ErrInvalidSchema)
		}
		if f.SourceSpan.ByteOffset < 0 || f.SourceSpan.ByteLength < 0 {
			return fmt.Errorf("finding[%d] source_span byte offsets must be >= 0: %w", i, ErrInvalidSchema)
		}
		if f.SourceSpan.CharStart < 0 || f.SourceSpan.CharEnd < f.SourceSpan.CharStart {
			return fmt.Errorf("finding[%d] source_span char bounds are invalid: %w", i, ErrInvalidSchema)
		}
		if f.SourceSpan.ObjectRef == "" || f.SourceSpan.TagPath == "" {
			return fmt.Errorf("finding[%d] source_span object_ref and tag_path are required: %w", i, ErrInvalidSchema)
		}
	}

	return nil
}

func isSupportedProfile(profile string) bool {
	return profile == "PDF/UA-1" || profile == "PDF/UA-2"
}

func isValidSeverity(sev Severity) bool {
	switch sev {
	case SeverityCritical, SeverityMajor, SeverityMinor, SeverityInfo:
		return true
	default:
		return false
	}
}

func isValidFloatRange(v, minVal, maxVal float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= minVal && v <= maxVal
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

func validateLanguageTag(lang string) error {
	if len(lang) > maxLangLen {
		return fmt.Errorf("options.language exceeds max length %d: %w", maxLangLen, ErrInvalidSchema)
	}
	for i := 0; i < len(lang); i++ {
		c := lang[i]
		isValid := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-'
		if !isValid {
			return fmt.Errorf("options.language contains invalid character %q: %w", c, ErrInvalidSchema)
		}
	}
	return nil
}

func validateWebhookURL(raw string) error {
	if len(raw) > maxWebhookURLLen {
		return fmt.Errorf("webhook_url exceeds max length %d: %w", maxWebhookURLLen, ErrInvalidSchema)
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x20 || raw[i] == 0x7f {
			return fmt.Errorf("webhook_url contains control character: %w", ErrInvalidSchema)
		}
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid webhook_url: %w", ErrInvalidSchema)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("webhook_url scheme %q is not allowed: %w", parsed.Scheme, ErrSSRFBlocked)
	}
	if parsed.User != nil {
		return fmt.Errorf("webhook_url must not contain embedded userinfo: %w", ErrSSRFBlocked)
	}
	if parsed.Host == "" || parsed.Hostname() == "" {
		return fmt.Errorf("webhook_url must include a host: %w", ErrInvalidSchema)
	}
	return nil
}

func validateMetadata(meta map[string]string) error {
	if len(meta) > maxMetadataKeys {
		return fmt.Errorf("metadata exceeds max %d entries: %w", maxMetadataKeys, ErrInvalidSchema)
	}
	for k, v := range meta {
		if k == "" || len(k) > maxMetadataKeyLen {
			return fmt.Errorf("metadata key %q length must be in [1, %d]: %w", k, maxMetadataKeyLen, ErrInvalidSchema)
		}
		if hasControlChars(k) {
			return fmt.Errorf("metadata key %q contains control characters: %w", k, ErrInvalidSchema)
		}
		if len(v) > maxMetadataValLen {
			return fmt.Errorf("metadata value for %q exceeds max length %d: %w", k, maxMetadataValLen, ErrInvalidSchema)
		}
		if hasControlChars(v) {
			return fmt.Errorf("metadata value for %q contains control characters: %w", k, ErrInvalidSchema)
		}
	}
	return nil
}

func hasControlChars(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func decodeAndValidatePDF(encoded string) ([]byte, error) {
	trimmed := strings.TrimSpace(encoded)
	if trimmed == "" {
		return nil, fmt.Errorf("pdf_base64 must not be empty: %w", ErrInvalidPDF)
	}
	if len(trimmed) > MaxPayloadBytes {
		return nil, fmt.Errorf("pdf_base64 exceeds max payload size: %w", ErrInvalidPDF)
	}

	decoded, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil {
		return nil, fmt.Errorf("decode pdf_base64: %w", ErrInvalidPDF)
	}
	if len(decoded) == 0 {
		return nil, fmt.Errorf("decoded pdf is empty: %w", ErrInvalidPDF)
	}
	if len(decoded) > MaxPDFBytes {
		return nil, fmt.Errorf("decoded pdf exceeds max size %d bytes: %w", MaxPDFBytes, ErrInvalidPDF)
	}

	headerEnd := min(len(decoded), pdfMagicWindow)
	if !bytes.Contains(decoded[:headerEnd], []byte("%PDF-")) {
		return nil, fmt.Errorf("missing %%PDF- magic header: %w", ErrInvalidPDF)
	}
	eofStart := max(0, len(decoded)-pdfMagicWindow)
	if !bytes.Contains(decoded[eofStart:], []byte("%%EOF")) {
		return nil, fmt.Errorf("missing %%EOF trailer marker: %w", ErrInvalidPDF)
	}
	if err := checkPDFStructureSafety(decoded); err != nil {
		return nil, err
	}

	return decoded, nil
}

func checkPDFStructureSafety(data []byte) error {
	scanLen := min(len(data), MaxPDFScanBytes)
	scan := data[:scanLen]

	if bytes.Count(scan, []byte("/ObjStm")) > maxObjStmMarkers {
		return fmt.Errorf("excessive /ObjStm markers detected: %w", ErrInvalidPDF)
	}

	depth := 0
	for i := 0; i+1 < len(scan); i++ {
		if scan[i] == '<' && scan[i+1] == '<' {
			depth++
			if depth > maxDictNestDepth {
				return fmt.Errorf("excessive PDF dictionary nesting depth: %w", ErrInvalidPDF)
			}
			i++
		} else if scan[i] == '>' && scan[i+1] == '>' {
			if depth > 0 {
				depth--
			}
			i++
		}
	}

	return nil
}
