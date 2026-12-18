package libreoffice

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
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/metadata"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/gotenberg"
	libreofficeapi "github.com/rejoansardar23/gootrjberg/v9/pkg/modules/libreoffice/api"
)

// AuthMode selects how incoming requests are authenticated and authorized.
type AuthMode string

// OIDCPrincipal represents a verified caller identity from OIDC or RBAC.
type OIDCPrincipal struct {
	Subject  string
	TenantID string
	Role     string
}

// AuthPolicy enforces constant-time RBAC token matching and OIDC fail-closed
// authorization for HTTP and gRPC endpoints.
type AuthPolicy struct {
	mode   AuthMode
	tokens []rbacTokenEntry
}

// StateStore maintains bounded, tenant-isolated conversion job records with
// canonical idempotency deduplication, bounded artifact memory, and optional
// atomic disk persistence.
type StateStore struct {
	mu               sync.RWMutex
	stateFile        string
	maxRecords       int
	maxArtifactBytes int64
	artifactBytes    int64
	records          map[string]*StateRecord
	artifacts        map[string][]byte
	artifactOrder    []string
	idempotency      map[string]string
	order            []string
}

// EventBroker fans out CloudEvents per job with bounded history retention and
// guaranteed terminal event delivery.
type EventBroker struct {
	mu           sync.Mutex
	maxHistories int
	histories    map[string][]CloudEvent
	closed       map[string]bool
	historyOrder []string
	subscribers  map[string]map[chan CloudEvent]struct{}
}

// ServiceConfig aggregates dependencies required by [Service].
type ServiceConfig struct {
	Store        *StateStore
	Adapter      *ResilientAdapter
	Backpressure *BackpressureController
	Cache        *DeterministicCache
	Broker       *EventBroker
	Auth         *AuthPolicy
	Logger       *slog.Logger
}

// Service orchestrates Office-to-PDF v2 HTTP, SSE, and gRPC bidirectional
// streaming workflows.
type Service struct {
	store        *StateStore
	adapter      *ResilientAdapter
	backpressure *BackpressureController
	cache        *DeterministicCache
	broker       *EventBroker
	auth         *AuthPolicy
	logger       *slog.Logger

	ctx        context.Context
	cancel     context.CancelFunc
	asyncWG    sync.WaitGroup
	asyncCount atomic.Int64

	requestsCounter  metric.Int64Counter
	fallbacksCounter metric.Int64Counter
	cacheHitsCounter metric.Int64Counter
	durationHist     metric.Float64Histogram
}

type oidcContextKey struct{}

type rbacTokenEntry struct {
	tokenHash [sha256.Size]byte
	tenantID  string
	role      string
}

type persistedStateSnapshot struct {
	Table   string         `json:"table"`
	Records []*StateRecord `json:"records"`
}

type compactPayloadSummary struct {
	SchemaVersion string `json:"schema_version"`
	DocumentCount int    `json:"document_count"`
	Merge         bool   `json:"merge"`
	Async         bool   `json:"async"`
	PDFProfile    string `json:"pdf_profile"`
}

type asyncCreateResponse struct {
	*StateRecord
	EventsURL   string `json:"events_url"`
	ArtifactURL string `json:"artifact_url"`
}

type grpcJSONCodec struct{}

type grpcLibreOfficeServer interface {
	StreamConvert(grpc.ServerStream) error
}

// Authentication modes, gRPC descriptors, and service capacity defaults.
const (
	// AuthModeLocalRBAC authenticates requests using pre-hashed static tokens.
	AuthModeLocalRBAC AuthMode = "local-rbac"
	// AuthModeOIDC requires a verified OIDC principal or matching token.
	AuthModeOIDC AuthMode = "oidc"
	// AuthModePermissiveDev allows unauthenticated local development requests.
	AuthModePermissiveDev AuthMode = "permissive-dev"

	// GRPCJSONCodecName is the registered gRPC codec name for JSON frames.
	GRPCJSONCodecName = "json"
	// GRPCServiceName is the fully qualified gRPC service name.
	GRPCServiceName = "gootrjberg.libreoffice.v2.LibreOfficeService"
	// GRPCMethodStreamConvert is the full gRPC method path for StreamConvert.
	GRPCMethodStreamConvert = "/gootrjberg.libreoffice.v2.LibreOfficeService/StreamConvert"

	defaultMaxStateRecords   = 10000
	defaultMaxArtifactBytes  = 64 << 20
	defaultMaxEventHistories = 10000
	subscriberBufferSize     = 16
	grpcArtifactChunkBytes   = 64 << 10
	cloudEventSpecVersion    = "1.0"
	routeBasePath            = "/api/v2/gootrjberg/libreoffice-office-to-pdf"
)

var _ encoding.Codec = grpcJSONCodec{}

func init() {
	encoding.RegisterCodec(grpcJSONCodec{})
}

// WithOIDCPrincipal attaches a verified [OIDCPrincipal] to ctx.
func WithOIDCPrincipal(ctx context.Context, principal OIDCPrincipal) context.Context {
	return context.WithValue(ctx, oidcContextKey{}, principal)
}

// OIDCPrincipalFromContext retrieves a verified [OIDCPrincipal] from ctx.
func OIDCPrincipalFromContext(ctx context.Context) (OIDCPrincipal, bool) {
	if ctx == nil {
		return OIDCPrincipal{}, false
	}
	p, ok := ctx.Value(oidcContextKey{}).(OIDCPrincipal)
	if !ok || strings.TrimSpace(p.TenantID) == "" {
		return OIDCPrincipal{}, false
	}
	return p, true
}

// NewAuthPolicy builds an [AuthPolicy] and pre-hashes all configured RBAC
// tokens (comma-separated token:tenant_id:role entries) using SHA-256.
func NewAuthPolicy(mode, rawTokens string) (*AuthPolicy, error) {
	m := AuthMode(strings.TrimSpace(mode))
	if m == "" {
		m = AuthModeLocalRBAC
	}
	switch m {
	case AuthModeLocalRBAC, AuthModeOIDC, AuthModePermissiveDev:
	default:
		return nil, fmt.Errorf("unsupported auth mode %q: %w", mode, ErrInvalidSchema)
	}

	entries := make([]rbacTokenEntry, 0)
	if strings.TrimSpace(rawTokens) != "" {
		parts := strings.SplitSeq(rawTokens, ",")
		for item := range parts {
			trimmed := strings.TrimSpace(item)
			if trimmed == "" {
				continue
			}
			tok, tenantID, role, parseErr := parseRBACTokenEntry(trimmed)
			if parseErr != nil {
				return nil, parseErr
			}
			for _, entry := range entries {
				if entry.tokenHash == sha256.Sum256([]byte(tok)) {
					return nil, fmt.Errorf("duplicate RBAC token: %w", ErrInvalidSchema)
				}
			}
			if tenantID != "*" {
				if err := ValidateTenantID(tenantID); err != nil {
					return nil, fmt.Errorf("rbac token tenant_id: %w", err)
				}
			}
			entries = append(entries, rbacTokenEntry{
				tokenHash: sha256.Sum256([]byte(tok)),
				tenantID:  tenantID,
				role:      role,
			})
		}
	}

	return &AuthPolicy{
		mode:   m,
		tokens: entries,
	}, nil
}

// AuthorizeEcho validates caller identity and role for an Echo HTTP request.
func (p *AuthPolicy) AuthorizeEcho(c *echo.Context, requiredRole string) (OIDCPrincipal, error) {
	req := c.Request()
	bearer := extractBearerToken(req.Header.Get("Authorization"))
	if bearer == "" {
		bearer = strings.TrimSpace(req.Header.Get("X-API-Key"))
	}
	tenantHeader := strings.TrimSpace(req.Header.Get("X-Tenant-ID"))
	roleHeader := strings.TrimSpace(req.Header.Get("X-Tenant-Role"))
	if roleHeader == "" {
		roleHeader = strings.TrimSpace(req.Header.Get("X-Role"))
	}

	oidcPrincipal, hasOIDC := extractEchoOIDCPrincipal(c)
	if !hasOIDC {
		oidcPrincipal, hasOIDC = OIDCPrincipalFromContext(req.Context())
	}

	return p.authorize(oidcPrincipal, hasOIDC, bearer, tenantHeader, roleHeader, requiredRole)
}

// AuthorizeGRPC validates caller identity and role for a gRPC streaming call.
func (p *AuthPolicy) AuthorizeGRPC(ctx context.Context, bearer, tenantHeader, roleHeader, requiredRole string) (OIDCPrincipal, error) {
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if bearer == "" {
			if vals := md.Get("authorization"); len(vals) > 0 {
				bearer = extractBearerToken(vals[0])
			}
		}
		if bearer == "" {
			if vals := md.Get("x-api-key"); len(vals) > 0 {
				bearer = strings.TrimSpace(vals[0])
			}
		}
		if tenantHeader == "" {
			if vals := md.Get("x-tenant-id"); len(vals) > 0 {
				tenantHeader = strings.TrimSpace(vals[0])
			}
		}
		if roleHeader == "" {
			if vals := md.Get("x-tenant-role"); len(vals) > 0 {
				roleHeader = strings.TrimSpace(vals[0])
			}
		}
		if roleHeader == "" {
			if vals := md.Get("x-role"); len(vals) > 0 {
				roleHeader = strings.TrimSpace(vals[0])
			}
		}
	}

	oidcPrincipal, hasOIDC := OIDCPrincipalFromContext(ctx)
	return p.authorize(oidcPrincipal, hasOIDC, strings.TrimSpace(bearer), strings.TrimSpace(tenantHeader), strings.TrimSpace(roleHeader), requiredRole)
}

func (p *AuthPolicy) authorize(oidcPrincipal OIDCPrincipal, hasOIDC bool, bearer, tenantHeader, roleHeader, requiredRole string) (OIDCPrincipal, error) {
	switch p.mode {
	case AuthModeOIDC:
		if hasOIDC {
			if err := ValidateTenantID(oidcPrincipal.TenantID); err != nil {
				return OIDCPrincipal{}, fmt.Errorf("invalid OIDC tenant_id: %w", ErrUnauthorized)
			}
			if tenantHeader != "" && tenantHeader != oidcPrincipal.TenantID {
				return OIDCPrincipal{}, fmt.Errorf("tenant header does not match OIDC principal: %w", ErrForbidden)
			}
			role := strings.ToLower(strings.TrimSpace(oidcPrincipal.Role))
			if !roleSatisfies(role, requiredRole) {
				return OIDCPrincipal{}, fmt.Errorf("role %q insufficient for %s: %w", role, requiredRole, ErrForbidden)
			}
			oidcPrincipal.Role = role
			return oidcPrincipal, nil
		}
		return p.authorizeByToken(bearer, tenantHeader, roleHeader, requiredRole)

	case AuthModeLocalRBAC:
		if hasOIDC && bearer == "" {
			if err := ValidateTenantID(oidcPrincipal.TenantID); err != nil {
				return OIDCPrincipal{}, fmt.Errorf("invalid principal tenant_id: %w", ErrUnauthorized)
			}
			if tenantHeader != "" && tenantHeader != oidcPrincipal.TenantID {
				return OIDCPrincipal{}, fmt.Errorf("tenant header does not match principal: %w", ErrForbidden)
			}
			role := strings.ToLower(strings.TrimSpace(oidcPrincipal.Role))
			if !roleSatisfies(role, requiredRole) {
				return OIDCPrincipal{}, fmt.Errorf("role %q insufficient for %s: %w", role, requiredRole, ErrForbidden)
			}
			oidcPrincipal.Role = role
			return oidcPrincipal, nil
		}
		return p.authorizeByToken(bearer, tenantHeader, roleHeader, requiredRole)

	case AuthModePermissiveDev:
		if bearer != "" && len(p.tokens) > 0 {
			return p.authorizeByToken(bearer, tenantHeader, roleHeader, requiredRole)
		}
		tenant := tenantHeader
		if tenant == "" {
			tenant = "dev-tenant"
		}
		if err := ValidateTenantID(tenant); err != nil {
			return OIDCPrincipal{}, fmt.Errorf("invalid tenant_id: %w", ErrInvalidSchema)
		}
		role := strings.ToLower(roleHeader)
		if role == "" {
			role = "admin"
		}
		if !roleSatisfies(role, requiredRole) {
			return OIDCPrincipal{}, fmt.Errorf("role %q insufficient for %s: %w", role, requiredRole, ErrForbidden)
		}
		return OIDCPrincipal{
			Subject:  "dev:" + tenant,
			TenantID: tenant,
			Role:     role,
		}, nil

	default:
		return OIDCPrincipal{}, fmt.Errorf("unknown auth mode: %w", ErrUnauthorized)
	}
}

func (p *AuthPolicy) authorizeByToken(bearer, tenantHeader, roleHeader, requiredRole string) (OIDCPrincipal, error) {
	if bearer == "" || len(p.tokens) == 0 {
		return OIDCPrincipal{}, fmt.Errorf("missing or unconfigured credentials: %w", ErrUnauthorized)
	}

	tenantID, role, matched := p.matchTokenConstantTime(bearer)
	if !matched {
		return OIDCPrincipal{}, fmt.Errorf("invalid bearer token: %w", ErrUnauthorized)
	}

	if tenantID == "*" {
		if tenantHeader == "" {
			return OIDCPrincipal{}, fmt.Errorf("X-Tenant-ID header is required for wildcard token: %w", ErrForbidden)
		}
		if err := ValidateTenantID(tenantHeader); err != nil {
			return OIDCPrincipal{}, fmt.Errorf("invalid X-Tenant-ID: %w", ErrForbidden)
		}
		tenantID = tenantHeader
	} else if tenantHeader != "" && tenantHeader != tenantID {
		return OIDCPrincipal{}, fmt.Errorf("X-Tenant-ID does not match token tenant: %w", ErrForbidden)
	}

	if role == "*" && roleHeader != "" {
		role = strings.ToLower(roleHeader)
	}
	if !roleSatisfies(role, requiredRole) {
		return OIDCPrincipal{}, fmt.Errorf("role %q insufficient for %s: %w", role, requiredRole, ErrForbidden)
	}

	return OIDCPrincipal{
		Subject:  "token:" + tenantID,
		TenantID: tenantID,
		Role:     role,
	}, nil
}

// matchTokenConstantTime evaluates every configured token hash without early
// exit or secret-dependent branching to prevent timing side channels.
func (p *AuthPolicy) matchTokenConstantTime(rawToken string) (string, string, bool) {
	sum := sha256.Sum256([]byte(rawToken))
	matchIdx := -1
	found := 0

	for i, entry := range p.tokens {
		eq := subtle.ConstantTimeCompare(sum[:], entry.tokenHash[:])
		matchIdx = subtle.ConstantTimeSelect(eq, i, matchIdx)
		found |= eq
	}

	if found == 1 && matchIdx >= 0 {
		return p.tokens[matchIdx].tenantID, p.tokens[matchIdx].role, true
	}

	return "", "", false
}

// NewStateStore constructs a bounded [StateStore] and loads any persisted
// records from stateFile after verifying every audit chain.
func NewStateStore(stateFile string, maxRecords int) (*StateStore, error) {
	if maxRecords <= 0 {
		maxRecords = defaultMaxStateRecords
	}

	store := &StateStore{
		stateFile:        strings.TrimSpace(stateFile),
		maxRecords:       maxRecords,
		maxArtifactBytes: defaultMaxArtifactBytes,
		records:          make(map[string]*StateRecord),
		artifacts:        make(map[string][]byte),
		artifactOrder:    make([]string, 0),
		idempotency:      make(map[string]string),
		order:            make([]string, 0),
	}

	if store.stateFile != "" {
		if err := store.loadFromDisk(); err != nil {
			return nil, err
		}
	}

	return store, nil
}

// Reserve registers a new job record for (tenantID, idempotencyKey) or returns
// the existing record if the key was already used with the same payloadSHA256.
// It returns [ErrIdempotencyConflict] when the payload digest differs.
func (s *StateStore) Reserve(tenantID, idempotencyKey, payloadSHA256 string, rec *StateRecord) (*StateRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	idemKey := makeIdempotencyLookupKey(tenantID, idempotencyKey)
	if existingID, ok := s.idempotency[idemKey]; ok {
		if existing, exists := s.records[existingID]; exists {
			if existing.PayloadSHA256 != payloadSHA256 {
				return nil, false, fmt.Errorf("idempotency key %q reused with different payload: %w", idempotencyKey, ErrIdempotencyConflict)
			}
			return cloneStateRecord(existing), true, nil
		}
	}

	var prevRecords map[string]*StateRecord
	var prevIdem map[string]string
	var prevOrder []string
	if s.stateFile != "" {
		prevRecords, prevIdem, prevOrder = s.snapshotMetadataLocked()
	}

	s.evictIfFullLocked()

	stored := cloneStateRecord(rec)
	s.records[stored.ID] = stored
	s.idempotency[idemKey] = stored.ID
	s.order = append(s.order, stored.ID)

	if s.stateFile != "" {
		if err := s.persistLocked(); err != nil {
			s.restoreMetadataLocked(prevRecords, prevIdem, prevOrder)
			return nil, false, err
		}
	}

	return cloneStateRecord(stored), false, nil
}

// Update persists an updated [StateRecord] and optional PDF artifact bytes,
// rolling back the in-memory metadata update if atomic disk persistence fails.
func (s *StateStore) Update(rec *StateRecord, pdfBytes []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if rec == nil {
		return fmt.Errorf("state record is nil: %w", ErrInvalidSchema)
	}
	if prev, ok := s.records[rec.ID]; !ok {
		return fmt.Errorf("job %q not found: %w", rec.ID, ErrNotFound)
	} else if prev.TenantID != rec.TenantID || prev.IdempotencyKey != rec.IdempotencyKey || prev.PayloadSHA256 != rec.PayloadSHA256 {
		return fmt.Errorf("immutable job identity: %w", ErrInvalidTransition)
	}

	var prevRecords map[string]*StateRecord
	var prevIdem map[string]string
	var prevOrder []string
	if s.stateFile != "" {
		prevRecords, prevIdem, prevOrder = s.snapshotMetadataLocked()
	}

	stored := cloneStateRecord(rec)
	s.records[stored.ID] = stored

	if s.stateFile != "" {
		if err := s.persistLocked(); err != nil {
			s.restoreMetadataLocked(prevRecords, prevIdem, prevOrder)
			return err
		}
	}

	if len(pdfBytes) > 0 {
		s.storeArtifactLocked(stored.ID, pdfBytes)
	}

	return nil
}

// Get retrieves a tenant-scoped [StateRecord], returning [ErrNotFound] when
// absent and [ErrForbidden] when owned by another tenant.
func (s *StateStore) Get(tenantID, id string) (*StateRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rec, ok := s.records[id]
	if !ok {
		return nil, fmt.Errorf("job %q not found: %w", id, ErrNotFound)
	}
	if rec.TenantID != tenantID {
		return nil, fmt.Errorf("job %q belongs to another tenant: %w", id, ErrForbidden)
	}
	return cloneStateRecord(rec), nil
}

// GetArtifact retrieves a tenant-scoped [StateRecord] and its PDF bytes.
func (s *StateStore) GetArtifact(tenantID, id string) (*StateRecord, []byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rec, ok := s.records[id]
	if !ok {
		return nil, nil, fmt.Errorf("job %q not found: %w", id, ErrNotFound)
	}
	if rec.TenantID != tenantID {
		return nil, nil, fmt.Errorf("job %q belongs to another tenant: %w", id, ErrForbidden)
	}

	var pdfBytes []byte
	if raw, has := s.artifacts[id]; has && len(raw) > 0 {
		pdfBytes = make([]byte, len(raw))
		copy(pdfBytes, raw)
	} else if rec.PDFBase64 != "" {
		decoded, err := base64.StdEncoding.DecodeString(rec.PDFBase64)
		if err != nil {
			return nil, nil, fmt.Errorf("decode persisted artifact: %w", err)
		}
		pdfBytes = decoded
	}

	return cloneStateRecord(rec), pdfBytes, nil
}

func (s *StateStore) storeArtifactLocked(id string, pdfBytes []byte) {
	s.removeArtifactLocked(id)

	copied := make([]byte, len(pdfBytes))
	copy(copied, pdfBytes)
	s.artifacts[id] = copied
	s.artifactOrder = append(s.artifactOrder, id)
	s.artifactBytes += int64(len(copied))

	for s.artifactBytes > s.maxArtifactBytes && len(s.artifactOrder) > 1 {
		oldestID := s.artifactOrder[0]
		s.artifactOrder = s.artifactOrder[1:]
		if raw, ok := s.artifacts[oldestID]; ok {
			s.artifactBytes -= int64(len(raw))
			delete(s.artifacts, oldestID)
		}
	}
}

func (s *StateStore) removeArtifactLocked(id string) {
	raw, ok := s.artifacts[id]
	if !ok {
		return
	}
	s.artifactBytes -= int64(len(raw))
	delete(s.artifacts, id)
	for i, existingID := range s.artifactOrder {
		if existingID == id {
			s.artifactOrder = append(s.artifactOrder[:i], s.artifactOrder[i+1:]...)
			break
		}
	}
}

func (s *StateStore) evictIfFullLocked() {
	for len(s.records) >= s.maxRecords && len(s.order) > 0 {
		evictIdx := -1
		for i, id := range s.order {
			if r, ok := s.records[id]; ok && isTerminalStatus(r.Status) {
				evictIdx = i
				break
			}
		}
		if evictIdx == -1 {
			evictIdx = 0
		}

		evictID := s.order[evictIdx]
		s.order = append(s.order[:evictIdx], s.order[evictIdx+1:]...)
		if r, ok := s.records[evictID]; ok {
			delete(s.idempotency, makeIdempotencyLookupKey(r.TenantID, r.IdempotencyKey))
		}
		delete(s.records, evictID)
		s.removeArtifactLocked(evictID)
	}
}

func (s *StateStore) loadFromDisk() error {
	raw, err := os.ReadFile(filepath.Clean(s.stateFile)) //nolint:gosec
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read state file %q: %w", s.stateFile, err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}

	var snap persistedStateSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return fmt.Errorf("unmarshal state file %q: %w", s.stateFile, err)
	}

	if snap.Table != TableNameState {
		return fmt.Errorf("unexpected snapshot table: %w", ErrAuditChecksumMismatch)
	}
	dirty := false
	for _, rec := range snap.Records {
		if rec == nil || s.records[rec.ID] != nil || s.idempotency[makeIdempotencyLookupKey(rec.TenantID, rec.IdempotencyKey)] != "" {
			return fmt.Errorf("invalid or duplicate saved job: %w", ErrAuditChecksumMismatch)
		}
		if err := VerifyAuditChain(rec); err != nil {
			return fmt.Errorf("verify audit chain for job %q: %w", rec.ID, err)
		}
		s.evictIfFullLocked()
		cloned := cloneStateRecord(rec)
		if !isTerminalStatus(cloned.Status) {
			cloned.Error = &ErrorEnvelope{
				Code:          ErrorCodeProviderUnavailable,
				Message:       "conversion job interrupted by server restart",
				Retryable:     true,
				CorrelationID: cloned.CorrelationID,
			}
			if transErr := TransitionState(cloned, StatusFailed, "interrupted by server restart", time.Now().UTC()); transErr != nil {
				return fmt.Errorf("transition orphaned job %q on load: %w", cloned.ID, transErr)
			}
			dirty = true
		}
		s.records[cloned.ID] = cloned
		s.idempotency[makeIdempotencyLookupKey(cloned.TenantID, cloned.IdempotencyKey)] = cloned.ID
		s.order = append(s.order, cloned.ID)
		if cloned.PDFBase64 != "" {
			if decoded, decErr := base64.StdEncoding.DecodeString(cloned.PDFBase64); decErr == nil && len(decoded) > 0 {
				s.storeArtifactLocked(cloned.ID, decoded)
			}
		}
	}

	if dirty {
		if err := s.persistLocked(); err != nil {
			return fmt.Errorf("persist recovered orphaned jobs: %w", err)
		}
	}

	return nil
}

func (s *StateStore) persistLocked() error {
	if s.stateFile == "" {
		return nil
	}

	dir := filepath.Dir(filepath.Clean(s.stateFile))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create state directory %q: %w", dir, err)
	}

	recs := make([]*StateRecord, 0, len(s.order))
	for _, id := range s.order {
		if r, ok := s.records[id]; ok {
			recs = append(recs, cloneStateRecord(r))
		}
	}

	payload, err := json.Marshal(persistedStateSnapshot{
		Table:   TableNameState,
		Records: recs,
	})
	if err != nil {
		return fmt.Errorf("marshal state snapshot: %w", err)
	}

	tmpPath := fmt.Sprintf("%s.tmp-%d", s.stateFile, time.Now().UnixNano())
	f, err := os.OpenFile(filepath.Clean(tmpPath), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec
	if err != nil {
		return fmt.Errorf("open temp state file: %w", err)
	}

	if _, err := f.Write(payload); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write temp state file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("sync temp state file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temp state file: %w", err)
	}
	if err := os.Rename(tmpPath, s.stateFile); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("atomic rename state file: %w", err)
	}

	return nil
}

func (s *StateStore) snapshotMetadataLocked() (map[string]*StateRecord, map[string]string, []string) {
	recs := make(map[string]*StateRecord, len(s.records))
	for k, v := range s.records {
		recs[k] = cloneStateRecord(v)
	}
	idem := make(map[string]string, len(s.idempotency))
	maps.Copy(idem, s.idempotency)
	ord := make([]string, len(s.order))
	copy(ord, s.order)
	return recs, idem, ord
}

func (s *StateStore) restoreMetadataLocked(recs map[string]*StateRecord, idem map[string]string, ord []string) {
	s.records = recs
	s.idempotency = idem
	s.order = ord
}

// NewEventBroker creates a bounded [EventBroker].
func NewEventBroker(maxHistories int) *EventBroker {
	if maxHistories <= 0 {
		maxHistories = defaultMaxEventHistories
	}
	return &EventBroker{
		maxHistories: maxHistories,
		histories:    make(map[string][]CloudEvent),
		closed:       make(map[string]bool),
		historyOrder: make([]string, 0),
		subscribers:  make(map[string]map[chan CloudEvent]struct{}),
	}
}

// Publish records ev for jobID and delivers it to active subscribers without
// blocking. When terminal is true, delivery is guaranteed even when a
// subscriber buffer is full, after which subscriber channels are closed.
func (b *EventBroker) Publish(jobID string, ev CloudEvent, terminal bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if _, exists := b.histories[jobID]; !exists {
		b.evictOldHistoriesLocked()
		b.historyOrder = append(b.historyOrder, jobID)
	}
	b.histories[jobID] = append(b.histories[jobID], ev)

	subs := b.subscribers[jobID]
	for ch := range subs {
		select {
		case ch <- ev:
		default:
			if terminal {
				select {
				case <-ch:
				default:
				}
				select {
				case ch <- ev:
				default:
				}
			}
		}
		if terminal {
			close(ch)
		}
	}

	if terminal {
		b.closed[jobID] = true
		delete(b.subscribers, jobID)
	}
}

// Subscribe returns replayed events after lastEventID, a live channel when the
// job is still active, an unsubscribe callback, and whether the job is closed.
func (b *EventBroker) Subscribe(jobID, lastEventID string) ([]CloudEvent, <-chan CloudEvent, func(), bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	hist := b.histories[jobID]
	replay := filterEventsAfter(hist, lastEventID)
	if b.closed[jobID] {
		return replay, nil, func() {}, true
	}

	ch := make(chan CloudEvent, subscriberBufferSize)
	if b.subscribers[jobID] == nil {
		b.subscribers[jobID] = make(map[chan CloudEvent]struct{})
	}
	b.subscribers[jobID][ch] = struct{}{}

	unsub := func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if subs, ok := b.subscribers[jobID]; ok {
			delete(subs, ch)
			if len(subs) == 0 {
				delete(b.subscribers, jobID)
			}
		}
	}

	return replay, ch, unsub, false
}

func (b *EventBroker) evictOldHistoriesLocked() {
	for len(b.histories) >= b.maxHistories && len(b.historyOrder) > 0 {
		evictIdx := -1
		for i, id := range b.historyOrder {
			if b.closed[id] {
				evictIdx = i
				break
			}
		}
		if evictIdx == -1 {
			evictIdx = 0
		}
		evictID := b.historyOrder[evictIdx]
		b.historyOrder = append(b.historyOrder[:evictIdx], b.historyOrder[evictIdx+1:]...)
		delete(b.histories, evictID)
		delete(b.closed, evictID)
	}
}

// NewService constructs a [Service] wired with OTel metrics and resilience
// controls.
func NewService(cfg ServiceConfig) (*Service, error) {
	if cfg.Store == nil {
		return nil, errors.New("state store is required")
	}
	if cfg.Adapter == nil {
		return nil, errors.New("resilient adapter is required")
	}
	if cfg.Backpressure == nil {
		cfg.Backpressure = NewBackpressureController(1, 16, 64, defaultTargetLatency)
	}
	if cfg.Cache == nil {
		cfg.Cache = NewDeterministicCache(defaultCacheMaxEntries, defaultCacheMaxBytes)
	}
	if cfg.Broker == nil {
		cfg.Broker = NewEventBroker(defaultMaxEventHistories)
	}
	if cfg.Auth == nil {
		authPolicy, err := NewAuthPolicy(string(AuthModeLocalRBAC), "")
		if err != nil {
			return nil, fmt.Errorf("default auth policy: %w", err)
		}
		cfg.Auth = authPolicy
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	meter := gotenberg.Meter()
	requestsCounter, err := meter.Int64Counter(
		"gotenberg.libreoffice_office_to_pdf.requests",
		metric.WithDescription("Total LibreOffice Office-to-PDF v2 conversion requests"),
		metric.WithUnit("{request}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create requests counter: %w", err)
	}

	fallbacksCounter, err := meter.Int64Counter(
		"gotenberg.libreoffice_office_to_pdf.fallbacks",
		metric.WithDescription("Total LibreOffice Office-to-PDF v2 deterministic fallback generations"),
		metric.WithUnit("{fallback}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create fallbacks counter: %w", err)
	}

	cacheHitsCounter, err := meter.Int64Counter(
		"gotenberg.libreoffice_office_to_pdf.cache_hits",
		metric.WithDescription("Total LibreOffice Office-to-PDF v2 deterministic cache hits"),
		metric.WithUnit("{hit}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create cache_hits counter: %w", err)
	}

	durationHist, err := meter.Float64Histogram(
		"gotenberg.libreoffice_office_to_pdf.duration",
		metric.WithDescription("Duration of LibreOffice Office-to-PDF v2 conversion jobs"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return nil, fmt.Errorf("create duration histogram: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	return &Service{
		store:            cfg.Store,
		adapter:          cfg.Adapter,
		backpressure:     cfg.Backpressure,
		cache:            cfg.Cache,
		broker:           cfg.Broker,
		auth:             cfg.Auth,
		logger:           cfg.Logger,
		ctx:              ctx,
		cancel:           cancel,
		requestsCounter:  requestsCounter,
		fallbacksCounter: fallbacksCounter,
		cacheHitsCounter: cacheHitsCounter,
		durationHist:     durationHist,
	}, nil
}

// Close cancels active background jobs and waits for them to finish.
func (s *Service) Close() {
	s.cancel()
	s.asyncWG.Wait()
}

// AsyncCount returns the number of currently running asynchronous jobs.
func (s *Service) AsyncCount() int64 {
	return s.asyncCount.Load()
}

// HandleCreate handles POST /api/v2/gootrjberg/libreoffice-office-to-pdf.
func (s *Service) HandleCreate(c *echo.Context) error {
	reqCtx := c.Request().Context()
	corrID := correlationIDFromEcho(c)

	principal, err := s.auth.AuthorizeEcho(c, "write")
	if err != nil {
		return s.writeErrorResponse(c, err, corrID)
	}

	idemKey := strings.TrimSpace(c.Request().Header.Get("Idempotency-Key"))
	if err := ValidateIdempotencyKey(idemKey); err != nil {
		return s.writeErrorResponse(c, err, corrID)
	}

	limitedBody := http.MaxBytesReader(c.Response(), c.Request().Body, MaxPayloadBytes)
	rawBody, err := io.ReadAll(limitedBody)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return c.JSON(http.StatusRequestEntityTooLarge, ErrorEnvelope{
				Code:          ErrorCodeValidationFailed,
				Message:       fmt.Sprintf("request payload exceeds maximum allowed size of %d bytes", MaxPayloadBytes),
				Retryable:     false,
				CorrelationID: corrID,
			})
		}
		return s.writeErrorResponse(c, fmt.Errorf("read request body: %w", ErrInvalidSchema), corrID)
	}

	var req ConvertRequest
	decoder := json.NewDecoder(bytes.NewReader(rawBody))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil || !errors.Is(decoder.Decode(new(any)), io.EOF) {
		return s.writeErrorResponse(c, fmt.Errorf("decode JSON body: %w", ErrInvalidSchema), corrID)
	}
	if err := req.NormalizeAndValidate(); err != nil {
		return s.writeErrorResponse(c, err, corrID)
	}

	rec, replayed, err := s.reserveJob(principal.TenantID, idemKey, corrID, &req)
	if err != nil {
		return s.writeErrorResponse(c, err, corrID)
	}

	root, _ := c.Get("rootPath").(string)
	base := strings.TrimSuffix(root, "/") + routeBasePath
	if replayed {
		c.Response().Header().Set("X-Idempotency-Replayed", "true")
		if rec.Status == StatusFailed {
			env := rec.Error
			if env == nil {
				env = &ErrorEnvelope{
					Code:          ErrorCodeProviderUnavailable,
					Message:       "conversion job failed",
					Retryable:     true,
					CorrelationID: corrID,
				}
			}
			status := statusForErrorEnvelope(env)
			if status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable {
				c.Response().Header().Set("Retry-After", "5")
			}
			return c.JSON(status, env)
		}
		if isTerminalStatus(rec.Status) {
			return c.JSON(http.StatusOK, rec)
		}
		return c.JSON(http.StatusAccepted, asyncCreateResponse{
			StateRecord: rec,
			EventsURL:   fmt.Sprintf("%s/%s/events", base, rec.ID),
			ArtifactURL: fmt.Sprintf("%s/%s/artifact", base, rec.ID),
		})
	}

	inlineSSE := strings.Contains(strings.ToLower(c.Request().Header.Get("Accept")), "text/event-stream")
	if req.Async && !inlineSSE {
		s.launchAsyncJob(reqCtx, rec, &req)
		return c.JSON(http.StatusAccepted, asyncCreateResponse{
			StateRecord: rec,
			EventsURL:   fmt.Sprintf("%s/%s/events", base, rec.ID),
			ArtifactURL: fmt.Sprintf("%s/%s/artifact", base, rec.ID),
		})
	}

	if inlineSSE {
		s.launchAsyncJob(reqCtx, rec, &req)
		return s.streamEventsForJob(c, principal.TenantID, rec.ID, "")
	}

	completedRec, _, execErr := s.executeJob(reqCtx, rec, &req)
	if execErr != nil {
		return s.writeErrorResponse(c, execErr, corrID)
	}

	return c.JSON(http.StatusOK, completedRec)
}

// HandleGet handles GET /api/v2/gootrjberg/libreoffice-office-to-pdf/:id.
func (s *Service) HandleGet(c *echo.Context) error {
	ctx, cancel := context.WithTimeout(c.Request().Context(), s.adapter.SyncTimeout())
	defer cancel()
	c.SetRequest(c.Request().WithContext(ctx))

	corrID := correlationIDFromEcho(c)
	principal, err := s.auth.AuthorizeEcho(c, "read")
	if err != nil {
		return s.writeErrorResponse(c, err, corrID)
	}

	id := strings.TrimSpace(c.Param("id"))
	if err := ValidateSafeIdentifier("id", id, MaxIdempotencyKeyLen); err != nil {
		return s.writeErrorResponse(c, err, corrID)
	}

	if err := ctx.Err(); err != nil {
		return s.writeErrorResponse(c, err, corrID)
	}

	rec, err := s.store.Get(principal.TenantID, id)
	if err != nil {
		return s.writeErrorResponse(c, err, corrID)
	}

	return c.JSON(http.StatusOK, rec)
}

// HandleEvents handles GET /api/v2/gootrjberg/libreoffice-office-to-pdf/:id/events.
func (s *Service) HandleEvents(c *echo.Context) error {
	controlCtx, cancel := context.WithTimeout(c.Request().Context(), s.adapter.SyncTimeout())
	defer cancel()

	corrID := correlationIDFromEcho(c)
	principal, err := s.auth.AuthorizeEcho(c, "read")
	if err != nil {
		return s.writeErrorResponse(c, err, corrID)
	}

	id := strings.TrimSpace(c.Param("id"))
	if err := ValidateSafeIdentifier("id", id, MaxIdempotencyKeyLen); err != nil {
		return s.writeErrorResponse(c, err, corrID)
	}

	if err := controlCtx.Err(); err != nil {
		return s.writeErrorResponse(c, err, corrID)
	}

	if _, err := s.store.Get(principal.TenantID, id); err != nil {
		return s.writeErrorResponse(c, err, corrID)
	}

	lastEventID := strings.TrimSpace(c.Request().Header.Get("Last-Event-ID"))
	return s.streamEventsForJob(c, principal.TenantID, id, lastEventID)
}

// HandleArtifact handles GET /api/v2/gootrjberg/libreoffice-office-to-pdf/:id/artifact.
func (s *Service) HandleArtifact(c *echo.Context) error {
	ctx, cancel := context.WithTimeout(c.Request().Context(), s.adapter.SyncTimeout())
	defer cancel()
	c.SetRequest(c.Request().WithContext(ctx))

	corrID := correlationIDFromEcho(c)
	principal, err := s.auth.AuthorizeEcho(c, "read")
	if err != nil {
		return s.writeErrorResponse(c, err, corrID)
	}

	id := strings.TrimSpace(c.Param("id"))
	if err := ValidateSafeIdentifier("id", id, MaxIdempotencyKeyLen); err != nil {
		return s.writeErrorResponse(c, err, corrID)
	}

	if err := ctx.Err(); err != nil {
		return s.writeErrorResponse(c, err, corrID)
	}

	rec, pdfBytes, err := s.store.GetArtifact(principal.TenantID, id)
	if err != nil {
		return s.writeErrorResponse(c, err, corrID)
	}

	if rec.Status == StatusFailed {
		return c.JSON(http.StatusConflict, ErrorEnvelope{
			Code:                 ErrorCodeNotFound,
			Message:              fmt.Sprintf("artifact for job %q is unavailable because the job failed", id),
			Retryable:            false,
			DegradedFallbackUsed: rec.DegradedFallbackUsed,
			CorrelationID:        corrID,
		})
	}

	if rec.Status != StatusCompleted && rec.Status != StatusDegradedFallback {
		return c.JSON(http.StatusConflict, ErrorEnvelope{
			Code:                 ErrorCodeNotFound,
			Message:              fmt.Sprintf("artifact for job %q is not ready (status: %s)", id, rec.Status),
			Retryable:            true,
			DegradedFallbackUsed: rec.DegradedFallbackUsed,
			CorrelationID:        corrID,
		})
	}

	if len(pdfBytes) == 0 {
		return c.JSON(http.StatusNotFound, ErrorEnvelope{
			Code:          ErrorCodeNotFound,
			Message:       fmt.Sprintf("artifact bytes for job %q are unavailable", id),
			Retryable:     false,
			CorrelationID: corrID,
		})
	}

	hdr := c.Response().Header()
	hdr.Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.pdf"`, id))
	hdr.Set("X-Content-SHA256", rec.PDFSHA256)
	hdr.Set("X-Audit-Checksum", rec.AuditChecksum)
	hdr.Set("X-PDF-Profile", rec.PDFProfile)
	hdr.Set("X-Cache-Hit", strconv.FormatBool(rec.CacheHit))
	hdr.Set("X-Degraded-Fallback", strconv.FormatBool(rec.DegradedFallbackUsed))

	return c.Blob(http.StatusOK, "application/pdf", pdfBytes)
}

// RegisterGRPCServer registers the bidirectional streaming LibreOffice v2 gRPC
// service on srv.
func RegisterGRPCServer(srv *grpc.Server, svc *Service) {
	srv.RegisterService(&grpc.ServiceDesc{
		ServiceName: GRPCServiceName,
		HandlerType: (*grpcLibreOfficeServer)(nil),
		Methods:     nil,
		Streams: []grpc.StreamDesc{
			{
				StreamName:    "StreamConvert",
				Handler:       grpcStreamConvertHandler,
				ServerStreams: true,
				ClientStreams: true,
			},
		},
		Metadata: "gootrjberg_libreoffice_v2.proto",
	}, svc)
}

// StreamConvert handles bidirectional gRPC streaming conversions using
// [StreamFrame] JSON frames.
func (s *Service) StreamConvert(stream grpc.ServerStream) error {
	ctx := stream.Context()

	var initFrame StreamFrame
	if err := stream.RecvMsg(&initFrame); err != nil {
		if errors.Is(err, io.EOF) {
			return s.sendGRPCError(stream, fmt.Errorf("missing init stream frame: %w", ErrInvalidSchema), "")
		}
		return fmt.Errorf("receive init stream frame: %w", err)
	}
	if !strings.EqualFold(strings.TrimSpace(initFrame.Kind), "init") {
		return s.sendGRPCError(stream, fmt.Errorf("first stream frame must be init: %w", ErrInvalidSchema), "")
	}

	corrID := strings.TrimSpace(initFrame.CorrelationID)
	if corrID == "" {
		corrID = uuid.NewString()
	}

	// Authenticate immediately on init before accepting any chunk frames.
	principal, err := s.auth.AuthorizeGRPC(ctx, initFrame.BearerToken, initFrame.TenantID, initFrame.Role, "write")
	if err != nil {
		return s.sendGRPCError(stream, err, corrID)
	}

	idemKey := strings.TrimSpace(initFrame.IdempotencyKey)
	if idemKey == "" {
		if md, ok := metadata.FromIncomingContext(ctx); ok {
			if vals := md.Get("idempotency-key"); len(vals) > 0 {
				idemKey = strings.TrimSpace(vals[0])
			}
		}
	}
	if err := ValidateIdempotencyKey(idemKey); err != nil {
		return s.sendGRPCError(stream, err, corrID)
	}

	var totalBytes int64
	if initFrame.Request != nil {
		for _, doc := range initFrame.Request.Documents {
			totalBytes += int64(len(doc.ContentBase64))
			if totalBytes > MaxPayloadBytes {
				return s.sendGRPCError(stream, fmt.Errorf("request payload exceeds %d bytes: %w", MaxPayloadBytes, ErrInvalidSchema), corrID)
			}
		}
	}

	chunksByFile := make(map[string]*bytes.Buffer)
	chunkOrder := make([]string, 0)

	for {
		var frame StreamFrame
		recvErr := stream.RecvMsg(&frame)
		if errors.Is(recvErr, io.EOF) {
			break
		}
		if recvErr != nil {
			return fmt.Errorf("receive stream frame: %w", recvErr)
		}

		switch strings.ToLower(strings.TrimSpace(frame.Kind)) {
		case "chunk":
			fname := strings.TrimSpace(frame.Filename)
			if fname == "" {
				return s.sendGRPCError(stream, ErrInvalidSchema, corrID)
			}
			totalBytes += int64(len(frame.Chunk))
			if totalBytes > MaxPayloadBytes {
				return s.sendGRPCError(stream, fmt.Errorf("streamed payload exceeds %d bytes: %w", MaxPayloadBytes, ErrInvalidSchema), corrID)
			}
			buf, ok := chunksByFile[fname]
			if !ok {
				buf = &bytes.Buffer{}
				chunksByFile[fname] = buf
				chunkOrder = append(chunkOrder, fname)
			}
			_, _ = buf.Write(frame.Chunk)
		case "eof":
			goto inputDone
		default:
			return s.sendGRPCError(stream, fmt.Errorf("unsupported stream frame kind %q: %w", frame.Kind, ErrInvalidSchema), corrID)
		}
	}

inputDone:
	req := initFrame.Request
	if req == nil {
		req = &ConvertRequest{}
	}
	for _, fname := range chunkOrder {
		buf := chunksByFile[fname]
		req.Documents = append(req.Documents, DocumentInput{
			Filename:      fname,
			ContentBase64: base64.StdEncoding.EncodeToString(buf.Bytes()),
		})
	}
	// Release chunk buffers promptly once assembled into the request.
	clear(chunksByFile)

	if err := req.NormalizeAndValidate(); err != nil {
		return s.sendGRPCError(stream, err, corrID)
	}

	rec, replayed, err := s.reserveJob(principal.TenantID, idemKey, corrID, req)
	if err != nil {
		return s.sendGRPCError(stream, err, corrID)
	}

	var sendMu sync.Mutex
	sendFrame := func(f *StreamFrame) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		return stream.SendMsg(f)
	}

	if replayed {
		if rec.Status == StatusFailed {
			env := rec.Error
			if env == nil {
				env = s.errorEnvelopeFor(ErrCircuitOpen, corrID)
			}
			_ = sendFrame(&StreamFrame{Kind: "error", CorrelationID: corrID, Error: env})
			return nil
		}
		_, pdfBytes, artErr := s.store.GetArtifact(principal.TenantID, rec.ID)
		if artErr == nil && len(pdfBytes) > 0 {
			if err := sendGRPCArtifactChunks(sendFrame, corrID, rec.ID, pdfBytes); err != nil {
				return err
			}
		}
		if err := sendFrame(&StreamFrame{Kind: "record", CorrelationID: corrID, Record: rec}); err != nil {
			return fmt.Errorf("send replayed record frame: %w", err)
		}
		return sendFrame(&StreamFrame{Kind: "eof", CorrelationID: corrID})
	}

	replay, liveCh, unsub, closed := s.broker.Subscribe(rec.ID, "")
	defer unsub()

	eventsCtx, cancelEvents := context.WithCancel(ctx)
	defer cancelEvents()

	eventsDone := make(chan struct{})
	go func() {
		defer close(eventsDone)
		for _, ev := range replay {
			evCopy := ev
			_ = sendFrame(&StreamFrame{Kind: "event", CorrelationID: corrID, Event: &evCopy})
		}
		if closed || liveCh == nil {
			return
		}
		for {
			select {
			case ev, ok := <-liveCh:
				if !ok {
					return
				}
				evCopy := ev
				_ = sendFrame(&StreamFrame{Kind: "event", CorrelationID: corrID, Event: &evCopy})
			case <-eventsCtx.Done():
				return
			case <-s.ctx.Done():
				return
			}
		}
	}()

	completedRec, pdfBytes, execErr := s.executeJob(ctx, rec, req)
	cancelEvents()
	<-eventsDone

	if execErr != nil {
		return s.sendGRPCError(stream, execErr, corrID)
	}

	if err := sendGRPCArtifactChunks(sendFrame, corrID, completedRec.ID, pdfBytes); err != nil {
		return err
	}
	if err := sendFrame(&StreamFrame{Kind: "record", CorrelationID: corrID, Record: completedRec}); err != nil {
		return fmt.Errorf("send final record frame: %w", err)
	}
	if err := sendFrame(&StreamFrame{Kind: "eof", CorrelationID: corrID}); err != nil {
		return fmt.Errorf("send eof frame: %w", err)
	}

	return nil
}

// Marshal serializes v as JSON for the gRPC JSON codec.
func (grpcJSONCodec) Marshal(v any) ([]byte, error) {
	return json.Marshal(v)
}

// Unmarshal deserializes JSON data into v for the gRPC JSON codec.
func (grpcJSONCodec) Unmarshal(data []byte, v any) error {
	return json.Unmarshal(data, v)
}

// Name returns the codec identifier.
func (grpcJSONCodec) Name() string {
	return GRPCJSONCodecName
}

func grpcStreamConvertHandler(srv any, stream grpc.ServerStream) error {
	return srv.(grpcLibreOfficeServer).StreamConvert(stream)
}

func (s *Service) reserveJob(tenantID, idemKey, corrID string, req *ConvertRequest) (*StateRecord, bool, error) {
	canonicalPayload, err := json.Marshal(req)
	if err != nil {
		return nil, false, fmt.Errorf("marshal canonical request: %w", err)
	}
	payloadHash := sha256.Sum256(canonicalPayload)
	payloadSHA256 := hex.EncodeToString(payloadHash[:])

	summaryPayload, err := json.Marshal(compactPayloadSummary{
		SchemaVersion: req.SchemaVersion,
		DocumentCount: len(req.Documents),
		Merge:         req.Merge,
		Async:         req.Async,
		PDFProfile:    req.Options.PDFProfile,
	})
	if err != nil {
		return nil, false, fmt.Errorf("marshal payload summary: %w", err)
	}

	contentDigest, err := computeContentDigest(req, true)
	if err != nil {
		return nil, false, err
	}

	rec := &StateRecord{
		ID:             "lo-" + uuid.NewString(),
		TenantID:       tenantID,
		IdempotencyKey: idemKey,
		PayloadJSON:    summaryPayload,
		PayloadSHA256:  payloadSHA256,
		ContentDigest:  contentDigest,
		PDFProfile:     req.Options.PDFProfile,
		CorrelationID:  corrID,
	}
	if err := TransitionState(rec, StatusPending, "job accepted", time.Now().UTC()); err != nil {
		return nil, false, err
	}

	reserved, replayed, err := s.store.Reserve(tenantID, idemKey, payloadSHA256, rec)
	if err != nil {
		return nil, false, err
	}

	if !replayed {
		s.publishEvent(reserved, 10, "job accepted", false)
	}

	return reserved, replayed, nil
}

func (s *Service) launchAsyncJob(parent context.Context, rec *StateRecord, req *ConvertRequest) {
	jobCtx := trace.ContextWithSpanContext(s.ctx, trace.SpanContextFromContext(parent))
	s.asyncCount.Add(1)

	s.asyncWG.Go(func() {
		defer s.asyncCount.Add(-1)

		if _, _, err := s.executeJob(jobCtx, rec, req); err != nil {
			s.logger.WarnContext(s.ctx, "async LibreOffice v2 job failed",
				slog.String("job_id", rec.ID),
				slog.String("tenant_id", rec.TenantID),
				slog.Any("error", err),
			)
		}
	})
}

func (s *Service) executeJob(ctx context.Context, rec *StateRecord, req *ConvertRequest) (*StateRecord, []byte, error) {
	start := time.Now()
	s.requestsCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("gotenberg.libreoffice_office_to_pdf.pdf_profile", req.Options.PDFProfile)))
	defer func() {
		s.durationHist.Record(ctx, time.Since(start).Seconds())
	}()

	working := cloneStateRecord(rec)

	if err := TransitionState(working, StatusValidated, "request validated", time.Now().UTC()); err != nil {
		return nil, nil, err
	}
	if err := s.store.Update(working, nil); err != nil {
		return nil, nil, err
	}
	s.publishEvent(working, 25, "request validated", false)

	// Check deterministic tenant-scoped cache before acquiring worker capacity.
	if cachedBytes, cachedSHA, ok := s.cache.Get(working.TenantID, working.ContentDigest); ok {
		s.cacheHitsCounter.Add(ctx, 1)
		working.CacheHit = true
		working.PDFSHA256 = cachedSHA
		working.PDFBytes = len(cachedBytes)

		if err := TransitionState(working, StatusCompleted, "served from deterministic cache", time.Now().UTC()); err != nil {
			return nil, nil, err
		}
		if err := s.store.Update(working, cachedBytes); err != nil {
			return nil, nil, err
		}
		s.publishEvent(working, 100, "served from deterministic cache", true)
		return working, cachedBytes, nil
	}

	release, err := s.backpressure.Acquire(ctx)
	if err != nil {
		return s.failJob(ctx, working, err)
	}

	var failed bool
	defer func() {
		release(time.Since(start), failed)
	}()

	if err := TransitionState(working, StatusConverting, "converting Office documents", time.Now().UTC()); err != nil {
		failed = true
		return nil, nil, err
	}
	if err := s.store.Update(working, nil); err != nil {
		failed = true
		return nil, nil, err
	}
	s.publishEvent(working, 55, "converting Office documents", false)

	res, convErr := s.adapter.Convert(ctx, req, working.ID)
	if convErr != nil {
		failed = true
		return s.failJob(ctx, working, convErr)
	}

	if err := TransitionState(working, StatusFinalizing, "finalizing PDF artifact", time.Now().UTC()); err != nil {
		failed = true
		return nil, nil, err
	}
	if err := s.store.Update(working, nil); err != nil {
		failed = true
		return nil, nil, err
	}
	s.publishEvent(working, 85, "finalizing PDF artifact", false)

	pdfSum := sha256.Sum256(res.PDFBytes)
	pdfSHA256 := hex.EncodeToString(pdfSum[:])

	working.PDFSHA256 = pdfSHA256
	working.PDFBytes = len(res.PDFBytes)
	working.DegradedFallbackUsed = res.DegradedFallback

	finalStatus := StatusCompleted
	detail := "conversion completed"
	if res.DegradedFallback {
		finalStatus = StatusDegradedFallback
		detail = "conversion completed with deterministic fallback"
		s.fallbacksCounter.Add(ctx, 1)
	} else {
		s.cache.Put(working.TenantID, working.ContentDigest, res.PDFBytes, pdfSHA256)
	}

	if err := TransitionState(working, finalStatus, detail, time.Now().UTC()); err != nil {
		failed = true
		return nil, nil, err
	}
	if err := s.store.Update(working, res.PDFBytes); err != nil {
		failed = true
		return nil, nil, err
	}
	s.publishEvent(working, 100, detail, true)

	return working, res.PDFBytes, nil
}

func (s *Service) failJob(_ context.Context, working *StateRecord, cause error) (*StateRecord, []byte, error) {
	working.Error = s.errorEnvelopeFor(cause, working.CorrelationID)
	if err := TransitionState(working, StatusFailed, working.Error.Message, time.Now().UTC()); err == nil {
		if storeErr := s.store.Update(working, nil); storeErr != nil {
			cause = errors.Join(cause, storeErr)
		}
		s.publishEvent(working, 100, working.Error.Message, true)
	}
	return nil, nil, cause
}

func (s *Service) publishEvent(rec *StateRecord, progress int, detail string, terminal bool) {
	ev := CloudEvent{
		SpecVersion:          cloudEventSpecVersion,
		Type:                 EventTypeV1,
		Source:               routeBasePath,
		ID:                   fmt.Sprintf("%s-%d", rec.ID, rec.StepCount),
		Time:                 rec.UpdatedAt.UTC(),
		Subject:              rec.ID,
		TenantID:             rec.TenantID,
		CorrelationID:        rec.CorrelationID,
		Status:               rec.Status,
		Progress:             progress,
		AuditChecksum:        rec.AuditChecksum,
		CacheHit:             rec.CacheHit,
		DegradedFallbackUsed: rec.DegradedFallbackUsed,
		Data: map[string]any{
			"detail":      detail,
			"pdf_profile": rec.PDFProfile,
			"pdf_bytes":   rec.PDFBytes,
		},
	}
	s.broker.Publish(rec.ID, ev, terminal)
}

func (s *Service) streamEventsForJob(c *echo.Context, tenantID, jobID, lastEventID string) error {
	rc := http.NewResponseController(c.Response())
	_ = rc.SetWriteDeadline(time.Time{})

	hdr := c.Response().Header()
	hdr.Set("Content-Type", "text/event-stream")
	hdr.Set("Cache-Control", "no-cache")
	hdr.Set("Connection", "keep-alive")
	hdr.Set("X-Accel-Buffering", "no")
	c.Response().WriteHeader(http.StatusOK)
	_ = rc.Flush()

	replay, liveCh, unsub, closed := s.broker.Subscribe(jobID, lastEventID)
	defer unsub()

	if len(replay) == 0 {
		if rec, err := s.store.Get(tenantID, jobID); err == nil && isTerminalStatus(rec.Status) {
			synth := CloudEvent{
				SpecVersion:          cloudEventSpecVersion,
				Type:                 EventTypeV1,
				Source:               routeBasePath,
				ID:                   fmt.Sprintf("%s-%d", rec.ID, rec.StepCount),
				Time:                 rec.UpdatedAt.UTC(),
				Subject:              rec.ID,
				TenantID:             rec.TenantID,
				CorrelationID:        rec.CorrelationID,
				Status:               rec.Status,
				Progress:             100,
				AuditChecksum:        rec.AuditChecksum,
				CacheHit:             rec.CacheHit,
				DegradedFallbackUsed: rec.DegradedFallbackUsed,
				Data: map[string]any{
					"detail":      "reloaded terminal state",
					"pdf_profile": rec.PDFProfile,
					"pdf_bytes":   rec.PDFBytes,
				},
			}
			if lastEventID == "" || lastEventID != synth.ID {
				_ = writeSSEEvent(c.Response(), rc, synth)
			}
			return nil
		}
	}

	for _, ev := range replay {
		if err := writeSSEEvent(c.Response(), rc, ev); err != nil {
			return nil
		}
	}
	if closed || liveCh == nil {
		return nil
	}

	reqCtx := c.Request().Context()
	for {
		select {
		case ev, ok := <-liveCh:
			if !ok {
				return nil
			}
			if err := writeSSEEvent(c.Response(), rc, ev); err != nil {
				return nil
			}
		case <-reqCtx.Done():
			return nil
		case <-s.ctx.Done():
			return nil
		}
	}
}

func (s *Service) writeErrorResponse(c *echo.Context, err error, corrID string) error {
	status, env := s.classifyHTTPStatus(err, corrID)
	if status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable {
		c.Response().Header().Set("Retry-After", "5")
	}
	return c.JSON(status, env)
}

func (s *Service) sendGRPCError(stream grpc.ServerStream, err error, corrID string) error {
	env := s.errorEnvelopeFor(err, corrID)
	return stream.SendMsg(&StreamFrame{
		Kind:          "error",
		CorrelationID: corrID,
		Error:         env,
	})
}

func (s *Service) errorEnvelopeFor(err error, corrID string) *ErrorEnvelope {
	_, env := s.classifyHTTPStatus(err, corrID)
	return &env
}

func (s *Service) classifyHTTPStatus(err error, corrID string) (int, ErrorEnvelope) {
	var unavailable *ProviderUnavailableError
	if errors.As(err, &unavailable) {
		return http.StatusServiceUnavailable, ErrorEnvelope{
			Code:          unavailable.Code,
			Message:       unavailable.Message,
			Retryable:     unavailable.Retryable,
			CorrelationID: corrID,
		}
	}

	var retryable *RetryableError
	if errors.As(err, &retryable) {
		return http.StatusServiceUnavailable, ErrorEnvelope{
			Code:          ErrorCodeProviderUnavailable,
			Message:       "LibreOffice conversion provider is temporarily unavailable",
			Retryable:     true,
			CorrelationID: corrID,
		}
	}

	var missingFonts *libreofficeapi.MissingFontsError
	if errors.Is(err, libreofficeapi.ErrInvalidPdfFormats) ||
		errors.Is(err, libreofficeapi.ErrInvalidPassword) ||
		errors.Is(err, libreofficeapi.ErrLoadFailed) ||
		errors.As(err, &missingFonts) {
		return http.StatusUnprocessableEntity, ErrorEnvelope{
			Code:          ErrorCodeValidationFailed,
			Message:       err.Error(),
			Retryable:     false,
			CorrelationID: corrID,
		}
	}

	switch {
	case errors.Is(err, ErrUnauthorized):
		return http.StatusUnauthorized, ErrorEnvelope{
			Code:          ErrorCodeUnauthorized,
			Message:       "authentication required",
			Retryable:     false,
			CorrelationID: corrID,
		}
	case errors.Is(err, ErrForbidden):
		return http.StatusForbidden, ErrorEnvelope{
			Code:          ErrorCodeForbidden,
			Message:       "access denied",
			Retryable:     false,
			CorrelationID: corrID,
		}
	case errors.Is(err, ErrNotFound):
		return http.StatusNotFound, ErrorEnvelope{
			Code:          ErrorCodeNotFound,
			Message:       "conversion record not found",
			Retryable:     false,
			CorrelationID: corrID,
		}
	case errors.Is(err, ErrIdempotencyConflict):
		return http.StatusConflict, ErrorEnvelope{
			Code:          ErrorCodeConflict,
			Message:       "idempotency key reused with a different request payload",
			Retryable:     false,
			CorrelationID: corrID,
		}
	case errors.Is(err, ErrBackpressureSaturated):
		return http.StatusTooManyRequests, ErrorEnvelope{
			Code:          ErrorCodeBackpressure,
			Message:       "conversion queue capacity saturated; retry later",
			Retryable:     true,
			CorrelationID: corrID,
		}
	case errors.Is(err, ErrMacroBlocked),
		errors.Is(err, ErrArchiveUnsafe):
		return http.StatusUnprocessableEntity, ErrorEnvelope{
			Code:          ErrorCodeValidationFailed,
			Message:       err.Error(),
			Retryable:     false,
			CorrelationID: corrID,
		}
	case errors.Is(err, ErrInvalidSchema),
		errors.Is(err, ErrUnsupportedFormat):
		return http.StatusBadRequest, ErrorEnvelope{
			Code:          ErrorCodeValidationFailed,
			Message:       err.Error(),
			Retryable:     false,
			CorrelationID: corrID,
		}
	case errors.Is(err, ErrCircuitOpen),
		errors.Is(err, context.DeadlineExceeded):
		return http.StatusServiceUnavailable, ErrorEnvelope{
			Code:          ErrorCodeProviderUnavailable,
			Message:       "LibreOffice conversion provider is temporarily unavailable",
			Retryable:     true,
			CorrelationID: corrID,
		}
	default:
		return http.StatusServiceUnavailable, ErrorEnvelope{
			Code:          ErrorCodeProviderUnavailable,
			Message:       "LibreOffice conversion provider is temporarily unavailable",
			Retryable:     true,
			CorrelationID: corrID,
		}
	}
}

func statusForErrorEnvelope(env *ErrorEnvelope) int {
	if env == nil {
		return http.StatusServiceUnavailable
	}
	switch env.Code {
	case ErrorCodeUnauthorized:
		return http.StatusUnauthorized
	case ErrorCodeForbidden:
		return http.StatusForbidden
	case ErrorCodeNotFound:
		return http.StatusNotFound
	case ErrorCodeConflict:
		return http.StatusConflict
	case ErrorCodeBackpressure:
		return http.StatusTooManyRequests
	case ErrorCodeValidationFailed:
		return http.StatusUnprocessableEntity
	case ErrorCodeProviderUnavailable:
		return http.StatusServiceUnavailable
	default:
		return http.StatusServiceUnavailable
	}
}

func sendGRPCArtifactChunks(sendFrame func(*StreamFrame) error, corrID, jobID string, pdfBytes []byte) error {
	if len(pdfBytes) == 0 {
		return nil
	}
	seq := 0
	for offset := 0; offset < len(pdfBytes); offset += grpcArtifactChunkBytes {
		end := min(offset+grpcArtifactChunkBytes, len(pdfBytes))
		chunk := make([]byte, end-offset)
		copy(chunk, pdfBytes[offset:end])
		seq++
		if err := sendFrame(&StreamFrame{
			Kind:          "artifact",
			CorrelationID: corrID,
			Filename:      jobID + ".pdf",
			Chunk:         chunk,
			Sequence:      seq,
		}); err != nil {
			return fmt.Errorf("send artifact chunk %d: %w", seq, err)
		}
	}
	return nil
}

func writeSSEEvent(w io.Writer, rc *http.ResponseController, ev CloudEvent) error {
	payload, err := json.Marshal(ev)
	if err != nil {
		return fmt.Errorf("marshal SSE CloudEvent: %w", err)
	}
	if _, err := fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", ev.ID, ev.Type, payload); err != nil {
		return fmt.Errorf("write SSE frame: %w", err)
	}
	_ = rc.Flush()
	return nil
}

func parseRBACTokenEntry(trimmed string) (string, string, string, error) {
	tok, rest, ok := strings.Cut(trimmed, ":")
	if !ok {
		return "", "", "", fmt.Errorf("invalid rbac token entry format (expected token:tenant_id:role): %w", ErrInvalidSchema)
	}

	tok = strings.TrimSpace(tok)
	rest = strings.TrimSpace(rest)
	lowerRest := strings.ToLower(rest)

	var tenantID string
	var role string

	switch {
	case strings.HasSuffix(lowerRest, ":render:write"):
		tenantID = strings.TrimSpace(rest[:len(rest)-len(":render:write")])
		role = "render:write"
	case strings.HasSuffix(lowerRest, ":render:read"):
		tenantID = strings.TrimSpace(rest[:len(rest)-len(":render:read")])
		role = "render:read"
	default:
		idx := strings.LastIndex(rest, ":")
		if idx <= 0 || idx >= len(rest)-1 {
			return "", "", "", fmt.Errorf("invalid rbac token entry format (expected token:tenant_id:role): %w", ErrInvalidSchema)
		}
		tenantID = strings.TrimSpace(rest[:idx])
		role = strings.ToLower(strings.TrimSpace(rest[idx+1:]))
	}

	if tok == "" || tenantID == "" || role == "" {
		return "", "", "", fmt.Errorf("rbac token entry has empty fields: %w", ErrInvalidSchema)
	}

	return tok, tenantID, role, nil
}

func extractBearerToken(headerVal string) string {
	scheme, token, ok := strings.Cut(strings.TrimSpace(headerVal), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

func extractEchoOIDCPrincipal(c *echo.Context) (OIDCPrincipal, bool) {
	if raw := c.Get("oidcPrincipal"); raw != nil {
		switch p := raw.(type) {
		case OIDCPrincipal:
			if strings.TrimSpace(p.TenantID) != "" {
				return p, true
			}
		case *OIDCPrincipal:
			if p != nil && strings.TrimSpace(p.TenantID) != "" {
				return *p, true
			}
		}
	}

	tenantRaw, okTenant := c.Get("oidcTenantID").(string)
	roleRaw, okRole := c.Get("oidcRole").(string)
	if okTenant && strings.TrimSpace(tenantRaw) != "" {
		sub, _ := c.Get("oidcSubject").(string)
		role := ""
		if okRole {
			role = strings.TrimSpace(roleRaw)
		}
		return OIDCPrincipal{
			Subject:  strings.TrimSpace(sub),
			TenantID: strings.TrimSpace(tenantRaw),
			Role:     role,
		}, true
	}

	return OIDCPrincipal{}, false
}

func roleSatisfies(actual, required string) bool {
	actual = strings.ToLower(strings.TrimSpace(actual))
	required = strings.ToLower(strings.TrimSpace(required))
	if actual == "admin" || actual == "*" {
		return true
	}
	switch required {
	case "read":
		return actual == "render:read" || actual == "render:write" ||
			actual == "viewer" || actual == "reader" ||
			actual == "operator" || actual == "writer" ||
			actual == "read" || actual == "write"
	case "write":
		return actual == "render:write" ||
			actual == "operator" || actual == "writer" || actual == "write"
	default:
		return actual == required && actual != ""
	}
}

func correlationIDFromEcho(c *echo.Context) string {
	if id := strings.TrimSpace(c.Request().Header.Get("Gotenberg-Trace")); id != "" {
		return id
	}
	if id := strings.TrimSpace(c.Request().Header.Get("X-Correlation-ID")); id != "" {
		return id
	}
	if id, ok := c.Get("trace").(string); ok && strings.TrimSpace(id) != "" {
		return strings.TrimSpace(id)
	}
	return uuid.NewString()
}

func makeIdempotencyLookupKey(tenantID, idempotencyKey string) string {
	return tenantID + "\x00" + idempotencyKey
}

func isTerminalStatus(st JobStatus) bool {
	return st == StatusCompleted || st == StatusDegradedFallback || st == StatusFailed
}

func cloneStateRecord(rec *StateRecord) *StateRecord {
	if rec == nil {
		return nil
	}
	cp := *rec
	if len(rec.PayloadJSON) > 0 {
		cp.PayloadJSON = make(json.RawMessage, len(rec.PayloadJSON))
		copy(cp.PayloadJSON, rec.PayloadJSON)
	}
	if rec.Error != nil {
		errCopy := *rec.Error
		cp.Error = &errCopy
	}
	if len(rec.Checkpoints) > 0 {
		cp.Checkpoints = make([]StateCheckpoint, len(rec.Checkpoints))
		copy(cp.Checkpoints, rec.Checkpoints)
	}
	return &cp
}

func filterEventsAfter(events []CloudEvent, lastEventID string) []CloudEvent {
	if len(events) == 0 {
		return nil
	}
	if lastEventID == "" {
		out := make([]CloudEvent, len(events))
		copy(out, events)
		return out
	}
	for i, ev := range events {
		if ev.ID == lastEventID {
			if i+1 >= len(events) {
				return nil
			}
			out := make([]CloudEvent, len(events[i+1:]))
			copy(out, events[i+1:])
			return out
		}
	}
	out := make([]CloudEvent, len(events))
	copy(out, events)
	return out
}
