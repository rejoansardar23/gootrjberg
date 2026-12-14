package libreoffice

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// JobStatus represents the lifecycle state of a LibreOffice conversion job.
type JobStatus string

// ErrorEnvelope describes a structured error returned by conversion workflows.
type ErrorEnvelope struct {
	Code                 string `json:"code"`
	Message              string `json:"message"`
	Retryable            bool   `json:"retryable"`
	DegradedFallbackUsed bool   `json:"degraded_fallback_used"`
	CorrelationID        string `json:"correlation_id,omitempty"`
}

// ConvertOptions configures PDF rendering behavior for Office documents.
type ConvertOptions struct {
	Landscape                bool    `json:"landscape,omitempty"`
	PageRanges               string  `json:"page_ranges,omitempty"`
	PDFProfile               string  `json:"pdf_profile,omitempty"`
	PDFUA                    bool    `json:"pdf_ua,omitempty"`
	PaperWidth               float64 `json:"paper_width,omitempty"`
	PaperHeight              float64 `json:"paper_height,omitempty"`
	Quality                  int     `json:"quality,omitempty"`
	LosslessImageCompression bool    `json:"lossless_image_compression,omitempty"`
	SinglePageSheets         bool    `json:"single_page_sheets,omitempty"`
	SkipEmptyPages           bool    `json:"skip_empty_pages,omitempty"`
	ExportBookmarks          bool    `json:"export_bookmarks,omitempty"`
	FailOnMissingFonts       bool    `json:"fail_on_missing_fonts,omitempty"`
	AllowMacros              bool    `json:"allow_macros,omitempty"`
	Locale                   string  `json:"locale,omitempty"`
}

// DocumentInput holds a single base64-encoded Office file or ZIP archive.
type DocumentInput struct {
	Filename      string `json:"filename"`
	ContentType   string `json:"content_type,omitempty"`
	ContentBase64 string `json:"content_base64"`
}

// ConvertRequest represents an Office-to-PDF conversion request payload.
type ConvertRequest struct {
	SchemaVersion string            `json:"schema_version,omitempty"`
	Documents     []DocumentInput   `json:"documents"`
	Options       ConvertOptions    `json:"options"`
	Async         bool              `json:"async,omitempty"`
	Merge         bool              `json:"merge,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
}

// StateCheckpoint records an audited state transition in a job lifecycle.
type StateCheckpoint struct {
	Sequence  int       `json:"sequence"`
	From      JobStatus `json:"from"`
	To        JobStatus `json:"to"`
	Timestamp time.Time `json:"timestamp"`
	Checksum  string    `json:"checksum"`
	Detail    string    `json:"detail,omitempty"`
}

// StateRecord persists the conversion job state and tamper-evident audit chain.
type StateRecord struct {
	ID                   string            `json:"id"`
	TenantID             string            `json:"tenant_id"`
	IdempotencyKey       string            `json:"idempotency_key"`
	Status               JobStatus         `json:"status"`
	PayloadJSON          json.RawMessage   `json:"payload_json,omitempty"`
	PayloadSHA256        string            `json:"payload_sha256"`
	ContentDigest        string            `json:"content_digest"`
	AuditChecksum        string            `json:"audit_checksum"`
	PrevChecksum         string            `json:"prev_checksum,omitempty"`
	StepCount            int               `json:"step_count"`
	CacheHit             bool              `json:"cache_hit"`
	DegradedFallbackUsed bool              `json:"degraded_fallback_used"`
	PDFBase64            string            `json:"pdf_base64,omitempty"`
	PDFSHA256            string            `json:"pdf_sha256,omitempty"`
	PDFBytes             int               `json:"pdf_bytes,omitempty"`
	PDFProfile           string            `json:"pdf_profile,omitempty"`
	CorrelationID        string            `json:"correlation_id,omitempty"`
	Error                *ErrorEnvelope    `json:"error,omitempty"`
	Checkpoints          []StateCheckpoint `json:"checkpoints,omitempty"`
	CreatedAt            time.Time         `json:"created_at"`
	UpdatedAt            time.Time         `json:"updated_at"`
}

// CloudEvent represents a CloudEvents 1.0 notification for conversion progress.
type CloudEvent struct {
	SpecVersion          string         `json:"specversion"`
	Type                 string         `json:"type"`
	Source               string         `json:"source"`
	ID                   string         `json:"id"`
	Time                 time.Time      `json:"time"`
	Subject              string         `json:"subject,omitempty"`
	TenantID             string         `json:"tenant_id"`
	CorrelationID        string         `json:"correlation_id,omitempty"`
	Status               JobStatus      `json:"status"`
	Progress             int            `json:"progress"`
	AuditChecksum        string         `json:"audit_checksum,omitempty"`
	CacheHit             bool           `json:"cache_hit"`
	DegradedFallbackUsed bool           `json:"degraded_fallback_used"`
	Data                 map[string]any `json:"data,omitempty"`
}

// StreamFrame encodes a bidirectional streaming message for gRPC conversion.
type StreamFrame struct {
	Kind           string          `json:"kind"`
	TenantID       string          `json:"tenant_id,omitempty"`
	IdempotencyKey string          `json:"idempotency_key,omitempty"`
	Role           string          `json:"role,omitempty"`
	BearerToken    string          `json:"bearer_token,omitempty"`
	CorrelationID  string          `json:"correlation_id,omitempty"`
	Request        *ConvertRequest `json:"request,omitempty"`
	Filename       string          `json:"filename,omitempty"`
	Chunk          []byte          `json:"chunk,omitempty"`
	Sequence       int             `json:"sequence,omitempty"`
	Event          *CloudEvent     `json:"event,omitempty"`
	Record         *StateRecord    `json:"record,omitempty"`
	Error          *ErrorEnvelope  `json:"error,omitempty"`
}

const (
	// ContractName identifies the HTTP PDF render contract.
	ContractName = "contracts.pdf.render.http.v1"
	// OwnerID identifies the owning team for LibreOffice conversion.
	OwnerID = "OWN-01"
	// FeatureID identifies the Office-to-PDF feature.
	FeatureID = "R01-F02"
	// SchemaVersionV2 is the supported conversion request schema version.
	SchemaVersionV2 = "2026-01-v2"
	// EventTypeV1 is the CloudEvents type emitted by conversion workflows.
	EventTypeV1 = "com.signet.r01.libreoffice_office_to_pdf.v1"
	// TableNameState is the persistence table name for conversion state records.
	TableNameState = "gootrjberg_core_f02_state_f02"
	// DefaultPDFProfile is the default archival PDF profile.
	DefaultPDFProfile = "PDF/A-2b"

	// ErrorCodeProviderUnavailable indicates the LibreOffice engine is unavailable.
	ErrorCodeProviderUnavailable = "OWN01_PROVIDER_UNAVAILABLE"
	// ErrorCodeValidationFailed indicates request validation failed.
	ErrorCodeValidationFailed = "OWN01_VALIDATION_FAILED"
	// ErrorCodeUnauthorized indicates missing or invalid caller credentials.
	ErrorCodeUnauthorized = "OWN01_UNAUTHORIZED"
	// ErrorCodeForbidden indicates the caller lacks permission for the operation.
	ErrorCodeForbidden = "OWN01_FORBIDDEN"
	// ErrorCodeNotFound indicates the requested conversion record does not exist.
	ErrorCodeNotFound = "OWN01_NOT_FOUND"
	// ErrorCodeConflict indicates an idempotency key payload mismatch.
	ErrorCodeConflict = "OWN01_IDEMPOTENCY_CONFLICT"
	// ErrorCodeBackpressure indicates worker and queue capacity are exhausted.
	ErrorCodeBackpressure = "OWN01_BACKPRESSURE_LIMIT"

	// MaxPayloadBytes limits the total HTTP request body size to 16 MiB.
	MaxPayloadBytes = 16 << 20
	// MaxDocumentBytes limits each decoded document size to 12 MiB.
	MaxDocumentBytes = 12 << 20
	// MaxBatchDocuments limits the number of documents per conversion request.
	MaxBatchDocuments = 16
	// MaxArchiveEntries limits the number of extracted entries in a ZIP archive.
	MaxArchiveEntries = 1000
	// MaxArchiveRatio limits the decompressed-to-compressed ratio for archives.
	MaxArchiveRatio = 100
	// MaxArchiveTotalBytes limits the total decompressed size of a ZIP archive to 64 MiB.
	MaxArchiveTotalBytes = 64 << 20
	// MaxIdempotencyKeyLen limits the length of an idempotency key.
	MaxIdempotencyKeyLen = 128
	// MaxTenantIDLen limits the length of a tenant identifier.
	MaxTenantIDLen = 128
	// MaxFilenameLen limits the length of a document filename.
	MaxFilenameLen = 255

	// StatusPending indicates a newly accepted job awaiting validation.
	StatusPending JobStatus = "pending"
	// StatusValidated indicates the request passed schema and security checks.
	StatusValidated JobStatus = "validated"
	// StatusConverting indicates LibreOffice conversion is in progress.
	StatusConverting JobStatus = "converting"
	// StatusFinalizing indicates post-processing and PDF/A remediation are running.
	StatusFinalizing JobStatus = "finalizing"
	// StatusCompleted indicates the conversion finished and produced a PDF.
	StatusCompleted JobStatus = "completed"
	// StatusDegradedFallback indicates conversion produced an offline fallback PDF.
	StatusDegradedFallback JobStatus = "degraded_fallback"
	// StatusFailed indicates the conversion failed terminally.
	StatusFailed JobStatus = "failed"

	maxPaperDimension   = 200.0
	maxQuality          = 100
	maxMetadataKeys     = 32
	maxMetadataKeyLen   = 64
	maxMetadataValueLen = 512
	maxLocaleLen        = 64
	maxPageRangesLen    = 128
)

var (
	// ErrInvalidSchema indicates a request or identifier violates schema rules.
	ErrInvalidSchema = errors.New("invalid schema")
	// ErrUnsupportedFormat indicates a document extension is not in the allowlist.
	ErrUnsupportedFormat = errors.New("unsupported document format")
	// ErrMacroBlocked indicates a macro-enabled Office format was rejected.
	ErrMacroBlocked = errors.New("macro-enabled document format blocked")
	// ErrArchiveUnsafe indicates a ZIP archive violates safety limits or paths.
	ErrArchiveUnsafe = errors.New("unsafe archive")
	// ErrInvalidTransition indicates a disallowed job state machine transition.
	ErrInvalidTransition = errors.New("invalid state transition")
	// ErrAuditChecksumMismatch indicates an audit chain integrity failure.
	ErrAuditChecksumMismatch = errors.New("audit checksum mismatch")
	// ErrIdempotencyConflict indicates an idempotency key was reused with different input.
	ErrIdempotencyConflict = errors.New("idempotency key conflict")
	// ErrUnauthorized indicates missing or invalid authentication credentials.
	ErrUnauthorized = errors.New("unauthorized")
	// ErrForbidden indicates insufficient authorization for the requested resource.
	ErrForbidden = errors.New("forbidden")
	// ErrNotFound indicates the requested state record was not found.
	ErrNotFound = errors.New("not found")
	// ErrCircuitOpen indicates the LibreOffice circuit breaker is open.
	ErrCircuitOpen = errors.New("circuit breaker open")
	// ErrBackpressureSaturated indicates the worker queue is at capacity.
	ErrBackpressureSaturated = errors.New("backpressure queue saturated")

	allowedPDFProfiles = map[string]struct{}{
		"PDF/A-1b": {},
		"PDF/A-2b": {},
		"PDF/A-3b": {},
		"PDF/A-4":  {},
	}

	macroExtensions = map[string]struct{}{
		".docm": {},
		".xlsm": {},
		".pptm": {},
		".dotm": {},
		".xltm": {},
		".potm": {},
		".xlam": {},
		".ppam": {},
	}

	allowedExtensions = map[string]struct{}{
		".docx": {},
		".doc":  {},
		".odt":  {},
		".rtf":  {},
		".txt":  {},
		".html": {},
		".htm":  {},
		".xlsx": {},
		".xls":  {},
		".ods":  {},
		".csv":  {},
		".pptx": {},
		".ppt":  {},
		".odp":  {},
		".zip":  {},
	}
)

// NormalizeAndValidate applies default values and validates all fields on a
// [ConvertRequest].
func (r *ConvertRequest) NormalizeAndValidate() error {
	if r == nil {
		return fmt.Errorf("request is nil: %w", ErrInvalidSchema)
	}

	r.SchemaVersion = strings.TrimSpace(r.SchemaVersion)
	if r.SchemaVersion == "" {
		r.SchemaVersion = SchemaVersionV2
	}
	if r.SchemaVersion != SchemaVersionV2 {
		return fmt.Errorf("unsupported schema_version %q: %w", r.SchemaVersion, ErrInvalidSchema)
	}

	r.Options.PDFProfile = strings.TrimSpace(r.Options.PDFProfile)
	if r.Options.PDFProfile == "" {
		r.Options.PDFProfile = DefaultPDFProfile
	}
	if _, ok := allowedPDFProfiles[r.Options.PDFProfile]; !ok {
		return fmt.Errorf("unsupported pdf_profile %q: %w", r.Options.PDFProfile, ErrInvalidSchema)
	}
	if r.Options.PDFProfile == "PDF/A-4" && r.Options.PDFUA {
		return fmt.Errorf("PDF/A-4 cannot be combined with PDF/UA: %w", ErrInvalidSchema)
	}

	if err := validatePaperDimensions(r.Options.PaperWidth, r.Options.PaperHeight); err != nil {
		return err
	}

	if r.Options.Quality < 0 || r.Options.Quality > maxQuality {
		return fmt.Errorf("quality %d must be between 0 and %d: %w", r.Options.Quality, maxQuality, ErrInvalidSchema)
	}

	r.Options.PageRanges = strings.TrimSpace(r.Options.PageRanges)
	if len(r.Options.PageRanges) > maxPageRangesLen || hasControlChars(r.Options.PageRanges) {
		return fmt.Errorf("invalid page_ranges: %w", ErrInvalidSchema)
	}

	r.Options.Locale = strings.TrimSpace(r.Options.Locale)
	if len(r.Options.Locale) > maxLocaleLen || hasControlChars(r.Options.Locale) {
		return fmt.Errorf("invalid locale: %w", ErrInvalidSchema)
	}

	if err := validateMetadata(r.Metadata); err != nil {
		return err
	}

	if len(r.Documents) == 0 || len(r.Documents) > MaxBatchDocuments {
		return fmt.Errorf("documents count %d must be between 1 and %d: %w", len(r.Documents), MaxBatchDocuments, ErrInvalidSchema)
	}

	for i := range r.Documents {
		cleanName, err := SanitizeFilename(r.Documents[i].Filename)
		if err != nil {
			return fmt.Errorf("documents[%d]: %w", i, err)
		}
		r.Documents[i].Filename = cleanName

		if err := validateDocumentExtension(cleanName, r.Options.AllowMacros); err != nil {
			return fmt.Errorf("documents[%d]: %w", i, err)
		}

		content := strings.TrimSpace(r.Documents[i].ContentBase64)
		if content == "" {
			return fmt.Errorf("documents[%d] content_base64 is empty: %w", i, ErrInvalidSchema)
		}
		if strings.EqualFold(filepath.Ext(cleanName), ".zip") {
			decoded, err := decodeBase64Bounded(content, MaxDocumentBytes)
			if err != nil {
				return fmt.Errorf("documents[%d]: %w", i, err)
			}
			if err := validateZipArchiveBytes(decoded, r.Options.AllowMacros); err != nil {
				return fmt.Errorf("documents[%d]: %w", i, err)
			}
		} else if err := validateBase64Size(content, MaxDocumentBytes); err != nil {
			return fmt.Errorf("documents[%d]: %w", i, err)
		}
	}

	return nil
}

// ValidateTenantID validates that tenantID is a non-empty safe identifier within
// [MaxTenantIDLen].
func ValidateTenantID(tenantID string) error {
	return ValidateSafeIdentifier("tenant_id", tenantID, MaxTenantIDLen)
}

// ValidateIdempotencyKey validates that key is a non-empty safe identifier
// within [MaxIdempotencyKeyLen].
func ValidateIdempotencyKey(key string) error {
	return ValidateSafeIdentifier("idempotency_key", key, MaxIdempotencyKeyLen)
}

// ValidateSafeIdentifier verifies that value is non-empty, within maxLen, and
// contains only safe identifier characters without path traversal or control bytes.
func ValidateSafeIdentifier(field, value string, maxLen int) error {
	if value == "" {
		return fmt.Errorf("%s is required: %w", field, ErrInvalidSchema)
	}
	if maxLen > 0 && len(value) > maxLen {
		return fmt.Errorf("%s exceeds max length %d: %w", field, maxLen, ErrInvalidSchema)
	}
	if strings.Contains(value, "..") {
		return fmt.Errorf("%s contains forbidden path sequence: %w", field, ErrInvalidSchema)
	}
	for i := 0; i < len(value); i++ {
		b := value[i]
		if !isSafeIdentifierByte(b) {
			return fmt.Errorf("%s contains invalid character: %w", field, ErrInvalidSchema)
		}
	}
	return nil
}

// SanitizeFilename validates and cleans a document filename, rejecting empty
// names, path separators, traversal sequences, control characters, NUL bytes,
// and names exceeding [MaxFilenameLen].
func SanitizeFilename(name string) (string, error) {
	if strings.ContainsRune(name, '\x00') || hasControlChars(name) {
		return "", fmt.Errorf("filename contains control characters: %w", ErrInvalidSchema)
	}
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", fmt.Errorf("filename is empty: %w", ErrInvalidSchema)
	}
	if len(trimmed) > MaxFilenameLen {
		return "", fmt.Errorf("filename exceeds max length %d: %w", MaxFilenameLen, ErrInvalidSchema)
	}
	if strings.ContainsAny(trimmed, "/\\") {
		return "", fmt.Errorf("filename must not contain path separators: %w", ErrInvalidSchema)
	}
	if trimmed == "." || trimmed == ".." || strings.Contains(trimmed, "..") {
		return "", fmt.Errorf("filename must not contain traversal sequences: %w", ErrInvalidSchema)
	}
	return trimmed, nil
}

func validatePaperDimensions(width, height float64) error {
	if math.IsNaN(width) || math.IsInf(width, 0) || math.IsNaN(height) || math.IsInf(height, 0) {
		return fmt.Errorf("paper dimensions must be finite numbers: %w", ErrInvalidSchema)
	}
	if width == 0 && height == 0 {
		return nil
	}
	if (width == 0) != (height == 0) {
		return fmt.Errorf("paper_width and paper_height must both be set or both be zero: %w", ErrInvalidSchema)
	}
	if width <= 0 || width > maxPaperDimension || height <= 0 || height > maxPaperDimension {
		return fmt.Errorf("paper dimensions must be in (0, %.0f]: %w", maxPaperDimension, ErrInvalidSchema)
	}
	return nil
}

func validateMetadata(metadata map[string]string) error {
	if len(metadata) > maxMetadataKeys {
		return fmt.Errorf("metadata exceeds %d keys: %w", maxMetadataKeys, ErrInvalidSchema)
	}
	for k, v := range metadata {
		if k == "" || len(k) > maxMetadataKeyLen || hasControlChars(k) {
			return fmt.Errorf("invalid metadata key %q: %w", k, ErrInvalidSchema)
		}
		if len(v) > maxMetadataValueLen || hasControlChars(v) {
			return fmt.Errorf("invalid metadata value for key %q: %w", k, ErrInvalidSchema)
		}
	}
	return nil
}

func validateDocumentExtension(filename string, allowMacros bool) error {
	ext := strings.ToLower(filepath.Ext(filename))
	if ext == "" {
		return fmt.Errorf("filename %q has no extension: %w", filename, ErrUnsupportedFormat)
	}
	if _, isMacro := macroExtensions[ext]; isMacro {
		if !allowMacros {
			return fmt.Errorf("macro format %q is blocked: %w", ext, ErrMacroBlocked)
		}
		return nil
	}
	if _, ok := allowedExtensions[ext]; !ok {
		return fmt.Errorf("format %q is unsupported: %w", ext, ErrUnsupportedFormat)
	}
	return nil
}

func validateBase64Size(encoded string, maxBytes int64) error {
	dec := base64.NewDecoder(base64.StdEncoding, strings.NewReader(encoded))
	written, err := io.Copy(io.Discard, io.LimitReader(dec, maxBytes+1))
	if err != nil {
		return fmt.Errorf("invalid base64 content: %w", ErrInvalidSchema)
	}
	if written == 0 {
		return fmt.Errorf("decoded content is empty: %w", ErrInvalidSchema)
	}
	if written > maxBytes {
		return fmt.Errorf("decoded content exceeds %d bytes: %w", maxBytes, ErrInvalidSchema)
	}
	return nil
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func isSafeIdentifierByte(b byte) bool {
	if (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') {
		return true
	}
	switch b {
	case '-', '_', '.', ':', '@':
		return true
	default:
		return false
	}
}

func decodeBase64Bounded(encoded string, maxBytes int64) ([]byte, error) {
	dec := base64.NewDecoder(base64.StdEncoding, strings.NewReader(encoded))
	var buf bytes.Buffer
	written, err := io.Copy(&buf, io.LimitReader(dec, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("invalid base64 content: %w", ErrInvalidSchema)
	}
	if written == 0 {
		return nil, fmt.Errorf("decoded content is empty: %w", ErrInvalidSchema)
	}
	if written > maxBytes {
		return nil, fmt.Errorf("decoded content exceeds %d bytes: %w", maxBytes, ErrInvalidSchema)
	}
	return buf.Bytes(), nil
}

func validateZipArchiveBytes(data []byte, allowMacros bool) error {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return fmt.Errorf("open zip archive: %w", ErrArchiveUnsafe)
	}

	entryCount := 0
	for _, f := range zr.File {
		if f.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink entry %q is not allowed", ErrArchiveUnsafe, f.Name)
		}
		if f.FileInfo().IsDir() || isIgnoredArchiveEntry(f.Name) {
			continue
		}
		if f.Flags&0x1 != 0 {
			return fmt.Errorf("encrypted archive entry %q: %w", f.Name, ErrArchiveUnsafe)
		}

		cleanEntry, err := validateArchiveEntryPath(f.Name)
		if err != nil {
			return err
		}

		entryCount++
		if entryCount > MaxArchiveEntries {
			return fmt.Errorf("archive exceeds max entries %d: %w", MaxArchiveEntries, ErrArchiveUnsafe)
		}

		base := filepath.Base(cleanEntry)
		if strings.EqualFold(filepath.Ext(base), ".zip") {
			return fmt.Errorf("nested archive %q is not allowed: %w", base, ErrArchiveUnsafe)
		}
		if err := validateDocumentExtension(base, allowMacros); err != nil {
			return fmt.Errorf("archive entry %q: %w", base, err)
		}
	}
	return nil
}
