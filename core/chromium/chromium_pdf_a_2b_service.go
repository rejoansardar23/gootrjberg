package chromium

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/gotenberg"
)

const (
	// AuthModeLocalRBAC enforces fail-closed tenant header and local RBAC checks.
	AuthModeLocalRBAC = "local-rbac"
	// AuthModeOIDC enforces fail-closed tenant header, bearer token, and role checks.
	AuthModeOIDC = "oidc"
	// AuthModePermissiveDev permits local development requests without auth headers.
	AuthModePermissiveDev = "permissive-dev"

	// AuthActionRead represents read-only access to job state, events, and artifacts.
	AuthActionRead = "read"
	// AuthActionWrite represents mutating access to create render jobs.
	AuthActionWrite = "write"

	headerTenantID            = "X-Tenant-ID"
	headerTenantRole          = "X-Tenant-Role"
	headerRole                = "X-Role"
	headerIdempotencyKey      = "Idempotency-Key"
	headerIdempotencyReplayed = "X-Idempotency-Replayed"
	headerAuditChecksum       = "X-Audit-Checksum"
	headerDegradedFallback    = "X-Degraded-Fallback"
	headerPDFProfile          = "X-PDF-Profile"
	headerContentSHA256       = "X-Content-SHA256"
	headerGotenbergTrace      = "Gotenberg-Trace"
	headerLastEventID         = "Last-Event-ID"

	sseBufferSize             = 32
	defaultMaxStateRecords    = 10000
	defaultMaxBrokerHistories = 10000
	maxJobIDLen               = 128
	maxCorrelationIDLen       = 128
)

var (
	errConcurrencyLimitReached = errors.New("maximum concurrent jobs limit reached")
	errServiceShuttingDown     = errors.New("service is shutting down")
)

// RBACTokenEntry maps a static bearer token to a tenant and role for standalone local RBAC.
type RBACTokenEntry struct {
	Token    string
	TenantID string
	Role     string
}

type hashedRBACToken struct {
	digest [sha256.Size]byte
	entry  RBACTokenEntry
}

type oidcPrincipalContextKey struct{}

// OIDCPrincipal represents an upstream-verified OIDC identity attached to request
// or Echo context for fail-closed [AuthModeOIDC] authorization.
type OIDCPrincipal struct {
	TenantID string
	Subject  string
	Role     string
}

// WithOIDCPrincipal attaches a verified [OIDCPrincipal] to ctx.
func WithOIDCPrincipal(ctx context.Context, principal OIDCPrincipal) context.Context {
	return context.WithValue(ctx, oidcPrincipalContextKey{}, principal)
}

func oidcPrincipalFromContext(ctx context.Context) (OIDCPrincipal, bool) {
	if ctx == nil {
		return OIDCPrincipal{}, false
	}
	p, ok := ctx.Value(oidcPrincipalContextKey{}).(OIDCPrincipal)
	if !ok || strings.TrimSpace(p.TenantID) == "" {
		return OIDCPrincipal{}, false
	}
	return p, true
}

// AuthContext holds the verified tenant identity and role extracted for a request.
type AuthContext struct {
	TenantID string
	Subject  string
	Role     string
}

// AuthPolicy implements fail-closed tenant isolation and RBAC verification per SES-1.
type AuthPolicy struct {
	mode   string
	tokens []hashedRBACToken
}

// ParseRBACTokens parses a comma-separated list of "token:tenant_id:role" entries.
func ParseRBACTokens(raw string) (map[string]RBACTokenEntry, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}

	entries := strings.Split(trimmed, ",")
	tokens := make(map[string]RBACTokenEntry, len(entries))
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		parts := strings.SplitN(entry, ":", 3)
		if len(parts) != 3 {
			return nil, fmt.Errorf("%w: rbac token entry must have format token:tenant_id:role", ErrInvalidSchema)
		}
		tok := strings.TrimSpace(parts[0])
		tenantID := strings.TrimSpace(parts[1])
		role := strings.TrimSpace(parts[2])
		if tok == "" || role == "" {
			return nil, fmt.Errorf("%w: rbac token and role must not be empty", ErrInvalidSchema)
		}
		if err := ValidateTenantID(tenantID); err != nil {
			return nil, fmt.Errorf("invalid tenant_id in rbac token entry: %w", err)
		}
		if _, duplicate := tokens[tok]; duplicate || strings.ContainsAny(tok, " \t\r\n") || !roleAllowsAction(role, AuthActionRead) {
			return nil, fmt.Errorf("%w: duplicate or invalid token or role", ErrInvalidSchema)
		}
		tokens[tok] = RBACTokenEntry{
			Token:    tok,
			TenantID: tenantID,
			Role:     role,
		}
	}

	return tokens, nil
}

// NewAuthPolicy constructs an [AuthPolicy] for the given mode and optional token map.
// Configured tokens are pre-hashed with SHA-256 for constant-time comparison.
func NewAuthPolicy(mode string, tokens map[string]RBACTokenEntry) *AuthPolicy {
	normalized := strings.ToLower(strings.TrimSpace(mode))
	if normalized == "" {
		normalized = AuthModeLocalRBAC
	}
	hashed := make([]hashedRBACToken, 0, len(tokens))
	for k, v := range tokens {
		v.Token = ""
		hashed = append(hashed, hashedRBACToken{
			digest: sha256.Sum256([]byte(k)),
			entry:  v,
		})
	}
	return &AuthPolicy{
		mode:   normalized,
		tokens: hashed,
	}
}

// Authorize validates tenant identity and role permissions for action ("read" or "write").
func (p *AuthPolicy) Authorize(r *http.Request, action string) (AuthContext, error) {
	if r == nil {
		return AuthContext{}, fmt.Errorf("%w: request is nil", ErrUnauthorized)
	}

	tenantID := strings.TrimSpace(r.Header.Get(headerTenantID))
	roleHeader := strings.TrimSpace(r.Header.Get(headerTenantRole))
	if roleHeader == "" {
		roleHeader = strings.TrimSpace(r.Header.Get(headerRole))
	}

	if p.mode == AuthModePermissiveDev {
		if tenantID == "" {
			tenantID = "dev-tenant"
		}
		if err := ValidateTenantID(tenantID); err != nil {
			return AuthContext{}, fmt.Errorf("%w: %v", ErrUnauthorized, err)
		}
		role := roleHeader
		if role == "" {
			role = "render:write,render:read"
		}
		if !roleAllowsAction(role, action) {
			return AuthContext{}, fmt.Errorf("%w: role %q cannot perform %s", ErrForbidden, role, action)
		}
		return AuthContext{TenantID: tenantID, Subject: "dev-user", Role: role}, nil
	}

	if err := ValidateTenantID(tenantID); err != nil {
		return AuthContext{}, fmt.Errorf("%w: missing or invalid %s header", ErrUnauthorized, headerTenantID)
	}

	if p.mode == AuthModeLocalRBAC && len(p.tokens) > 0 {
		bearer, ok := extractBearerToken(r.Header.Get("Authorization"))
		if !ok {
			return AuthContext{}, fmt.Errorf("%w: missing or malformed bearer token", ErrUnauthorized)
		}
		entry, matched := p.matchToken(bearer)
		if !matched {
			return AuthContext{}, fmt.Errorf("%w: unrecognized bearer token", ErrUnauthorized)
		}
		if entry.TenantID != tenantID {
			return AuthContext{}, fmt.Errorf("%w: token tenant does not match %s header", ErrForbidden, headerTenantID)
		}
		if !roleAllowsAction(entry.Role, action) {
			return AuthContext{}, fmt.Errorf("%w: role %q cannot perform %s", ErrForbidden, entry.Role, action)
		}
		return AuthContext{
			TenantID: entry.TenantID,
			Subject:  "token:" + entry.TenantID,
			Role:     entry.Role,
		}, nil
	}

	if p.mode == AuthModeOIDC {
		principal, ok := oidcPrincipalFromContext(r.Context())
		if !ok {
			return AuthContext{}, fmt.Errorf("%w: verified OIDC principal required in oidc mode", ErrUnauthorized)
		}
		if principal.TenantID != tenantID {
			return AuthContext{}, fmt.Errorf("%w: verified OIDC tenant does not match %s header", ErrForbidden, headerTenantID)
		}
		role := strings.TrimSpace(principal.Role)
		if !roleAllowsAction(role, action) {
			return AuthContext{}, fmt.Errorf("%w: role %q cannot perform %s", ErrForbidden, role, action)
		}
		subject := strings.TrimSpace(principal.Subject)
		if subject == "" {
			return AuthContext{}, fmt.Errorf("%w: missing OIDC subject", ErrUnauthorized)
		}
		return AuthContext{
			TenantID: principal.TenantID,
			Subject:  subject,
			Role:     role,
		}, nil
	}

	return AuthContext{}, fmt.Errorf("%w: verified credentials required", ErrUnauthorized)
}

func (p *AuthPolicy) matchToken(candidate string) (RBACTokenEntry, bool) {
	candDigest := sha256.Sum256([]byte(candidate))
	var matchedEntry RBACTokenEntry
	matched := false
	for _, item := range p.tokens {
		if subtle.ConstantTimeCompare(candDigest[:], item.digest[:]) == 1 {
			matchedEntry = item.entry
			matched = true
		}
	}
	return matchedEntry, matched
}

func extractBearerToken(authHeader string) (string, bool) {
	parts := strings.SplitN(strings.TrimSpace(authHeader), " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", false
	}
	tok := strings.TrimSpace(parts[1])
	if tok == "" {
		return "", false
	}
	return tok, true
}

func roleAllowsAction(rawRole, action string) bool {
	roles := strings.SplitSeq(rawRole, ",")
	for r := range roles {
		norm := strings.ToLower(strings.TrimSpace(r))
		switch action {
		case AuthActionWrite:
			if norm == "admin" || norm == "render:write" || norm == "write" || norm == "writer" {
				return true
			}
		case AuthActionRead:
			if norm == "admin" || norm == "render:write" || norm == "write" || norm == "writer" ||
				norm == "render:read" || norm == "read" || norm == "reader" || norm == "read-only" || norm == "viewer" {
				return true
			}
		}
	}
	return false
}

// StateStore persists [StateRecord] entries for table gootrjberg_core_f01_state_f01
// with strict tenant isolation, idempotency deduplication, bounded capacity, and
// optional atomic disk persistence.
type StateStore struct {
	mu               sync.RWMutex
	records          map[string]*StateRecord
	idempotencyIndex map[string]string
	stateFile        string
	maxRecords       int
	usedBytes        int
}

type persistedState struct {
	Table   string         `json:"table"`
	Records []*StateRecord `json:"records"`
}

// NewStateStore creates a [StateStore] and loads any existing records from stateFile
// while verifying each record's identifiers and audit checksum chain.
func NewStateStore(stateFile string) (*StateStore, error) {
	s := &StateStore{
		records:          make(map[string]*StateRecord),
		idempotencyIndex: make(map[string]string),
		stateFile:        strings.TrimSpace(stateFile),
		maxRecords:       defaultMaxStateRecords,
	}

	if s.stateFile != "" {
		if err := s.loadFromFile(); err != nil {
			return nil, fmt.Errorf("load state file %q: %w", s.stateFile, err)
		}
	}

	return s, nil
}

func idempotencyCompositeKey(tenantID, key string) string {
	return tenantID + "\x00" + key
}

// exactReplay returns only previously accepted bytes for this tenant and key.
// Alternate JSON encodings still go through canonicalization and reserve.
func (s *StateStore) exactReplay(tenant, key string, digest [sha256.Size]byte) *StateRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec := s.records[s.idempotencyIndex[idempotencyCompositeKey(tenant, key)]]
	if rec == nil || rec.TenantID != tenant || rec.IdempotencyKey != key || rec.wireDigest != digest || digest == [sha256.Size]byte{} {
		return nil
	}
	return cloneStateRecord(rec)
}

// Reserve atomically registers rec under its (tenant_id, idempotency_key) pair.
// When the key already exists with a matching payload digest, Reserve returns the
// existing record with replayed=true. When the payload digest differs, Reserve returns
// [ErrIdempotencyConflict].
func (s *StateStore) Reserve(rec *StateRecord) (*StateRecord, bool, error) {
	if rec == nil {
		return nil, false, fmt.Errorf("%w: state record is nil", ErrInvalidSchema)
	}

	return s.reserve(rec, nil)
}

func (s *StateStore) reserve(rec *StateRecord, admit func() error) (*StateRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	compKey := idempotencyCompositeKey(rec.TenantID, rec.IdempotencyKey)
	if existingID, ok := s.idempotencyIndex[compKey]; ok {
		existing := s.records[existingID]
		if existing != nil {
			if existing.PayloadSHA256 != rec.PayloadSHA256 {
				return nil, false, fmt.Errorf("%w: idempotency key %q reused with different payload", ErrIdempotencyConflict, rec.IdempotencyKey)
			}
			return cloneStateRecord(existing), true, nil
		}
	}

	if _, ok := s.records[rec.ID]; ok {
		return nil, false, fmt.Errorf("%w: duplicate job id", ErrIdempotencyConflict)
	}
	if err := VerifyAuditChain(rec); err != nil {
		return nil, false, err
	}
	if admit != nil {
		if err := admit(); err != nil {
			return nil, false, err
		}
	}
	initialSize := s.usedBytes
	evicted, err := s.makeRoomLocked(nil, rec)
	if err != nil {
		return nil, false, err
	}

	stored := cloneStateRecord(rec)
	s.records[stored.ID] = stored
	s.idempotencyIndex[compKey] = stored.ID

	if err := s.persistLocked(); err != nil {
		s.usedBytes = initialSize
		delete(s.records, stored.ID)
		delete(s.idempotencyIndex, compKey)
		s.restoreLocked(evicted)
		return nil, false, fmt.Errorf("persist reserved state: %w", err)
	}

	return cloneStateRecord(stored), false, nil
}

// Update replaces the stored state record for rec.ID and persists atomically when configured.
func (s *StateStore) Update(rec *StateRecord) error {
	if rec == nil {
		return fmt.Errorf("%w: state record is nil", ErrInvalidSchema)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	prev, exists := s.records[rec.ID]
	if !exists {
		return fmt.Errorf("%w: job %q", ErrNotFound, rec.ID)
	}
	if prev.TenantID != rec.TenantID || prev.IdempotencyKey != rec.IdempotencyKey || prev.PayloadSHA256 != rec.PayloadSHA256 || !bytes.Equal(prev.PayloadJSON, rec.PayloadJSON) || prev.CorrelationID != rec.CorrelationID || !prev.CreatedAt.Equal(rec.CreatedAt) || prev.PDFProfile != rec.PDFProfile {
		return fmt.Errorf("%w: immutable job identity", ErrInvalidTransition)
	}
	if rec.StepCount <= prev.StepCount || isTerminalStatus(prev.Status) || len(rec.Checkpoints) < prev.StepCount || (prev.StepCount > 0 && rec.Checkpoints[prev.StepCount-1].Checksum != prev.AuditChecksum) {
		return fmt.Errorf("%w: stale job state", ErrInvalidTransition)
	}
	if err := VerifyAuditChain(rec); err != nil {
		return err
	}
	initialSize := s.usedBytes
	evicted, err := s.makeRoomLocked(prev, rec)
	if err != nil {
		return err
	}
	s.records[rec.ID] = cloneStateRecord(rec)

	if err := s.persistLocked(); err != nil {
		// A failed disk write must not leave a phantom running job in memory.
		// The next successful snapshot will also save this terminal failure.
		if rec.Status == StatusFailed {
			return fmt.Errorf("persist failure state: %w", err)
		}
		s.usedBytes = initialSize
		s.restoreLocked(evicted)
		s.records[rec.ID] = prev
		return fmt.Errorf("persist updated state: %w", err)
	}

	return nil
}

// Delete removes a record by jobID if present and persists the change when configured.
func (s *StateStore) Delete(jobID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	rec, exists := s.records[jobID]
	if !exists || rec == nil {
		return nil
	}
	delete(s.records, jobID)
	delete(s.idempotencyIndex, idempotencyCompositeKey(rec.TenantID, rec.IdempotencyKey))
	if err := s.persistLocked(); err != nil {
		s.restoreLocked([]*StateRecord{rec})
		return fmt.Errorf("persist deleted state: %w", err)
	}
	s.usedBytes -= recordSize(rec)
	return nil
}

// Get retrieves jobID strictly scoped to tenantID. Cross-tenant access returns [ErrForbidden].
func (s *StateStore) Get(tenantID, jobID string) (*StateRecord, error) {
	return s.GetContext(context.Background(), tenantID, jobID)
}

// GetContext retrieves jobID strictly scoped to tenantID while honoring ctx deadlines.
// Cross-tenant access returns [ErrForbidden].
func (s *StateStore) GetContext(ctx context.Context, tenantID, jobID string) (*StateRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("state store lookup canceled: %w", err)
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("state store lookup canceled: %w", err)
	}

	rec, exists := s.records[jobID]
	if !exists || rec == nil {
		return nil, fmt.Errorf("%w: job %q", ErrNotFound, jobID)
	}
	if rec.TenantID != tenantID {
		return nil, fmt.Errorf("%w: tenant mismatch for job %q", ErrForbidden, jobID)
	}

	return cloneStateRecord(rec), nil
}

// Count returns the total number of stored state records.
func (s *StateStore) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return len(s.records)
}

// Count retained inputs and base64 artifacts as well as per-job bookkeeping.
const maxStateBytes = 128 << 20

func recordSize(rec *StateRecord) int {
	if rec == nil {
		return 0
	}
	return len(rec.PayloadJSON) + len(rec.PDFBase64) + 4096
}

func (s *StateStore) restoreLocked(records []*StateRecord) {
	for _, rec := range records {
		s.records[rec.ID] = rec
		s.idempotencyIndex[idempotencyCompositeKey(rec.TenantID, rec.IdempotencyKey)] = rec.ID
	}
}

func (s *StateStore) makeRoomLocked(prev, next *StateRecord) ([]*StateRecord, error) {
	count := len(s.records)
	if prev == nil {
		count++
	}
	size := s.usedBytes + recordSize(next) - recordSize(prev)
	var evicted []*StateRecord
	if size > maxStateBytes || count > s.maxRecords {
		var candidates []*StateRecord
		for _, rec := range s.records {
			if rec != prev && isTerminalStatus(rec.Status) {
				candidates = append(candidates, rec)
			}
		}
		slices.SortFunc(candidates, func(a, b *StateRecord) int { return a.UpdatedAt.Compare(b.UpdatedAt) })
		for _, rec := range candidates {
			evicted = append(evicted, rec)
			size -= recordSize(rec)
			count--
			if size <= maxStateBytes && count <= s.maxRecords {
				break
			}
		}
		if size > maxStateBytes || count > s.maxRecords {
			return nil, errConcurrencyLimitReached
		}
		for _, rec := range evicted {
			delete(s.records, rec.ID)
			delete(s.idempotencyIndex, idempotencyCompositeKey(rec.TenantID, rec.IdempotencyKey))
		}
	}
	s.usedBytes = size
	return evicted, nil
}

func (s *StateStore) loadFromFile() error {
	if info, err := os.Stat(s.stateFile); err == nil && info.Size() > maxStateBytes*2 {
		return fmt.Errorf("%w: state file too large", ErrInvalidSchema)
	}
	data, err := os.ReadFile(s.stateFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read state file: %w", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}

	var snapshot persistedState
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return fmt.Errorf("unmarshal state file: %w", err)
	}

	if snapshot.Table != TableNameState || len(snapshot.Records) > s.maxRecords {
		return fmt.Errorf("%w: invalid state table or size", ErrInvalidSchema)
	}
	recovered := false
	for _, rec := range snapshot.Records {
		if rec == nil || len(rec.PayloadJSON) == 0 || len(rec.PayloadJSON) > MaxPayloadBytes || ((rec.Status == StatusCompleted || rec.Status == StatusDegradedFallback) && rec.PDFBase64 == "") {
			return fmt.Errorf("%w: invalid saved record", ErrAuditChecksumMismatch)
		}
		key := idempotencyCompositeKey(rec.TenantID, rec.IdempotencyKey)
		if s.records[rec.ID] != nil || s.idempotencyIndex[key] != "" {
			return fmt.Errorf("%w: duplicate saved record", ErrAuditChecksumMismatch)
		}
		s.usedBytes += recordSize(rec)
		if s.usedBytes > maxStateBytes {
			return fmt.Errorf("%w: stored state too large", ErrInvalidSchema)
		}
		if err := validateSafeIdentifier("id", rec.ID, maxJobIDLen); err != nil {
			return fmt.Errorf("invalid record id in state file: %w", err)
		}
		if err := ValidateTenantID(rec.TenantID); err != nil {
			return fmt.Errorf("invalid tenant_id for record %q: %w", rec.ID, err)
		}
		if err := ValidateIdempotencyKey(rec.IdempotencyKey); err != nil {
			return fmt.Errorf("invalid idempotency_key for record %q: %w", rec.ID, err)
		}
		if err := VerifyAuditChain(rec); err != nil {
			return fmt.Errorf("verify audit chain for record %q: %w", rec.ID, err)
		}
		if !isTerminalStatus(rec.Status) {
			rec.Error = &ErrorEnvelope{Code: ErrorCodeProviderUnavailable, Message: "render interrupted by service restart", Retryable: true, CorrelationID: rec.CorrelationID}
			now := time.Now().UTC()
			if now.Before(rec.UpdatedAt) {
				now = rec.UpdatedAt
			}
			if err := TransitionState(rec, StatusFailed, rec.Error.Message, now); err != nil {
				return fmt.Errorf("recover interrupted job: %w", err)
			}
			recovered = true
		}
		s.records[rec.ID] = cloneStateRecord(rec)
		s.idempotencyIndex[idempotencyCompositeKey(rec.TenantID, rec.IdempotencyKey)] = rec.ID
	}

	if recovered {
		return s.persistLocked()
	}
	return nil
}

func (s *StateStore) persistLocked() error {
	if s.stateFile == "" {
		return nil
	}

	dir := filepath.Dir(s.stateFile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}

	list := make([]*StateRecord, 0, len(s.records))
	for _, rec := range s.records {
		list = append(list, rec)
	}

	payload, err := json.Marshal(persistedState{
		Table:   TableNameState,
		Records: list,
	})
	if err != nil {
		return fmt.Errorf("marshal state snapshot: %w", err)
	}

	tmpFile, err := os.CreateTemp(dir, ".state-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp state file: %w", err)
	}
	tmpPath := tmpFile.Name()

	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("chmod temp state file: %w", err)
	}
	if _, err := tmpFile.Write(payload); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write temp state file: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("sync temp state file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temp state file: %w", err)
	}
	if err := os.Rename(tmpPath, s.stateFile); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename temp state file: %w", err)
	}

	return nil
}

func cloneStateRecord(rec *StateRecord) *StateRecord {
	if rec == nil {
		return nil
	}
	cp := *rec
	if rec.PayloadJSON != nil {
		cp.PayloadJSON = append(json.RawMessage(nil), rec.PayloadJSON...)
	}
	if rec.Error != nil {
		errCopy := *rec.Error
		cp.Error = &errCopy
	}
	if rec.Checkpoints != nil {
		cp.Checkpoints = make([]StateCheckpoint, len(rec.Checkpoints))
		copy(cp.Checkpoints, rec.Checkpoints)
	}
	return &cp
}

func cloneRenderRequest(req *RenderRequest) *RenderRequest {
	if req == nil {
		return nil
	}
	cp := *req
	if req.Metadata != nil {
		cp.Metadata = make(map[string]string, len(req.Metadata))
		maps.Copy(cp.Metadata, req.Metadata)
	}
	if req.Pipeline != nil {
		cp.Pipeline = make([]PipelineNode, len(req.Pipeline))
		for i, node := range req.Pipeline {
			nodeCopy := node
			if node.DependsOn != nil {
				nodeCopy.DependsOn = make([]string, len(node.DependsOn))
				copy(nodeCopy.DependsOn, node.DependsOn)
			}
			if node.Params != nil {
				nodeCopy.Params = make(map[string]any, len(node.Params))
				maps.Copy(nodeCopy.Params, node.Params)
			}
			cp.Pipeline[i] = nodeCopy
		}
	}
	return &cp
}

// EventBroker manages per-job CloudEvent replay history and non-blocking bounded
// SSE subscriber channels.
type EventBroker struct {
	mu           sync.RWMutex
	history      map[string][]CloudEvent
	subscribers  map[string]map[chan CloudEvent]struct{}
	closed       map[string]bool
	closedOrder  []string
	maxHistories int
}

// NewEventBroker creates an initialized [EventBroker] with bounded replay history.
func NewEventBroker() *EventBroker {
	return &EventBroker{
		history:      make(map[string][]CloudEvent),
		subscribers:  make(map[string]map[chan CloudEvent]struct{}),
		closed:       make(map[string]bool),
		maxHistories: defaultMaxBrokerHistories,
	}
}

// Publish records evt in the job's replay buffer and fans it out without blocking
// slow SSE subscribers. When terminal is true, full subscriber channels drop one
// oldest buffered event to guarantee delivery of the terminal event before closing.
func (b *EventBroker) Publish(jobID string, evt CloudEvent, terminal bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.history[jobID] = append(b.history[jobID], evt)

	subs := b.subscribers[jobID]
	for ch := range subs {
		select {
		case ch <- evt:
		default:
			if terminal {
				select {
				case <-ch:
				default:
				}
				select {
				case ch <- evt:
				default:
				}
			}
		}
	}

	if terminal {
		if !b.closed[jobID] {
			b.closed[jobID] = true
			b.closedOrder = append(b.closedOrder, jobID)
		}
		for ch := range subs {
			close(ch)
		}
		delete(b.subscribers, jobID)
		b.pruneClosedHistoriesLocked()
	}
}

func (b *EventBroker) pruneClosedHistoriesLocked() {
	limit := b.maxHistories
	if limit <= 0 {
		limit = defaultMaxBrokerHistories
	}
	for len(b.history) > limit && len(b.closedOrder) > 0 {
		oldest := b.closedOrder[0]
		b.closedOrder = b.closedOrder[1:]
		delete(b.history, oldest)
		delete(b.closed, oldest)
	}
}

// Subscribe returns a snapshot of past events, a live channel for subsequent events,
// a boolean indicating whether the job has already reached a terminal state, and an
// unsubscribe cleanup callback.
func (b *EventBroker) Subscribe(jobID string) ([]CloudEvent, <-chan CloudEvent, bool, func()) {
	b.mu.Lock()
	defer b.mu.Unlock()

	hist := b.history[jobID]
	replay := make([]CloudEvent, len(hist))
	copy(replay, hist)

	if b.closed[jobID] {
		return replay, nil, true, func() {}
	}

	ch := make(chan CloudEvent, sseBufferSize)
	if b.subscribers[jobID] == nil {
		b.subscribers[jobID] = make(map[chan CloudEvent]struct{})
	}
	b.subscribers[jobID][ch] = struct{}{}

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			if subs, ok := b.subscribers[jobID]; ok {
				if _, present := subs[ch]; present {
					delete(subs, ch)
					close(ch)
				}
				if len(subs) == 0 {
					delete(b.subscribers, jobID)
				}
			}
		})
	}

	return replay, ch, false, unsubscribe
}

// AsyncCreateResponse wraps [StateRecord] with hypermedia links for 202 Accepted responses.
type AsyncCreateResponse struct {
	*StateRecord
	EventsURL   string `json:"events_url"`
	ArtifactURL string `json:"artifact_url"`
}

// Service orchestrates R01-F01 Chromium PDF/A-2b request validation, DAG compilation,
// state persistence, resilient rendering, SSE streaming, and OpenTelemetry metrics.
type Service struct {
	adapter *ResilientAdapter
	store   *StateStore
	broker  *EventBroker
	auth    *AuthPolicy
	logger  *slog.Logger
	sem     chan struct{}
	ingress chan struct{}
	streams chan struct{}

	requestsCounter metric.Int64Counter
	fallbackCounter metric.Int64Counter
	durationHist    metric.Float64Histogram

	shutdownMu    sync.Mutex
	closing       bool
	asyncInFlight atomic.Int64
	asyncWG       sync.WaitGroup
	ctx           context.Context
	cancel        context.CancelFunc
}

// NewService constructs a [Service] wired to adapter, store, broker, and authPolicy.
func NewService(
	adapter *ResilientAdapter,
	store *StateStore,
	broker *EventBroker,
	authPolicy *AuthPolicy,
	logger *slog.Logger,
	maxConcurrentJobs int,
) *Service {
	if maxConcurrentJobs <= 0 {
		maxConcurrentJobs = 4
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if adapter == nil {
		adapter = NewResilientAdapter(nil, logger, DefaultResilientAdapterConfig())
	}
	if store == nil {
		store, _ = NewStateStore("")
	}
	if broker == nil {
		broker = NewEventBroker()
	}
	if authPolicy == nil {
		authPolicy = NewAuthPolicy(AuthModeLocalRBAC, nil)
	}

	meter := gotenberg.Meter()
	reqCounter, _ := meter.Int64Counter(
		"gotenberg.chromium_pdf_a_2b.requests",
		metric.WithDescription("Total R01-F01 Chromium PDF/A-2b render requests"),
	)
	fbCounter, _ := meter.Int64Counter(
		"gotenberg.chromium_pdf_a_2b.fallbacks",
		metric.WithDescription("Total R01-F01 deterministic PDF/A-2b fallback executions"),
	)
	durHist, _ := meter.Float64Histogram(
		"gotenberg.chromium_pdf_a_2b.duration",
		metric.WithDescription("Duration of R01-F01 Chromium PDF/A-2b render jobs"),
		metric.WithUnit("s"),
	)

	ctx, cancel := context.WithCancel(context.Background())

	return &Service{
		adapter: adapter,
		store:   store,
		broker:  broker,
		auth:    authPolicy,
		logger:  logger,
		sem:     make(chan struct{}, maxConcurrentJobs),
		ingress: make(chan struct{}, 4), streams: make(chan struct{}, 128),
		requestsCounter: reqCounter,
		fallbackCounter: fbCounter,
		durationHist:    durHist,
		ctx:             ctx,
		cancel:          cancel,
	}
}

// AsyncCount returns the count of active asynchronous render jobs.
func (s *Service) AsyncCount() int64 {
	return s.asyncInFlight.Load()
}

// Shutdown cancels background work and waits for in-flight asynchronous jobs until ctx expires.
func (s *Service) Shutdown(ctx context.Context) error {
	s.shutdownMu.Lock()
	s.closing = true
	s.shutdownMu.Unlock()

	s.cancel()

	done := make(chan struct{})
	go func() {
		s.asyncWG.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("shutdown timed out with %d async jobs running: %w", s.asyncInFlight.Load(), ctx.Err())
	}
}

// HandleCreate handles POST /api/v2/gootrjberg/chromium-pdf-a-2b requests in
// synchronous JSON, asynchronous 202 Accepted, or inline SSE streaming mode.
func (s *Service) HandleCreate(c *echo.Context) error {
	corrID := correlationIDFromContext(c)

	authCtx, err := s.authorizeRequest(c, AuthActionWrite)
	if err != nil {
		return writeAuthError(c, corrID, err)
	}

	idemKey := strings.TrimSpace(c.Request().Header.Get(headerIdempotencyKey))
	if err := ValidateIdempotencyKey(idemKey); err != nil {
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrorCodeValidationFailed, fmt.Sprintf("invalid %s header: %v", headerIdempotencyKey, err), false, corrID)
	}

	select {
	case s.ingress <- struct{}{}:
	case <-c.Request().Context().Done():
		return c.Request().Context().Err()
	}
	reading := true
	defer func() {
		if reading {
			<-s.ingress
		}
	}()
	rawBody, err := readBoundedBody(c.Response(), c.Request().Body, MaxPayloadBytes)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return writeErrorEnvelope(c, http.StatusRequestEntityTooLarge, ErrorCodeValidationFailed, "request payload exceeds maximum allowed size", false, corrID)
		}
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrorCodeValidationFailed, err.Error(), false, corrID)
	}

	digest := sha256.Sum256(rawBody)
	if retry := s.store.exactReplay(authCtx.TenantID, idemKey, digest); retry != nil {
		<-s.ingress
		reading = false
		setRecordHeaders(c, retry, true)
		return s.writeJobResponse(c, retry, corrID, wantsSSE(c.Request()))
	}

	var req RenderRequest
	if err := decodeRequest(rawBody, &req); err != nil {
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrorCodeValidationFailed, fmt.Sprintf("invalid JSON payload: %v", err), false, corrID)
	}

	plan, err := CompilePipeline(&req)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, ErrPipelineCycle) || errors.Is(err, ErrPipelineTooComplex) {
			status = http.StatusUnprocessableEntity
		}
		return writeErrorEnvelope(c, status, ErrorCodeValidationFailed, err.Error(), false, corrID)
	}

	if err := validateExecutablePlan(plan); err != nil {
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrorCodeValidationFailed, err.Error(), false, corrID)
	}
	canonicalBody, err := json.Marshal(&req)
	if len(canonicalBody) > MaxPayloadBytes {
		return writeErrorEnvelope(c, http.StatusRequestEntityTooLarge, ErrorCodeValidationFailed, "canonical payload exceeds maximum allowed size", false, corrID)
	}
	if err != nil {
		s.logger.ErrorContext(c.Request().Context(), "marshal canonical request failed", slog.String("correlation_id", corrID), slog.String("error", err.Error()))
		return writeErrorEnvelope(c, http.StatusInternalServerError, ErrorCodeProviderUnavailable, "internal server error", false, corrID)
	}
	payloadSum := sha256.Sum256(canonicalBody)
	payloadSHA := hex.EncodeToString(payloadSum[:])
	now := time.Now().UTC()

	rec := &StateRecord{
		wireDigest:     digest,
		ID:             uuid.NewString(),
		TenantID:       authCtx.TenantID,
		IdempotencyKey: idemKey,
		Status:         StatusPending,
		PayloadJSON:    json.RawMessage(canonicalBody),
		PayloadSHA256:  payloadSHA,
		PDFProfile:     req.PDFProfile,
		CorrelationID:  corrID,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	rec.AuditChecksum = ComputeAuditChecksum(rec)

	if err := TransitionState(rec, StatusValidated, fmt.Sprintf("compiled %d pipeline nodes (plan=%s)", len(plan.OrderedNodes), plan.PlanChecksum[:12]), now); err != nil {
		s.logger.ErrorContext(c.Request().Context(), "transition validated state failed", slog.String("correlation_id", corrID), slog.String("error", err.Error()))
		return writeErrorEnvelope(c, http.StatusInternalServerError, ErrorCodeProviderUnavailable, "internal server error", false, corrID)
	}

	stream := wantsSSE(c.Request())
	async := req.Async || stream
	stored, replayed, err := s.admit(rec, async)
	<-s.ingress
	reading = false
	if err != nil {
		if errors.Is(err, errConcurrencyLimitReached) || errors.Is(err, errServiceShuttingDown) {
			return s.writeLaunchError(c, corrID, err)
		}
		if errors.Is(err, ErrIdempotencyConflict) {
			return writeErrorEnvelope(c, http.StatusConflict, ErrorCodeConflict, err.Error(), false, corrID)
		}
		s.logger.ErrorContext(c.Request().Context(), "reserve state record failed", slog.String("correlation_id", corrID), slog.String("error", err.Error()))
		return writeErrorEnvelope(c, http.StatusInternalServerError, ErrorCodeProviderUnavailable, "internal server error", true, corrID)
	}

	setRecordHeaders(c, stored, replayed)
	if async && !replayed {
		s.launchAsyncJob(c.Request().Context(), stored, &req, plan, corrID)
	}
	if replayed || async {
		return s.writeJobResponse(c, stored, corrID, stream)
	}
	defer func() { <-s.sem }()

	s.publishStatusEvent(stored, progressForStatus(stored.Status), map[string]any{
		"plan_checksum": plan.PlanChecksum,
		"node_count":    len(plan.OrderedNodes),
		"depth":         plan.Depth,
	}, false)

	finalRec, execErr := s.executeJob(c.Request().Context(), stored, &req, corrID)
	if execErr != nil {
		var provErr *ProviderUnavailableError
		if errors.As(execErr, &provErr) {
			return c.JSON(http.StatusServiceUnavailable, provErr.Envelope())
		}
		s.logger.ErrorContext(c.Request().Context(), "synchronous render job failed", slog.String("job_id", stored.ID), slog.String("correlation_id", corrID), slog.String("error", execErr.Error()))
		return writeErrorEnvelope(c, http.StatusServiceUnavailable, ErrorCodeProviderUnavailable, "chromium PDF/A-2b backend unavailable", true, corrID)
	}

	setRecordHeaders(c, finalRec, false)
	return c.JSON(http.StatusOK, finalRec)
}

func (s *Service) writeJobResponse(c *echo.Context, stored *StateRecord, corrID string, stream bool) error {
	if stream {
		return s.streamJobEvents(c, stored)
	}

	if stored.Status == StatusFailed {
		if stored.Error != nil {
			return c.JSON(http.StatusServiceUnavailable, *stored.Error)
		}
		return writeErrorEnvelope(c, http.StatusServiceUnavailable, ErrorCodeProviderUnavailable, "chromium PDF/A-2b backend unavailable", true, corrID)
	}
	if !isTerminalStatus(stored.Status) {
		root, _ := c.Get("rootPath").(string)
		location := strings.TrimSuffix(root, "/") + RouteBasePath + "/" + stored.ID
		c.Response().Header().Set("Location", location)
		return c.JSON(http.StatusAccepted, AsyncCreateResponse{StateRecord: stored, EventsURL: location + "/events", ArtifactURL: location + "/artifact"})
	}
	return c.JSON(http.StatusOK, stored)
}

func (s *Service) writeLaunchError(c *echo.Context, corrID string, err error) error {
	if errors.Is(err, errConcurrencyLimitReached) {
		return writeErrorEnvelope(c, http.StatusTooManyRequests, ErrorCodeProviderUnavailable, "maximum concurrent jobs limit reached", true, corrID)
	}
	if errors.Is(err, errServiceShuttingDown) {
		return writeErrorEnvelope(c, http.StatusServiceUnavailable, ErrorCodeProviderUnavailable, "service is shutting down", true, corrID)
	}
	s.logger.ErrorContext(c.Request().Context(), "launch async job failed", slog.String("correlation_id", corrID), slog.String("error", err.Error()))
	return writeErrorEnvelope(c, http.StatusInternalServerError, ErrorCodeProviderUnavailable, "internal server error", true, corrID)
}

func (s *Service) withSyncTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, s.adapter.SyncTimeout())
}

func (s *Service) authorizeRequest(c *echo.Context, action string) (AuthContext, error) {
	req := c.Request()
	if tenant, ok := c.Get("oidcTenantID").(string); ok && strings.TrimSpace(tenant) != "" {
		role, _ := c.Get("oidcRole").(string)
		subject, _ := c.Get("oidcSubject").(string)
		req = req.WithContext(WithOIDCPrincipal(req.Context(), OIDCPrincipal{
			TenantID: strings.TrimSpace(tenant),
			Subject:  strings.TrimSpace(subject),
			Role:     strings.TrimSpace(role),
		}))
	}
	return s.auth.Authorize(req, action)
}

// HandleGet handles GET /api/v2/gootrjberg/chromium-pdf-a-2b/:id requests.
func (s *Service) HandleGet(c *echo.Context) error {
	corrID := correlationIDFromContext(c)

	authCtx, err := s.authorizeRequest(c, AuthActionRead)
	if err != nil {
		return writeAuthError(c, corrID, err)
	}

	jobID := strings.TrimSpace(c.Param("id"))
	if err := validateSafeIdentifier("id", jobID, maxJobIDLen); err != nil {
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrorCodeValidationFailed, err.Error(), false, corrID)
	}

	syncCtx, cancel := s.withSyncTimeout(c.Request().Context())
	defer cancel()

	rec, err := s.store.GetContext(syncCtx, authCtx.TenantID, jobID)
	if err != nil {
		return s.writeStoreError(c, corrID, err)
	}

	setRecordHeaders(c, rec, false)
	return c.JSON(http.StatusOK, rec)
}

// HandleEvents handles GET /api/v2/gootrjberg/chromium-pdf-a-2b/:id/events SSE streams.
func (s *Service) HandleEvents(c *echo.Context) error {
	corrID := correlationIDFromContext(c)

	authCtx, err := s.authorizeRequest(c, AuthActionRead)
	if err != nil {
		return writeAuthError(c, corrID, err)
	}

	jobID := strings.TrimSpace(c.Param("id"))
	if err := validateSafeIdentifier("id", jobID, maxJobIDLen); err != nil {
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrorCodeValidationFailed, err.Error(), false, corrID)
	}

	syncCtx, cancel := s.withSyncTimeout(c.Request().Context())
	defer cancel()

	rec, err := s.store.GetContext(syncCtx, authCtx.TenantID, jobID)
	if err != nil {
		return s.writeStoreError(c, corrID, err)
	}

	return s.streamJobEvents(c, rec)
}

// HandleArtifact handles GET /api/v2/gootrjberg/chromium-pdf-a-2b/:id/artifact requests
// returning raw PDF/A-2b bytes.
func (s *Service) HandleArtifact(c *echo.Context) error {
	corrID := correlationIDFromContext(c)

	authCtx, err := s.authorizeRequest(c, AuthActionRead)
	if err != nil {
		return writeAuthError(c, corrID, err)
	}

	jobID := strings.TrimSpace(c.Param("id"))
	if err := validateSafeIdentifier("id", jobID, maxJobIDLen); err != nil {
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrorCodeValidationFailed, err.Error(), false, corrID)
	}

	syncCtx, cancel := s.withSyncTimeout(c.Request().Context())
	defer cancel()

	rec, err := s.store.GetContext(syncCtx, authCtx.TenantID, jobID)
	if err != nil {
		return s.writeStoreError(c, corrID, err)
	}

	if rec.PDFBase64 == "" {
		if !isTerminalStatus(rec.Status) {
			return writeErrorEnvelope(c, http.StatusConflict, ErrorCodeNotFound, "render artifact is not ready yet", true, corrID)
		}
		return writeErrorEnvelope(c, http.StatusNotFound, ErrorCodeNotFound, "render artifact is not available for this job", false, corrID)
	}

	pdfBytes, err := base64.StdEncoding.DecodeString(rec.PDFBase64)
	if err != nil {
		s.logger.ErrorContext(c.Request().Context(), "decode stored artifact failed", slog.String("job_id", rec.ID), slog.String("correlation_id", corrID), slog.String("error", err.Error()))
		return writeErrorEnvelope(c, http.StatusInternalServerError, ErrorCodeProviderUnavailable, "internal server error", false, corrID)
	}

	c.Response().Header().Set(headerAuditChecksum, rec.AuditChecksum)
	c.Response().Header().Set(headerPDFProfile, PDFProfilePDFA2b)
	c.Response().Header().Set(headerDegradedFallback, strconv.FormatBool(rec.DegradedFallbackUsed))
	c.Response().Header().Set(headerContentSHA256, rec.PDFSHA256)
	c.Response().Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.pdf"`, rec.ID))
	return c.Blob(http.StatusOK, "application/pdf", pdfBytes)
}

// Serialize shutdown with admission. A replay never needs another worker slot.
func (s *Service) admit(rec *StateRecord, async bool) (*StateRecord, bool, error) {
	s.shutdownMu.Lock()
	defer s.shutdownMu.Unlock()
	acquired := false
	stored, replayed, err := s.store.reserve(rec, func() error {
		if s.closing {
			return errServiceShuttingDown
		}
		select {
		case s.sem <- struct{}{}:
			acquired = true
			return nil
		default:
			return errConcurrencyLimitReached
		}
	})
	if err != nil && acquired {
		<-s.sem
	}
	if err == nil && !replayed && async {
		s.asyncInFlight.Add(1)
		s.asyncWG.Add(1)
	}
	return stored, replayed, err
}

func (s *Service) launchAsyncJob(parent context.Context, rec *StateRecord, req *RenderRequest, plan *CompiledPlan, corrID string) {
	recCopy := cloneStateRecord(rec)
	reqCopy := cloneRenderRequest(req)
	jobCtx := trace.ContextWithSpanContext(s.ctx, trace.SpanContextFromContext(parent))

	s.publishStatusEvent(recCopy, progressForStatus(recCopy.Status), map[string]any{
		"plan_checksum": plan.PlanChecksum,
		"node_count":    len(plan.OrderedNodes),
		"depth":         plan.Depth,
	}, false)

	go func() {
		defer func() { <-s.sem }()
		defer s.asyncWG.Done()
		defer s.asyncInFlight.Add(-1)

		if _, err := s.executeJob(jobCtx, recCopy, reqCopy, corrID); err != nil {
			s.logger.WarnContext(
				s.ctx,
				"async chromium PDF/A-2b job finished with error",
				slog.String("job_id", recCopy.ID),
				slog.String("correlation_id", corrID),
				slog.String("error", err.Error()),
			)
		}
	}()
}

type remediationKey struct{}

var errJobCheckpoint = errors.New("job checkpoint could not be saved")

func (s *Service) executeJob(ctx context.Context, rec *StateRecord, req *RenderRequest, corrID string) (*StateRecord, error) {
	start := time.Now()
	defer func() {
		if s.durationHist != nil {
			s.durationHist.Record(
				ctx,
				time.Since(start).Seconds(),
				metric.WithAttributes(
					attribute.String("gotenberg.feature_id", FeatureID),
					attribute.String("gotenberg.status", string(rec.Status)),
				),
			)
		}
	}()

	if err := TransitionState(rec, StatusRendering, "invoking chromium PDF/A-2b adapter", time.Now().UTC()); err != nil {
		s.failRecord(ctx, rec, ErrorCodeProviderUnavailable, "internal state transition error", false, corrID)
		return rec, err
	}
	if err := s.store.Update(rec); err != nil {
		s.failRecord(ctx, rec, ErrorCodeProviderUnavailable, "state storage unavailable", true, corrID)
		return rec, fmt.Errorf("store rendering status: %w", err)
	}
	s.publishStatusEvent(rec, progressForStatus(rec.Status), nil, false)

	beforeRemediation := func() error {
		if rec.Status == StatusRemediating {
			return nil
		}
		if err := TransitionState(rec, StatusRemediating, "remediating PDF/A-2b artifact", time.Now().UTC()); err != nil {
			return fmt.Errorf("%w: %w", errJobCheckpoint, err)
		}
		if err := s.store.Update(rec); err != nil {
			return fmt.Errorf("%w: %w", errJobCheckpoint, err)
		}
		s.publishStatusEvent(rec, progressForStatus(rec.Status), nil, false)
		return nil
	}
	renderCtx := context.WithValue(ctx, remediationKey{}, beforeRemediation)
	pdfBytes, degraded, err := s.adapter.RenderForJob(renderCtx, rec.ID, req, corrID)
	if err == nil && (len(pdfBytes) == 0 || len(pdfBytes) > maxArtifactBytes) {
		err = fmt.Errorf("invalid rendered PDF size %d", len(pdfBytes))
	}
	if err == nil && !degraded {
		err = beforeRemediation()
	}
	if err != nil {
		code := ErrorCodeProviderUnavailable
		msg := "chromium PDF/A-2b backend unavailable"
		retryable := true
		var provErr *ProviderUnavailableError
		if errors.As(err, &provErr) {
			env := provErr.Envelope()
			code = env.Code
			msg = env.Message
			retryable = env.Retryable
		}
		s.failRecord(ctx, rec, code, msg, retryable, corrID)
		s.recordRequestMetric(ctx, StatusFailed, false)
		return rec, err
	}

	previous := cloneStateRecord(rec)
	pdfSum := sha256.Sum256(pdfBytes)
	rec.PDFBase64 = base64.StdEncoding.EncodeToString(pdfBytes)
	rec.PDFSHA256 = hex.EncodeToString(pdfSum[:])
	rec.PDFBytes = len(pdfBytes)
	rec.PDFProfile = PDFProfilePDFA2b
	rec.DegradedFallbackUsed = degraded

	targetStatus := StatusCompleted
	detail := "chromium PDF/A-2b rendering and remediation completed"
	if degraded {
		targetStatus = StatusDegradedFallback
		detail = "completed with deterministic PDF/A-2b fallback"
	}

	if err := TransitionState(rec, targetStatus, detail, time.Now().UTC()); err != nil {
		s.failRecord(ctx, rec, ErrorCodeProviderUnavailable, "internal state transition error", false, corrID)
		return rec, err
	}
	if err := s.store.Update(rec); err != nil {
		s.failRecord(ctx, previous, ErrorCodeProviderUnavailable, "state storage unavailable", true, corrID)
		return previous, fmt.Errorf("store terminal status: %w", err)
	}

	s.recordRequestMetric(ctx, targetStatus, degraded)
	s.publishStatusEvent(rec, progressForStatus(targetStatus), map[string]any{
		"pdf_sha256":             rec.PDFSHA256,
		"pdf_bytes":              rec.PDFBytes,
		"pdf_profile":            rec.PDFProfile,
		"degraded_fallback_used": rec.DegradedFallbackUsed,
	}, true)

	return rec, nil
}

func (s *Service) failRecord(ctx context.Context, rec *StateRecord, code, msg string, retryable bool, corrID string) {
	rec.Error = &ErrorEnvelope{
		Code:                 code,
		Message:              msg,
		Retryable:            retryable,
		DegradedFallbackUsed: rec.DegradedFallbackUsed,
		CorrelationID:        corrID,
	}
	if err := TransitionState(rec, StatusFailed, msg, time.Now().UTC()); err != nil {
		s.logger.ErrorContext(ctx, "transition failed record status", slog.String("error", err.Error()))
	}
	if err := s.store.Update(rec); err != nil {
		s.logger.ErrorContext(ctx, "persist failed record status", slog.String("error", err.Error()))
	}
	s.publishStatusEvent(rec, progressForStatus(StatusFailed), map[string]any{
		"error_code": code,
		"message":    msg,
	}, true)
}

func (s *Service) recordRequestMetric(ctx context.Context, status JobStatus, degraded bool) {
	if s.requestsCounter != nil {
		s.requestsCounter.Add(
			ctx,
			1,
			metric.WithAttributes(
				attribute.String("gotenberg.feature_id", FeatureID),
				attribute.String("gotenberg.status", string(status)),
			),
		)
	}
	if degraded && s.fallbackCounter != nil {
		s.fallbackCounter.Add(
			ctx,
			1,
			metric.WithAttributes(attribute.String("gotenberg.feature_id", FeatureID)),
		)
	}
}

func (s *Service) publishStatusEvent(rec *StateRecord, progress int, data map[string]any, terminal bool) {
	evt := CloudEvent{
		SpecVersion:          "1.0",
		Type:                 EventTypeV1,
		Source:               fmt.Sprintf("/gootrjberg/%s/%s", OwnerID, FeatureID),
		ID:                   uuid.NewString(),
		Time:                 time.Now().UTC(),
		Subject:              rec.ID,
		TenantID:             rec.TenantID,
		CorrelationID:        rec.CorrelationID,
		Status:               rec.Status,
		Progress:             progress,
		AuditChecksum:        rec.AuditChecksum,
		DegradedFallbackUsed: rec.DegradedFallbackUsed,
		Data:                 data,
	}
	s.broker.Publish(rec.ID, evt, terminal)
}

func (s *Service) streamJobEvents(c *echo.Context, rec *StateRecord) error {
	select {
	case s.streams <- struct{}{}:
		defer func() { <-s.streams }()
	default:
		return s.writeLaunchError(c, rec.CorrelationID, errConcurrencyLimitReached)
	}
	rc := http.NewResponseController(c.Response())
	if err := rc.SetWriteDeadline(time.Time{}); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		s.logger.WarnContext(c.Request().Context(), "clear SSE write deadline failed", slog.String("error", err.Error()))
	}

	headers := c.Response().Header()
	headers.Set("Content-Type", "text/event-stream")
	headers.Set("Cache-Control", "no-cache")
	headers.Set("Connection", "keep-alive")
	headers.Set("X-Accel-Buffering", "no")
	c.Response().WriteHeader(http.StatusOK)

	lastEventID := strings.TrimSpace(c.Request().Header.Get(headerLastEventID))

	replay, ch, done, unsubscribe := s.broker.Subscribe(rec.ID)
	defer unsubscribe()

	if len(replay) == 0 && !done && isTerminalStatus(rec.Status) {
		evtTime := rec.UpdatedAt
		if evtTime.IsZero() {
			evtTime = time.Now().UTC()
		}
		data := map[string]any{}
		if rec.Status == StatusFailed {
			if rec.Error != nil {
				data["error_code"] = rec.Error.Code
				data["message"] = rec.Error.Message
			}
		} else {
			data["pdf_sha256"] = rec.PDFSHA256
			data["pdf_bytes"] = rec.PDFBytes
			data["pdf_profile"] = rec.PDFProfile
			data["degraded_fallback_used"] = rec.DegradedFallbackUsed
		}
		synthetic := CloudEvent{
			SpecVersion:          "1.0",
			Type:                 EventTypeV1,
			Source:               fmt.Sprintf("/gootrjberg/%s/%s", OwnerID, FeatureID),
			ID:                   rec.ID + "-terminal",
			Time:                 evtTime,
			Subject:              rec.ID,
			TenantID:             rec.TenantID,
			CorrelationID:        rec.CorrelationID,
			Status:               rec.Status,
			Progress:             100,
			AuditChecksum:        rec.AuditChecksum,
			DegradedFallbackUsed: rec.DegradedFallbackUsed,
			Data:                 data,
		}
		if lastEventID != synthetic.ID {
			if err := writeSSEEvent(c.Response(), rc, synthetic); err != nil {
				return err
			}
		}
		return nil
	}

	replay = filterReplayAfterEventID(replay, lastEventID)

	for _, evt := range replay {
		if err := writeSSEEvent(c.Response(), rc, evt); err != nil {
			return err
		}
	}

	if done {
		return nil
	}

	reqCtx := c.Request().Context()
	for {
		select {
		case <-reqCtx.Done():
			return nil
		case <-s.ctx.Done():
			return nil
		case evt, ok := <-ch:
			if !ok {
				return nil
			}
			if err := writeSSEEvent(c.Response(), rc, evt); err != nil {
				return err
			}
			if isTerminalStatus(evt.Status) {
				return nil
			}
		}
	}
}

func filterReplayAfterEventID(replay []CloudEvent, lastEventID string) []CloudEvent {
	if lastEventID == "" {
		return replay
	}
	for i, evt := range replay {
		if evt.ID == lastEventID {
			return replay[i+1:]
		}
	}
	return replay
}

func writeSSEEvent(w http.ResponseWriter, rc *http.ResponseController, evt CloudEvent) error {
	if err := rc.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		return fmt.Errorf("SSE deadline: %w", err)
	}
	data, err := json.Marshal(evt)
	if err != nil {
		return fmt.Errorf("marshal SSE cloud event: %w", err)
	}
	if _, err := fmt.Fprintf(w, "event: %s\nid: %s\ndata: %s\n\n", evt.Type, evt.ID, data); err != nil {
		return fmt.Errorf("write SSE cloud event: %w", err)
	}
	if err := rc.Flush(); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		return fmt.Errorf("flush SSE stream: %w", err)
	}
	return nil
}

func readBoundedBody(w http.ResponseWriter, body io.ReadCloser, limit int64) ([]byte, error) {
	if body == nil {
		return nil, fmt.Errorf("%w: request body must not be empty", ErrInvalidSchema)
	}
	limited := http.MaxBytesReader(w, body, limit)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("read request body: %w", err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, fmt.Errorf("%w: request body must not be empty", ErrInvalidSchema)
	}
	return raw, nil
}

func wantsSSE(r *http.Request) bool {
	for part := range strings.SplitSeq(r.Header.Get("Accept"), ",") {
		media, params, err := mime.ParseMediaType(strings.TrimSpace(part))
		if err != nil || media != "text/event-stream" {
			continue
		}
		if q, ok := params["q"]; ok {
			v, e := strconv.ParseFloat(q, 64)
			if e != nil || !(v > 0 && v <= 1) {
				continue
			}
		}
		return true
	}
	return false
}

func isTerminalStatus(status JobStatus) bool {
	return status == StatusCompleted || status == StatusDegradedFallback || status == StatusFailed
}

func progressForStatus(status JobStatus) int {
	switch status {
	case StatusPending:
		return 0
	case StatusValidated:
		return 15
	case StatusRendering:
		return 45
	case StatusRemediating:
		return 80
	case StatusCompleted, StatusDegradedFallback, StatusFailed:
		return 100
	default:
		return 0
	}
}

func sanitizeCorrelationID(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	count := 0
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			continue
		}
		if count >= maxCorrelationIDLen {
			break
		}
		b.WriteRune(r)
		count++
	}
	return strings.TrimSpace(b.String())
}

func correlationIDFromContext(c *echo.Context) string {
	if val, ok := c.Get("correlationId").(string); ok {
		if clean := sanitizeCorrelationID(val); clean != "" {
			return clean
		}
	}
	if traceHeader := sanitizeCorrelationID(c.Request().Header.Get(headerGotenbergTrace)); traceHeader != "" {
		return traceHeader
	}
	return uuid.NewString()
}

func setRecordHeaders(c *echo.Context, rec *StateRecord, replayed bool) {
	c.Response().Header().Set(headerIdempotencyReplayed, strconv.FormatBool(replayed))
	c.Response().Header().Set(headerAuditChecksum, rec.AuditChecksum)
	c.Response().Header().Set(headerDegradedFallback, strconv.FormatBool(rec.DegradedFallbackUsed))
}

func writeAuthError(c *echo.Context, corrID string, err error) error {
	if errors.Is(err, ErrForbidden) {
		return writeErrorEnvelope(c, http.StatusForbidden, ErrorCodeForbidden, "access denied", false, corrID)
	}
	return writeErrorEnvelope(c, http.StatusUnauthorized, ErrorCodeUnauthorized, "valid tenant credentials required", false, corrID)
}

func (s *Service) writeStoreError(c *echo.Context, corrID string, err error) error {
	if errors.Is(err, ErrForbidden) {
		return writeErrorEnvelope(c, http.StatusForbidden, ErrorCodeForbidden, "access denied for requested resource", false, corrID)
	}
	if errors.Is(err, ErrNotFound) {
		return writeErrorEnvelope(c, http.StatusNotFound, ErrorCodeNotFound, err.Error(), false, corrID)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return writeErrorEnvelope(c, http.StatusGatewayTimeout, ErrorCodeProviderUnavailable, "control-plane request timed out", true, corrID)
	}
	s.logger.ErrorContext(c.Request().Context(), "state store operation failed", slog.String("correlation_id", corrID), slog.String("error", err.Error()))
	return writeErrorEnvelope(c, http.StatusInternalServerError, ErrorCodeProviderUnavailable, "internal server error", true, corrID)
}

func writeErrorEnvelope(c *echo.Context, status int, code, message string, retryable bool, corrID string) error {
	return c.JSON(status, ErrorEnvelope{
		Code:                 code,
		Message:              message,
		Retryable:            retryable,
		DegradedFallbackUsed: false,
		CorrelationID:        corrID,
	})
}

// decodeRequest enforces the wire contract before applying SDK defaults.
func decodeRequest(raw []byte, req *RenderRequest) error {
	if !utf8.Valid(raw) {
		return errors.New("invalid UTF-8")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	keys, err := checkJSON(d, 0, "")
	if err != nil {
		return err
	}
	if _, err = d.Token(); !errors.Is(err, io.EOF) {
		return errors.New("expected a single JSON object")
	}
	d = json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(req); err != nil {
		return fmt.Errorf("decode request: %w", err)
	}
	if req.SchemaVersion != SchemaVersionV2 || req.PDFProfile != PDFProfilePDFA2b {
		return errors.New("expected schema_version 2026-01-v2 and pdf_profile PDF/A-2b")
	}
	if (req.SourceType != "html" && req.SourceType != "url") || !keys[req.SourceType] || keys["html"] == keys["url"] {
		return errors.New("provide exactly the selected html or url source")
	}
	return nil
}

// Reject duplicate names, nulls and case-insensitive aliases before Go's
// JSON decoder can collapse them. Depth and width are bounded independently.
func checkJSON(d *json.Decoder, depth int, field string) (map[string]bool, error) {
	if depth > 8 {
		return nil, errors.New("request nesting limit exceeded")
	}
	t, err := d.Token()
	if err != nil {
		return nil, fmt.Errorf("read JSON value: %w", err)
	}
	if t == nil {
		return nil, errors.New("null values are not allowed")
	}
	if t != json.Delim('{') && t != json.Delim('[') {
		return nil, nil
	}
	keys := make(map[string]bool)
	for n := 0; d.More(); n++ {
		if n >= 1024 {
			return nil, errors.New("too many entries")
		}
		key := ""
		if t == json.Delim('{') {
			token, err := d.Token()
			if err != nil {
				return nil, fmt.Errorf("read JSON field: %w", err)
			}
			key, _ = token.(string)
			if keys[key] || (field != "metadata" && strings.ToLower(key) != key) {
				return nil, errors.New("duplicate or noncanonical field name")
			}
			keys[key] = true
		}
		if _, err := checkJSON(d, depth+1, key); err != nil {
			return nil, err
		}
	}
	if _, err := d.Token(); err != nil {
		return nil, fmt.Errorf("close JSON value: %w", err)
	}
	return keys, nil
}

func validateExecutablePlan(plan *CompiledPlan) error {
	stages := canonicalPipelineNodes()
	for _, node := range plan.OrderedNodes {
		for len(stages) > 0 && stages[0].Op != node.Op {
			stages = stages[1:]
		}
		if len(stages) == 0 {
			return fmt.Errorf("%w: unsupported or out-of-order stage %q", ErrInvalidSchema, node.Op)
		}
		stages = stages[1:]
		if len(node.Params) > 0 && (node.Op != "remediate_pdfa2b" || len(node.Params) != 1 || node.Params["profile"] != PDFProfilePDFA2b) {
			return fmt.Errorf("%w: unsupported parameters for %q", ErrInvalidSchema, node.Op)
		}
	}
	return nil
}
