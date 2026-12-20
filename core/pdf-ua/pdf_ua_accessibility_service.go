package pdfua

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/gotenberg"
)

// OIDCPrincipal represents a verified identity extracted from an OIDC token.
type OIDCPrincipal struct {
	Subject  string `json:"sub"`
	TenantID string `json:"tenant_id"`
	Role     string `json:"role"`
}

// AuthPrincipal holds the resolved caller identity and permissions for a request.
type AuthPrincipal struct {
	Subject  string
	TenantID string
	Role     string
}

type rbacTokenEntry struct {
	tokenHash [sha256.Size]byte
	tenantID  string
	role      string
}

// AuthPolicy enforces tenant-scoped authentication and RBAC authorization.
type AuthPolicy struct {
	mode   string
	tokens []rbacTokenEntry
}

type oidcPrincipalCtxKey struct{}

// StateStore persists bounded PDF/UA analysis records and remediated PDF artifacts.
type StateStore struct {
	mu             sync.RWMutex
	stateFile      string
	maxRecords     int
	maxArtifactMem int64
	records        map[string]*StateRecord
	byIdempotency  map[string]string
	insertionOrder []string
	artifacts      map[string][]byte
	artifactOrder  []string
	artifactBytes  int64
	logger         *slog.Logger
}

type persistedStateSnapshot struct {
	Table   string         `json:"table"`
	SavedAt time.Time      `json:"saved_at"`
	Records []*StateRecord `json:"records"`
}

// EventBroker fan-outs bounded CloudEvents to SSE subscribers with guaranteed
// terminal event delivery.
type EventBroker struct {
	mu           sync.Mutex
	bufferSize   int
	maxHistories int
	nextSubID    uint64
	histories    map[string][]CloudEvent
	historyOrder []string
	closed       map[string]bool
	subs         map[string]map[uint64]chan CloudEvent
}

// CreateAnalysisResponse is returned by POST /api/v2/gootrjberg/pdf-ua-accessibility.
type CreateAnalysisResponse struct {
	StateRecord
	ReportURL   string `json:"report_url"`
	EventsURL   string `json:"events_url"`
	ArtifactURL string `json:"artifact_url"`
}

// Service implements the HTTP handlers, execution lifecycle, idempotency,
// webhook delivery, and telemetry for PDF/UA Accessibility v2.
type Service struct {
	adapter     *ResilientAdapter
	store       *StateStore
	broker      *EventBroker
	auth        *AuthPolicy
	logger      *slog.Logger
	asyncSem    chan struct{}
	activeAsync atomic.Int64
	wg          sync.WaitGroup

	reqCounter      metric.Int64Counter
	fallbackCounter metric.Int64Counter
	durationHist    metric.Float64Histogram
	scoreHist       metric.Float64Histogram
}

type compactPayloadSummary struct {
	SchemaVersion      string          `json:"schema_version"`
	Filename           string          `json:"filename"`
	Options            AnalysisOptions `json:"options"`
	Async              bool            `json:"async"`
	WebhookURLRedacted string          `json:"webhook_url_redacted,omitempty"`
	PDFBytes           int             `json:"pdf_bytes"`
	PDFSHA256          string          `json:"pdf_sha256"`
}

const (
	// AuthModeLocalRBAC authenticates requests using local pre-hashed RBAC tokens.
	AuthModeLocalRBAC = "local-rbac"
	// AuthModeOIDC authenticates requests strictly from verified OIDC principals.
	AuthModeOIDC = "oidc"
	// AuthModePermissiveDev permits local development requests using tenant headers.
	AuthModePermissiveDev = "permissive-dev"

	// RoleRenderRead grants read-only access to analysis records, reports, events, and artifacts.
	RoleRenderRead = "render:read"
	// RoleRenderWrite grants write and read access for PDF/UA analysis operations.
	RoleRenderWrite = "render:write"
	// RoleAdmin grants full administrative access for PDF/UA analysis operations.
	RoleAdmin = "admin"

	defaultMaxRecords         = 10000
	defaultMaxHistories       = 10000
	defaultMaxArtifactBytes   = 64 << 20
	maxStateFileBytes         = 64 << 20
	defaultMaxConcurrentAsync = 64
	eventSourceURI            = "/api/v2/gootrjberg/pdf-ua-accessibility"
	cloudEventsSpecVersion    = "1.0"
	devDefaultTenantID        = "dev-tenant"
)

// WithOIDCPrincipal attaches a verified [OIDCPrincipal] to ctx.
func WithOIDCPrincipal(ctx context.Context, principal OIDCPrincipal) context.Context {
	return context.WithValue(ctx, oidcPrincipalCtxKey{}, principal)
}

// OIDCPrincipalFromContext extracts a verified [OIDCPrincipal] from ctx.
func OIDCPrincipalFromContext(ctx context.Context) (OIDCPrincipal, bool) {
	if ctx == nil {
		return OIDCPrincipal{}, false
	}
	p, ok := ctx.Value(oidcPrincipalCtxKey{}).(OIDCPrincipal)
	if !ok || strings.TrimSpace(p.TenantID) == "" {
		return OIDCPrincipal{}, false
	}
	return p, true
}

// NewAuthPolicy builds an [AuthPolicy] with SHA-256 pre-hashed RBAC tokens.
func NewAuthPolicy(mode, rawTokens string) (*AuthPolicy, error) {
	normalizedMode := strings.TrimSpace(mode)
	if normalizedMode == "" {
		normalizedMode = AuthModeLocalRBAC
	}
	switch normalizedMode {
	case AuthModeLocalRBAC, AuthModeOIDC, AuthModePermissiveDev:
	default:
		return nil, fmt.Errorf("unsupported auth mode %q: %w", normalizedMode, ErrInvalidSchema)
	}

	entries, err := parseRBACTokens(rawTokens)
	if err != nil {
		return nil, err
	}

	return &AuthPolicy{
		mode:   normalizedMode,
		tokens: entries,
	}, nil
}

// Authenticate validates caller credentials and required role for the request.
func (p *AuthPolicy) Authenticate(c *echo.Context, requiredRole string) (AuthPrincipal, error) {
	if p == nil {
		return AuthPrincipal{}, ErrUnauthorized
	}

	req := c.Request()
	tenantHeader := strings.TrimSpace(req.Header.Get("X-Tenant-ID"))
	if tenantHeader != "" {
		if err := ValidateTenantID(tenantHeader); err != nil {
			return AuthPrincipal{}, ErrForbidden
		}
	}

	oidcPrincipal, hasOIDC := extractOIDCPrincipal(c)

	switch p.mode {
	case AuthModeOIDC:
		if !hasOIDC {
			return AuthPrincipal{}, ErrUnauthorized
		}
		if err := ValidateTenantID(oidcPrincipal.TenantID); err != nil {
			return AuthPrincipal{}, ErrForbidden
		}
		if tenantHeader != "" && tenantHeader != oidcPrincipal.TenantID {
			return AuthPrincipal{}, ErrForbidden
		}
		if !roleAllows(oidcPrincipal.Role, requiredRole) {
			return AuthPrincipal{}, ErrForbidden
		}
		return AuthPrincipal(oidcPrincipal), nil

	case AuthModeLocalRBAC:
		if hasOIDC {
			if err := ValidateTenantID(oidcPrincipal.TenantID); err != nil {
				return AuthPrincipal{}, ErrForbidden
			}
			if tenantHeader != "" && tenantHeader != oidcPrincipal.TenantID {
				return AuthPrincipal{}, ErrForbidden
			}
			if !roleAllows(oidcPrincipal.Role, requiredRole) {
				return AuthPrincipal{}, ErrForbidden
			}
			return AuthPrincipal(oidcPrincipal), nil
		}

		bearer, ok := extractBearerToken(req.Header.Get("Authorization"))
		if !ok {
			return AuthPrincipal{}, ErrUnauthorized
		}

		entry, matched := p.matchTokenConstantTime(bearer)
		if !matched {
			return AuthPrincipal{}, ErrUnauthorized
		}

		resolvedTenant := entry.tenantID
		if resolvedTenant == "*" {
			if tenantHeader == "" {
				return AuthPrincipal{}, ErrForbidden
			}
			resolvedTenant = tenantHeader
		} else if tenantHeader != "" && tenantHeader != resolvedTenant {
			return AuthPrincipal{}, ErrForbidden
		}

		if err := ValidateTenantID(resolvedTenant); err != nil {
			return AuthPrincipal{}, ErrForbidden
		}
		if !roleAllows(entry.role, requiredRole) {
			return AuthPrincipal{}, ErrForbidden
		}

		return AuthPrincipal{
			Subject:  "rbac:" + resolvedTenant,
			TenantID: resolvedTenant,
			Role:     entry.role,
		}, nil

	case AuthModePermissiveDev:
		if hasOIDC {
			if err := ValidateTenantID(oidcPrincipal.TenantID); err != nil {
				return AuthPrincipal{}, ErrForbidden
			}
			if tenantHeader != "" && tenantHeader != oidcPrincipal.TenantID {
				return AuthPrincipal{}, ErrForbidden
			}
			if !roleAllows(oidcPrincipal.Role, requiredRole) {
				return AuthPrincipal{}, ErrForbidden
			}
			return AuthPrincipal(oidcPrincipal), nil
		}

		if bearer, ok := extractBearerToken(req.Header.Get("Authorization")); ok && len(p.tokens) > 0 {
			entry, matched := p.matchTokenConstantTime(bearer)
			if !matched {
				return AuthPrincipal{}, ErrUnauthorized
			}
			resolvedTenant := entry.tenantID
			if resolvedTenant == "*" {
				resolvedTenant = tenantHeader
			}
			if resolvedTenant == "" {
				resolvedTenant = devDefaultTenantID
			}
			if tenantHeader != "" && entry.tenantID != "*" && tenantHeader != entry.tenantID {
				return AuthPrincipal{}, ErrForbidden
			}
			if !roleAllows(entry.role, requiredRole) {
				return AuthPrincipal{}, ErrForbidden
			}
			return AuthPrincipal{
				Subject:  "rbac:" + resolvedTenant,
				TenantID: resolvedTenant,
				Role:     entry.role,
			}, nil
		}

		resolvedTenant := tenantHeader
		if resolvedTenant == "" {
			resolvedTenant = devDefaultTenantID
		}
		role := strings.TrimSpace(req.Header.Get("X-Tenant-Role"))
		if role == "" {
			role = RoleRenderWrite
		}
		if !roleAllows(role, requiredRole) {
			return AuthPrincipal{}, ErrForbidden
		}
		return AuthPrincipal{
			Subject:  "dev:" + resolvedTenant,
			TenantID: resolvedTenant,
			Role:     role,
		}, nil

	default:
		return AuthPrincipal{}, ErrUnauthorized
	}
}

func (p *AuthPolicy) matchTokenConstantTime(presented string) (rbacTokenEntry, bool) {
	if len(p.tokens) == 0 || presented == "" {
		return rbacTokenEntry{}, false
	}

	presentedHash := sha256.Sum256([]byte(presented))
	matchedIdx := -1
	matchedFlag := 0

	for i := range p.tokens {
		eq := subtle.ConstantTimeCompare(presentedHash[:], p.tokens[i].tokenHash[:])
		matchedIdx = subtle.ConstantTimeSelect(eq, i, matchedIdx)
		matchedFlag = subtle.ConstantTimeSelect(eq, 1, matchedFlag)
	}

	if matchedFlag != 1 || matchedIdx < 0 || matchedIdx >= len(p.tokens) {
		return rbacTokenEntry{}, false
	}
	return p.tokens[matchedIdx], true
}

func extractOIDCPrincipal(c *echo.Context) (OIDCPrincipal, bool) {
	if c == nil {
		return OIDCPrincipal{}, false
	}
	if p, ok := OIDCPrincipalFromContext(c.Request().Context()); ok {
		return p, true
	}
	if tenant, ok := c.Get("oidcTenantID").(string); ok {
		role, _ := c.Get("oidcRole").(string)
		subject, _ := c.Get("oidcSubject").(string)
		if tenant != "" && subject != "" && role != "" {
			return OIDCPrincipal{TenantID: tenant, Subject: subject, Role: role}, true
		}
	}
	if raw := c.Get("oidc_principal"); raw != nil {
		if p, ok := raw.(OIDCPrincipal); ok && strings.TrimSpace(p.TenantID) != "" {
			return p, true
		}
		if p, ok := raw.(*OIDCPrincipal); ok && p != nil && strings.TrimSpace(p.TenantID) != "" {
			return *p, true
		}
	}
	return OIDCPrincipal{}, false
}

func extractBearerToken(headerVal string) (string, bool) {
	scheme, token, ok := strings.Cut(strings.TrimSpace(headerVal), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return "", false
	}
	return token, true
}

func parseRBACTokens(raw string) ([]rbacTokenEntry, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}

	parts := strings.Split(trimmed, ",")
	entries := make([]rbacTokenEntry, 0, len(parts))
	for _, part := range parts {
		item := strings.TrimSpace(part)
		if item == "" {
			continue
		}

		token, tenantID, role, err := splitRBACTokenEntry(item)
		if err != nil {
			return nil, err
		}
		hash := sha256.Sum256([]byte(token))
		for _, other := range entries {
			if other.tokenHash == hash {
				return nil, errors.New("duplicate bearer token")
			}
		}
		entries = append(entries, rbacTokenEntry{
			tokenHash: hash,
			tenantID:  tenantID,
			role:      role,
		})
	}
	return entries, nil
}

func splitRBACTokenEntry(entry string) (string, string, string, error) {
	var prefix, role string
	switch {
	case strings.HasSuffix(entry, ":"+RoleRenderWrite):
		role = RoleRenderWrite
		prefix = strings.TrimSuffix(entry, ":"+RoleRenderWrite)
	case strings.HasSuffix(entry, ":"+RoleRenderRead):
		role = RoleRenderRead
		prefix = strings.TrimSuffix(entry, ":"+RoleRenderRead)
	default:
		lastColon := strings.LastIndex(entry, ":")
		if lastColon <= 0 || lastColon == len(entry)-1 {
			return "", "", "", fmt.Errorf("invalid rbac token entry format: %w", ErrInvalidSchema)
		}
		prefix = entry[:lastColon]
		role = strings.TrimSpace(entry[lastColon+1:])
	}

	tenantColon := strings.LastIndex(prefix, ":")
	if tenantColon <= 0 || tenantColon == len(prefix)-1 {
		return "", "", "", fmt.Errorf("invalid rbac token entry format: %w", ErrInvalidSchema)
	}

	token := strings.TrimSpace(prefix[:tenantColon])
	tenantID := strings.TrimSpace(prefix[tenantColon+1:])
	if token == "" || tenantID == "" || !isValidRole(role) {
		return "", "", "", fmt.Errorf("invalid rbac token fields: %w", ErrInvalidSchema)
	}
	if tenantID != "*" {
		if err := ValidateTenantID(tenantID); err != nil {
			return "", "", "", err
		}
	}
	return token, tenantID, role, nil
}

func isValidRole(role string) bool {
	switch role {
	case RoleRenderRead, RoleRenderWrite, RoleAdmin:
		return true
	default:
		return false
	}
}

func roleAllows(actual, required string) bool {
	switch actual {
	case RoleAdmin:
		return true
	case RoleRenderWrite:
		return required == RoleRenderWrite || required == RoleRenderRead
	case RoleRenderRead:
		return required == RoleRenderRead
	default:
		return false
	}
}

// NewStateStore creates a bounded [StateStore] and loads existing persisted
// records when stateFile is configured.
func NewStateStore(stateFile string, logger *slog.Logger) (*StateStore, error) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	trimmedStateFile := strings.TrimSpace(stateFile)
	if trimmedStateFile != "" && hasPathTraversal(trimmedStateFile) {
		return nil, fmt.Errorf("state_file contains path traversal segments: %w", ErrInvalidSchema)
	}

	s := &StateStore{
		stateFile:      trimmedStateFile,
		maxRecords:     defaultMaxRecords,
		maxArtifactMem: defaultMaxArtifactBytes,
		records:        make(map[string]*StateRecord),
		byIdempotency:  make(map[string]string),
		artifacts:      make(map[string][]byte),
		logger:         logger,
	}

	if s.stateFile != "" {
		if err := s.loadFromDisk(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// Reserve atomically inserts a new [StateRecord] or returns an existing record
// when the tenant idempotency key already exists with a matching payload digest.
func (s *StateStore) Reserve(rec *StateRecord) (*StateRecord, bool, error) {
	if rec == nil {
		return nil, false, fmt.Errorf("state record is nil: %w", ErrInvalidSchema)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	idemKey := idempotencyMapKey(rec.TenantID, rec.IdempotencyKey)
	if existingID, ok := s.byIdempotency[idemKey]; ok {
		if existing, exists := s.records[existingID]; exists {
			if existing.PayloadSHA256 != rec.PayloadSHA256 {
				return nil, false, ErrIdempotencyConflict
			}
			return cloneStateRecord(existing), true, nil
		}
		delete(s.byIdempotency, idemKey)
	}

	var evictedRec *StateRecord
	var evictedOrderIdx int
	if len(s.records) >= s.maxRecords {
		evictedRec, evictedOrderIdx = s.evictOldestTerminalLocked()
		if evictedRec == nil {
			return nil, false, ErrBackpressureSaturated
		}
	}

	stored := cloneStateRecord(rec)
	s.records[stored.ID] = stored
	s.byIdempotency[idemKey] = stored.ID
	s.insertionOrder = append(s.insertionOrder, stored.ID)

	if err := s.persistLocked(); err != nil {
		delete(s.records, stored.ID)
		delete(s.byIdempotency, idemKey)
		s.insertionOrder = s.insertionOrder[:len(s.insertionOrder)-1]
		if evictedRec != nil {
			s.restoreEvictedLocked(evictedRec, evictedOrderIdx)
		}
		return nil, false, fmt.Errorf("persist reserved state record: %w", err)
	}

	return cloneStateRecord(stored), false, nil
}

// Get returns a defensive copy of the [StateRecord] identified by id.
func (s *StateStore) Get(id string) (*StateRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rec, ok := s.records[id]
	if !ok {
		return nil, ErrNotFound
	}
	return cloneStateRecord(rec), nil
}

// Update atomically mutates a [StateRecord] and rolls back on persistence error.
func (s *StateStore) Update(id string, mutate func(rec *StateRecord) error) (*StateRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	current, ok := s.records[id]
	if !ok {
		return nil, ErrNotFound
	}

	candidate := cloneStateRecord(current)
	if err := mutate(candidate); err != nil {
		return nil, err
	}

	s.records[id] = candidate
	if err := s.persistLocked(); err != nil {
		s.records[id] = current
		return nil, fmt.Errorf("persist updated state record: %w", err)
	}

	return cloneStateRecord(candidate), nil
}

// PutArtifact stores remediated PDF bytes under a bounded 64 MiB FIFO budget.
func (s *StateStore) PutArtifact(id string, pdfBytes []byte) {
	if id == "" || len(pdfBytes) == 0 {
		return
	}

	size := int64(len(pdfBytes))
	if size > s.maxArtifactMem {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if prev, exists := s.artifacts[id]; exists {
		s.artifactBytes -= int64(len(prev))
		delete(s.artifacts, id)
		s.removeArtifactOrderLocked(id)
	}

	for s.artifactBytes+size > s.maxArtifactMem && len(s.artifactOrder) > 0 {
		oldestID := s.artifactOrder[0]
		s.artifactOrder = s.artifactOrder[1:]
		if oldest, ok := s.artifacts[oldestID]; ok {
			s.artifactBytes -= int64(len(oldest))
			delete(s.artifacts, oldestID)
		}
	}

	copied := make([]byte, len(pdfBytes))
	copy(copied, pdfBytes)
	s.artifacts[id] = copied
	s.artifactOrder = append(s.artifactOrder, id)
	s.artifactBytes += size
}

// GetArtifact returns a copy of the remediated PDF bytes for id, if present.
func (s *StateStore) GetArtifact(id string) ([]byte, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	data, ok := s.artifacts[id]
	if !ok || len(data) == 0 {
		return nil, false
	}
	out := make([]byte, len(data))
	copy(out, data)
	return out, true
}

func (s *StateStore) evictOldestTerminalLocked() (*StateRecord, int) {
	for i, id := range s.insertionOrder {
		rec, ok := s.records[id]
		if !ok {
			continue
		}
		if isTerminalStatus(rec.Status) {
			delete(s.records, id)
			delete(s.byIdempotency, idempotencyMapKey(rec.TenantID, rec.IdempotencyKey))
			s.insertionOrder = append(s.insertionOrder[:i], s.insertionOrder[i+1:]...)
			return rec, i
		}
	}
	return nil, -1
}

func (s *StateStore) restoreEvictedLocked(rec *StateRecord, idx int) {
	s.records[rec.ID] = rec
	s.byIdempotency[idempotencyMapKey(rec.TenantID, rec.IdempotencyKey)] = rec.ID
	if idx < 0 || idx > len(s.insertionOrder) {
		s.insertionOrder = append(s.insertionOrder, rec.ID)
		return
	}
	s.insertionOrder = append(s.insertionOrder, "")
	copy(s.insertionOrder[idx+1:], s.insertionOrder[idx:])
	s.insertionOrder[idx] = rec.ID
}

func (s *StateStore) removeArtifactOrderLocked(id string) {
	for i, existing := range s.artifactOrder {
		if existing == id {
			s.artifactOrder = append(s.artifactOrder[:i], s.artifactOrder[i+1:]...)
			return
		}
	}
}

func (s *StateStore) loadFromDisk() error {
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

	raw, err := io.ReadAll(io.LimitReader(f, maxStateFileBytes+1))
	if err != nil {
		return fmt.Errorf("read state file: %w", err)
	}
	if len(raw) > maxStateFileBytes {
		return fmt.Errorf("state file exceeds maximum allowed size of %d bytes: %w", maxStateFileBytes, ErrInvalidSchema)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}

	var snap persistedStateSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return fmt.Errorf("decode state snapshot: %w", err)
	}

	now := time.Now().UTC()
	recoveredOrphans := false

	for _, rec := range snap.Records {
		if rec == nil || rec.ID == "" {
			continue
		}
		if err := VerifyAuditChain(rec); err != nil {
			return fmt.Errorf("verify audit chain for record %s: %w", rec.ID, err)
		}
		if !isTerminalStatus(rec.Status) {
			rec.Error = &ErrorEnvelope{
				Code:          ErrorCodeProviderUnavailable,
				Message:       "analysis interrupted by service restart",
				Retryable:     true,
				CorrelationID: rec.CorrelationID,
			}
			if err := TransitionState(rec, StatusFailed, "recovered orphaned in-flight job after restart", now); err != nil {
				return fmt.Errorf("recover orphaned record %s: %w", rec.ID, err)
			}
			recoveredOrphans = true
		}

		stored := cloneStateRecord(rec)
		s.records[stored.ID] = stored
		s.byIdempotency[idempotencyMapKey(stored.TenantID, stored.IdempotencyKey)] = stored.ID
		s.insertionOrder = append(s.insertionOrder, stored.ID)
	}

	if recoveredOrphans {
		if err := s.persistLocked(); err != nil {
			return fmt.Errorf("persist recovered orphan state: %w", err)
		}
	}
	return nil
}

func (s *StateStore) persistLocked() error {
	if s.stateFile == "" {
		return nil
	}

	dir := filepath.Dir(s.stateFile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}

	records := make([]*StateRecord, 0, len(s.insertionOrder))
	for _, id := range s.insertionOrder {
		if rec, ok := s.records[id]; ok {
			records = append(records, rec)
		}
	}

	snap := persistedStateSnapshot{
		Table:   TableNameState,
		SavedAt: time.Now().UTC(),
		Records: records,
	}

	data, err := json.Marshal(snap)
	if err != nil {
		return fmt.Errorf("marshal state snapshot: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".pdfua-state-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary state file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temporary state file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temporary state file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("fsync temporary state file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temporary state file: %w", err)
	}
	if err := os.Rename(tmpPath, s.stateFile); err != nil {
		return fmt.Errorf("atomic rename state file: %w", err)
	}
	cleanup = false
	if dirFile, dirErr := os.Open(dir); dirErr == nil { //nolint:gosec // dir is validated state file directory.
		_ = dirFile.Sync()
		_ = dirFile.Close()
	}
	return nil
}

// NewEventBroker constructs a bounded non-blocking [EventBroker].
func NewEventBroker(bufferSize int) *EventBroker {
	if bufferSize <= 0 {
		bufferSize = EventBufferSize
	}
	return &EventBroker{
		bufferSize:   bufferSize,
		maxHistories: defaultMaxHistories,
		histories:    make(map[string][]CloudEvent),
		closed:       make(map[string]bool),
		subs:         make(map[string]map[uint64]chan CloudEvent),
	}
}

// Publish appends event to the job history and fans it out without blocking.
// When terminal is true, delivery of the terminal event is guaranteed even if
// a subscriber buffer is full, after which subscriber channels are closed.
func (b *EventBroker) Publish(jobID string, event CloudEvent, terminal bool) {
	if b == nil || jobID == "" {
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if _, exists := b.histories[jobID]; !exists {
		if len(b.histories) >= b.maxHistories && len(b.historyOrder) > 0 {
			oldest := b.historyOrder[0]
			b.historyOrder = b.historyOrder[1:]
			delete(b.histories, oldest)
			delete(b.closed, oldest)
		}
		b.historyOrder = append(b.historyOrder, jobID)
	}
	hist := b.histories[jobID]
	if b.bufferSize > 0 && len(hist) >= b.bufferSize {
		hist = hist[len(hist)-b.bufferSize+1:]
	}
	b.histories[jobID] = append(hist, event)

	subscribers := b.subs[jobID]
	for subID, ch := range subscribers {
		if terminal {
			select {
			case ch <- event:
			default:
				select {
				case <-ch:
				default:
				}
				select {
				case ch <- event:
				default:
				}
			}
			close(ch)
			delete(subscribers, subID)
			continue
		}

		select {
		case ch <- event:
		default:
		}
	}

	if terminal {
		b.closed[jobID] = true
		delete(b.subs, jobID)
	}
}

// Subscribe returns any buffered events after lastEventID and a live channel
// for future events until the job reaches a terminal state.
func (b *EventBroker) Subscribe(jobID, lastEventID string) ([]CloudEvent, <-chan CloudEvent, bool, func()) {
	if b == nil {
		return nil, nil, true, func() {}
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	history := b.histories[jobID]
	startIdx := 0
	if lastEventID != "" {
		for i, ev := range history {
			if ev.ID == lastEventID {
				startIdx = i + 1
				break
			}
		}
	}

	var backlog []CloudEvent
	if startIdx < len(history) {
		backlog = make([]CloudEvent, len(history)-startIdx)
		copy(backlog, history[startIdx:])
	}

	if b.closed[jobID] {
		return backlog, nil, true, func() {}
	}

	b.nextSubID++
	subID := b.nextSubID
	ch := make(chan CloudEvent, b.bufferSize)
	if b.subs[jobID] == nil {
		b.subs[jobID] = make(map[uint64]chan CloudEvent)
	}
	b.subs[jobID][subID] = ch

	cancel := func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if jobSubs, ok := b.subs[jobID]; ok {
			if existing, exists := jobSubs[subID]; exists {
				delete(jobSubs, subID)
				close(existing)
			}
			if len(jobSubs) == 0 {
				delete(b.subs, jobID)
			}
		}
	}

	return backlog, ch, false, cancel
}

// NewService creates a [Service] wired with OpenTelemetry metrics and bounded
// asynchronous worker concurrency.
func NewService(
	adapter *ResilientAdapter,
	store *StateStore,
	broker *EventBroker,
	auth *AuthPolicy,
	logger *slog.Logger,
) *Service {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if broker == nil {
		broker = NewEventBroker(EventBufferSize)
	}

	meter := gotenberg.Meter()
	reqCounter, _ := meter.Int64Counter(
		"gotenberg.pdf_ua_accessibility.requests",
		metric.WithDescription("Total PDF/UA accessibility analysis requests"),
	)
	fallbackCounter, _ := meter.Int64Counter(
		"gotenberg.pdf_ua_accessibility.fallbacks",
		metric.WithDescription("Total PDF/UA accessibility degraded heuristic fallbacks"),
	)
	durationHist, _ := meter.Float64Histogram(
		"gotenberg.pdf_ua_accessibility.duration",
		metric.WithDescription("PDF/UA accessibility analysis duration"),
		metric.WithUnit("s"),
	)
	scoreHist, _ := meter.Float64Histogram(
		"gotenberg.pdf_ua_accessibility.compliance_score",
		metric.WithDescription("PDF/UA accessibility compliance score distribution"),
	)

	return &Service{
		adapter:         adapter,
		store:           store,
		broker:          broker,
		auth:            auth,
		logger:          logger,
		asyncSem:        make(chan struct{}, defaultMaxConcurrentAsync),
		reqCounter:      reqCounter,
		fallbackCounter: fallbackCounter,
		durationHist:    durationHist,
		scoreHist:       scoreHist,
	}
}

// ActiveAsyncJobs returns the number of currently executing async analysis jobs.
func (s *Service) ActiveAsyncJobs() int64 {
	if s == nil {
		return 0
	}
	return s.activeAsync.Load()
}

// Shutdown waits for in-flight async jobs to finish or until ctx expires.
func (s *Service) Shutdown(ctx context.Context) error {
	if s == nil {
		return nil
	}
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("shutdown pdf/ua service: %w", ctx.Err())
	}
}

// HandleCreate handles POST /api/v2/gootrjberg/pdf-ua-accessibility for sync,
// async, and inline SSE analysis requests.
func (s *Service) HandleCreate(c *echo.Context) error {
	ctx := c.Request().Context()
	corrID := correlationIDFromContext(c)

	principal, err := s.auth.Authenticate(c, RoleRenderWrite)
	if err != nil {
		return writeAuthError(c, err, corrID)
	}

	idempotencyKey := strings.TrimSpace(c.Request().Header.Get("Idempotency-Key"))
	if err := ValidateIdempotencyKey(idempotencyKey); err != nil {
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrorEnvelope{
			Code:          ErrorCodeValidationFailed,
			Message:       "Idempotency-Key header is required and must be a valid identifier",
			Retryable:     false,
			CorrelationID: corrID,
		})
	}

	limitedBody := http.MaxBytesReader(c.Response(), c.Request().Body, MaxPayloadBytes)
	rawBody, err := io.ReadAll(limitedBody)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return writeErrorEnvelope(c, http.StatusRequestEntityTooLarge, ErrorEnvelope{
				Code:          ErrorCodeValidationFailed,
				Message:       fmt.Sprintf("request payload exceeds maximum allowed size of %d bytes", MaxPayloadBytes),
				Retryable:     false,
				CorrelationID: corrID,
			})
		}
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrorEnvelope{
			Code:          ErrorCodeValidationFailed,
			Message:       "failed to read request body",
			Retryable:     false,
			CorrelationID: corrID,
		})
	}

	var req AnalysisRequest
	dec := json.NewDecoder(bytes.NewReader(rawBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || !errors.Is(dec.Decode(new(any)), io.EOF) {
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrorEnvelope{
			Code:          ErrorCodeValidationFailed,
			Message:       "invalid JSON request payload",
			Retryable:     false,
			CorrelationID: corrID,
		})
	}

	pdfBytes, err := req.NormalizeAndValidate()
	if err != nil {
		switch {
		case errors.Is(err, ErrSSRFBlocked):
			return writeErrorEnvelope(c, http.StatusForbidden, ErrorEnvelope{
				Code:          ErrorCodeSSRFBlocked,
				Message:       "webhook_url is not permitted by outbound security policy",
				Retryable:     false,
				CorrelationID: corrID,
			})
		case errors.Is(err, ErrInvalidPDF):
			return writeErrorEnvelope(c, http.StatusUnprocessableEntity, ErrorEnvelope{
				Code:          ErrorCodeValidationFailed,
				Message:       "pdf_base64 must contain a valid PDF document",
				Retryable:     false,
				CorrelationID: corrID,
			})
		default:
			return writeErrorEnvelope(c, http.StatusBadRequest, ErrorEnvelope{
				Code:          ErrorCodeValidationFailed,
				Message:       err.Error(),
				Retryable:     false,
				CorrelationID: corrID,
			})
		}
	}

	if req.WebhookURL != "" {
		if err := s.adapter.ValidateWebhookURL(ctx, req.WebhookURL); err != nil {
			return writeErrorEnvelope(c, http.StatusForbidden, ErrorEnvelope{
				Code:          ErrorCodeSSRFBlocked,
				Message:       "webhook_url is not permitted by outbound security policy",
				Retryable:     false,
				CorrelationID: corrID,
			})
		}
	}

	pdfDigest := sha256.Sum256(pdfBytes)
	pdfSHA256 := hex.EncodeToString(pdfDigest[:])
	payloadSHA256 := computeCanonicalPayloadSHA256(req, pdfSHA256)
	redactedWebhook := ""
	if req.WebhookURL != "" {
		redactedWebhook = gotenberg.RedactURL(req.WebhookURL)
	}

	summaryBytes, _ := json.Marshal(compactPayloadSummary{
		SchemaVersion:      req.SchemaVersion,
		Filename:           req.Filename,
		Options:            req.Options,
		Async:              req.Async,
		WebhookURLRedacted: redactedWebhook,
		PDFBytes:           len(pdfBytes),
		PDFSHA256:          pdfSHA256,
	})

	now := time.Now().UTC()
	rec := &StateRecord{
		ID:                 uuid.NewString(),
		TenantID:           principal.TenantID,
		IdempotencyKey:     idempotencyKey,
		Filename:           req.Filename,
		Profile:            req.Options.Profile,
		WebhookURLRedacted: redactedWebhook,
		PayloadJSON:        summaryBytes,
		PayloadSHA256:      payloadSHA256,
		PDFSHA256:          pdfSHA256,
		CorrelationID:      corrID,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	if err := TransitionState(rec, StatusPending, "analysis request accepted", now); err != nil {
		return writeErrorEnvelope(c, http.StatusInternalServerError, ErrorEnvelope{
			Code:          ErrorCodeProviderUnavailable,
			Message:       "failed to initialize analysis state",
			Retryable:     true,
			CorrelationID: corrID,
		})
	}

	stored, replayed, err := s.store.Reserve(rec)
	if err != nil {
		switch {
		case errors.Is(err, ErrIdempotencyConflict):
			return writeErrorEnvelope(c, http.StatusConflict, ErrorEnvelope{
				Code:          ErrorCodeConflict,
				Message:       "Idempotency-Key was already used with a different payload",
				Retryable:     false,
				CorrelationID: corrID,
			})
		case errors.Is(err, ErrBackpressureSaturated):
			return writeErrorEnvelope(c, http.StatusTooManyRequests, ErrorEnvelope{
				Code:          ErrorCodeBackpressure,
				Message:       "analysis state capacity is saturated; retry later",
				Retryable:     true,
				CorrelationID: corrID,
			})
		default:
			return writeErrorEnvelope(c, http.StatusInternalServerError, ErrorEnvelope{
				Code:          ErrorCodeProviderUnavailable,
				Message:       "failed to reserve analysis job",
				Retryable:     true,
				CorrelationID: corrID,
			})
		}
	}

	if replayed {
		c.Response().Header().Set("X-Idempotency-Replayed", "true")
		if stored.Status == StatusFailed && stored.Error != nil {
			return writeErrorEnvelope(c, httpStatusForErrorCode(stored.Error.Code), *stored.Error)
		}
		return c.JSON(http.StatusOK, buildCreateResponse(c, stored))
	}

	s.publishLifecycleEvent(stored, 5, false)

	acceptsSSE := strings.Contains(strings.ToLower(c.Request().Header.Get("Accept")), "text/event-stream")
	if acceptsSSE {
		if !s.tryLaunchAsync(ctx, stored.ID, req, pdfBytes, corrID) {
			env := ErrorEnvelope{
				Code:          ErrorCodeBackpressure,
				Message:       "async analysis concurrency limit reached; retry later",
				Retryable:     true,
				CorrelationID: corrID,
			}
			s.failRecord(stored.ID, env, "backpressure concurrency limit reached")
			return writeErrorEnvelope(c, http.StatusTooManyRequests, env)
		}
		return s.streamEvents(c, stored)
	}

	if req.Async {
		if !s.tryLaunchAsync(ctx, stored.ID, req, pdfBytes, corrID) {
			env := ErrorEnvelope{
				Code:          ErrorCodeBackpressure,
				Message:       "async analysis concurrency limit reached; retry later",
				Retryable:     true,
				CorrelationID: corrID,
			}
			s.failRecord(stored.ID, env, "backpressure concurrency limit reached")
			return writeErrorEnvelope(c, http.StatusTooManyRequests, env)
		}
		return c.JSON(http.StatusAccepted, buildCreateResponse(c, stored))
	}

	syncCtx, cancel := context.WithTimeout(ctx, s.adapter.SyncTimeout())
	defer cancel()

	finalRec := s.executeAnalysis(syncCtx, stored.ID, req, pdfBytes, corrID)
	if finalRec == nil {
		return writeErrorEnvelope(c, http.StatusInternalServerError, ErrorEnvelope{
			Code:          ErrorCodeProviderUnavailable,
			Message:       "analysis failed unexpectedly",
			Retryable:     true,
			CorrelationID: corrID,
		})
	}
	if finalRec.Status == StatusFailed && finalRec.Error != nil {
		return writeErrorEnvelope(c, httpStatusForErrorCode(finalRec.Error.Code), *finalRec.Error)
	}

	return c.JSON(http.StatusOK, buildCreateResponse(c, finalRec))
}

// HandleGet handles GET /api/v2/gootrjberg/pdf-ua-accessibility/:id.
func (s *Service) HandleGet(c *echo.Context) error {
	corrID := correlationIDFromContext(c)
	rec, err := s.authorizeAndLoadRecord(c, RoleRenderRead, corrID)
	if err != nil || rec == nil {
		return err
	}
	return c.JSON(http.StatusOK, rec)
}

// HandleReport handles GET /api/v2/gootrjberg/pdf-ua-accessibility/:id/report.
func (s *Service) HandleReport(c *echo.Context) error {
	corrID := correlationIDFromContext(c)
	rec, err := s.authorizeAndLoadRecord(c, RoleRenderRead, corrID)
	if err != nil || rec == nil {
		return err
	}

	if rec.Status == StatusFailed {
		return writeErrorEnvelope(c, http.StatusConflict, ErrorEnvelope{
			Code:          ErrorCodeConflict,
			Message:       "analysis failed; no accessibility report is available",
			Retryable:     false,
			CorrelationID: corrID,
		})
	}
	if rec.Report == nil {
		return writeErrorEnvelope(c, http.StatusConflict, ErrorEnvelope{
			Code:          ErrorCodeConflict,
			Message:       "accessibility report is not ready yet",
			Retryable:     true,
			CorrelationID: corrID,
		})
	}

	return c.JSON(http.StatusOK, rec.Report)
}

// HandleEvents handles GET /api/v2/gootrjberg/pdf-ua-accessibility/:id/events.
func (s *Service) HandleEvents(c *echo.Context) error {
	corrID := correlationIDFromContext(c)
	rec, err := s.authorizeAndLoadRecord(c, RoleRenderRead, corrID)
	if err != nil || rec == nil {
		return err
	}
	return s.streamEvents(c, rec)
}

// HandleArtifact handles GET /api/v2/gootrjberg/pdf-ua-accessibility/:id/artifact.
func (s *Service) HandleArtifact(c *echo.Context) error {
	corrID := correlationIDFromContext(c)
	rec, err := s.authorizeAndLoadRecord(c, RoleRenderRead, corrID)
	if err != nil || rec == nil {
		return err
	}

	if rec.Status == StatusFailed {
		return writeErrorEnvelope(c, http.StatusConflict, ErrorEnvelope{
			Code:          ErrorCodeConflict,
			Message:       "analysis failed; no remediated artifact is available",
			Retryable:     false,
			CorrelationID: corrID,
		})
	}
	if !isTerminalStatus(rec.Status) {
		return writeErrorEnvelope(c, http.StatusConflict, ErrorEnvelope{
			Code:          ErrorCodeConflict,
			Message:       "remediated artifact is not ready yet",
			Retryable:     true,
			CorrelationID: corrID,
		})
	}
	if !rec.HasRemediatedArtifact {
		return writeErrorEnvelope(c, http.StatusNotFound, ErrorEnvelope{
			Code:          ErrorCodeNotFound,
			Message:       "no remediated PDF artifact exists for this job",
			Retryable:     false,
			CorrelationID: corrID,
		})
	}

	artifactBytes, ok := s.store.GetArtifact(rec.ID)
	if !ok {
		return writeErrorEnvelope(c, http.StatusNotFound, ErrorEnvelope{
			Code:          ErrorCodeNotFound,
			Message:       "remediated PDF artifact is no longer retained in memory",
			Retryable:     false,
			CorrelationID: corrID,
		})
	}

	c.Response().Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", rec.Filename))
	c.Response().Header().Set("X-Content-SHA256", rec.RemediatedPDFSHA256)
	return c.Blob(http.StatusOK, "application/pdf", artifactBytes)
}

func (s *Service) authorizeAndLoadRecord(c *echo.Context, requiredRole, corrID string) (*StateRecord, error) {
	principal, err := s.auth.Authenticate(c, requiredRole)
	if err != nil {
		return nil, writeAuthError(c, err, corrID)
	}

	id := strings.TrimSpace(c.Param("id"))
	if err := ValidateSafeIdentifier("id", id, MaxIdempotencyKeyLen); err != nil {
		return nil, writeErrorEnvelope(c, http.StatusBadRequest, ErrorEnvelope{
			Code:          ErrorCodeValidationFailed,
			Message:       "invalid job id parameter",
			Retryable:     false,
			CorrelationID: corrID,
		})
	}

	rec, err := s.store.Get(id)
	if err != nil {
		return nil, writeErrorEnvelope(c, http.StatusNotFound, ErrorEnvelope{
			Code:          ErrorCodeNotFound,
			Message:       "analysis job not found",
			Retryable:     false,
			CorrelationID: corrID,
		})
	}

	if rec.TenantID != principal.TenantID {
		return nil, writeErrorEnvelope(c, http.StatusForbidden, ErrorEnvelope{
			Code:          ErrorCodeForbidden,
			Message:       "access to the requested tenant resource is forbidden",
			Retryable:     false,
			CorrelationID: corrID,
		})
	}

	return rec, nil
}

func (s *Service) tryLaunchAsync(
	parentCtx context.Context,
	jobID string,
	req AnalysisRequest,
	pdfBytes []byte,
	corrID string,
) bool {
	select {
	case s.asyncSem <- struct{}{}:
	default:
		return false
	}

	s.activeAsync.Add(1)
	s.wg.Add(1)

	go func() {
		defer func() {
			<-s.asyncSem
			s.activeAsync.Add(-1)
			s.wg.Done()
		}()

		asyncCtx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), DefaultMediaPDFTimeout)
		defer cancel()
		_ = s.executeAnalysis(asyncCtx, jobID, req, pdfBytes, corrID)
	}()
	return true
}

func (s *Service) executeAnalysis(
	ctx context.Context,
	jobID string,
	req AnalysisRequest,
	pdfBytes []byte,
	corrID string,
) *StateRecord {
	start := time.Now()

	validated, err := s.store.Update(jobID, func(rec *StateRecord) error {
		return TransitionState(rec, StatusValidated, "request schema and PDF payload validated", time.Now().UTC())
	})
	if err != nil {
		return nil
	}
	s.publishLifecycleEvent(validated, 20, false)

	analyzing, err := s.store.Update(jobID, func(rec *StateRecord) error {
		return TransitionState(rec, StatusAnalyzing, "executing PDF/UA accessibility analysis", time.Now().UTC())
	})
	if err != nil {
		return validated
	}
	s.publishLifecycleEvent(analyzing, 50, false)

	report, remediatedBytes, degradedFallback, err := s.adapter.Analyze(ctx, s.logger, pdfBytes, req.Options)
	if err != nil {
		env := mapAnalysisError(err, corrID)
		failed := s.failRecord(jobID, env, "analysis execution failed")
		s.recordMetrics(ctx, StatusFailed, degradedFallback, 0, time.Since(start))
		if req.WebhookURL != "" && failed != nil {
			s.dispatchCallback(ctx, failed, req.WebhookURL, corrID)
		}
		return failed
	}

	if err := ValidateReportSchema(report); err != nil {
		env := ErrorEnvelope{
			Code:          ErrorCodeValidationFailed,
			Message:       "generated accessibility report failed schema validation",
			Retryable:     false,
			CorrelationID: corrID,
		}
		failed := s.failRecord(jobID, env, "report schema validation failed")
		s.recordMetrics(ctx, StatusFailed, degradedFallback, 0, time.Since(start))
		return failed
	}

	scoring, err := s.store.Update(jobID, func(rec *StateRecord) error {
		return TransitionState(rec, StatusScoring, "calibrating accessibility confidence and score", time.Now().UTC())
	})
	if err != nil {
		return analyzing
	}
	s.publishLifecycleEvent(scoring, 80, false)

	var remediatedSHA string
	if len(remediatedBytes) > 0 {
		sum := sha256.Sum256(remediatedBytes)
		remediatedSHA = hex.EncodeToString(sum[:])
		s.store.PutArtifact(jobID, remediatedBytes)
	}

	finalStatus := StatusCompleted
	finalDetail := "pdf/ua accessibility analysis completed"
	if degradedFallback {
		finalStatus = StatusDegradedFallback
		finalDetail = "pdf/ua accessibility analysis completed via degraded heuristic fallback"
	}

	finalRec, err := s.store.Update(jobID, func(rec *StateRecord) error {
		rec.Report = report
		rec.DegradedFallbackUsed = degradedFallback
		if len(remediatedBytes) > 0 {
			rec.HasRemediatedArtifact = true
			rec.RemediatedPDFBytes = len(remediatedBytes)
			rec.RemediatedPDFSHA256 = remediatedSHA
		}
		return TransitionState(rec, finalStatus, finalDetail, time.Now().UTC())
	})
	if err != nil {
		return scoring
	}

	terminalEvent := buildCloudEvent(finalRec, 100)
	s.broker.Publish(finalRec.ID, terminalEvent, true)
	s.recordMetrics(ctx, finalRec.Status, degradedFallback, report.Score, time.Since(start))

	if req.WebhookURL != "" {
		s.dispatchCallback(ctx, finalRec, req.WebhookURL, corrID)
		if refreshed, getErr := s.store.Get(jobID); getErr == nil {
			finalRec = refreshed
		}
	}

	return finalRec
}

func (s *Service) failRecord(jobID string, env ErrorEnvelope, detail string) *StateRecord {
	failed, err := s.store.Update(jobID, func(rec *StateRecord) error {
		rec.Error = &env
		if isTerminalStatus(rec.Status) {
			return nil
		}
		return TransitionState(rec, StatusFailed, detail, time.Now().UTC())
	})
	if err != nil {
		return nil
	}
	s.publishLifecycleEvent(failed, 100, true)
	return failed
}

func (s *Service) dispatchCallback(ctx context.Context, rec *StateRecord, webhookURL, corrID string) {
	if s.adapter == nil || s.adapter.Dispatcher() == nil {
		return
	}
	event := buildCloudEvent(rec, 100)
	statusCode, err := s.adapter.Dispatcher().Dispatch(ctx, s.logger, webhookURL, corrID, event)
	delivered := err == nil && statusCode >= http.StatusOK && statusCode < http.StatusMultipleChoices
	if err != nil {
		s.logger.WarnContext(ctx, "webhook callback delivery failed",
			slog.String("job_id", rec.ID),
			slog.String("webhook_url", gotenberg.RedactURL(webhookURL)),
			slog.Any("error", err),
		)
	}
	_, _ = s.store.Update(rec.ID, func(target *StateRecord) error {
		target.WebhookDelivered = delivered
		target.WebhookHTTPStatus = statusCode
		return nil
	})
}

func (s *Service) publishLifecycleEvent(rec *StateRecord, progress int, terminal bool) {
	if rec == nil || s.broker == nil {
		return
	}
	s.broker.Publish(rec.ID, buildCloudEvent(rec, progress), terminal)
}

func (s *Service) streamEvents(c *echo.Context, rec *StateRecord) error {
	rc := http.NewResponseController(c.Response())
	_ = rc.SetWriteDeadline(time.Time{})

	lastEventID := strings.TrimSpace(c.Request().Header.Get("Last-Event-ID"))
	backlog, ch, alreadyClosed, cancel := s.broker.Subscribe(rec.ID, lastEventID)
	defer cancel()

	// Do not wait on a live channel for an already-terminal record (including post-restart records).
	if isTerminalStatus(rec.Status) {
		cancel()
		ch = nil
		alreadyClosed = true
		// The store commits before the broker publishes. Preserve buffered
		// progress, then supply the durable result if publication is pending
		// or history was evicted. Never resend an acknowledged final event.
		final := buildCloudEvent(rec, 100)
		if lastEventID == final.ID {
			backlog = nil
		} else if len(backlog) == 0 || !isTerminalStatus(backlog[len(backlog)-1].Status) {
			backlog = append(backlog, final)
		}
	}

	hdr := c.Response().Header()
	hdr.Set("Content-Type", "text/event-stream")
	hdr.Set("Cache-Control", "no-cache")
	hdr.Set("Connection", "keep-alive")
	hdr.Set("X-Accel-Buffering", "no")
	c.Response().WriteHeader(http.StatusOK)
	_ = rc.Flush()

	for _, ev := range backlog {
		if err := writeSSEFrame(c.Response(), rc, ev); err != nil {
			return nil
		}
		if isTerminalStatus(ev.Status) {
			return nil
		}
	}

	if alreadyClosed || ch == nil {
		return nil
	}

	reqCtx := c.Request().Context()
	for {
		select {
		case <-reqCtx.Done():
			return nil
		case ev, ok := <-ch:
			if !ok {
				return nil
			}
			if err := writeSSEFrame(c.Response(), rc, ev); err != nil {
				return nil
			}
			if isTerminalStatus(ev.Status) {
				return nil
			}
		}
	}
}

func (s *Service) recordMetrics(
	ctx context.Context,
	status AnalysisStatus,
	degradedFallback bool,
	score float64,
	elapsed time.Duration,
) {
	attrs := metric.WithAttributes(attribute.String("gotenberg.pdf_ua_accessibility.status", string(status)))
	if s.reqCounter != nil {
		s.reqCounter.Add(ctx, 1, attrs)
	}
	if degradedFallback && s.fallbackCounter != nil {
		s.fallbackCounter.Add(ctx, 1)
	}
	if s.durationHist != nil {
		s.durationHist.Record(ctx, elapsed.Seconds(), attrs)
	}
	if status != StatusFailed && s.scoreHist != nil {
		s.scoreHist.Record(ctx, score, attrs)
	}
}

func writeSSEFrame(w http.ResponseWriter, rc *http.ResponseController, ev CloudEvent) error {
	payload, err := json.Marshal(ev)
	if err != nil {
		return fmt.Errorf("marshal sse cloud event: %w", err)
	}
	if _, err := fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", ev.ID, ev.Type, payload); err != nil {
		return fmt.Errorf("write sse frame: %w", err)
	}
	_ = rc.Flush()
	return nil
}

func buildCloudEvent(rec *StateRecord, progress int) CloudEvent {
	ev := CloudEvent{
		SpecVersion:          cloudEventsSpecVersion,
		Type:                 EventTypeV1,
		Source:               eventSourceURI,
		ID:                   fmt.Sprintf("%s-%d", rec.ID, rec.StepCount),
		Time:                 rec.UpdatedAt.UTC(),
		Subject:              rec.ID,
		TenantID:             rec.TenantID,
		CorrelationID:        rec.CorrelationID,
		Status:               rec.Status,
		Progress:             progress,
		AuditChecksum:        rec.AuditChecksum,
		DegradedFallbackUsed: rec.DegradedFallbackUsed,
		Data: map[string]any{
			"job_id":     rec.ID,
			"status":     rec.Status,
			"step_count": rec.StepCount,
			"profile":    rec.Profile,
		},
	}
	if rec.Report != nil {
		ev.Score = rec.Report.Score
		ev.Compliant = rec.Report.Compliant
		ev.Data["score"] = rec.Report.Score
		ev.Data["compliant"] = rec.Report.Compliant
		ev.Data["model_source"] = rec.Report.ModelSource
	}
	if rec.Error != nil {
		ev.Data["error_code"] = rec.Error.Code
		ev.Data["error_message"] = rec.Error.Message
	}
	return ev
}

func buildCreateResponse(c *echo.Context, rec *StateRecord) CreateAnalysisResponse {
	root, _ := c.Get("rootPath").(string)
	base := strings.TrimRight(root, "/") + fmt.Sprintf("%s/%s", apiBasePath, rec.ID)
	return CreateAnalysisResponse{
		StateRecord: *rec,
		ReportURL:   base + "/report",
		EventsURL:   base + "/events",
		ArtifactURL: base + "/artifact",
	}
}

func writeAuthError(c *echo.Context, err error, corrID string) error {
	if errors.Is(err, ErrForbidden) {
		return writeErrorEnvelope(c, http.StatusForbidden, ErrorEnvelope{
			Code:          ErrorCodeForbidden,
			Message:       "insufficient permissions for the requested resource",
			Retryable:     false,
			CorrelationID: corrID,
		})
	}
	return writeErrorEnvelope(c, http.StatusUnauthorized, ErrorEnvelope{
		Code:          ErrorCodeUnauthorized,
		Message:       "valid authentication credentials are required",
		Retryable:     false,
		CorrelationID: corrID,
	})
}

func writeErrorEnvelope(c *echo.Context, status int, env ErrorEnvelope) error {
	if status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable {
		c.Response().Header().Set("Retry-After", "5")
	}
	return c.JSON(status, env)
}

func mapAnalysisError(err error, corrID string) ErrorEnvelope {
	var providerErr *ProviderUnavailableError
	switch {
	case errors.Is(err, ErrSSRFBlocked):
		return ErrorEnvelope{
			Code:          ErrorCodeSSRFBlocked,
			Message:       "outbound request blocked by security policy",
			Retryable:     false,
			CorrelationID: corrID,
		}
	case errors.Is(err, ErrInvalidPDF), errors.Is(err, ErrInvalidSchema):
		return ErrorEnvelope{
			Code:          ErrorCodeValidationFailed,
			Message:       "invalid PDF input or schema",
			Retryable:     false,
			CorrelationID: corrID,
		}
	case errors.Is(err, ErrBackpressureSaturated):
		return ErrorEnvelope{
			Code:          ErrorCodeBackpressure,
			Message:       "processing capacity saturated; retry later",
			Retryable:     true,
			CorrelationID: corrID,
		}
	case errors.As(err, &providerErr), errors.Is(err, ErrCircuitOpen), errors.Is(err, context.DeadlineExceeded):
		return ErrorEnvelope{
			Code:          ErrorCodeProviderUnavailable,
			Message:       "accessibility enrichment provider is currently unavailable",
			Retryable:     true,
			CorrelationID: corrID,
		}
	default:
		return ErrorEnvelope{
			Code:          ErrorCodeProviderUnavailable,
			Message:       "accessibility analysis failed",
			Retryable:     true,
			CorrelationID: corrID,
		}
	}
}

func httpStatusForErrorCode(code string) int {
	switch code {
	case ErrorCodeSSRFBlocked, ErrorCodeForbidden:
		return http.StatusForbidden
	case ErrorCodeUnauthorized:
		return http.StatusUnauthorized
	case ErrorCodeValidationFailed:
		return http.StatusUnprocessableEntity
	case ErrorCodeBackpressure:
		return http.StatusTooManyRequests
	case ErrorCodeProviderUnavailable:
		return http.StatusServiceUnavailable
	case ErrorCodeConflict:
		return http.StatusConflict
	case ErrorCodeNotFound:
		return http.StatusNotFound
	default:
		return http.StatusBadGateway
	}
}

func correlationIDFromContext(c *echo.Context) string {
	if c == nil {
		return uuid.NewString()
	}
	if raw := c.Get("trace"); raw != nil {
		if traceID, ok := raw.(string); ok && strings.TrimSpace(traceID) != "" {
			return strings.TrimSpace(traceID)
		}
	}
	if hdr := strings.TrimSpace(c.Request().Header.Get("Gotenberg-Trace")); hdr != "" {
		return hdr
	}
	return uuid.NewString()
}

func computeCanonicalPayloadSHA256(req AnalysisRequest, pdfSHA256 string) string {
	canonical := struct {
		SchemaVersion string            `json:"schema_version"`
		Filename      string            `json:"filename"`
		PDFSHA256     string            `json:"pdf_sha256"`
		Options       AnalysisOptions   `json:"options"`
		WebhookURL    string            `json:"webhook_url"`
		Async         bool              `json:"async"`
		Metadata      map[string]string `json:"metadata,omitempty"`
	}{
		SchemaVersion: req.SchemaVersion,
		Filename:      req.Filename,
		PDFSHA256:     pdfSHA256,
		Options:       req.Options,
		WebhookURL:    req.WebhookURL,
		Async:         req.Async,
		Metadata:      req.Metadata,
	}
	encoded, _ := json.Marshal(canonical)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func idempotencyMapKey(tenantID, idempotencyKey string) string {
	return tenantID + "\x00" + idempotencyKey
}

func isTerminalStatus(status AnalysisStatus) bool {
	return status == StatusCompleted || status == StatusDegradedFallback || status == StatusFailed
}

func cloneStateRecord(src *StateRecord) *StateRecord {
	if src == nil {
		return nil
	}
	cp := *src
	if len(src.PayloadJSON) > 0 {
		cp.PayloadJSON = make(json.RawMessage, len(src.PayloadJSON))
		copy(cp.PayloadJSON, src.PayloadJSON)
	}
	if len(src.Checkpoints) > 0 {
		cp.Checkpoints = make([]StateCheckpoint, len(src.Checkpoints))
		copy(cp.Checkpoints, src.Checkpoints)
	}
	if src.Error != nil {
		errCopy := *src.Error
		cp.Error = &errCopy
	}
	if src.Report != nil {
		repCopy := *src.Report
		if len(src.Report.Findings) > 0 {
			repCopy.Findings = make([]AccessibilityFinding, len(src.Report.Findings))
			copy(repCopy.Findings, src.Report.Findings)
		}
		cp.Report = &repCopy
	}
	return &cp
}

func hasPathTraversal(p string) bool {
	if strings.Contains(p, "..") {
		if slices.Contains(strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }), "..") {
			return true
		}
	}
	return false
}
