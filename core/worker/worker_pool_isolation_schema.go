package worker

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Core R01-F06 module, contract, schema, and protocol constants.
const (
	ModuleID               = "worker_pool_isolation"
	SchemaVersionV2        = "2026-01-v2"
	EventTypeV1            = "com.signet.r01.worker_pool_isolation.v1"
	EntityName             = "gootrjberg_core_f06_state_f06"
	CloudEventsSpecVersion = "1.0"

	BaseRoute       = "/api/v2/gootrjberg/worker-pool-isolation"
	GraphQLRoute    = BaseRoute + "/graphql"
	StreamRoute     = BaseRoute + "/stream"
	IndexRoute      = BaseRoute + "/index"
	PoolsStatsRoute = BaseRoute + "/pools"

	HeaderIdempotencyKey      = "Idempotency-Key"
	HeaderIdempotencyReplayed = "X-Idempotency-Replayed"
	HeaderTenantID            = "X-Tenant-ID"
	HeaderCorrelationID       = "X-Correlation-ID"
	HeaderZedToken            = "X-Zed-Token" //nolint:gosec // HTTP header name, not a credential
	HeaderPlanChecksum        = "X-Query-Plan-Checksum"
	HeaderSpillUsed           = "X-Spill-To-Disk-Used"
	HeaderArrowBatchFormat    = "application/vnd.apache.arrow.stream+x-gootrjberg-batch"

	// EventBufferSize and [SES-2] SLA defaults.
	EventBufferSize             = 1000
	MaxPayloadBytes             = 16 << 20  // 16 MiB request cap
	MaxQueryMemoryBytes         = 512 << 20 // Hard 512 MiB per-query memory ceiling
	DefaultSpillThresholdBytes  = 512 << 20 // Hard 512 MiB ceiling (configurable lower in tests)
	MaxStateFileBytes           = 64 << 20  // 64 MiB disk load/save cap
	MaxStateRecords             = 10000
	MaxPageLimit                = 500
	DefaultPageLimit            = 50
	MaxSourcesPerQuery          = 32
	MaxFiltersPerQuery          = 32
	MaxTagsPerDocument          = 32
	MaxIdentifierLength         = 128
	MaxQueryTextLength          = 2048
	DefaultRRFK                 = 60.0
	DefaultConnectTimeout       = 1500 * time.Millisecond
	DefaultSyncTimeout          = 5000 * time.Millisecond
	DefaultMediaTimeout         = 30000 * time.Millisecond
	DefaultFallbackTimeout      = 400 * time.Millisecond
	DefaultMaxRetries           = 3
	DefaultBreakerFailures      = 5
	DefaultBreakerWindow        = 30 * time.Second
	DefaultBreakerProbeInterval = 15 * time.Second
	DefaultTenantMaxConcurrency = 4
	DefaultGlobalMaxConcurrency = 16
)

// Structured error codes (OWN-01 contract).
const (
	ErrCodeValidation          = "OWN01_VALIDATION_FAILED"
	ErrCodeUnauthorized        = "OWN01_UNAUTHORIZED"
	ErrCodeForbidden           = "OWN01_FORBIDDEN"
	ErrCodeNotFound            = "OWN01_NOT_FOUND"
	ErrCodeIdempotencyConflict = "OWN01_IDEMPOTENCY_CONFLICT"
	ErrCodeQuotaExceeded       = "OWN01_TENANT_QUOTA_EXCEEDED"
	ErrCodeMemoryLimitExceeded = "OWN01_MEMORY_CEILING_EXCEEDED"
	ErrCodeTamperDetected      = "OWN01_TAMPER_DETECTED"
	ErrCodeProviderUnavailable = "OWN01_PROVIDER_UNAVAILABLE"
	ErrCodeBackpressure        = "OWN01_BACKPRESSURE_LIMIT"
)

// Sentinel errors for errors.Is matching.
var (
	ErrValidation          = errors.New("validation failed")
	ErrUnauthorized        = errors.New("unauthorized")
	ErrForbidden           = errors.New("forbidden")
	ErrNotFound            = errors.New("not found")
	ErrIdempotencyConflict = errors.New("idempotency conflict")
	ErrQuotaExceeded       = errors.New("tenant worker pool quota exceeded")
	ErrMemoryLimitExceeded = errors.New("query memory ceiling exceeded")
	ErrAuditTampered       = errors.New("audit chain tampered")
	ErrInvalidCursor       = errors.New("invalid or cross-tenant cursor")
	ErrProviderUnavailable = errors.New("provider unavailable")
	ErrBackpressure        = errors.New("backpressure limit reached")
	ErrPathTraversal       = errors.New("unsafe path traversal detected")
)

// JobStatus represents a state-machine node for gootrjberg_core_f06_state_f06.
type JobStatus string

const (
	// JobStatusQueued indicates the query job is waiting for worker pool capacity.
	JobStatusQueued JobStatus = "queued"
	// JobStatusPlanning indicates the cost-based query planner is computing the plan.
	JobStatusPlanning JobStatus = "planning"
	// JobStatusExecuting indicates the federated query is actively running.
	JobStatusExecuting JobStatus = "executing"
	// JobStatusCompleted indicates the query succeeded via the primary worker pool.
	JobStatusCompleted JobStatus = "completed"
	// JobStatusDegradedCompleted indicates the query succeeded via deterministic offline fallback.
	JobStatusDegradedCompleted JobStatus = "degraded_completed"
	// JobStatusFailed indicates the query terminated with an error.
	JobStatusFailed JobStatus = "failed"
)

// IsTerminalStatus reports whether status is terminal.
func IsTerminalStatus(status JobStatus) bool {
	switch status {
	case JobStatusCompleted, JobStatusDegradedCompleted, JobStatusFailed:
		return true
	case JobStatusQueued, JobStatusPlanning, JobStatusExecuting:
		return false
	default:
		return false
	}
}

// IsValidTransition validates the R01-F06 job FSM transitions.
func IsValidTransition(from, to JobStatus) bool {
	switch from {
	case "":
		return to == JobStatusQueued
	case JobStatusQueued:
		return to == JobStatusPlanning || to == JobStatusFailed
	case JobStatusPlanning:
		return to == JobStatusExecuting || to == JobStatusDegradedCompleted || to == JobStatusFailed
	case JobStatusExecuting:
		return to == JobStatusCompleted || to == JobStatusDegradedCompleted || to == JobStatusFailed
	case JobStatusCompleted, JobStatusDegradedCompleted, JobStatusFailed:
		return false
	default:
		return false
	}
}

// ErrorEnvelope is the [SES-2] structured JSON error payload.
type ErrorEnvelope struct {
	Code                 string         `json:"code"`
	Message              string         `json:"message"`
	Retryable            bool           `json:"retryable"`
	DegradedFallbackUsed bool           `json:"degraded_fallback_used"`
	CorrelationID        string         `json:"correlation_id,omitempty"`
	Details              map[string]any `json:"details,omitempty"`
}

// IndexedDocument represents a single indexed render/worker record in a pool shard.
type IndexedDocument struct {
	DocID          uint32            `json:"doc_id"`
	ExternalID     string            `json:"external_id"`
	TenantID       string            `json:"tenant_id"`
	SourcePool     string            `json:"source_pool"`
	Status         string            `json:"status"`
	StageOp        string            `json:"stage_op,omitempty"`
	Tags           []string          `json:"tags,omitempty"`
	Score          float64           `json:"score"`
	PayloadBytes   int64             `json:"payload_bytes"`
	CreatedAtUnix  int64             `json:"created_at_unix"`
	PermissionBits uint64            `json:"permission_bits,omitempty"`
	Attributes     map[string]string `json:"attributes,omitempty"`
}

// PredicateFilter defines a structured filter eligible for predicate pushdown.
type PredicateFilter struct {
	Field    string `json:"field"`
	Operator string `json:"operator"` // eq, in, gte, lte, contains
	Value    string `json:"value"`
}

// QueryRequest is the versioned REST / GraphQL / Stream request for R01-F06.
type QueryRequest struct {
	SchemaVersion      string            `json:"schema_version"`
	TenantID           string            `json:"tenant_id,omitempty"`
	QueryText          string            `json:"query_text,omitempty"`
	Sources            []string          `json:"sources,omitempty"`
	Filters            []PredicateFilter `json:"filters,omitempty"`
	ZedToken           string            `json:"zed_token,omitempty"`
	RequiredPermission uint64            `json:"required_permission,omitempty"`
	Limit              int               `json:"limit,omitempty"`
	Cursor             string            `json:"cursor,omitempty"`
	RRFK               float64           `json:"rrf_k,omitempty"`
	MemoryBudgetBytes  int64             `json:"memory_budget_bytes,omitempty"`
	Async              bool              `json:"async,omitempty"`
	ForceFallback      bool              `json:"force_fallback,omitempty"`
}

// QueryPlan captures the cost-based query planner decision and pushdown trace.
type QueryPlan struct {
	PlanChecksum       string            `json:"plan_checksum"`
	EstimatedCost      float64           `json:"estimated_cost"`
	CandidateCount     uint64            `json:"candidate_count"`
	PushedPredicates   []PredicateFilter `json:"pushed_predicates,omitempty"`
	ResidualPredicates []PredicateFilter `json:"residual_predicates,omitempty"`
	SelectedSources    []string          `json:"selected_sources"`
	R22FilterMode      string            `json:"r22_filter_mode"` // "zed_token_bitmap" or "local_rbac_bitmap"
	ZedToken           string            `json:"zed_token,omitempty"`
	RRFK               float64           `json:"rrf_k"`
	SpillThreshold     int64             `json:"spill_threshold_bytes"`
	PlannedAt          time.Time         `json:"planned_at"`
}

// FusedHit is a ranked query result after Reciprocal Rank Fusion.
type FusedHit struct {
	DocID         uint32            `json:"doc_id"`
	ExternalID    string            `json:"external_id"`
	TenantID      string            `json:"tenant_id"`
	SourcePool    string            `json:"source_pool"`
	Status        string            `json:"status"`
	StageOp       string            `json:"stage_op,omitempty"`
	Tags          []string          `json:"tags,omitempty"`
	RRFScore      float64           `json:"rrf_score"`
	SourceRanks   map[string]int    `json:"source_ranks,omitempty"`
	PayloadBytes  int64             `json:"payload_bytes"`
	CreatedAtUnix int64             `json:"created_at_unix"`
	Attributes    map[string]string `json:"attributes,omitempty"`
}

// SpillMetrics records per-query memory usage and deterministic 0o600 spill-to-disk stats.
type SpillMetrics struct {
	MemoryCeilingBytes int64 `json:"memory_ceiling_bytes"`
	PeakMemoryBytes    int64 `json:"peak_memory_bytes"`
	SpilledToDisk      bool  `json:"spilled_to_disk"`
	SpilledBytes       int64 `json:"spilled_bytes"`
	SpillFilesCreated  int   `json:"spill_files_created"`
	SpillFilesCleaned  int   `json:"spill_files_cleaned"`
}

// QueryResult is the execution output of a federated worker pool query.
type QueryResult struct {
	Plan                 *QueryPlan   `json:"plan"`
	Hits                 []FusedHit   `json:"hits"`
	TotalMatched         int          `json:"total_matched"`
	NextCursor           string       `json:"next_cursor,omitempty"`
	HasMore              bool         `json:"has_more"`
	Spill                SpillMetrics `json:"spill"`
	BackendUsed          string       `json:"backend_used"`
	DegradedFallbackUsed bool         `json:"degraded_fallback_used"`
	DurationUs           int64        `json:"duration_us"`
}

// AuditCheckpoint records one immutable step in the SHA-256 audit chain.
type AuditCheckpoint struct {
	Seq          int       `json:"seq"`
	From         JobStatus `json:"from"`
	To           JobStatus `json:"to"`
	Timestamp    time.Time `json:"timestamp"`
	Detail       string    `json:"detail"`
	PrevChecksum string    `json:"prev_checksum"`
	Checksum     string    `json:"checksum"`
}

// StateRecord is the R01-F06 entity gootrjberg_core_f06_state_f06.
type StateRecord struct {
	ID                   string            `json:"id"`
	Entity               string            `json:"entity"`
	TenantID             string            `json:"tenant_id"`
	IdempotencyKey       string            `json:"idempotency_key,omitempty"`
	PayloadSHA256        string            `json:"payload_sha256"`
	Status               JobStatus         `json:"status"`
	PayloadJSON          string            `json:"payload_json"`
	PlanChecksum         string            `json:"plan_checksum,omitempty"`
	CursorToken          string            `json:"cursor_token,omitempty"`
	SpillMetrics         *SpillMetrics     `json:"spill_metrics,omitempty"`
	Result               *QueryResult      `json:"result,omitempty"`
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

// CreateQueryResponse is returned on POST /api/v2/gootrjberg/worker-pool-isolation.
type CreateQueryResponse struct {
	Record              *StateRecord `json:"record"`
	EventsURL           string       `json:"events_url"`
	StreamURL           string       `json:"stream_url"`
	IdempotencyReplayed bool         `json:"idempotency_replayed"`
}

// GraphQLRequest represents a GraphQL query payload for the worker pool endpoint.
type GraphQLRequest struct {
	Query         string         `json:"query"`
	OperationName string         `json:"operationName,omitempty"`
	Variables     map[string]any `json:"variables,omitempty"`
}

// GraphQLError is a standard GraphQL error entry.
type GraphQLError struct {
	Message    string         `json:"message"`
	Extensions map[string]any `json:"extensions,omitempty"`
}

// GraphQLResponse is a standard GraphQL response envelope.
type GraphQLResponse struct {
	Data   map[string]any `json:"data,omitempty"`
	Errors []GraphQLError `json:"errors,omitempty"`
}

// CloudEvent is a CloudEvents 1.0 frame emitted over SSE.
type CloudEvent struct {
	SpecVersion     string    `json:"specversion"`
	ID              string    `json:"id"`
	Source          string    `json:"source"`
	Type            string    `json:"type"`
	Subject         string    `json:"subject"`
	Time            time.Time `json:"time"`
	DataContentType string    `json:"datacontenttype"`
	Data            any       `json:"data"`
}

// PoolStats reports live tenant-isolated worker pool utilization.
type PoolStats struct {
	GlobalInFlight   int            `json:"global_in_flight"`
	GlobalCapacity   int            `json:"global_capacity"`
	TenantInFlight   map[string]int `json:"tenant_in_flight"`
	TenantQuota      int            `json:"tenant_quota"`
	CircuitState     string         `json:"circuit_state"`
	IndexedDocuments uint64         `json:"indexed_documents"`
}

// IndexBatchRequest indexes documents into a tenant's isolated shards.
type IndexBatchRequest struct {
	SchemaVersion string            `json:"schema_version"`
	Documents     []IndexedDocument `json:"documents"`
}

// CursorPayload is HMAC-bound to tenantID and planChecksum to prevent cross-tenant cursor IDOR.
type CursorPayload struct {
	TenantID     string `json:"t"`
	PlanChecksum string `json:"p"`
	Offset       int    `json:"o"`
	IssuedAtUnix int64  `json:"i"`
}

var safeIDRegexp = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,127}$`)

// HasPathTraversal reports whether a path contains traversal or null-byte sequences.
func HasPathTraversal(p string) bool {
	if strings.ContainsRune(p, '\x00') {
		return true
	}
	cleaned := strings.ReplaceAll(p, "\\", "/")
	for part := range strings.SplitSeq(cleaned, "/") {
		if part == ".." {
			return true
		}
	}
	return false
}

// ValidateSafeIdentifier checks that an identifier is bounded and free of path traversal.
func ValidateSafeIdentifier(id string) error {
	if len(id) == 0 || len(id) > MaxIdentifierLength {
		return fmt.Errorf("identifier length out of bounds: %w", ErrValidation)
	}
	if strings.Contains(id, "..") || strings.ContainsAny(id, "/\\") {
		return fmt.Errorf("identifier contains forbidden path characters: %w", ErrPathTraversal)
	}
	if !safeIDRegexp.MatchString(id) {
		return fmt.Errorf("identifier %q contains invalid characters: %w", id, ErrValidation)
	}
	return nil
}

// ValidateTenantID validates a tenant identifier.
func ValidateTenantID(id string) error {
	if err := ValidateSafeIdentifier(id); err != nil {
		return fmt.Errorf("invalid tenant_id: %w", err)
	}
	return nil
}

// NormalizeAndValidate validates and normalizes a QueryRequest in place.
func (q *QueryRequest) NormalizeAndValidate(tenantID string) error {
	if q == nil {
		return fmt.Errorf("query request is nil: %w", ErrValidation)
	}
	if q.SchemaVersion == "" {
		q.SchemaVersion = SchemaVersionV2
	}
	if q.SchemaVersion != SchemaVersionV2 {
		return fmt.Errorf("unsupported schema_version %q: %w", q.SchemaVersion, ErrValidation)
	}
	if err := ValidateTenantID(tenantID); err != nil {
		return err
	}
	if q.TenantID != "" && q.TenantID != tenantID {
		return fmt.Errorf("payload tenant_id mismatch: %w", ErrForbidden)
	}
	q.TenantID = tenantID

	q.QueryText = strings.TrimSpace(q.QueryText)
	if len(q.QueryText) > MaxQueryTextLength {
		return fmt.Errorf("query_text exceeds %d bytes: %w", MaxQueryTextLength, ErrValidation)
	}
	if len(q.Sources) > MaxSourcesPerQuery {
		return fmt.Errorf("sources exceeds max %d: %w", MaxSourcesPerQuery, ErrValidation)
	}
	for i, src := range q.Sources {
		src = strings.TrimSpace(src)
		if err := ValidateSafeIdentifier(src); err != nil {
			return fmt.Errorf("invalid source[%d]: %w", i, err)
		}
		q.Sources[i] = src
	}
	if len(q.Filters) > MaxFiltersPerQuery {
		return fmt.Errorf("filters exceeds max %d: %w", MaxFiltersPerQuery, ErrValidation)
	}
	for i, f := range q.Filters {
		field := strings.ToLower(strings.TrimSpace(f.Field))
		op := strings.ToLower(strings.TrimSpace(f.Operator))
		if !isSupportedFilterField(field) {
			return fmt.Errorf("unsupported filter[%d].field %q: %w", i, f.Field, ErrValidation)
		}
		if !isSupportedFilterOp(op) {
			return fmt.Errorf("unsupported filter[%d].operator %q: %w", i, f.Operator, ErrValidation)
		}
		if len(f.Value) > 256 {
			return fmt.Errorf("filter[%d].value exceeds 256 bytes: %w", i, ErrValidation)
		}
		q.Filters[i].Field = field
		q.Filters[i].Operator = op
		q.Filters[i].Value = strings.TrimSpace(f.Value)
	}
	if q.Limit <= 0 {
		q.Limit = DefaultPageLimit
	}
	if q.Limit > MaxPageLimit {
		return fmt.Errorf("limit %d exceeds max %d: %w", q.Limit, MaxPageLimit, ErrValidation)
	}
	if q.RRFK <= 0 {
		q.RRFK = DefaultRRFK
	}
	if q.RRFK > 10000 {
		return fmt.Errorf("rrf_k exceeds max 10000: %w", ErrValidation)
	}
	if q.MemoryBudgetBytes < 0 || q.MemoryBudgetBytes > MaxQueryMemoryBytes {
		return fmt.Errorf("memory_budget_bytes must be within [0, %d]: %w", MaxQueryMemoryBytes, ErrValidation)
	}
	return nil
}

func isSupportedFilterField(field string) bool {
	switch field {
	case "status", "source_pool", "tag", "stage_op", "created_at_unix", "payload_bytes", "score":
		return true
	default:
		return false
	}
}

func isSupportedFilterOp(op string) bool {
	switch op {
	case "eq", "in", "gte", "lte", "contains":
		return true
	default:
		return false
	}
}

// CanonicalQueryDigest returns the deterministic SHA-256 hex digest and canonical JSON of a QueryRequest.
func CanonicalQueryDigest(q *QueryRequest) (string, []byte, error) {
	if q == nil {
		return "", nil, fmt.Errorf("nil query request: %w", ErrValidation)
	}
	clone := *q
	if len(q.Sources) > 0 {
		clone.Sources = slices.Clone(q.Sources)
		slices.Sort(clone.Sources)
	}
	if len(q.Filters) > 0 {
		clone.Filters = slices.Clone(q.Filters)
		slices.SortFunc(clone.Filters, func(a, b PredicateFilter) int {
			if a.Field != b.Field {
				return strings.Compare(a.Field, b.Field)
			}
			if a.Operator != b.Operator {
				return strings.Compare(a.Operator, b.Operator)
			}
			return strings.Compare(a.Value, b.Value)
		})
	}
	raw, err := json.Marshal(clone)
	if err != nil {
		return "", nil, fmt.Errorf("marshal canonical query: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), raw, nil
}

// EncodeCursor encodes and HMAC-signs a tenant-scoped cursor token.
func EncodeCursor(secret []byte, payload CursorPayload) (string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal cursor payload: %w", err)
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(raw)
	sig := mac.Sum(nil)
	return base64.RawURLEncoding.EncodeToString(raw) + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// DecodeAndVerifyCursor verifies HMAC integrity and tenant/plan ownership of a cursor token.
func DecodeAndVerifyCursor(secret []byte, token, expectedTenantID, expectedPlanChecksum string) (CursorPayload, error) {
	var zero CursorPayload
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return zero, fmt.Errorf("malformed cursor structure: %w", ErrInvalidCursor)
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return zero, fmt.Errorf("decode cursor payload: %w", ErrInvalidCursor)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return zero, fmt.Errorf("decode cursor signature: %w", ErrInvalidCursor)
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(raw)
	expectedSig := mac.Sum(nil)
	if !hmac.Equal(sig, expectedSig) {
		return zero, fmt.Errorf("cursor signature mismatch: %w", ErrInvalidCursor)
	}
	var payload CursorPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return zero, fmt.Errorf("unmarshal cursor payload: %w", ErrInvalidCursor)
	}
	if payload.TenantID != expectedTenantID {
		return zero, fmt.Errorf("cursor tenant mismatch: %w", ErrForbidden)
	}
	if expectedPlanChecksum != "" && payload.PlanChecksum != expectedPlanChecksum {
		return zero, fmt.Errorf("cursor plan checksum mismatch: %w", ErrInvalidCursor)
	}
	if payload.Offset < 0 {
		return zero, fmt.Errorf("negative cursor offset: %w", ErrInvalidCursor)
	}
	if payload.IssuedAtUnix > 0 {
		age := time.Since(time.Unix(payload.IssuedAtUnix, 0).UTC())
		if age > 24*time.Hour {
			return zero, fmt.Errorf("cursor expired: %w", ErrInvalidCursor)
		}
	}
	return payload, nil
}

// isHexSHA256 checks whether s is a valid 64-char lowercase hex SHA-256 digest.
func isHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
