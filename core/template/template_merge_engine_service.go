package template

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/modules/api"
)

// AuthMode controls how incoming REST and gRPC callers are authenticated.
type AuthMode string

// AuthMode values supported by [AuthPolicy].
const (
	// AuthModeLocalRBAC enforces fail-closed constant-time local bearer token RBAC.
	AuthModeLocalRBAC AuthMode = "local-rbac"
	// AuthModeOIDC delegates bearer token verification to an [OIDCVerifier] hook.
	AuthModeOIDC AuthMode = "oidc"
	// AuthModePermissiveDev allows local development requests with a valid tenant ID.
	AuthModePermissiveDev AuthMode = "permissive-dev"
)

// RBAC roles enforced across REST and gRPC endpoints.
const (
	// RoleRenderRead permits reading merge status, events, artifacts, keys, policies, and verification checks.
	RoleRenderRead = "render:read"
	// RoleRenderWrite permits creating merge jobs.
	RoleRenderWrite = "render:write"
	// RoleAdmin grants full administrative access within the principal's tenant.
	RoleAdmin = "admin"
)

// Persistence bounds and gRPC method identifiers.
const (
	// MaxStateRecords is the maximum number of state records retained in [StateStore].
	MaxStateRecords = 10000
	// MaxStateFileBytes is the maximum persisted state file size read from or written to disk (64 MiB).
	MaxStateFileBytes = 64 << 20
	// MaxTotalArtifactBytes is the maximum aggregate in-memory PDF artifact budget retained by [StateStore] (32 MiB).
	MaxTotalArtifactBytes = 32 << 20
	// maxTrackedStreams bounds the number of per-job streams tracked by [EventBroker].
	maxTrackedStreams = 1024
	// HeaderArtifactSHA256 is the HTTP response header carrying the verified artifact SHA-256 digest.
	HeaderArtifactSHA256 = "X-Artifact-SHA256"
	// GRPCMethodCheckPolicyAndSignature is the full gRPC method path for verification checks.
	GRPCMethodCheckPolicyAndSignature = "/" + GRPCServiceName + "/CheckPolicyAndSignature"
	// GRPCMethodCheckHealth is the full gRPC method path for health checks.
	GRPCMethodCheckHealth = "/" + GRPCServiceName + "/CheckHealth"
)

// Principal describes an authenticated caller and its tenant-scoped RBAC roles.
type Principal struct {
	Subject  string
	TenantID string
	Roles    []string
}

// HasRole reports whether p holds role or [RoleAdmin].
func (p *Principal) HasRole(role string) bool {
	if p == nil {
		return false
	}
	for _, r := range p.Roles {
		if r == role || r == RoleAdmin {
			return true
		}
	}
	return false
}

// OIDCVerifier validates a bearer token in [AuthModeOIDC] and returns the resolved [Principal].
type OIDCVerifier func(ctx context.Context, bearerToken string) (*Principal, error)

// RBACTokenConfig defines a single local RBAC bearer token binding.
type RBACTokenConfig struct {
	Token    string
	TenantID string
	Roles    []string
}

type hashedRBACToken struct {
	digest   [sha256.Size]byte
	tenantID string
	roles    []string
	subject  string
}

// AuthPolicy enforces [SES-1] fail-closed RBAC and OIDC authentication with
// constant-time token comparison and tenant header binding.
type AuthPolicy struct {
	mode         AuthMode
	tokens       []hashedRBACToken
	oidcVerifier OIDCVerifier
}

// NewAuthPolicy creates an [AuthPolicy] for mode, pre-hashing all configured local RBAC tokens.
func NewAuthPolicy(mode AuthMode, tokens []RBACTokenConfig, oidcVerifier OIDCVerifier) (*AuthPolicy, error) {
	if mode == "" {
		mode = AuthModeLocalRBAC
	}
	switch mode {
	case AuthModeLocalRBAC, AuthModeOIDC, AuthModePermissiveDev:
	default:
		return nil, fmt.Errorf("unsupported auth mode %q: %w", mode, ErrValidation)
	}

	hashed := make([]hashedRBACToken, 0, len(tokens))
	for i, tc := range tokens {
		if strings.TrimSpace(tc.Token) == "" {
			return nil, fmt.Errorf("rbac token[%d] is empty: %w", i, ErrValidation)
		}
		if err := ValidateTenantID(tc.TenantID); err != nil {
			return nil, fmt.Errorf("rbac token[%d] tenant_id: %w", i, err)
		}
		roles := make([]string, 0, len(tc.Roles))
		for _, role := range tc.Roles {
			trimmed := strings.TrimSpace(role)
			if trimmed != "" {
				roles = append(roles, trimmed)
			}
		}
		if len(roles) == 0 {
			return nil, fmt.Errorf("rbac token[%d] must specify at least one role: %w", i, ErrValidation)
		}
		digest := sha256.Sum256([]byte(tc.Token))
		for _, other := range hashed {
			if other.digest == digest {
				return nil, fmt.Errorf("duplicate bearer token at entry %d: %w", i, ErrValidation)
			}
		}
		hashed = append(hashed, hashedRBACToken{
			digest:   digest,
			tenantID: tc.TenantID,
			roles:    roles,
			subject:  fmt.Sprintf("rbac:%s:%d", tc.TenantID, i),
		})
	}

	return &AuthPolicy{
		mode:         mode,
		tokens:       hashed,
		oidcVerifier: oidcVerifier,
	}, nil
}

// ParseRBACTokenSpecs parses CLI token strings in the format "token:tenantID:role1|role2".
func ParseRBACTokenSpecs(specs []string) ([]RBACTokenConfig, error) {
	out := make([]RBACTokenConfig, 0, len(specs))
	for i, raw := range specs {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		parts := strings.SplitN(trimmed, ":", 3)
		if len(parts) != 3 {
			return nil, fmt.Errorf("rbac token spec[%d] must use format token:tenantID:role1|role2: %w", i, ErrValidation)
		}
		roles := strings.Split(parts[2], "|")
		out = append(out, RBACTokenConfig{
			Token:    parts[0],
			TenantID: parts[1],
			Roles:    roles,
		})
	}
	return out, nil
}

// ParseTrustedKeySpecs parses CLI trusted key strings in the format "tenantID:keyID:base64PubKey".
func ParseTrustedKeySpecs(specs []string) ([]TrustedKey, error) {
	out := make([]TrustedKey, 0, len(specs))
	for i, raw := range specs {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		parts := strings.SplitN(trimmed, ":", 3)
		if len(parts) != 3 {
			return nil, fmt.Errorf("trusted key spec[%d] must use format tenantID:keyID:base64PubKey: %w", i, ErrValidation)
		}
		out = append(out, TrustedKey{
			TenantID:        parts[0],
			KeyID:           parts[1],
			PublicKeyBase64: parts[2],
			Status:          KeyStatusActive,
		})
	}
	return out, nil
}

// Authenticate validates credentials and enforces tenant binding and requiredRole.
func (p *AuthPolicy) Authenticate(ctx context.Context, authHeader, tenantHeader, requiredRole string) (*Principal, error) {
	if p == nil {
		return nil, fmt.Errorf("auth policy is nil: %w", ErrUnauthorized)
	}
	tenantHeader = strings.TrimSpace(tenantHeader)

	switch p.mode {
	case AuthModePermissiveDev:
		tenantID := tenantHeader
		if tenantID == "" {
			tenantID = "default"
		}
		if err := ValidateTenantID(tenantID); err != nil {
			return nil, fmt.Errorf("permissive-dev tenant_id invalid: %w", ErrForbidden)
		}
		return &Principal{
			Subject:  "dev:" + tenantID,
			TenantID: tenantID,
			Roles:    []string{RoleRenderRead, RoleRenderWrite, RoleAdmin},
		}, nil

	case AuthModeOIDC:
		token, err := extractBearerToken(authHeader)
		if err != nil {
			return nil, err
		}
		if p.oidcVerifier == nil {
			return nil, fmt.Errorf("OIDC verifier is not configured: %w", ErrUnauthorized)
		}
		principal, err := p.oidcVerifier(ctx, token)
		if err != nil || principal == nil {
			return nil, fmt.Errorf("OIDC token verification failed: %w", ErrUnauthorized)
		}
		if err := ValidateTenantID(principal.TenantID); err != nil {
			return nil, fmt.Errorf("invalid principal tenant_id: %w", ErrForbidden)
		}
		return authorizePrincipal(principal, tenantHeader, requiredRole)

	case AuthModeLocalRBAC:
		token, err := extractBearerToken(authHeader)
		if err != nil {
			return nil, err
		}
		if len(p.tokens) == 0 {
			return nil, fmt.Errorf("no RBAC tokens configured: %w", ErrUnauthorized)
		}
		presented := sha256.Sum256([]byte(token))
		matchedIdx := -1
		matchedFlag := 0
		for i := range p.tokens {
			eq := subtle.ConstantTimeCompare(presented[:], p.tokens[i].digest[:])
			matchedIdx = subtle.ConstantTimeSelect(eq, i, matchedIdx)
			matchedFlag |= eq
		}
		if matchedFlag != 1 || matchedIdx < 0 {
			return nil, fmt.Errorf("invalid bearer token: %w", ErrUnauthorized)
		}
		entry := p.tokens[matchedIdx]
		principal := &Principal{
			Subject:  entry.subject,
			TenantID: entry.tenantID,
			Roles:    slices.Clone(entry.roles),
		}
		return authorizePrincipal(principal, tenantHeader, requiredRole)

	default:
		return nil, fmt.Errorf("unsupported auth mode %q: %w", p.mode, ErrUnauthorized)
	}
}

func authorizePrincipal(principal *Principal, tenantHeader, requiredRole string) (*Principal, error) {
	if tenantHeader != "" && tenantHeader != principal.TenantID {
		return nil, fmt.Errorf("X-Tenant-ID %q does not match authenticated tenant %q: %w", tenantHeader, principal.TenantID, ErrForbidden)
	}
	if requiredRole != "" && !principal.HasRole(requiredRole) {
		return nil, fmt.Errorf("principal lacks required role %q: %w", requiredRole, ErrForbidden)
	}
	return principal, nil
}

func extractBearerToken(authHeader string) (string, error) {
	trimmed := strings.TrimSpace(authHeader)
	if trimmed == "" {
		return "", fmt.Errorf("missing Authorization header: %w", ErrUnauthorized)
	}
	parts := strings.SplitN(trimmed, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || strings.TrimSpace(parts[1]) == "" {
		return "", fmt.Errorf("malformed Bearer Authorization header: %w", ErrUnauthorized)
	}
	return strings.TrimSpace(parts[1]), nil
}

func hasUnsafeFilePath(p string) bool {
	if strings.ContainsRune(p, '\x00') {
		return true
	}
	cleaned := filepath.ToSlash(p)
	for _, segment := range strings.Split(cleaned, "/") {
		if segment == ".." {
			return true
		}
	}
	lower := strings.ToLower(p)
	return strings.Contains(lower, "%2e%2e")
}

type persistedStateSnapshot struct {
	Entity    string            `json:"entity"`
	UpdatedAt time.Time         `json:"updated_at"`
	Records   []*StateRecord    `json:"records"`
	Artifacts map[string][]byte `json:"artifacts,omitempty"`
}

// StateStore provides bounded, tamper-verified, atomic fsync persistence for
// [StateRecord] entities and merged PDF artifacts.
type StateStore struct {
	mu                 sync.RWMutex
	stateFile          string
	maxRecords         int
	maxArtifactBytes   int64
	totalArtifactBytes int64
	records            map[string]*StateRecord
	order              []string
	artifacts          map[string][]byte
	idempotency        map[string]string
}

// NewStateStore creates a [StateStore], optionally loading and verifying persisted
// state from stateFile.
func NewStateStore(stateFile string, maxRecords int) (*StateStore, error) {
	if stateFile != "" && hasUnsafeFilePath(stateFile) {
		return nil, fmt.Errorf("state_file %q contains path traversal: %w", stateFile, ErrPathTraversal)
	}
	if maxRecords <= 0 || maxRecords > MaxStateRecords {
		maxRecords = MaxStateRecords
	}
	store := &StateStore{
		stateFile:        stateFile,
		maxRecords:       maxRecords,
		maxArtifactBytes: MaxTotalArtifactBytes,
		records:          make(map[string]*StateRecord),
		artifacts:        make(map[string][]byte),
		idempotency:      make(map[string]string),
	}
	if stateFile != "" {
		if err := store.loadFromDisk(); err != nil {
			return nil, err
		}
	}
	return store, nil
}

func (s *StateStore) loadFromDisk() error {
	// #nosec G304 -- stateFile is validated against path traversal in NewStateStore.
	f, err := os.Open(s.stateFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("open state file: %w", err)
	}
	defer func() {
		_ = f.Close()
	}()

	raw, err := io.ReadAll(io.LimitReader(f, MaxStateFileBytes+1))
	if err != nil {
		return fmt.Errorf("read state file: %w", err)
	}
	if len(raw) > MaxStateFileBytes {
		return fmt.Errorf("state file exceeds %d byte limit: %w", MaxStateFileBytes, ErrValidation)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}

	var snap persistedStateSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return fmt.Errorf("unmarshal persisted state: %w", err)
	}

	if len(snap.Records) > s.maxRecords {
		return fmt.Errorf("persisted state record count %d exceeds limit %d: %w", len(snap.Records), s.maxRecords, ErrValidation)
	}

	recoveredAny := false
	now := time.Now().UTC()
	for _, rec := range snap.Records {
		if rec == nil {
			continue
		}
		if err := VerifyAuditChain(rec); err != nil {
			return fmt.Errorf("verify audit chain for record %q: %w", rec.ID, err)
		}
		if !IsTerminalStatus(rec.Status) {
			// A restart can observe a clock behind the last persisted event.
			recoveredAt := now
			if count := len(rec.Checkpoints); count > 0 && rec.Checkpoints[count-1].Timestamp.After(recoveredAt) {
				recoveredAt = rec.Checkpoints[count-1].Timestamp
			}
			if err := TransitionState(rec, JobStatusFailed, "recovered orphaned non-terminal job after restart", recoveredAt); err != nil {
				return fmt.Errorf("recover orphaned record %q: %w", rec.ID, err)
			}
			rec.Error = &ErrorEnvelope{
				Code:      ErrCodeProviderUnavailable,
				Message:   "job interrupted by service restart",
				Retryable: true,
			}
			recoveredAny = true
		}
		if len(s.records) >= s.maxRecords {
			s.evictOldestTerminalLocked()
		}
		cloned := cloneStateRecord(rec)
		s.records[cloned.ID] = cloned
		s.order = append(s.order, cloned.ID)
		if cloned.IdempotencyKey != "" {
			s.idempotency[idempotencyIndexKey(cloned.TenantID, cloned.IdempotencyKey)] = cloned.ID
		}
	}

	for _, id := range s.order {
		data, ok := snap.Artifacts[id]
		if !ok || len(data) == 0 {
			continue
		}
		expected := s.records[id].ArtifactSHA256
		if expected == "" || expected != fmt.Sprintf("%x", sha256.Sum256(data)) {
			return fmt.Errorf("invalid persisted artifact for %q: %w", id, ErrAuditTampered)
		}
		if s.totalArtifactBytes+int64(len(data)) > s.maxArtifactBytes {
			continue
		}
		cp := make([]byte, len(data))
		copy(cp, data)
		s.artifacts[id] = cp
		s.totalArtifactBytes += int64(len(cp))
	}

	if recoveredAny {
		return s.persistLocked()
	}
	return nil
}

func (s *StateStore) persistLocked() error {
	if s.stateFile == "" {
		return nil
	}
	records := make([]*StateRecord, 0, len(s.order))
	for _, id := range s.order {
		if rec, ok := s.records[id]; ok {
			records = append(records, rec)
		}
	}
	snap := persistedStateSnapshot{
		Entity:    EntityName,
		UpdatedAt: time.Now().UTC(),
		Records:   records,
		Artifacts: s.artifacts,
	}
	data, err := json.Marshal(snap)
	if err != nil {
		return fmt.Errorf("marshal state snapshot: %w", err)
	}
	if len(data) > MaxStateFileBytes {
		return fmt.Errorf("persisted state snapshot size %d exceeds %d byte limit: %w", len(data), MaxStateFileBytes, ErrValidation)
	}

	dir := filepath.Dir(s.stateFile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".gootrjberg-f05-*")
	if err != nil {
		return fmt.Errorf("create temp state file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp state file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp state file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("fsync temp state file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp state file: %w", err)
	}

	if err := os.Rename(tmpPath, s.stateFile); err != nil {
		return fmt.Errorf("atomic rename state file: %w", err)
	}
	cleanupTmp = false

	// Best-effort parent directory fsync for crash durability.
	// #nosec G304 -- dir is derived from validated stateFile.
	if dirFile, err := os.Open(dir); err == nil {
		_ = dirFile.Sync()
		_ = dirFile.Close()
	}
	return nil
}

// Create stores a new [StateRecord] and indexes its tenant-scoped idempotency key.
func (s *StateStore) Create(rec *StateRecord) error {
	if rec == nil {
		return fmt.Errorf("state record is nil: %w", ErrValidation)
	}
	if err := VerifyAuditChain(rec); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	return s.insertLocked(rec)
}

// Each disk write serializes the whole bounded snapshot. Preserve the old
// indexes, order and artifact accounting until its atomic rename succeeds.
// Values are immutable snapshots and are replaced, never edited in place.
func (s *StateStore) insertLocked(rec *StateRecord) error {
	if _, ok := s.records[rec.ID]; ok {
		return fmt.Errorf("duplicate record ID: %w", ErrIdempotencyConflict)
	}
	var rollback func()
	if s.stateFile != "" {
		records, keys, order, artifacts, total := maps.Clone(s.records), maps.Clone(s.idempotency), slices.Clone(s.order), maps.Clone(s.artifacts), s.totalArtifactBytes
		rollback = func() {
			s.records, s.idempotency, s.order, s.artifacts, s.totalArtifactBytes = records, keys, order, artifacts, total
		}
	}
	if len(s.records) >= s.maxRecords {
		s.evictOldestTerminalLocked()
		if len(s.records) >= s.maxRecords {
			return fmt.Errorf("no terminal job to evict: %w", ErrBackpressure)
		}
	}
	s.records[rec.ID] = cloneStateRecord(rec)
	s.order = append(s.order, rec.ID)
	if rec.IdempotencyKey != "" {
		s.idempotency[idempotencyIndexKey(rec.TenantID, rec.IdempotencyKey)] = rec.ID
	}
	if err := s.persistLocked(); err != nil {
		if rollback != nil {
			rollback()
		}
		return err
	}
	return nil
}

// ReserveIdempotent atomically checks the tenant-scoped idempotency index, validates
// payload digest equality on replay, or inserts and persists rec if no prior entry exists.
func (s *StateStore) ReserveIdempotent(rec *StateRecord) (*StateRecord, bool, error) {
	return s.reserve(rec, nil)
}

// Admit only new work under the idempotency lock. Replays need no worker,
// and rejected jobs must leave no reservation behind.
func (s *StateStore) reserve(rec *StateRecord, admit func() error) (*StateRecord, bool, error) {
	if rec == nil {
		return nil, false, fmt.Errorf("state record is nil: %w", ErrValidation)
	}
	if err := VerifyAuditChain(rec); err != nil {
		return nil, false, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if rec.IdempotencyKey != "" {
		idxKey := idempotencyIndexKey(rec.TenantID, rec.IdempotencyKey)
		if existingID, ok := s.idempotency[idxKey]; ok {
			if existing, exists := s.records[existingID]; exists {
				if existing.PayloadSHA256 != rec.PayloadSHA256 {
					return nil, false, fmt.Errorf("idempotency key %q reused with different payload: %w", rec.IdempotencyKey, ErrIdempotencyConflict)
				}
				return cloneStateRecord(existing), true, nil
			}
		}
	}

	if admit != nil {
		if err := admit(); err != nil {
			return nil, false, err
		}
	}
	if err := s.insertLocked(rec); err != nil {
		return nil, false, err
	}
	return cloneStateRecord(rec), false, nil
}

// Update replaces an existing [StateRecord] after verifying its audit chain.
func (s *StateStore) Update(rec *StateRecord) error {
	if rec == nil {
		return fmt.Errorf("state record is nil: %w", ErrValidation)
	}
	if err := VerifyAuditChain(rec); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.records[rec.ID]; !exists {
		return fmt.Errorf("state record %q: %w", rec.ID, ErrNotFound)
	}
	old := s.records[rec.ID]
	if !continuesRecord(old, rec) {
		return ErrAuditTampered
	}
	s.records[rec.ID] = cloneStateRecord(rec)
	if err := s.persistLocked(); err != nil {
		s.records[rec.ID] = old
		return err
	}
	return nil
}

// Get retrieves a cloned [StateRecord] by ID.
func (s *StateStore) Get(id string) (*StateRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.records[id]
	if !ok {
		return nil, fmt.Errorf("state record %q: %w", id, ErrNotFound)
	}
	return cloneStateRecord(rec), nil
}

// LookupIdempotency returns the existing [StateRecord] for tenantID and idempotencyKey, if any.
func (s *StateStore) LookupIdempotency(tenantID, idempotencyKey string) (*StateRecord, bool) {
	if idempotencyKey == "" {
		return nil, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	id, ok := s.idempotency[idempotencyIndexKey(tenantID, idempotencyKey)]
	if !ok {
		return nil, false
	}
	rec, ok := s.records[id]
	if !ok {
		return nil, false
	}
	return cloneStateRecord(rec), true
}

func continuesRecord(old, next *StateRecord) bool {
	return old.StepCount < len(next.Checkpoints) && next.Checkpoints[old.StepCount].PrevChecksum == old.AuditChecksum &&
		old.TenantID == next.TenantID && old.IdempotencyKey == next.IdempotencyKey && old.PayloadSHA256 == next.PayloadSHA256 &&
		old.ManifestSHA256 == next.ManifestSHA256 && old.CreatedAt.Equal(next.CreatedAt) && !IsTerminalStatus(old.Status)
}

// SaveArtifact stores the merged PDF bytes for record id within the bounded
// artifact byte budget and persists state.
func (s *StateStore) SaveArtifact(id string, pdfBytes []byte) error {
	return s.saveResult(id, pdfBytes, nil)
}

// Publish a completed record and its PDF in a single durable transaction.
func (s *StateStore) saveResult(id string, pdfBytes []byte, completed *StateRecord) (err error) {
	if completed != nil {
		if err := VerifyAuditChain(completed); err != nil {
			return err
		}
		if completed.ID != id || !IsTerminalStatus(completed.Status) || completed.ArtifactSHA256 != fmt.Sprintf("%x", sha256.Sum256(pdfBytes)) {
			return ErrAuditTampered
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.records[id]; !ok {
		return fmt.Errorf("state record %q: %w", id, ErrNotFound)
	}
	current := s.records[id]
	if completed != nil && (!continuesRecord(current, completed) || (completed.Status != JobStatusCompleted && completed.Status != JobStatusDegradedCompleted)) {
		return ErrAuditTampered
	}
	if completed == nil && current.ArtifactSHA256 != "" && current.ArtifactSHA256 != fmt.Sprintf("%x", sha256.Sum256(pdfBytes)) {
		return ErrAuditTampered
	}
	incomingSize := int64(len(pdfBytes))
	if incomingSize > s.maxArtifactBytes {
		return fmt.Errorf("artifact size %d exceeds artifact budget %d: %w", incomingSize, s.maxArtifactBytes, ErrValidation)
	}
	before, total, prev := maps.Clone(s.artifacts), s.totalArtifactBytes, s.records[id]
	defer func() {
		if err != nil {
			s.artifacts, s.totalArtifactBytes, s.records[id] = before, total, prev
		}
	}()
	if completed != nil {
		s.records[id] = cloneStateRecord(completed)
	}
	if existing, ok := s.artifacts[id]; ok {
		s.totalArtifactBytes -= int64(len(existing))
		delete(s.artifacts, id)
	}
	for s.totalArtifactBytes+incomingSize > s.maxArtifactBytes {
		if !s.evictOldestTerminalArtifactLocked(id) {
			return fmt.Errorf("artifact memory budget %d exceeded: %w", s.maxArtifactBytes, ErrBackpressure)
		}
	}
	cp := make([]byte, len(pdfBytes))
	copy(cp, pdfBytes)
	s.artifacts[id] = cp
	s.totalArtifactBytes += incomingSize
	return s.persistLocked()
}

// LoadArtifact retrieves the merged PDF bytes for record id and verifies their SHA-256
// digest against the record's ArtifactSHA256.
func (s *StateStore) LoadArtifact(id string) ([]byte, string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.records[id]
	if !ok {
		return nil, "", fmt.Errorf("state record %q: %w", id, ErrNotFound)
	}
	data, ok := s.artifacts[id]
	if !ok || len(data) == 0 {
		return nil, "", fmt.Errorf("artifact for record %q: %w", id, ErrNotFound)
	}
	sum := sha256.Sum256(data)
	actualHex := hex.EncodeToString(sum[:])
	if rec.ArtifactSHA256 == "" || !hmac.Equal([]byte(actualHex), []byte(rec.ArtifactSHA256)) {
		return nil, "", fmt.Errorf("artifact digest mismatch for record %q: %w", id, ErrAuditTampered)
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	return cp, actualHex, nil
}

// MutateArtifactForTesting overwrites stored artifact bytes without updating the record
// checksum so tamper-detection paths can be exercised in tests.
func (s *StateStore) MutateArtifactForTesting(id string, corrupted []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if prev, ok := s.artifacts[id]; ok {
		s.totalArtifactBytes -= int64(len(prev))
	}
	cp := make([]byte, len(corrupted))
	copy(cp, corrupted)
	s.artifacts[id] = cp
	s.totalArtifactBytes += int64(len(cp))
}

func (s *StateStore) evictOldestTerminalArtifactLocked(excludeID string) bool {
	for _, id := range s.order {
		if id == excludeID {
			continue
		}
		art, hasArt := s.artifacts[id]
		if !hasArt {
			continue
		}
		rec := s.records[id]
		if rec == nil || IsTerminalStatus(rec.Status) {
			delete(s.artifacts, id)
			s.totalArtifactBytes -= int64(len(art))
			if s.totalArtifactBytes < 0 {
				s.totalArtifactBytes = 0
			}
			return true
		}
	}
	return false
}

func (s *StateStore) evictOldestTerminalLocked() {
	for i, id := range s.order {
		rec := s.records[id]
		if rec != nil && IsTerminalStatus(rec.Status) {
			if rec.IdempotencyKey != "" {
				delete(s.idempotency, idempotencyIndexKey(rec.TenantID, rec.IdempotencyKey))
			}
			if art, ok := s.artifacts[id]; ok {
				s.totalArtifactBytes -= int64(len(art))
				if s.totalArtifactBytes < 0 {
					s.totalArtifactBytes = 0
				}
			}
			delete(s.records, id)
			delete(s.artifacts, id)
			s.order = append(s.order[:i], s.order[i+1:]...)
			return
		}
	}
}

func idempotencyIndexKey(tenantID, idempotencyKey string) string {
	return tenantID + "\x00" + idempotencyKey
}

func cloneStateRecord(rec *StateRecord) *StateRecord {
	if rec == nil {
		return nil
	}
	out := *rec
	if rec.Checkpoints != nil {
		out.Checkpoints = slices.Clone(rec.Checkpoints)
	}
	if rec.PolicyDecision != nil {
		pd := *rec.PolicyDecision
		pd.EvaluationOrder = slices.Clone(rec.PolicyDecision.EvaluationOrder)
		pd.Results = slices.Clone(rec.PolicyDecision.Results)
		out.PolicyDecision = &pd
	}
	if rec.Error != nil {
		errCopy := *rec.Error
		if rec.Error.Details != nil {
			errCopy.Details = make(map[string]any, len(rec.Error.Details))
			for k, v := range rec.Error.Details {
				errCopy.Details[k] = v
			}
		}
		out.Error = &errCopy
	}
	if rec.CompletedAt != nil {
		ts := *rec.CompletedAt
		out.CompletedAt = &ts
	}
	return &out
}

type storedEvent struct {
	Seq      int
	Terminal bool
	Event    CloudEvent
}

type jobEventStream struct {
	nextSeq  int
	terminal bool
	buffer   []storedEvent
	subs     map[chan storedEvent]struct{}
}

// EventBroker manages bounded per-job CloudEvents 1.0 streams with Last-Event-ID
// replay, non-blocking fan-out, and post-restart terminal replay.
type EventBroker struct {
	mu      sync.Mutex
	streams map[string]*jobEventStream
	order   []string
}

// NewEventBroker creates a new [EventBroker].
func NewEventBroker() *EventBroker {
	return &EventBroker{
		streams: make(map[string]*jobEventStream),
	}
}

func (b *EventBroker) evictClosedStreamsLocked() {
	for len(b.streams) >= maxTrackedStreams {
		evicted := false
		for i, id := range b.order {
			st, ok := b.streams[id]
			if !ok {
				b.order = append(b.order[:i], b.order[i+1:]...)
				evicted = true
				break
			}
			if st.terminal && len(st.subs) == 0 {
				delete(b.streams, id)
				b.order = append(b.order[:i], b.order[i+1:]...)
				evicted = true
				break
			}
		}
		if evicted {
			continue
		}
		// Fallback: evict oldest stream with zero active subscribers.
		for i, id := range b.order {
			if st, ok := b.streams[id]; ok && len(st.subs) == 0 {
				delete(b.streams, id)
				b.order = append(b.order[:i], b.order[i+1:]...)
				evicted = true
				break
			}
		}
		if !evicted {
			break
		}
	}
}

// Publish appends a CloudEvents 1.0 event for jobID and fans it out to subscribers.
func (b *EventBroker) Publish(jobID string, rec *StateRecord, detail string) {
	if rec == nil || jobID == "" {
		return
	}
	b.mu.Lock()
	stream, ok := b.streams[jobID]
	if !ok {
		if len(b.streams) >= maxTrackedStreams {
			b.evictClosedStreamsLocked()
		}
		stream = &jobEventStream{
			subs: make(map[chan storedEvent]struct{}),
		}
		b.streams[jobID] = stream
		b.order = append(b.order, jobID)
	}
	stream.nextSeq++
	seq := stream.nextSeq
	terminal := IsTerminalStatus(rec.Status)
	if terminal {
		stream.terminal = true
	}
	ev := storedEvent{
		Seq:      seq,
		Terminal: terminal,
		Event:    buildCloudEvent(jobID, seq, rec, detail),
	}

	if len(stream.buffer) >= EventBufferSize {
		stream.buffer = append(stream.buffer[1:], ev)
	} else {
		stream.buffer = append(stream.buffer, ev)
	}

	subs := make([]chan storedEvent, 0, len(stream.subs))
	for ch := range stream.subs {
		subs = append(subs, ch)
	}
	b.mu.Unlock()

	for _, ch := range subs {
		if terminal {
			deliverTerminalEvent(ch, ev)
		} else {
			select {
			case ch <- ev:
			default:
			}
		}
	}
}

func deliverTerminalEvent(ch chan storedEvent, ev storedEvent) {
	select {
	case ch <- ev:
		return
	default:
	}
	// Make room by dropping one queued non-terminal event so terminal delivery is guaranteed.
	select {
	case <-ch:
	default:
	}
	select {
	case ch <- ev:
	default:
	}
}

// Subscribe returns replayed events after lastEventID, a live event channel, and an
// unsubscribe cleanup callback.
func (b *EventBroker) Subscribe(
	jobID string,
	lastEventID string,
	currentRec *StateRecord,
) ([]storedEvent, <-chan storedEvent, func()) {
	lastSeq := 0
	if trimmed := strings.TrimSpace(lastEventID); trimmed != "" {
		if parsed, err := strconv.Atoi(trimmed); err == nil && parsed > 0 {
			lastSeq = parsed
		}
	}

	b.mu.Lock()
	stream, ok := b.streams[jobID]
	if !ok && currentRec != nil && IsTerminalStatus(currentRec.Status) {
		b.mu.Unlock()
		var replay []storedEvent
		seq := currentRec.StepCount
		if seq <= 0 {
			seq = 1
		}
		if seq > lastSeq {
			replay = []storedEvent{
				{
					Seq:      seq,
					Terminal: true,
					Event:    buildCloudEvent(jobID, seq, currentRec, "post-restart terminal state replay"),
				},
			}
		}
		return replay, nil, func() {}
	}
	if !ok {
		if len(b.streams) >= maxTrackedStreams {
			b.evictClosedStreamsLocked()
		}
		stream = &jobEventStream{
			subs: make(map[chan storedEvent]struct{}),
		}
		b.streams[jobID] = stream
		b.order = append(b.order, jobID)
	}

	var replay []storedEvent
	if len(stream.buffer) == 0 && currentRec != nil && IsTerminalStatus(currentRec.Status) {
		seq := currentRec.StepCount
		if seq <= 0 {
			seq = 1
		}
		if seq > lastSeq {
			replay = []storedEvent{
				{
					Seq:      seq,
					Terminal: true,
					Event:    buildCloudEvent(jobID, seq, currentRec, "post-restart terminal state replay"),
				},
			}
		}
	} else {
		for _, ev := range stream.buffer {
			if ev.Seq > lastSeq {
				replay = append(replay, ev)
			}
		}
	}

	ch := make(chan storedEvent, 64)
	stream.subs[ch] = struct{}{}
	b.mu.Unlock()

	unsubscribe := func() {
		b.mu.Lock()
		if st, exists := b.streams[jobID]; exists {
			delete(st.subs, ch)
		}
		b.mu.Unlock()
	}
	return replay, ch, unsubscribe
}

func buildCloudEvent(jobID string, seq int, rec *StateRecord, detail string) CloudEvent {
	return CloudEvent{
		SpecVersion:     CloudEventsSpecVersion,
		ID:              strconv.Itoa(seq),
		Source:          BaseRoute,
		Type:            EventTypeV1,
		Subject:         jobID,
		Time:            time.Now().UTC(),
		DataContentType: "application/json",
		Data: map[string]any{
			"id":                     rec.ID,
			"tenant_id":              rec.TenantID,
			"status":                 rec.Status,
			"step_count":             rec.StepCount,
			"audit_checksum":         rec.AuditChecksum,
			"backend_used":           rec.BackendUsed,
			"degraded_fallback_used": rec.DegradedFallbackUsed,
			"detail":                 detail,
		},
	}
}

// TemplateMergeCheckServer defines the low-latency gRPC verification and health service.
type TemplateMergeCheckServer interface {
	CheckPolicyAndSignature(ctx context.Context, req *VerifyCheckRequest) (*VerifyCheckResponse, error)
	CheckHealth(ctx context.Context, req *HealthCheckRequest) (*HealthCheckResponse, error)
}

// TemplateMergeCheckServiceDesc is the pure-Go [grpc.ServiceDesc] for [TemplateMergeCheckServer].
var TemplateMergeCheckServiceDesc = grpc.ServiceDesc{
	ServiceName: GRPCServiceName,
	HandlerType: (*TemplateMergeCheckServer)(nil),
	Methods: []grpc.MethodDesc{
		{
			MethodName: "CheckPolicyAndSignature",
			Handler:    grpcCheckPolicyAndSignatureHandler,
		},
		{
			MethodName: "CheckHealth",
			Handler:    grpcCheckHealthHandler,
		},
	},
	Streams:  []grpc.StreamDesc{},
	Metadata: "gootrjberg/template/v2/template_merge_check.proto",
}

func grpcCheckPolicyAndSignatureHandler(
	srv any,
	ctx context.Context,
	dec func(any) error,
	interceptor grpc.UnaryServerInterceptor,
) (any, error) {
	in := new(VerifyCheckRequest)
	if err := dec(in); err != nil {
		return nil, err
	}
	server, ok := srv.(TemplateMergeCheckServer)
	if !ok {
		return nil, status.Error(codes.Internal, "invalid gRPC server handler")
	}
	if interceptor == nil {
		return server.CheckPolicyAndSignature(ctx, in)
	}
	info := &grpc.UnaryServerInfo{
		Server:     srv,
		FullMethod: GRPCMethodCheckPolicyAndSignature,
	}
	handler := func(ctx context.Context, req any) (any, error) {
		typed, ok := req.(*VerifyCheckRequest)
		if !ok {
			return nil, status.Error(codes.InvalidArgument, "invalid verify check request type")
		}
		return server.CheckPolicyAndSignature(ctx, typed)
	}
	return interceptor(ctx, in, info, handler)
}

func grpcCheckHealthHandler(
	srv any,
	ctx context.Context,
	dec func(any) error,
	interceptor grpc.UnaryServerInterceptor,
) (any, error) {
	in := new(HealthCheckRequest)
	if err := dec(in); err != nil {
		return nil, err
	}
	server, ok := srv.(TemplateMergeCheckServer)
	if !ok {
		return nil, status.Error(codes.Internal, "invalid gRPC server handler")
	}
	if interceptor == nil {
		return server.CheckHealth(ctx, in)
	}
	info := &grpc.UnaryServerInfo{
		Server:     srv,
		FullMethod: GRPCMethodCheckHealth,
	}
	handler := func(ctx context.Context, req any) (any, error) {
		typed, ok := req.(*HealthCheckRequest)
		if !ok {
			return nil, status.Error(codes.InvalidArgument, "invalid health check request type")
		}
		return server.CheckHealth(ctx, typed)
	}
	return interceptor(ctx, in, info, handler)
}

// ServiceConfig groups dependencies required to construct a [Service].
type ServiceConfig struct {
	Auth           *AuthPolicy
	Governance     *GovernanceEngine
	Merger         *ResilientMerger
	Store          *StateStore
	MaxConcurrency int
	Logger         *slog.Logger
}

// Service implements the Template Merge Engine REST API, SSE event streaming,
// durable state persistence, and pure-Go gRPC verification server.
type Service struct {
	auth       *AuthPolicy
	governance *GovernanceEngine
	merger     *ResilientMerger
	store      *StateStore
	events     *EventBroker
	sem        chan struct{}
	logger     *slog.Logger

	workerMu     sync.Mutex
	workerCtx    context.Context
	workerCancel context.CancelFunc
	workerWG     sync.WaitGroup

	grpcMu       sync.Mutex
	grpcServer   *grpc.Server
	grpcListener net.Listener
}

// NewService constructs a [Service] with validated defaults for optional dependencies.
func NewService(cfg ServiceConfig) (*Service, error) {
	if cfg.Auth == nil {
		var err error
		cfg.Auth, err = NewAuthPolicy(AuthModeLocalRBAC, nil, nil)
		if err != nil {
			return nil, err
		}
	}
	if cfg.Governance == nil {
		cfg.Governance = NewGovernanceEngine(nil, nil, nil)
	}
	if cfg.Merger == nil {
		cfg.Merger = NewResilientMerger(
			NewGotenbergPDFMerger(nil, cfg.Logger),
			NewLithoFallbackMerger(),
			DefaultResilientMergerConfig(),
			cfg.Logger,
		)
	}
	if cfg.Store == nil {
		var err error
		cfg.Store, err = NewStateStore("", MaxStateRecords)
		if err != nil {
			return nil, err
		}
	}
	if cfg.MaxConcurrency <= 0 {
		cfg.MaxConcurrency = defaultMaxConcurrency
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	initModuleMetrics(cfg.Logger)

	workerCtx, workerCancel := context.WithCancel(context.Background())

	return &Service{
		auth:         cfg.Auth,
		governance:   cfg.Governance,
		merger:       cfg.Merger,
		store:        cfg.Store,
		events:       NewEventBroker(),
		sem:          make(chan struct{}, cfg.MaxConcurrency),
		logger:       cfg.Logger,
		workerCtx:    workerCtx,
		workerCancel: workerCancel,
	}, nil
}

// Governance returns the underlying [GovernanceEngine].
func (s *Service) Governance() *GovernanceEngine {
	return s.governance
}

// Merger returns the underlying [ResilientMerger].
func (s *Service) Merger() *ResilientMerger {
	return s.merger
}

// Store returns the underlying [StateStore].
func (s *Service) Store() *StateStore {
	return s.store
}

// Routes returns the Echo HTTP routes registered under [BaseRoute].
func (s *Service) Routes() []api.Route {
	return []api.Route{
		{Method: http.MethodPost, Path: BaseRoute, Handler: s.handleCreateMerge},
		{Method: http.MethodGet, Path: BaseRoute + "/:id", Handler: s.handleGetMerge},
		{Method: http.MethodGet, Path: BaseRoute + "/:id/events", Handler: s.handleStreamEvents},
		{Method: http.MethodGet, Path: BaseRoute + "/:id/artifact", Handler: s.handleGetArtifact},
		{Method: http.MethodPost, Path: BaseRoute + "/verify", Handler: s.handleVerifyCheck},
		{Method: http.MethodGet, Path: BaseRoute + "/policies", Handler: s.handleListPolicies},
		{Method: http.MethodPost, Path: BaseRoute + "/policies/register", Handler: s.handleCreatePolicy},
		{Method: http.MethodGet, Path: BaseRoute + "/keys", Handler: s.handleListKeys},
		{Method: http.MethodPost, Path: BaseRoute + "/keys/register", Handler: s.handleCreateKey},
		{Method: http.MethodPost, Path: BaseRoute + "/keys/:id/revoke", Handler: s.handleRevokeKey},
	}
}

// StartGRPCServer binds a TCP listener on addr (supporting ":0" ephemeral ports)
// and serves [TemplateMergeCheckServer] using the pure-Go JSON codec.
func (s *Service) StartGRPCServer(addr string) (net.Addr, error) {
	s.grpcMu.Lock()
	defer s.grpcMu.Unlock()

	if s.grpcServer != nil && s.grpcListener != nil {
		return s.grpcListener.Addr(), nil
	}
	if strings.TrimSpace(addr) == "" {
		addr = defaultGRPCAddr
	}
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen gRPC on %s: %w", addr, err)
	}
	srv := grpc.NewServer(grpc.ForceServerCodec(grpcJSONCodec{}))
	srv.RegisterService(&TemplateMergeCheckServiceDesc, s)

	s.grpcServer = srv
	s.grpcListener = lis

	go func() {
		if serveErr := srv.Serve(lis); serveErr != nil && !errors.Is(serveErr, grpc.ErrServerStopped) {
			s.logger.Error("template merge gRPC server stopped with error", slog.Any("error", serveErr))
		}
	}()

	return lis.Addr(), nil
}

// StopGRPCServer gracefully stops the gRPC server, falling back to immediate Stop
// when ctx expires.
func (s *Service) StopGRPCServer(ctx context.Context) {
	s.grpcMu.Lock()
	srv := s.grpcServer
	s.grpcServer = nil
	s.grpcListener = nil
	s.grpcMu.Unlock()

	if srv == nil {
		return
	}
	if ctx == nil {
		srv.Stop()
		return
	}

	done := make(chan struct{})
	go func() {
		srv.GracefulStop()
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
		srv.Stop()
	}
}

// Shutdown stops the gRPC server, cancels and drains in-flight async merge workers
// within ctx's deadline, and stops the merger background health probe.
func (s *Service) Shutdown(ctx context.Context) {
	s.StopGRPCServer(ctx)
	s.workerMu.Lock()
	if s.workerCancel != nil {
		s.workerCancel()
	}
	s.workerMu.Unlock()
	done := make(chan struct{})
	go func() {
		s.workerWG.Wait()
		close(done)
	}()
	if ctx != nil {
		select {
		case <-done:
		case <-ctx.Done():
		}
	} else {
		<-done
	}
	if s.merger != nil {
		s.merger.Stop()
	}
}

// CheckPolicyAndSignature implements [TemplateMergeCheckServer.CheckPolicyAndSignature]
// with fail-closed RBAC/OIDC authentication and strict tenant isolation.
func (s *Service) CheckPolicyAndSignature(ctx context.Context, req *VerifyCheckRequest) (*VerifyCheckResponse, error) {
	start := time.Now()
	authHeader, tenantHeader := extractGRPCAuthHeaders(ctx)
	principal, err := s.auth.Authenticate(ctx, authHeader, tenantHeader, RoleRenderRead)
	if err != nil {
		return nil, mapAuthErrorToGRPC(err)
	}
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "verify check request is nil")
	}

	reqCopy := *req
	if reqCopy.TenantID == "" {
		reqCopy.TenantID = principal.TenantID
	} else if reqCopy.TenantID != principal.TenantID {
		return nil, status.Error(codes.PermissionDenied, "cross-tenant verification denied")
	}

	verifyCtx, cancelVerify := context.WithTimeout(ctx, s.merger.cfg.SyncTimeout)
	resp, err := s.governance.VerifyCheck(verifyCtx, &reqCopy)
	cancelVerify()
	if err != nil {
		if errors.Is(err, ErrForbidden) {
			return nil, status.Error(codes.PermissionDenied, err.Error())
		}
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	recordVerificationMetric(ctx, resp.Allowed, time.Since(start))
	return resp, nil
}

// CheckHealth implements [TemplateMergeCheckServer.CheckHealth].
func (s *Service) CheckHealth(ctx context.Context, _ *HealthCheckRequest) (*HealthCheckResponse, error) {
	start := time.Now()
	state := s.merger.CircuitState()
	backend := s.merger.ActiveBackend()
	healthStatus := "SERVING"
	if state == CircuitOpen {
		healthStatus = "DEGRADED"
	}
	if err := ctx.Err(); err != nil {
		return nil, status.Error(codes.Canceled, err.Error())
	}
	return &HealthCheckResponse{
		Status:       healthStatus,
		Backend:      backend,
		CircuitState: string(state),
		LatencyUs:    time.Since(start).Microseconds(),
		CheckedAt:    time.Now().UTC(),
	}, nil
}

// Serialize admission with shutdown so Add can never race a zero-count Wait.
func (s *Service) acquireWorker() error {
	s.workerMu.Lock()
	defer s.workerMu.Unlock()
	if s.workerCtx.Err() != nil {
		return ErrProviderUnavailable
	}
	select {
	case s.sem <- struct{}{}:
		s.workerWG.Add(1)
		return nil
	default:
		return ErrBackpressure
	}
}

func (s *Service) releaseWorker() {
	<-s.sem
	s.workerWG.Done()
}

func (s *Service) handleCreateMerge(c *echo.Context) error {
	start := time.Now()
	reqCtx := c.Request().Context()
	corrID := correlationIDFromRequest(c.Request())

	principal, err := s.authenticateHTTP(c, RoleRenderWrite)
	if err != nil || principal == nil {
		return err
	}

	rawBody, err := readBoundedBody(c.Request().Body, MaxPayloadBytes)
	if err != nil {
		if errors.Is(err, errPayloadTooLarge) {
			return writeErrorEnvelope(c, http.StatusRequestEntityTooLarge, ErrCodeValidation, "payload exceeds 16 MiB limit", false, corrID)
		}
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrCodeValidation, "failed to read request body", false, corrID)
	}

	var manifest MergeManifest
	if err := decodeMergeJSON(rawBody, &manifest); err != nil {
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrCodeValidation, "invalid JSON manifest payload", false, corrID)
	}

	decodedPDFs, err := manifest.NormalizeAndValidate(principal.TenantID)
	if err != nil {
		return writeMappedDomainError(c, err, corrID)
	}

	manifestSHA, _, err := CanonicalManifestDigest(&manifest)
	if err != nil {
		return writeMappedDomainError(c, err, corrID)
	}
	payloadSHA, _, err := CanonicalPayloadDigest(&manifest)
	if err != nil {
		return writeMappedDomainError(c, err, corrID)
	}

	idemKey := strings.TrimSpace(c.Request().Header.Get(HeaderIdempotencyKey))
	if idemKey != "" {
		if err := ValidateSafeIdentifier(idemKey); err != nil {
			return writeErrorEnvelope(c, http.StatusBadRequest, ErrCodeValidation, "invalid Idempotency-Key header", false, corrID)
		}
	}

	now := time.Now().UTC()
	rec := &StateRecord{
		ID:             uuid.NewString(),
		Entity:         EntityName,
		TenantID:       principal.TenantID,
		IdempotencyKey: idemKey,
		PayloadSHA256:  payloadSHA,
		PayloadJSON:    redactedManifestSummaryJSON(&manifest, decodedPDFs),
		ManifestSHA256: manifestSHA,
		SignatureKeyID: manifest.SignatureKeyID,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := TransitionState(rec, JobStatusQueued, "merge job accepted", now); err != nil {
		return writeErrorEnvelope(c, http.StatusInternalServerError, ErrCodeValidation, err.Error(), false, corrID)
	}
	acquired := false
	defer func() {
		if acquired {
			s.releaseWorker()
		}
	}()
	reserved, replayed, err := s.store.reserve(rec, func() error {
		if err := s.acquireWorker(); err != nil {
			return err
		}
		acquired = true
		return nil
	})
	if err != nil {
		return writeMappedDomainError(c, err, corrID)
	}
	if replayed {
		if corrID != "" {
			c.Response().Header().Set(HeaderCorrelationID, corrID)
		}
		c.Response().Header().Set(HeaderIdempotencyReplayed, "true")
		if reserved.Status == JobStatusDenied && reserved.Error != nil {
			return writeErrorEnvelope(c, http.StatusForbidden, reserved.Error.Code, reserved.Error.Message, false, corrID)
		}
		if reserved.Status == JobStatusFailed {
			return writeFailedMerge(c, reserved, corrID)
		}
		return c.JSON(http.StatusOK, buildCreateMergeResponse(c, reserved, true))
	}
	rec = reserved
	s.events.Publish(rec.ID, rec, "merge job accepted")

	if err := TransitionState(rec, JobStatusVerifying, "starting governance verification", time.Now().UTC()); err != nil {
		return writeErrorEnvelope(c, http.StatusInternalServerError, ErrCodeValidation, err.Error(), false, corrID)
	}
	if err := s.store.Update(rec); err != nil {
		return writeErrorEnvelope(c, http.StatusInternalServerError, ErrCodeProviderUnavailable, "failed to persist governance check", true, corrID)
	}
	s.events.Publish(rec.ID, rec, "starting governance verification")

	var totalBytes int64
	for _, b := range decodedPDFs {
		totalBytes += int64(len(b))
	}
	verifyReq := &VerifyCheckRequest{
		SchemaVersion:   manifest.SchemaVersion,
		TenantID:        principal.TenantID,
		TemplateID:      manifest.TemplateID,
		ManifestSHA256:  manifestSHA,
		SourcesCount:    len(decodedPDFs),
		TotalBytes:      totalBytes,
		Metadata:        manifest.Metadata,
		Variables:       manifest.Variables,
		PolicyID:        manifest.PolicyID,
		InlinePolicy:    manifest.InlinePolicy,
		SignatureKeyID:  manifest.SignatureKeyID,
		SignatureBase64: manifest.SignatureBase64,
	}

	verifyCtx, cancelVerify := context.WithTimeout(reqCtx, s.merger.cfg.SyncTimeout)
	verifyResp, verifyErr := s.governance.VerifyCheck(verifyCtx, verifyReq)
	cancelVerify()
	if verifyErr != nil {
		s.failRecord(rec, ErrCodeValidation, verifyErr.Error(), false, corrID)
		return writeMappedDomainError(c, verifyErr, corrID)
	}
	recordVerificationMetric(reqCtx, verifyResp.Allowed, time.Since(start))

	rec.SignatureVerified = verifyResp.SignatureVerified
	rec.PolicyDecision = verifyResp.PolicyDecision
	if !verifyResp.Allowed {
		errCode := verifyResp.ErrorCode
		if errCode == "" {
			errCode = ErrCodePolicyDenied
		}
		rec.Error = &ErrorEnvelope{
			Code:          errCode,
			Message:       verifyResp.Reason,
			Retryable:     false,
			CorrelationID: corrID,
		}
		if err := TransitionState(rec, JobStatusDenied, verifyResp.Reason, time.Now().UTC()); err != nil {
			return writeMappedDomainError(c, err, corrID)
		}
		if err := s.store.Update(rec); err != nil {
			return writeErrorEnvelope(c, http.StatusInternalServerError, ErrCodeProviderUnavailable, "failed to persist denial", true, corrID)
		}
		s.events.Publish(rec.ID, rec, verifyResp.Reason)
		return writeErrorEnvelope(c, http.StatusForbidden, errCode, verifyResp.Reason, false, corrID)
	}
	if err := TransitionState(rec, JobStatusMerging, "governance approved", time.Now().UTC()); err != nil {
		return writeMappedDomainError(c, err, corrID)
	}
	if err := s.store.Update(rec); err != nil {
		return writeErrorEnvelope(c, http.StatusInternalServerError, ErrCodeValidation, "failed to persist verification result", false, corrID)
	}

	if manifest.Async {
		manifestCopy := manifest
		acquired = false
		go func() {
			defer s.releaseWorker()
			s.executeMerge(s.workerCtx, rec.ID, decodedPDFs, &manifestCopy, corrID)
		}()
		if corrID != "" {
			c.Response().Header().Set(HeaderCorrelationID, corrID)
		}
		return c.JSON(http.StatusAccepted, buildCreateMergeResponse(c, rec, false))
	}

	s.executeMerge(reqCtx, rec.ID, decodedPDFs, &manifest, corrID)

	finalRec, err := s.store.Get(rec.ID)
	if err != nil {
		return writeErrorEnvelope(c, http.StatusInternalServerError, ErrCodeValidation, "failed to reload merge record", false, corrID)
	}
	if !IsTerminalStatus(finalRec.Status) {
		return writeErrorEnvelope(c, http.StatusServiceUnavailable, ErrCodeProviderUnavailable, "merge result not committed", true, corrID)
	}
	if finalRec.Status == JobStatusFailed {
		return writeFailedMerge(c, finalRec, corrID)
	}
	if corrID != "" {
		c.Response().Header().Set(HeaderCorrelationID, corrID)
	}
	return c.JSON(http.StatusOK, buildCreateMergeResponse(c, finalRec, false))
}

func writeFailedMerge(c *echo.Context, finalRec *StateRecord, corrID string) error {
	if finalRec.Error != nil && finalRec.Error.Code == ErrCodeBackpressure {
		c.Response().Header().Set("Retry-After", "5")
		return c.JSON(http.StatusTooManyRequests, finalRec.Error)
	}
	if finalRec.Error != nil && finalRec.Error.Code == ErrCodeProviderUnavailable {
		c.Response().Header().Set("Retry-After", "5")
		return c.JSON(http.StatusServiceUnavailable, finalRec.Error)
	}
	if finalRec.Error != nil {
		return c.JSON(http.StatusInternalServerError, finalRec.Error)
	}
	return writeErrorEnvelope(c, http.StatusInternalServerError, ErrCodeProviderUnavailable, "merge execution failed", true, corrID)
}

func (s *Service) executeMerge(
	ctx context.Context,
	recordID string,
	pdfs [][]byte,
	manifest *MergeManifest,
	corrID string,
) {
	start := time.Now()
	rec, err := s.store.Get(recordID)
	if err != nil {
		return
	}
	if rec.Status != JobStatusMerging {
		return
	}
	s.events.Publish(rec.ID, rec, "executing PDF merge")

	result, err := s.merger.Merge(ctx, pdfs, manifest.Variables, manifest.Metadata, manifest.ForceFallback)
	if err != nil {
		code := ErrCodeProviderUnavailable
		retryable := true
		if errors.Is(err, ErrValidation) || errors.Is(err, ErrDigestMismatch) || errors.Is(err, ErrPathTraversal) {
			code = ErrCodeValidation
			retryable = false
		}
		s.failRecord(rec, code, err.Error(), retryable, corrID)
		recordMergeMetric(ctx, "failed", false, time.Since(start))
		return
	}

	sum := sha256.Sum256(result.PDF)
	artifactSHA := hex.EncodeToString(sum[:])

	rec.ArtifactSHA256 = artifactSHA
	rec.ArtifactSizeBytes = int64(len(result.PDF))
	rec.PageCount = result.PageCount
	rec.BackendUsed = result.BackendUsed
	rec.DegradedFallbackUsed = result.DegradedFallbackUsed

	targetStatus := JobStatusCompleted
	detail := "merge completed via primary pool"
	if result.DegradedFallbackUsed {
		targetStatus = JobStatusDegradedCompleted
		detail = "merge completed via deterministic offline litho fallback"
	}

	if err := TransitionState(rec, targetStatus, detail, time.Now().UTC()); err != nil {
		s.failRecord(rec, ErrCodeValidation, err.Error(), false, corrID)
		return
	}
	if err := s.store.saveResult(rec.ID, result.PDF, rec); err != nil {
		s.logger.ErrorContext(ctx, "failed to persist merge result", slog.String("id", rec.ID), slog.Any("error", err))
		if pending, getErr := s.store.Get(rec.ID); getErr == nil {
			s.failRecord(pending, ErrCodeProviderUnavailable, "failed to save merge result", true, corrID)
		}
		return
	}
	s.events.Publish(rec.ID, rec, detail)
	recordMergeMetric(ctx, string(targetStatus), result.DegradedFallbackUsed, time.Since(start))
}

func (s *Service) failRecord(rec *StateRecord, code, msg string, retryable bool, corrID string) {
	rec.Error = &ErrorEnvelope{
		Code:          code,
		Message:       msg,
		Retryable:     retryable,
		CorrelationID: corrID,
	}
	if !IsTerminalStatus(rec.Status) {
		if err := TransitionState(rec, JobStatusFailed, msg, time.Now().UTC()); err != nil {
			s.logger.Error("failed to transition job", slog.Any("error", err))
			return
		}
	}
	if err := s.store.Update(rec); err != nil {
		s.logger.Error("failed to save job error", slog.Any("error", err))
		return
	}
	s.events.Publish(rec.ID, rec, msg)
}

func (s *Service) handleGetMerge(c *echo.Context) error {
	_, rec, err := s.authorizeAndLoadRecord(c, RoleRenderRead)
	if err != nil || rec == nil {
		return err
	}
	return c.JSON(http.StatusOK, rec)
}

func (s *Service) handleStreamEvents(c *echo.Context) error {
	_, rec, err := s.authorizeAndLoadRecord(c, RoleRenderRead)
	if err != nil || rec == nil {
		return err
	}

	lastEventID := c.Request().Header.Get("Last-Event-ID")
	replay, ch, unsubscribe := s.events.Subscribe(rec.ID, lastEventID, rec)
	defer unsubscribe()

	w := c.Response()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	flusher, _ := w.(http.Flusher)

	writeSSE := func(ev storedEvent) error {
		payload, marshalErr := json.Marshal(ev.Event)
		if marshalErr != nil {
			return marshalErr
		}
		if _, writeErr := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.Seq, EventTypeV1, payload); writeErr != nil {
			return writeErr
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}

	for _, ev := range replay {
		if err := writeSSE(ev); err != nil {
			return nil
		}
		if ev.Terminal {
			return nil
		}
	}

	if IsTerminalStatus(rec.Status) {
		return nil
	}

	ctx := c.Request().Context()
	for {
		select {
		case <-ctx.Done():
			return nil
		case ev := <-ch:
			if err := writeSSE(ev); err != nil {
				return nil
			}
			if ev.Terminal {
				return nil
			}
		}
	}
}

func (s *Service) handleGetArtifact(c *echo.Context) error {
	corrID := correlationIDFromRequest(c.Request())
	_, rec, err := s.authorizeAndLoadRecord(c, RoleRenderRead)
	if err != nil || rec == nil {
		return err
	}

	data, actualSHA, err := s.store.LoadArtifact(rec.ID)
	if err != nil {
		if errors.Is(err, ErrAuditTampered) {
			return writeErrorEnvelope(c, http.StatusInternalServerError, ErrCodeTamperDetected, "artifact SHA-256 integrity check failed", false, corrID)
		}
		return writeErrorEnvelope(c, http.StatusNotFound, ErrCodeNotFound, "merged PDF artifact not available", false, corrID)
	}

	c.Response().Header().Set(HeaderArtifactSHA256, actualSHA)
	return c.Blob(http.StatusOK, "application/pdf", data)
}

func (s *Service) handleVerifyCheck(c *echo.Context) error {
	start := time.Now()
	corrID := correlationIDFromRequest(c.Request())

	principal, err := s.authenticateHTTP(c, RoleRenderRead)
	if err != nil || principal == nil {
		return err
	}

	rawBody, err := readBoundedBody(c.Request().Body, MaxPayloadBytes)
	if err != nil {
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrCodeValidation, "failed to read verify request body", false, corrID)
	}

	var req VerifyCheckRequest
	if err := decodeMergeJSON(rawBody, &req); err != nil {
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrCodeValidation, "invalid JSON verify request", false, corrID)
	}
	if req.TenantID == "" {
		req.TenantID = principal.TenantID
	} else if req.TenantID != principal.TenantID {
		return writeErrorEnvelope(c, http.StatusForbidden, ErrCodeForbidden, "cross-tenant verification denied", false, corrID)
	}

	verifyCtx, cancelVerify := context.WithTimeout(c.Request().Context(), s.merger.cfg.SyncTimeout)
	resp, err := s.governance.VerifyCheck(verifyCtx, &req)
	cancelVerify()
	if err != nil {
		return writeMappedDomainError(c, err, corrID)
	}
	recordVerificationMetric(c.Request().Context(), resp.Allowed, time.Since(start))

	if !resp.Allowed {
		return c.JSON(http.StatusForbidden, resp)
	}
	return c.JSON(http.StatusOK, resp)
}

func (s *Service) handleListPolicies(c *echo.Context) error {
	principal, err := s.authenticateHTTP(c, RoleRenderRead)
	if err != nil || principal == nil {
		return err
	}
	policies := s.governance.Policies.ListPolicies(principal.TenantID)
	return c.JSON(http.StatusOK, map[string]any{
		"tenant_id": principal.TenantID,
		"policies":  policies,
	})
}

func (s *Service) decodeAuthorizedJSON(c *echo.Context, role string, dst any) (*Principal, string, bool, error) {
	corrID := correlationIDFromRequest(c.Request())
	principal, err := s.authenticateHTTP(c, role)
	if err != nil || principal == nil {
		return nil, corrID, false, err
	}
	rawBody, err := readBoundedBody(c.Request().Body, MaxPayloadBytes)
	if err != nil {
		return nil, corrID, false, writeErrorEnvelope(c, http.StatusBadRequest, ErrCodeValidation, "failed to read request payload", false, corrID)
	}
	if err := decodeMergeJSON(rawBody, dst); err != nil {
		return nil, corrID, false, writeErrorEnvelope(c, http.StatusBadRequest, ErrCodeValidation, "invalid JSON payload", false, corrID)
	}
	return principal, corrID, true, nil
}

func (s *Service) handleCreatePolicy(c *echo.Context) error {
	var dag PolicyDAG
	principal, corrID, ok, err := s.decodeAuthorizedJSON(c, RoleAdmin, &dag)
	if !ok {
		return err
	}
	if dag.TenantID == "" {
		dag.TenantID = principal.TenantID
	} else if dag.TenantID != principal.TenantID {
		return writeErrorEnvelope(c, http.StatusForbidden, ErrCodeForbidden, "policy tenant_id must match caller tenant", false, corrID)
	}
	if err := s.governance.Policies.RegisterPolicy(dag); err != nil {
		return writeMappedDomainError(c, err, corrID)
	}
	s.governance.Cache.InvalidateTenant(principal.TenantID)
	return c.JSON(http.StatusCreated, dag)
}

func (s *Service) handleListKeys(c *echo.Context) error {
	principal, err := s.authenticateHTTP(c, RoleRenderRead)
	if err != nil || principal == nil {
		return err
	}
	keys := s.governance.Keys.ListKeys(principal.TenantID)
	return c.JSON(http.StatusOK, map[string]any{
		"tenant_id": principal.TenantID,
		"keys":      keys,
	})
}

func (s *Service) handleCreateKey(c *echo.Context) error {
	var key TrustedKey
	principal, corrID, ok, err := s.decodeAuthorizedJSON(c, RoleAdmin, &key)
	if !ok {
		return err
	}
	if key.TenantID == "" {
		key.TenantID = principal.TenantID
	} else if key.TenantID != principal.TenantID {
		return writeErrorEnvelope(c, http.StatusForbidden, ErrCodeForbidden, "key tenant_id must match caller tenant", false, corrID)
	}
	if key.Status == "" {
		key.Status = KeyStatusActive
	}
	if err := s.governance.Keys.RegisterKey(key); err != nil {
		return writeMappedDomainError(c, err, corrID)
	}
	s.governance.Cache.InvalidateTenant(principal.TenantID)
	return c.JSON(http.StatusCreated, key)
}

func (s *Service) handleRevokeKey(c *echo.Context) error {
	corrID := correlationIDFromRequest(c.Request())
	principal, err := s.authenticateHTTP(c, RoleAdmin)
	if err != nil || principal == nil {
		return err
	}

	keyID := strings.TrimSpace(c.Param("id"))
	if err := ValidateSafeIdentifier(keyID); err != nil {
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrCodeValidation, "invalid key id", false, corrID)
	}

	if err := s.governance.Keys.RevokeKey(principal.TenantID, keyID); err != nil {
		return writeMappedDomainError(c, err, corrID)
	}
	s.governance.Cache.InvalidateTenant(principal.TenantID)
	return c.JSON(http.StatusOK, map[string]any{
		"key_id":    keyID,
		"tenant_id": principal.TenantID,
		"status":    KeyStatusRevoked,
	})
}

func (s *Service) authenticateHTTP(c *echo.Context, requiredRole string) (*Principal, error) {
	corrID := correlationIDFromRequest(c.Request())
	authHeader := c.Request().Header.Get("Authorization")
	tenantHeader := c.Request().Header.Get(HeaderTenantID)

	principal, err := s.auth.Authenticate(c.Request().Context(), authHeader, tenantHeader, requiredRole)
	if err != nil {
		if errors.Is(err, ErrForbidden) {
			return nil, writeErrorEnvelope(c, http.StatusForbidden, ErrCodeForbidden, err.Error(), false, corrID)
		}
		return nil, writeErrorEnvelope(c, http.StatusUnauthorized, ErrCodeUnauthorized, err.Error(), false, corrID)
	}
	return principal, nil
}

func (s *Service) authorizeAndLoadRecord(c *echo.Context, requiredRole string) (*Principal, *StateRecord, error) {
	corrID := correlationIDFromRequest(c.Request())
	principal, err := s.authenticateHTTP(c, requiredRole)
	if err != nil || principal == nil {
		return nil, nil, err
	}

	id := strings.TrimSpace(c.Param("id"))
	if err := ValidateSafeIdentifier(id); err != nil {
		return nil, nil, writeErrorEnvelope(c, http.StatusBadRequest, ErrCodeValidation, "invalid merge record id", false, corrID)
	}

	rec, err := s.store.Get(id)
	if err != nil || rec == nil {
		return nil, nil, writeErrorEnvelope(c, http.StatusNotFound, ErrCodeNotFound, "merge record not found", false, corrID)
	}
	if rec.TenantID != principal.TenantID {
		return nil, nil, writeErrorEnvelope(c, http.StatusForbidden, ErrCodeForbidden, "cross-tenant access denied", false, corrID)
	}
	return principal, rec, nil
}

type redactedSourceSummary struct {
	Name      string `json:"name"`
	SizeBytes int    `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}

type redactedManifestSummary struct {
	SchemaVersion  string                  `json:"schema_version"`
	TemplateID     string                  `json:"template_id"`
	TenantID       string                  `json:"tenant_id"`
	PolicyID       string                  `json:"policy_id,omitempty"`
	SignatureKeyID string                  `json:"signature_key_id,omitempty"`
	Sources        []redactedSourceSummary `json:"sources"`
	Variables      map[string]string       `json:"variables,omitempty"`
	Metadata       map[string]string       `json:"metadata,omitempty"`
}

func redactedManifestSummaryJSON(manifest *MergeManifest, decodedPDFs [][]byte) string {
	if manifest == nil {
		return ""
	}
	sources := make([]redactedSourceSummary, 0, len(manifest.Sources))
	for i, src := range manifest.Sources {
		var size int
		var digest string
		if i < len(decodedPDFs) {
			size = len(decodedPDFs[i])
			sum := sha256.Sum256(decodedPDFs[i])
			digest = hex.EncodeToString(sum[:])
		}
		sources = append(sources, redactedSourceSummary{
			Name:      src.Name,
			SizeBytes: size,
			SHA256:    digest,
		})
	}
	summary := redactedManifestSummary{
		SchemaVersion:  manifest.SchemaVersion,
		TemplateID:     manifest.TemplateID,
		TenantID:       manifest.TenantID,
		PolicyID:       manifest.PolicyID,
		SignatureKeyID: manifest.SignatureKeyID,
		Sources:        sources,
		Variables:      manifest.Variables,
		Metadata:       manifest.Metadata,
	}
	raw, err := json.Marshal(summary)
	if err != nil {
		return ""
	}
	return string(raw)
}

func buildCreateMergeResponse(c *echo.Context, rec *StateRecord, replayed bool) CreateMergeResponse {
	root, _ := c.Get("rootPath").(string)
	base := strings.TrimRight(root, "/") + BaseRoute
	return CreateMergeResponse{
		Record:              rec,
		ReportURL:           base + "/" + rec.ID,
		EventsURL:           base + "/" + rec.ID + "/events",
		ArtifactURL:         base + "/" + rec.ID + "/artifact",
		IdempotencyReplayed: replayed,
	}
}

var errPayloadTooLarge = errors.New("payload too large")

func readBoundedBody(body io.Reader, limit int64) ([]byte, error) {
	if body == nil {
		return nil, fmt.Errorf("request body is nil: %w", ErrValidation)
	}
	raw, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, errPayloadTooLarge
	}
	return raw, nil
}

func correlationIDFromRequest(r *http.Request) string {
	if r == nil {
		return ""
	}
	return strings.TrimSpace(r.Header.Get(HeaderCorrelationID))
}

func writeErrorEnvelope(c *echo.Context, httpStatus int, code, msg string, retryable bool, corrID string) error {
	return c.JSON(httpStatus, ErrorEnvelope{
		Code:          code,
		Message:       msg,
		Retryable:     retryable,
		CorrelationID: corrID,
	})
}

func writeMappedDomainError(c *echo.Context, err error, corrID string) error {
	switch {
	case errors.Is(err, ErrForbidden):
		return writeErrorEnvelope(c, http.StatusForbidden, ErrCodeForbidden, err.Error(), false, corrID)
	case errors.Is(err, ErrUnauthorized):
		return writeErrorEnvelope(c, http.StatusUnauthorized, ErrCodeUnauthorized, err.Error(), false, corrID)
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrKeyNotFound):
		return writeErrorEnvelope(c, http.StatusNotFound, ErrCodeNotFound, err.Error(), false, corrID)
	case errors.Is(err, ErrIdempotencyConflict):
		return writeErrorEnvelope(c, http.StatusConflict, ErrCodeIdempotencyConflict, err.Error(), false, corrID)
	case errors.Is(err, ErrSignatureInvalid), errors.Is(err, ErrKeyRevoked):
		return writeErrorEnvelope(c, http.StatusForbidden, ErrCodeSignatureInvalid, err.Error(), false, corrID)
	case errors.Is(err, ErrPolicyDenied):
		return writeErrorEnvelope(c, http.StatusForbidden, ErrCodePolicyDenied, err.Error(), false, corrID)
	case errors.Is(err, ErrAuditTampered):
		return writeErrorEnvelope(c, http.StatusInternalServerError, ErrCodeTamperDetected, err.Error(), false, corrID)
	case errors.Is(err, ErrProviderUnavailable):
		c.Response().Header().Set("Retry-After", "5")
		return writeErrorEnvelope(c, http.StatusServiceUnavailable, ErrCodeProviderUnavailable, err.Error(), true, corrID)
	case errors.Is(err, ErrBackpressure):
		c.Response().Header().Set("Retry-After", "5")
		return writeErrorEnvelope(c, http.StatusTooManyRequests, ErrCodeBackpressure, err.Error(), true, corrID)
	default:
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrCodeValidation, err.Error(), false, corrID)
	}
}

func extractGRPCAuthHeaders(ctx context.Context) (string, string) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return "", ""
	}
	var authHeader, tenantHeader string
	if vals := md.Get("authorization"); len(vals) > 0 {
		authHeader = vals[0]
	}
	if vals := md.Get("x-tenant-id"); len(vals) > 0 {
		tenantHeader = vals[0]
	}
	return authHeader, tenantHeader
}

func mapAuthErrorToGRPC(err error) error {
	if errors.Is(err, ErrForbidden) {
		return status.Error(codes.PermissionDenied, err.Error())
	}
	return status.Error(codes.Unauthenticated, err.Error())
}

func recordVerificationMetric(ctx context.Context, allowed bool, dur time.Duration) {
	if modMetrics.verifications != nil {
		modMetrics.verifications.Add(ctx, 1, metric.WithAttributes(attribute.Bool("allowed", allowed)))
	}
	if modMetrics.durationMs != nil {
		modMetrics.durationMs.Record(ctx, float64(dur.Microseconds())/1000.0, metric.WithAttributes(attribute.String("op", "verify")))
	}
}

func recordMergeMetric(ctx context.Context, statusStr string, fallback bool, dur time.Duration) {
	if modMetrics.merges != nil {
		modMetrics.merges.Add(ctx, 1, metric.WithAttributes(attribute.String("status", statusStr)))
	}
	if fallback && modMetrics.fallbacks != nil {
		modMetrics.fallbacks.Add(ctx, 1)
	}
	if modMetrics.durationMs != nil {
		modMetrics.durationMs.Record(ctx, float64(dur.Microseconds())/1000.0, metric.WithAttributes(attribute.String("op", "merge")))
	}
}

// Interface guard.
var _ TemplateMergeCheckServer = (*Service)(nil)

func decodeMergeJSON(body []byte, dest any) error {
	d := json.NewDecoder(bytes.NewReader(body))
	d.DisallowUnknownFields()
	if err := d.Decode(dest); err != nil {
		return fmt.Errorf("decode merge request: %w", err)
	}
	if !errors.Is(d.Decode(new(any)), io.EOF) {
		return ErrValidation
	}
	return nil
}
