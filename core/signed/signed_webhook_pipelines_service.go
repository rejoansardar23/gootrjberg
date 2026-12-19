package signed

import (
	"bufio"
	"bytes"
	"context"
	crand "crypto/rand"
	"crypto/sha1" // #nosec G505 -- SHA-1 is mandated by RFC 6455 section 4.2.2 for Sec-WebSocket-Accept.
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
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

	"github.com/rejoansardar23/gootrjberg/v9/pkg/gotenberg"
)

// OIDCPrincipal represents an authenticated OIDC identity attached to a request
// context by upstream authentication middleware.
type OIDCPrincipal struct {
	Subject  string
	TenantID string
	Role     string
}

// AuthContext holds the resolved caller tenant and role after authorization.
type AuthContext struct {
	Subject  string
	TenantID string
	Role     string
}

// AuthPolicy enforces tenant-scoped authentication and RBAC authorization
// across local-rbac, oidc, and permissive-dev modes.
type AuthPolicy struct {
	mode   string
	tokens []hashedRBACToken
}

type hashedRBACToken struct {
	tokenHash [sha256.Size]byte
	tenantID  string
	role      string
}

type oidcPrincipalContextKey struct{}

// StateStore provides thread-safe, tenant-isolated persistence for
// gootrjberg_core_f03_state_f03 records and bounded offline fallback receipts.
type StateStore struct {
	mu                 sync.RWMutex
	stateFile          string
	maxRecords         int
	maxOfflineReceipts int
	records            map[string]*StateRecord
	order              []string
	idempotency        map[string]string
	offlineReceipts    []*OfflineReceipt
}

type persistedState struct {
	Table           string            `json:"table"`
	Order           []string          `json:"order"`
	Records         []*StateRecord    `json:"records"`
	OfflineReceipts []*OfflineReceipt `json:"offline_receipts,omitempty"`
}

type payloadSummary struct {
	Bytes  int    `json:"bytes"`
	SHA256 string `json:"sha256"`
}

// WSHub manages tenant-scoped RFC 6455 binary WebSocket subscriptions for
// real-time signed webhook pipeline state synchronization.
type WSHub struct {
	mu            sync.RWMutex
	maxSessions   int
	totalSessions int
	closed        bool
	subscribers   map[string]map[*wsConn]struct{}
}

type wsConn struct {
	tenantID   string
	pipelineID string
	conn       net.Conn
	writeMu    sync.Mutex
	sendCh     chan []byte
	doneCh     chan struct{}
	closeOnce  sync.Once
}

// Service coordinates HTTP handlers, RFC 6455 WebSocket streaming, state
// persistence, HMAC signing, resilient outbound delivery, and telemetry for
// Feature R01-F03 (Signed Webhook Pipelines).
type Service struct {
	store          *StateStore
	adapter        *ResilientAdapter
	signer         *HMACSigner
	hub            *WSHub
	auth           *AuthPolicy
	logger         *slog.Logger
	asyncCount     atomic.Int64
	wg             sync.WaitGroup
	shutdownCtx    context.Context
	shutdownCancel context.CancelFunc
	now            func() time.Time

	reqCounter      metric.Int64Counter
	fallbackCounter metric.Int64Counter
	wsSessionsGauge metric.Int64UpDownCounter
	durationHist    metric.Float64Histogram
}

type pipelineCreateResponse struct {
	Record      *StateRecord `json:"record"`
	SnapshotURL string       `json:"snapshot_url"`
	DeltasURL   string       `json:"deltas_url"`
	WSURL       string       `json:"ws_url"`
}

type snapshotResponse struct {
	PipelineID    string             `json:"pipeline_id"`
	TenantID      string             `json:"tenant_id"`
	AuditChecksum string             `json:"audit_checksum"`
	Snapshot      *CompactedSnapshot `json:"snapshot"`
	Deltas        []StateDelta       `json:"deltas,omitempty"`
}

type deltasResponse struct {
	PipelineID     string       `json:"pipeline_id"`
	TenantID       string       `json:"tenant_id"`
	SinceLamport   uint64       `json:"since_lamport"`
	CurrentLamport uint64       `json:"current_lamport"`
	Deltas         []StateDelta `json:"deltas"`
}

const (
	// AuthModeLocalRBAC authenticates callers with pre-hashed local RBAC tokens.
	AuthModeLocalRBAC = "local-rbac"

	// AuthModeOIDC authenticates callers strictly via verified OIDC principals.
	AuthModeOIDC = "oidc"

	// AuthModePermissiveDev allows local development headers without tokens.
	AuthModePermissiveDev = "permissive-dev"

	// RoleRenderRead authorizes read-only pipeline inspection and sync streams.
	RoleRenderRead = "render:read"

	// RoleRenderWrite authorizes creating and dispatching signed webhook pipelines.
	RoleRenderWrite = "render:write"

	// WSOpcodeBinary is the RFC 6455 binary data frame opcode.
	WSOpcodeBinary byte = 0x2

	// WSOpcodeClose is the RFC 6455 connection close control frame opcode.
	WSOpcodeClose byte = 0x8

	// WSOpcodePing is the RFC 6455 ping control frame opcode.
	WSOpcodePing byte = 0x9

	// WSOpcodePong is the RFC 6455 pong control frame opcode.
	WSOpcodePong byte = 0xA

	defaultMaxStoreRecords    = 10000
	defaultMaxOfflineReceipts = 10000
	defaultWSWriteQueueCap    = 64
	defaultWSWriteTimeout     = 5 * time.Second
	defaultRetryAfterSeconds  = "5"
	defaultDevTenantID        = "default-tenant"
	wsAcceptGUID              = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	cloudEventSpecVersion     = "1.0"
	cloudEventSource          = "/api/v2/gootrjberg/signed-webhook-pipelines"
	wsFrameMaxControlPayload  = 125
)

var (
	errWSFrameTooLarge = errors.New("websocket frame exceeds maximum allowed size")
	errWSUnmaskedFrame = errors.New("client websocket frame must be masked")
)

// WithOIDCPrincipal attaches principal to ctx for downstream [AuthPolicy]
// evaluation.
func WithOIDCPrincipal(ctx context.Context, principal OIDCPrincipal) context.Context {
	return context.WithValue(ctx, oidcPrincipalContextKey{}, principal)
}

// OIDCPrincipalFromContext extracts an [OIDCPrincipal] from ctx when present.
func OIDCPrincipalFromContext(ctx context.Context) (OIDCPrincipal, bool) {
	if ctx == nil {
		return OIDCPrincipal{}, false
	}
	p, ok := ctx.Value(oidcPrincipalContextKey{}).(OIDCPrincipal)
	return p, ok
}

// NewAuthPolicy builds an [AuthPolicy] for mode and comma-separated RBAC token
// entries formatted as "token:tenant_id:role".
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

	var tokens []hashedRBACToken
	if strings.TrimSpace(rawTokens) != "" {
		parts := strings.Split(rawTokens, ",")
		tokens = make([]hashedRBACToken, 0, len(parts))
		for _, part := range parts {
			trimmed := strings.TrimSpace(part)
			if trimmed == "" {
				continue
			}
			tok, tenantID, role, err := parseRBACTokenEntry(trimmed)
			if err != nil {
				return nil, err
			}
			hash := sha256.Sum256([]byte(tok))
			for _, previous := range tokens {
				if previous.tokenHash == hash {
					return nil, errors.New("duplicate signed webhook bearer token")
				}
			}
			tokens = append(tokens, hashedRBACToken{
				tokenHash: hash,
				tenantID:  tenantID,
				role:      role,
			})
		}
	}

	return &AuthPolicy{
		mode:   normalizedMode,
		tokens: tokens,
	}, nil
}

// Authorize validates caller credentials and enforces tenant isolation and
// requiredRole for the incoming HTTP or WebSocket request.
func (p *AuthPolicy) Authorize(c *echo.Context, requiredRole string) (AuthContext, error) {
	if p == nil {
		return AuthContext{}, fmt.Errorf("auth policy is nil: %w", ErrUnauthorized)
	}

	req := c.Request()
	tenantHeader := strings.TrimSpace(req.Header.Get("X-Tenant-ID"))
	oidcPrincipal, hasOIDC := extractOIDCPrincipal(c)

	switch p.mode {
	case AuthModeOIDC:
		if !hasOIDC || strings.TrimSpace(oidcPrincipal.TenantID) == "" || strings.TrimSpace(oidcPrincipal.Role) == "" {
			return AuthContext{}, fmt.Errorf("verified OIDC principal with tenant and role is required: %w", ErrUnauthorized)
		}
		if tenantHeader != "" && tenantHeader != oidcPrincipal.TenantID {
			return AuthContext{}, fmt.Errorf("tenant header mismatch: %w", ErrForbidden)
		}
		if err := ValidateTenantID(oidcPrincipal.TenantID); err != nil {
			return AuthContext{}, fmt.Errorf("invalid OIDC tenant_id: %w", ErrForbidden)
		}
		if !roleSatisfies(oidcPrincipal.Role, requiredRole) {
			return AuthContext{}, fmt.Errorf("role %q does not satisfy %q: %w", oidcPrincipal.Role, requiredRole, ErrForbidden)
		}
		return AuthContext(oidcPrincipal), nil

	case AuthModeLocalRBAC:
		if hasOIDC {
			if tenantHeader != "" && tenantHeader != oidcPrincipal.TenantID {
				return AuthContext{}, fmt.Errorf("tenant header mismatch: %w", ErrForbidden)
			}
			if strings.TrimSpace(oidcPrincipal.TenantID) == "" || strings.TrimSpace(oidcPrincipal.Role) == "" {
				return AuthContext{}, fmt.Errorf("OIDC principal missing tenant or role: %w", ErrUnauthorized)
			}
			if err := ValidateTenantID(oidcPrincipal.TenantID); err != nil {
				return AuthContext{}, fmt.Errorf("invalid OIDC tenant_id: %w", ErrForbidden)
			}
			if !roleSatisfies(oidcPrincipal.Role, requiredRole) {
				return AuthContext{}, fmt.Errorf("role %q does not satisfy %q: %w", oidcPrincipal.Role, requiredRole, ErrForbidden)
			}
			return AuthContext(oidcPrincipal), nil
		}

		rawToken, ok := extractBearerToken(req.Header.Get("Authorization"))
		if !ok {
			return AuthContext{}, fmt.Errorf("missing bearer token: %w", ErrUnauthorized)
		}

		matched, found := p.matchTokenConstantTime(rawToken)
		if !found {
			return AuthContext{}, fmt.Errorf("invalid bearer token: %w", ErrUnauthorized)
		}
		if tenantHeader != "" && tenantHeader != matched.tenantID {
			return AuthContext{}, fmt.Errorf("tenant header mismatch: %w", ErrForbidden)
		}
		if err := ValidateTenantID(matched.tenantID); err != nil {
			return AuthContext{}, fmt.Errorf("invalid token tenant_id: %w", ErrForbidden)
		}
		if !roleSatisfies(matched.role, requiredRole) {
			return AuthContext{}, fmt.Errorf("role %q does not satisfy %q: %w", matched.role, requiredRole, ErrForbidden)
		}
		return AuthContext{
			TenantID: matched.tenantID,
			Role:     matched.role,
		}, nil

	case AuthModePermissiveDev:
		if hasOIDC {
			if tenantHeader != "" && tenantHeader != oidcPrincipal.TenantID {
				return AuthContext{}, fmt.Errorf("tenant header mismatch: %w", ErrForbidden)
			}
			tenantID := strings.TrimSpace(oidcPrincipal.TenantID)
			if tenantID == "" {
				tenantID = defaultDevTenantID
			}
			role := strings.TrimSpace(oidcPrincipal.Role)
			if role == "" {
				role = "admin"
			}
			if err := ValidateTenantID(tenantID); err != nil {
				return AuthContext{}, fmt.Errorf("invalid tenant_id: %w", ErrForbidden)
			}
			if !roleSatisfies(role, requiredRole) {
				return AuthContext{}, fmt.Errorf("role %q does not satisfy %q: %w", role, requiredRole, ErrForbidden)
			}
			return AuthContext{
				Subject:  oidcPrincipal.Subject,
				TenantID: tenantID,
				Role:     role,
			}, nil
		}

		if rawToken, ok := extractBearerToken(req.Header.Get("Authorization")); ok && len(p.tokens) > 0 {
			matched, found := p.matchTokenConstantTime(rawToken)
			if !found {
				return AuthContext{}, fmt.Errorf("invalid bearer token: %w", ErrUnauthorized)
			}
			if tenantHeader != "" && tenantHeader != matched.tenantID {
				return AuthContext{}, fmt.Errorf("tenant header mismatch: %w", ErrForbidden)
			}
			if !roleSatisfies(matched.role, requiredRole) {
				return AuthContext{}, fmt.Errorf("role %q does not satisfy %q: %w", matched.role, requiredRole, ErrForbidden)
			}
			return AuthContext{
				TenantID: matched.tenantID,
				Role:     matched.role,
			}, nil
		}

		tenantID := tenantHeader
		if tenantID == "" {
			tenantID = defaultDevTenantID
		}
		if err := ValidateTenantID(tenantID); err != nil {
			return AuthContext{}, fmt.Errorf("invalid tenant_id: %w", ErrForbidden)
		}
		role := strings.TrimSpace(req.Header.Get("X-Tenant-Role"))
		if role == "" {
			role = "admin"
		}
		if !roleSatisfies(role, requiredRole) {
			return AuthContext{}, fmt.Errorf("role %q does not satisfy %q: %w", role, requiredRole, ErrForbidden)
		}
		return AuthContext{
			TenantID: tenantID,
			Role:     role,
		}, nil

	default:
		return AuthContext{}, fmt.Errorf("unsupported auth mode %q: %w", p.mode, ErrUnauthorized)
	}
}

func (p *AuthPolicy) matchTokenConstantTime(rawToken string) (hashedRBACToken, bool) {
	if len(p.tokens) == 0 {
		return hashedRBACToken{}, false
	}
	presented := sha256.Sum256([]byte(rawToken))
	matchedIdx := -1
	matchedFlag := 0

	for i := range p.tokens {
		eq := subtle.ConstantTimeCompare(p.tokens[i].tokenHash[:], presented[:])
		matchedIdx = subtle.ConstantTimeSelect(eq, i, matchedIdx)
		matchedFlag |= eq
	}

	if matchedFlag != 1 || matchedIdx < 0 {
		return hashedRBACToken{}, false
	}
	return p.tokens[matchedIdx], true
}

func parseRBACTokenEntry(entry string) (string, string, string, error) {
	token, rest, ok := strings.Cut(entry, ":")
	if !ok || strings.TrimSpace(token) == "" || strings.TrimSpace(rest) == "" {
		return "", "", "", fmt.Errorf("invalid RBAC token entry; expected token:tenant_id:role: %w", ErrInvalidSchema)
	}

	var tenantID, role string
	switch {
	case strings.HasSuffix(rest, ":"+RoleRenderWrite):
		tenantID = strings.TrimSuffix(rest, ":"+RoleRenderWrite)
		role = RoleRenderWrite
	case strings.HasSuffix(rest, ":"+RoleRenderRead):
		tenantID = strings.TrimSuffix(rest, ":"+RoleRenderRead)
		role = RoleRenderRead
	default:
		idx := strings.LastIndexByte(rest, ':')
		if idx <= 0 || idx >= len(rest)-1 {
			return "", "", "", fmt.Errorf("invalid RBAC token entry; expected token:tenant_id:role: %w", ErrInvalidSchema)
		}
		tenantID = rest[:idx]
		role = rest[idx+1:]
	}

	tenantID = strings.TrimSpace(tenantID)
	role = strings.TrimSpace(role)
	if err := ValidateTenantID(tenantID); err != nil {
		return "", "", "", err
	}
	if role == "" {
		return "", "", "", fmt.Errorf("RBAC token role must not be empty: %w", ErrInvalidSchema)
	}
	return token, tenantID, role, nil
}

func roleSatisfies(actual, required string) bool {
	act := strings.ToLower(strings.TrimSpace(actual))
	req := strings.ToLower(strings.TrimSpace(required))
	if req == "" {
		return true
	}

	actualLevel := roleRank(act)
	requiredLevel := roleRank(req)
	if actualLevel == 0 || requiredLevel == 0 {
		return act == req
	}
	return actualLevel >= requiredLevel
}

func roleRank(role string) int {
	switch role {
	case "read", "viewer", "reader", RoleRenderRead:
		return 1
	case "write", "editor", RoleRenderWrite:
		return 2
	case "admin", "owner", "operator":
		return 3
	default:
		return 0
	}
}

func extractBearerToken(header string) (string, bool) {
	scheme, token, ok := strings.Cut(strings.TrimSpace(header), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return "", false
	}
	return token, true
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
		switch v := raw.(type) {
		case OIDCPrincipal:
			return v, true
		case *OIDCPrincipal:
			if v != nil {
				return *v, true
			}
		}
	}
	return OIDCPrincipal{}, false
}

// NewStateStore initializes a [StateStore] backed by stateFile (when non-empty)
// with bounded in-memory capacity and crash-recovery audit verification.
func NewStateStore(stateFile string, maxRecords int) (*StateStore, error) {
	if maxRecords <= 0 {
		maxRecords = defaultMaxStoreRecords
	}

	store := &StateStore{
		stateFile:          strings.TrimSpace(stateFile),
		maxRecords:         maxRecords,
		maxOfflineReceipts: defaultMaxOfflineReceipts,
		records:            make(map[string]*StateRecord),
		order:              make([]string, 0),
		idempotency:        make(map[string]string),
		offlineReceipts:    make([]*OfflineReceipt, 0),
	}

	if store.stateFile != "" {
		if err := store.loadFromDisk(); err != nil {
			return nil, err
		}
	}

	return store, nil
}

// CreateOrGetIdempotent returns an existing [StateRecord] when the canonical
// (tenant_id, idempotency_key) matches the request fingerprint, returns
// [ErrIdempotencyConflict] on payload mismatch, or inserts a new pending record.
func (s *StateStore) CreateOrGetIdempotent(
	tenantID, idempotencyKey, webhookURLRedacted, method, keyID, payloadSHA256 string,
	payloadBytes int,
	nodeID, correlationID string,
	now time.Time,
) (*StateRecord, bool, error) {
	return s.createOrGet(tenantID, idempotencyKey, webhookURLRedacted, method, keyID, payloadSHA256, payloadBytes, nodeID, correlationID, now, "")
}

func (s *StateStore) createOrGet(
	tenantID, idempotencyKey, webhookURLRedacted, method, keyID, payloadSHA256 string,
	payloadBytes int,
	nodeID, correlationID string,
	now time.Time, binding string,
) (*StateRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	idemKey := canonicalIdempotencyKey(tenantID, idempotencyKey)
	if existingID, ok := s.idempotency[idemKey]; ok {
		existing, exists := s.records[existingID]
		if exists {
			samePayload := subtle.ConstantTimeCompare([]byte(existing.PayloadSHA256), []byte(payloadSHA256)) == 1
			sameTarget := existing.WebhookURLRedacted == webhookURLRedacted && existing.Method == method
			sameBinding := subtle.ConstantTimeCompare([]byte(existing.DeliveryBinding), []byte(binding)) == 1
			if !samePayload || !sameTarget || !sameBinding || existing.KeyID != keyID {
				return nil, false, fmt.Errorf("idempotency key %q reused with different payload: %w", idempotencyKey, ErrIdempotencyConflict)
			}
			return cloneStateRecord(existing), true, nil
		}
	}

	evictedID, evictedRec, evictedIdx, err := s.evictOldestTerminalLocked()
	if err != nil {
		return nil, false, err
	}

	summaryBytes, err := json.Marshal(payloadSummary{
		Bytes:  payloadBytes,
		SHA256: payloadSHA256,
	})
	if err != nil {
		return nil, false, fmt.Errorf("marshal compact payload summary: %w", err)
	}

	ts := now.UTC()
	if now.IsZero() {
		ts = time.Now().UTC()
	}

	rec := &StateRecord{
		ID:                 "swp_" + strings.ReplaceAll(uuid.NewString(), "-", ""),
		TenantID:           tenantID,
		IdempotencyKey:     idempotencyKey,
		WebhookURLRedacted: webhookURLRedacted,
		DeliveryBinding:    binding,
		Method:             method,
		KeyID:              keyID,
		PayloadJSON:        summaryBytes,
		PayloadSHA256:      payloadSHA256,
		VectorClock:        make(VectorClock),
		CorrelationID:      correlationID,
		CreatedAt:          ts,
		UpdatedAt:          ts,
	}

	if _, err := TransitionState(rec, StatusPending, nodeID, "pipeline accepted", map[string]string{
		"method": method,
		"key_id": keyID,
	}, ts); err != nil {
		s.restoreEvictedLocked(evictedID, evictedRec, evictedIdx)
		return nil, false, fmt.Errorf("initialize pending pipeline state: %w", err)
	}

	s.records[rec.ID] = rec
	s.order = append(s.order, rec.ID)
	s.idempotency[idemKey] = rec.ID

	if err := s.persistLocked(); err != nil {
		delete(s.records, rec.ID)
		s.order = s.order[:len(s.order)-1]
		delete(s.idempotency, idemKey)
		s.restoreEvictedLocked(evictedID, evictedRec, evictedIdx)
		return nil, false, fmt.Errorf("persist new pipeline state: %w", err)
	}

	return cloneStateRecord(rec), false, nil
}

// Update atomically persists an updated [StateRecord], rolling back the
// in-memory state if disk persistence fails.
func (s *StateStore) Update(rec *StateRecord) error {
	if rec == nil {
		return fmt.Errorf("state record is nil: %w", ErrInvalidSchema)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	prev, exists := s.records[rec.ID]
	if !exists {
		return fmt.Errorf("pipeline %q not found: %w", rec.ID, ErrNotFound)
	}

	if err := VerifyAuditChain(rec); err != nil {
		return err
	}
	// Prove the candidate advances from the currently committed transition,
	// including when multiple deltas are saved in one update.
	index := len(rec.Deltas) - (rec.StepCount - prev.StepCount)
	if index < 0 || index >= len(rec.Deltas) || rec.Deltas[index].PreviousChecksum != prev.AuditChecksum ||
		rec.TenantID != prev.TenantID || rec.IdempotencyKey != prev.IdempotencyKey || rec.DeliveryBinding != prev.DeliveryBinding ||
		rec.PayloadSHA256 != prev.PayloadSHA256 || !bytes.Equal(rec.PayloadJSON, prev.PayloadJSON) || rec.WebhookURLRedacted != prev.WebhookURLRedacted ||
		rec.Method != prev.Method || !rec.CreatedAt.Equal(prev.CreatedAt) || rec.CorrelationID != prev.CorrelationID {
		return fmt.Errorf("stale or unrelated pipeline state: %w", ErrInvalidTransition)
	}
	receipts := s.offlineReceipts
	if rec.Status == StatusDegradedFallback {
		rc := rec.OfflineReceipt
		if rc == nil || rc.ReceiptID == "" || rc.TenantID != rec.TenantID || rc.PipelineID != rec.ID || rc.PayloadSHA256 != rec.PayloadSHA256 {
			return fmt.Errorf("offline receipt identity mismatch: %w", ErrInvalidSchema)
		}
		s.appendReceiptLocked(rc)
	}
	s.records[rec.ID] = cloneStateRecord(rec)
	if err := s.persistLocked(); err != nil {
		s.offlineReceipts = receipts
		s.records[rec.ID] = prev
		return fmt.Errorf("persist updated pipeline state: %w", err)
	}
	return nil
}

// GetForTenant retrieves a deep copy of pipeline id owned by tenantID, returning
// [ErrNotFound] when absent or [ErrForbidden] when owned by another tenant.
func (s *StateStore) GetForTenant(tenantID, id string) (*StateRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rec, exists := s.records[id]
	if !exists {
		return nil, fmt.Errorf("pipeline %q not found: %w", id, ErrNotFound)
	}
	if rec.TenantID != tenantID {
		return nil, fmt.Errorf("pipeline %q belongs to another tenant: %w", id, ErrForbidden)
	}
	return cloneStateRecord(rec), nil
}

// AppendOfflineReceipt stores a deterministic [OfflineReceipt] in the bounded
// offline queue and persists it when stateFile is configured.
func (s *StateStore) AppendOfflineReceipt(receipt *OfflineReceipt) error {
	if receipt == nil {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	prev := s.offlineReceipts
	s.appendReceiptLocked(receipt)

	if err := s.persistLocked(); err != nil {
		s.offlineReceipts = prev
		return fmt.Errorf("persist offline receipt: %w", err)
	}
	return nil
}

func (s *StateStore) appendReceiptLocked(receipt *OfflineReceipt) {
	next := make([]*OfflineReceipt, len(s.offlineReceipts), len(s.offlineReceipts)+1)
	copy(next, s.offlineReceipts)
	if len(next) >= s.maxOfflineReceipts {
		next = next[1:]
	}
	copied := *receipt
	next = append(next, &copied)
	s.offlineReceipts = next
}

// ListOfflineReceipts returns all queued [OfflineReceipt] entries scoped to tenantID.
func (s *StateStore) ListOfflineReceipts(tenantID string) []OfflineReceipt {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]OfflineReceipt, 0)
	for _, r := range s.offlineReceipts {
		if r != nil && r.TenantID == tenantID {
			out = append(out, *r)
		}
	}
	return out
}

func (s *StateStore) evictOldestTerminalLocked() (string, *StateRecord, int, error) {
	if len(s.records) < s.maxRecords {
		return "", nil, -1, nil
	}

	for idx, id := range s.order {
		rec, ok := s.records[id]
		if !ok {
			continue
		}
		if isTerminalStatus(rec.Status) {
			delete(s.records, id)
			delete(s.idempotency, canonicalIdempotencyKey(rec.TenantID, rec.IdempotencyKey))
			s.order = append(s.order[:idx], s.order[idx+1:]...)
			return id, rec, idx, nil
		}
	}

	return "", nil, -1, fmt.Errorf("state store capacity of %d active records reached: %w", s.maxRecords, ErrBackpressureSaturated)
}

func (s *StateStore) restoreEvictedLocked(id string, rec *StateRecord, idx int) {
	if id == "" || rec == nil {
		return
	}
	s.records[id] = rec
	s.idempotency[canonicalIdempotencyKey(rec.TenantID, rec.IdempotencyKey)] = id
	if idx < 0 || idx > len(s.order) {
		s.order = append(s.order, id)
		return
	}
	s.order = append(s.order, "")
	copy(s.order[idx+1:], s.order[idx:])
	s.order[idx] = id
}

func (s *StateStore) loadFromDisk() error {
	cleanPath := filepath.Clean(s.stateFile)
	// #nosec G304 -- stateFile is an operator-configured CLI flag path.
	data, err := os.ReadFile(cleanPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read state file %q: %w", cleanPath, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}

	var persisted persistedState
	if err := json.Unmarshal(data, &persisted); err != nil {
		return fmt.Errorf("unmarshal state file %q: %w", cleanPath, err)
	}

	recoveredAny := false
	now := time.Now().UTC()

	for _, rec := range persisted.Records {
		if rec == nil {
			continue
		}
		if err := VerifyAuditChain(rec); err != nil {
			return fmt.Errorf("verify audit chain for record %q: %w", rec.ID, err)
		}
		if !isTerminalStatus(rec.Status) && rec.Status != StatusDegradedFallback {
			rec.Error = &ErrorEnvelope{
				Code:          ErrorCodeProviderUnavailable,
				Message:       "pipeline interrupted by process restart",
				Retryable:     true,
				CorrelationID: rec.CorrelationID,
			}
			if _, err := TransitionState(rec, StatusFailed, defaultNodeID, "recovered orphan pipeline after restart", nil, now); err != nil {
				return fmt.Errorf("recover orphan record %q: %w", rec.ID, err)
			}
			recoveredAny = true
		}

		s.records[rec.ID] = rec
		s.idempotency[canonicalIdempotencyKey(rec.TenantID, rec.IdempotencyKey)] = rec.ID
	}

	if len(persisted.Order) > 0 {
		for _, id := range persisted.Order {
			if _, ok := s.records[id]; ok {
				s.order = append(s.order, id)
			}
		}
	} else {
		for _, rec := range persisted.Records {
			if rec != nil {
				s.order = append(s.order, rec.ID)
			}
		}
	}

	for _, rcpt := range persisted.OfflineReceipts {
		if rcpt != nil {
			copied := *rcpt
			s.offlineReceipts = append(s.offlineReceipts, &copied)
		}
	}

	if recoveredAny {
		if err := s.persistLocked(); err != nil {
			return fmt.Errorf("persist recovered orphan pipelines: %w", err)
		}
	}
	return nil
}

func (s *StateStore) persistLocked() error {
	if s.stateFile == "" {
		return nil
	}

	cleanPath := filepath.Clean(s.stateFile)
	dir := filepath.Dir(cleanPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create state directory %q: %w", dir, err)
	}

	records := make([]*StateRecord, 0, len(s.order))
	for _, id := range s.order {
		if rec, ok := s.records[id]; ok {
			records = append(records, rec)
		}
	}

	payload := persistedState{
		Table:           TableNameState,
		Order:           s.order,
		Records:         records,
		OfflineReceipts: s.offlineReceipts,
	}

	encoded, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal state snapshot: %w", err)
	}

	tmpFile, err := os.CreateTemp(dir, ".swp-state-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary state file: %w", err)
	}
	tmpPath := tmpFile.Name()
	cleanup := func() {
		_ = os.Remove(tmpPath)
	}

	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		cleanup()
		return fmt.Errorf("set permissions on temporary state file: %w", err)
	}
	if _, err := tmpFile.Write(encoded); err != nil {
		_ = tmpFile.Close()
		cleanup()
		return fmt.Errorf("write temporary state file: %w", err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		cleanup()
		return fmt.Errorf("sync temporary state file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close temporary state file: %w", err)
	}
	if err := os.Rename(tmpPath, cleanPath); err != nil {
		cleanup()
		return fmt.Errorf("rename temporary state file: %w", err)
	}

	return nil
}

// NewWSHub creates a [WSHub] enforcing maxSessions concurrent WebSocket
// connections across all tenants and pipelines.
func NewWSHub(maxSessions int) *WSHub {
	if maxSessions <= 0 {
		maxSessions = defaultMaxWSSessions
	}
	return &WSHub{
		maxSessions: maxSessions,
		subscribers: make(map[string]map[*wsConn]struct{}),
	}
}

// ActiveSessions returns the current number of connected WebSocket sessions.
func (h *WSHub) ActiveSessions() int {
	if h == nil {
		return 0
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.totalSessions
}

// HasCapacity reports whether the hub can accept another WebSocket session.
func (h *WSHub) HasCapacity() bool {
	if h == nil {
		return false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return !h.closed && h.totalSessions < h.maxSessions
}

// Register attaches conn to the tenant-scoped pipeline subscription group and
// starts its non-blocking binary frame writer goroutine.
func (h *WSHub) Register(tenantID, pipelineID string, conn net.Conn) (*wsConn, error) {
	return h.register(tenantID, pipelineID, conn, nil)
}

// Register the subscriber and enqueue its initial snapshot under the same
// lock. Publishers persist before taking this lock, so a transition during
// the HTTP upgrade is represented in the snapshot or queued behind it.
func (h *WSHub) register(tenantID, pipelineID string, conn net.Conn, initial func() ([]byte, error)) (*wsConn, error) {
	if h == nil {
		return nil, fmt.Errorf("websocket hub is nil: %w", ErrBackpressureSaturated)
	}

	h.mu.Lock()
	if h.closed || h.totalSessions >= h.maxSessions {
		h.mu.Unlock()
		return nil, fmt.Errorf("websocket session limit of %d reached: %w", h.maxSessions, ErrBackpressureSaturated)
	}

	c := &wsConn{
		tenantID:   tenantID,
		pipelineID: pipelineID,
		conn:       conn,
		sendCh:     make(chan []byte, defaultWSWriteQueueCap),
		doneCh:     make(chan struct{}),
	}

	if initial != nil {
		data, err := initial()
		if err != nil {
			h.mu.Unlock()
			return nil, fmt.Errorf("prepare initial snapshot: %w", err)
		}
		c.sendCh <- data
	}
	key := wsSubKey(tenantID, pipelineID)
	group := h.subscribers[key]
	if group == nil {
		group = make(map[*wsConn]struct{})
		h.subscribers[key] = group
	}
	group[c] = struct{}{}
	h.totalSessions++
	h.mu.Unlock()

	go c.writeLoop()
	return c, nil
}

// Unregister removes c from the hub and closes its underlying connection.
func (h *WSHub) Unregister(c *wsConn) {
	if h == nil || c == nil {
		return
	}

	h.mu.Lock()
	key := wsSubKey(c.tenantID, c.pipelineID)
	if group, ok := h.subscribers[key]; ok {
		if _, exists := group[c]; exists {
			delete(group, c)
			h.totalSessions--
			if len(group) == 0 {
				delete(h.subscribers, key)
			}
		}
	}
	h.mu.Unlock()

	c.close()
}

// Broadcast serializes msg once and fans it out non-blockingly to all active
// subscribers for (tenantID, pipelineID), disconnecting slow consumers cleanly.
func (h *WSHub) Broadcast(tenantID, pipelineID string, msg WSMessage) {
	if h == nil {
		return
	}

	encoded, err := json.Marshal(msg)
	if err != nil {
		return
	}

	key := wsSubKey(tenantID, pipelineID)
	h.mu.RLock()
	group := h.subscribers[key]
	if len(group) == 0 {
		h.mu.RUnlock()
		return
	}
	targets := make([]*wsConn, 0, len(group))
	for sub := range group {
		targets = append(targets, sub)
	}
	h.mu.RUnlock()

	for _, sub := range targets {
		sub.enqueue(encoded)
	}
}

// CloseAll closes every active WebSocket session and rejects new registrations.
func (h *WSHub) CloseAll() {
	if h == nil {
		return
	}

	h.mu.Lock()
	h.closed = true
	all := make([]*wsConn, 0, h.totalSessions)
	for _, group := range h.subscribers {
		for sub := range group {
			all = append(all, sub)
		}
	}
	h.subscribers = make(map[string]map[*wsConn]struct{})
	h.totalSessions = 0
	h.mu.Unlock()

	for _, sub := range all {
		sub.close()
	}
}

func (c *wsConn) enqueue(payload []byte) {
	select {
	case <-c.doneCh:
		return
	default:
	}

	select {
	case c.sendCh <- payload:
	default:
		// Drop and close slow consumer so broadcast fan-out never blocks.
		c.close()
	}
}

func (c *wsConn) writeBinary(payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(defaultWSWriteTimeout))
	return WriteWSBinaryFrame(c.conn, payload, false)
}

func (c *wsConn) writeControl(opcode byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(defaultWSWriteTimeout))
	return writeWSFrame(c.conn, opcode, payload, false)
}

func (c *wsConn) writeLoop() {
	defer c.close()
	for {
		select {
		case <-c.doneCh:
			return
		case payload := <-c.sendCh:
			if err := c.writeBinary(payload); err != nil {
				return
			}
		}
	}
}

func (c *wsConn) close() {
	c.closeOnce.Do(func() {
		close(c.doneCh)
		_ = c.conn.Close()
	})
}

// WriteWSBinaryFrame writes a single RFC 6455 FIN binary frame (opcode 0x2)
// carrying payload to w. Client callers set masked=true; servers set masked=false.
func WriteWSBinaryFrame(w io.Writer, payload []byte, masked bool) error {
	return writeWSFrame(w, WSOpcodeBinary, payload, masked)
}

// ReadWSFrame reads a single RFC 6455 frame from r, enforcing maxBytes before
// allocating the payload buffer and validating client masking when expectMasked
// is true.
func ReadWSFrame(r *bufio.Reader, maxBytes int, expectMasked bool) (byte, []byte, error) {
	if maxBytes <= 0 {
		maxBytes = MaxWSFrameBytes
	}

	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}

	opcode := hdr[0] & 0x0f
	masked := (hdr[1] & 0x80) != 0
	if expectMasked && !masked {
		return 0, nil, errWSUnmaskedFrame
	}

	length := uint64(hdr[1] & 0x7f)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}

	if length > uint64(maxBytes) {
		return 0, nil, fmt.Errorf("websocket frame length %d exceeds limit %d: %w", length, maxBytes, errWSFrameTooLarge)
	}

	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(r, maskKey[:]); err != nil {
			return 0, nil, err
		}
	}

	// #nosec G115 -- length is bounds-checked against maxBytes above.
	payloadLen := int(length)
	payload := make([]byte, payloadLen)
	if payloadLen > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			return 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= maskKey[i%4]
			}
		}
	}

	return opcode, payload, nil
}

func writeWSFrame(w io.Writer, opcode byte, payload []byte, masked bool) error {
	payloadLen := len(payload)
	header := make([]byte, 0, 14)
	header = append(header, 0x80|(opcode&0x0f))

	var maskBit byte
	if masked {
		maskBit = 0x80
	}

	switch {
	case payloadLen < 126:
		header = append(header, maskBit|byte(payloadLen))
	case payloadLen <= 65535:
		header = append(header, maskBit|126, 0, 0)
		binary.BigEndian.PutUint16(header[len(header)-2:], uint16(payloadLen))
	default:
		header = append(header, maskBit|127, 0, 0, 0, 0, 0, 0, 0, 0)
		// #nosec G115 -- payloadLen is non-negative.
		binary.BigEndian.PutUint64(header[len(header)-8:], uint64(payloadLen))
	}

	var out []byte
	if masked {
		var maskKey [4]byte
		if _, err := crand.Read(maskKey[:]); err != nil {
			return fmt.Errorf("generate websocket mask key: %w", err)
		}
		header = append(header, maskKey[:]...)
		out = make([]byte, len(header)+payloadLen)
		copy(out, header)
		for i := range payload {
			out[len(header)+i] = payload[i] ^ maskKey[i%4]
		}
	} else {
		out = make([]byte, len(header)+payloadLen)
		copy(out, header)
		copy(out[len(header):], payload)
	}

	if _, err := w.Write(out); err != nil {
		return fmt.Errorf("write websocket frame: %w", err)
	}
	return nil
}

func computeWSAcceptKey(clientKey string) string {
	// #nosec G401 -- SHA-1 is required by RFC 6455 section 4.2.2 for Sec-WebSocket-Accept.
	h := sha1.New()
	_, _ = h.Write([]byte(strings.TrimSpace(clientKey)))
	_, _ = h.Write([]byte(wsAcceptGUID))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func hasConnectionUpgrade(values []string) bool {
	for _, headerVal := range values {
		for token := range strings.SplitSeq(headerVal, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return true
			}
		}
	}
	return false
}

func isValidWSKey(raw string) bool {
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
	return err == nil && len(decoded) == 16
}

// NewService constructs a [Service] wired with its store, resilient adapter,
// HMAC signer, WebSocket hub, auth policy, and OpenTelemetry metrics.
func NewService(
	store *StateStore,
	adapter *ResilientAdapter,
	signer *HMACSigner,
	hub *WSHub,
	auth *AuthPolicy,
	logger *slog.Logger,
) *Service {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	shutdownCtx, shutdownCancel := context.WithCancel(context.Background())
	meter := gotenberg.Meter()

	reqCounter, _ := meter.Int64Counter("gotenberg.signed_webhook_pipelines.requests")
	fallbackCounter, _ := meter.Int64Counter("gotenberg.signed_webhook_pipelines.fallbacks")
	wsSessionsGauge, _ := meter.Int64UpDownCounter("gotenberg.signed_webhook_pipelines.ws_sessions")
	durationHist, _ := meter.Float64Histogram("gotenberg.signed_webhook_pipelines.duration")

	return &Service{
		store:           store,
		adapter:         adapter,
		signer:          signer,
		hub:             hub,
		auth:            auth,
		logger:          logger,
		shutdownCtx:     shutdownCtx,
		shutdownCancel:  shutdownCancel,
		now:             time.Now,
		reqCounter:      reqCounter,
		fallbackCounter: fallbackCounter,
		wsSessionsGauge: wsSessionsGauge,
		durationHist:    durationHist,
	}
}

// AsyncCount returns the number of in-flight asynchronous pipeline deliveries.
func (s *Service) AsyncCount() int64 {
	if s == nil {
		return 0
	}
	return s.asyncCount.Load()
}

// Close closes active WebSocket sessions and waits for in-flight asynchronous
// deliveries to finish or ctx to expire.
func (s *Service) Close(ctx context.Context) {
	if s == nil {
		return
	}
	if s.hub != nil {
		s.hub.CloseAll()
	}
	if s.shutdownCancel != nil {
		s.shutdownCancel()
	}

	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
	}
}

// VerifySignature verifies an HMAC-SHA256 webhook signature against the
// service's configured [HMACSigner] using the current UTC time.
func (s *Service) VerifySignature(keyID string, timestamp int64, payload []byte, signature string) error {
	if s == nil || s.signer == nil {
		return fmt.Errorf("hmac signer is not configured: %w", ErrUnknownSigningKey)
	}
	return s.signer.Verify(keyID, timestamp, payload, signature, s.now().UTC())
}

// HandleCreate handles POST /api/v2/gootrjberg/signed-webhook-pipelines.
func (s *Service) HandleCreate(c *echo.Context) error {
	start := time.Now()
	corrID := resolveCorrelationID(c)
	reqCtx, cancel := context.WithTimeout(c.Request().Context(), s.adapter.SyncTimeout())
	defer cancel()

	authCtx, err := s.auth.Authorize(c, RoleRenderWrite)
	if err != nil {
		return s.writeAuthError(c, err, corrID)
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

	c.Request().Body = http.MaxBytesReader(c.Response(), c.Request().Body, MaxPayloadBytes)
	rawBody, err := io.ReadAll(c.Request().Body)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return writeErrorEnvelope(c, http.StatusRequestEntityTooLarge, ErrorEnvelope{
				Code:          ErrorCodeValidationFailed,
				Message:       fmt.Sprintf("request body exceeds maximum size of %d bytes", MaxPayloadBytes),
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

	var req PipelineRequest
	dec := json.NewDecoder(bytes.NewReader(rawBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || !errors.Is(dec.Decode(new(any)), io.EOF) {
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrorEnvelope{
			Code:          ErrorCodeValidationFailed,
			Message:       "request body must be valid JSON",
			Retryable:     false,
			CorrelationID: corrID,
		})
	}

	if err := req.NormalizeAndValidate(); err != nil {
		if errors.Is(err, ErrSSRFBlocked) {
			return writeErrorEnvelope(c, http.StatusForbidden, ErrorEnvelope{
				Code:          ErrorCodeSSRFBlocked,
				Message:       "webhook destination is not permitted",
				Retryable:     false,
				CorrelationID: corrID,
			})
		}
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrorEnvelope{
			Code:          ErrorCodeValidationFailed,
			Message:       err.Error(),
			Retryable:     false,
			CorrelationID: corrID,
		})
	}

	canonicalPayload, err := canonicalJSONBytes(req.EventPayload)
	if err != nil {
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrorEnvelope{
			Code:          ErrorCodeValidationFailed,
			Message:       "event_payload must be valid JSON",
			Retryable:     false,
			CorrelationID: corrID,
		})
	}
	req.EventPayload = canonicalPayload

	if err := s.adapter.ValidateTargetURL(reqCtx, req.WebhookURL); err != nil {
		if errors.Is(err, ErrSSRFBlocked) {
			return writeErrorEnvelope(c, http.StatusForbidden, ErrorEnvelope{
				Code:          ErrorCodeSSRFBlocked,
				Message:       "webhook destination is not permitted",
				Retryable:     false,
				CorrelationID: corrID,
			})
		}
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrorEnvelope{
			Code:          ErrorCodeValidationFailed,
			Message:       "invalid webhook destination",
			Retryable:     false,
			CorrelationID: corrID,
		})
	}

	payloadSum := sha256.Sum256(canonicalPayload)
	payloadSHA := hex.EncodeToString(payloadSum[:])
	redactedURL := gotenberg.RedactURL(req.WebhookURL)
	usedKeyID := req.KeyID
	if usedKeyID == "" && s.signer != nil {
		usedKeyID = s.signer.PrimaryKeyID()
	}

	binding, err := s.signer.deliveryBinding(authCtx.TenantID, usedKeyID, &req)
	if err != nil {
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrorEnvelope{Code: ErrorCodeValidationFailed, Message: "invalid webhook signing configuration", CorrelationID: corrID})
	}
	rec, replayed, err := s.store.createOrGet(
		authCtx.TenantID,
		idempotencyKey,
		redactedURL,
		req.Method,
		usedKeyID,
		payloadSHA,
		len(canonicalPayload),
		req.NodeID,
		corrID,
		s.now().UTC(),
		binding,
	)
	if err != nil {
		switch {
		case errors.Is(err, ErrIdempotencyConflict):
			return writeErrorEnvelope(c, http.StatusConflict, ErrorEnvelope{
				Code:          ErrorCodeConflict,
				Message:       "Idempotency-Key was already used with a different request payload",
				Retryable:     false,
				CorrelationID: corrID,
			})
		case errors.Is(err, ErrBackpressureSaturated):
			c.Response().Header().Set("Retry-After", defaultRetryAfterSeconds)
			return writeErrorEnvelope(c, http.StatusTooManyRequests, ErrorEnvelope{
				Code:          ErrorCodeBackpressure,
				Message:       "signed webhook pipeline capacity limit reached",
				Retryable:     true,
				CorrelationID: corrID,
			})
		default:
			return writeErrorEnvelope(c, http.StatusInternalServerError, ErrorEnvelope{
				Code:          ErrorCodeProviderUnavailable,
				Message:       "failed to persist signed webhook pipeline state",
				Retryable:     true,
				CorrelationID: corrID,
			})
		}
	}

	if replayed {
		c.Response().Header().Set("X-Idempotency-Replayed", "true")
		if rec.Status == StatusFailed {
			env := ErrorEnvelope{
				Code:                 ErrorCodeProviderUnavailable,
				Message:              "previous pipeline attempt failed",
				Retryable:            true,
				DegradedFallbackUsed: rec.DegradedFallbackUsed,
				CorrelationID:        corrID,
			}
			if rec.Error != nil {
				env = *rec.Error
			}
			status := http.StatusBadGateway
			switch env.Code {
			case ErrorCodeSSRFBlocked:
				status = http.StatusForbidden
			case ErrorCodeBackpressure:
				status = http.StatusTooManyRequests
				c.Response().Header().Set("Retry-After", defaultRetryAfterSeconds)
			case ErrorCodeProviderUnavailable:
				if env.Retryable {
					status = http.StatusServiceUnavailable
					c.Response().Header().Set("Retry-After", defaultRetryAfterSeconds)
				} else {
					status = http.StatusBadGateway
				}
			default:
				if env.Retryable {
					status = http.StatusServiceUnavailable
					c.Response().Header().Set("Retry-After", defaultRetryAfterSeconds)
				}
			}
			return writeErrorEnvelope(c, status, env)
		}
		return c.JSON(http.StatusOK, buildCreateResponse(c, rec))
	}

	if err := s.transitionAndBroadcast(rec, StatusValidated, req.NodeID, "request schema validated", map[string]string{
		"webhook_url_redacted": redactedURL,
	}); err != nil {
		return writeErrorEnvelope(c, http.StatusInternalServerError, ErrorEnvelope{
			Code:          ErrorCodeProviderUnavailable,
			Message:       "failed to advance pipeline validation state",
			Retryable:     true,
			CorrelationID: corrID,
		})
	}

	if req.Async {
		reqCopy := req
		reqCopy.EventPayload = append([]byte(nil), req.EventPayload...)
		payloadCopy := append([]byte(nil), canonicalPayload...)
		recCopy := cloneStateRecord(rec)

		s.asyncCount.Add(1)
		s.wg.Go(func() {
			defer s.asyncCount.Add(-1)

			asyncCtx, asyncCancel := context.WithTimeout(s.shutdownCtx, DefaultMediaPDFTimeout)
			defer asyncCancel()

			_ = s.executeDelivery(asyncCtx, recCopy, &reqCopy, payloadCopy, corrID)
		})

		s.recordRequestMetrics(reqCtx, "accepted", false, time.Since(start))
		return c.JSON(http.StatusAccepted, buildCreateResponse(c, rec))
	}

	deliverErr := s.executeDelivery(reqCtx, rec, &req, canonicalPayload, corrID)
	s.recordRequestMetrics(reqCtx, string(rec.Status), rec.DegradedFallbackUsed, time.Since(start))

	if deliverErr != nil {
		if errors.Is(deliverErr, ErrSSRFBlocked) {
			return writeErrorEnvelope(c, http.StatusForbidden, ErrorEnvelope{
				Code:          ErrorCodeSSRFBlocked,
				Message:       "webhook destination is not permitted",
				Retryable:     false,
				CorrelationID: corrID,
			})
		}
		var provErr *ProviderUnavailableError
		if errors.As(deliverErr, &provErr) {
			c.Response().Header().Set("Retry-After", defaultRetryAfterSeconds)
			return writeErrorEnvelope(c, http.StatusServiceUnavailable, ErrorEnvelope{
				Code:                 provErr.Code,
				Message:              provErr.Message,
				Retryable:            provErr.Retryable,
				DegradedFallbackUsed: rec.DegradedFallbackUsed,
				CorrelationID:        corrID,
			})
		}
		return writeErrorEnvelope(c, http.StatusBadGateway, ErrorEnvelope{
			Code:                 ErrorCodeProviderUnavailable,
			Message:              "signed webhook delivery failed",
			Retryable:            false,
			DegradedFallbackUsed: rec.DegradedFallbackUsed,
			CorrelationID:        corrID,
		})
	}

	return c.JSON(http.StatusOK, buildCreateResponse(c, rec))
}

// HandleGet handles GET /api/v2/gootrjberg/signed-webhook-pipelines/:id.
func (s *Service) HandleGet(c *echo.Context) error {
	ctx, cancel := context.WithTimeout(c.Request().Context(), s.adapter.SyncTimeout())
	defer cancel()
	_ = ctx

	corrID := resolveCorrelationID(c)
	authCtx, err := s.auth.Authorize(c, RoleRenderRead)
	if err != nil {
		return s.writeAuthError(c, err, corrID)
	}

	id := strings.TrimSpace(c.Param("id"))
	if err := ValidateSafeIdentifier("id", id, MaxPipelineNameLen); err != nil {
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrorEnvelope{
			Code:          ErrorCodeValidationFailed,
			Message:       err.Error(),
			Retryable:     false,
			CorrelationID: corrID,
		})
	}

	rec, err := s.store.GetForTenant(authCtx.TenantID, id)
	if err != nil {
		return s.writeLookupError(c, err, corrID)
	}

	return c.JSON(http.StatusOK, rec)
}

// HandleSnapshot handles GET /api/v2/gootrjberg/signed-webhook-pipelines/:id/snapshot.
func (s *Service) HandleSnapshot(c *echo.Context) error {
	ctx, cancel := context.WithTimeout(c.Request().Context(), s.adapter.SyncTimeout())
	defer cancel()
	_ = ctx

	corrID := resolveCorrelationID(c)
	authCtx, err := s.auth.Authorize(c, RoleRenderRead)
	if err != nil {
		return s.writeAuthError(c, err, corrID)
	}

	id := strings.TrimSpace(c.Param("id"))
	if err := ValidateSafeIdentifier("id", id, MaxPipelineNameLen); err != nil {
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrorEnvelope{
			Code:          ErrorCodeValidationFailed,
			Message:       err.Error(),
			Retryable:     false,
			CorrelationID: corrID,
		})
	}

	rec, err := s.store.GetForTenant(authCtx.TenantID, id)
	if err != nil {
		return s.writeLookupError(c, err, corrID)
	}

	resp := snapshotResponse{
		PipelineID:    rec.ID,
		TenantID:      rec.TenantID,
		AuditChecksum: rec.AuditChecksum,
		Snapshot:      rec.Snapshot,
	}

	if rawSince := strings.TrimSpace(c.QueryParam("since_lamport")); rawSince != "" {
		since, err := strconv.ParseUint(rawSince, 10, 64)
		if err != nil {
			return writeErrorEnvelope(c, http.StatusBadRequest, ErrorEnvelope{
				Code:          ErrorCodeValidationFailed,
				Message:       "since_lamport must be a non-negative integer",
				Retryable:     false,
				CorrelationID: corrID,
			})
		}
		resp.Deltas = DeltasSince(rec, since)
	}

	return c.JSON(http.StatusOK, resp)
}

// HandleDeltas handles GET /api/v2/gootrjberg/signed-webhook-pipelines/:id/deltas.
func (s *Service) HandleDeltas(c *echo.Context) error {
	ctx, cancel := context.WithTimeout(c.Request().Context(), s.adapter.SyncTimeout())
	defer cancel()
	_ = ctx

	corrID := resolveCorrelationID(c)
	authCtx, err := s.auth.Authorize(c, RoleRenderRead)
	if err != nil {
		return s.writeAuthError(c, err, corrID)
	}

	id := strings.TrimSpace(c.Param("id"))
	if err := ValidateSafeIdentifier("id", id, MaxPipelineNameLen); err != nil {
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrorEnvelope{
			Code:          ErrorCodeValidationFailed,
			Message:       err.Error(),
			Retryable:     false,
			CorrelationID: corrID,
		})
	}

	var since uint64
	if rawSince := strings.TrimSpace(c.QueryParam("since_lamport")); rawSince != "" {
		parsed, err := strconv.ParseUint(rawSince, 10, 64)
		if err != nil {
			return writeErrorEnvelope(c, http.StatusBadRequest, ErrorEnvelope{
				Code:          ErrorCodeValidationFailed,
				Message:       "since_lamport must be a non-negative integer",
				Retryable:     false,
				CorrelationID: corrID,
			})
		}
		since = parsed
	}

	rec, err := s.store.GetForTenant(authCtx.TenantID, id)
	if err != nil {
		return s.writeLookupError(c, err, corrID)
	}

	return c.JSON(http.StatusOK, deltasResponse{
		PipelineID:     rec.ID,
		TenantID:       rec.TenantID,
		SinceLamport:   since,
		CurrentLamport: rec.Lamport,
		Deltas:         DeltasSince(rec, since),
	})
}

// HandleWebSocket upgrades GET /api/v2/gootrjberg/signed-webhook-pipelines/:id/ws
// to an RFC 6455 binary WebSocket stream scoped to the authenticated tenant.
func (s *Service) HandleWebSocket(c *echo.Context) error {
	corrID := resolveCorrelationID(c)
	authCtx, err := s.auth.Authorize(c, RoleRenderRead)
	if err != nil {
		return s.writeAuthError(c, err, corrID)
	}

	id := strings.TrimSpace(c.Param("id"))
	if err := ValidateSafeIdentifier("id", id, MaxPipelineNameLen); err != nil {
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrorEnvelope{
			Code:          ErrorCodeValidationFailed,
			Message:       err.Error(),
			Retryable:     false,
			CorrelationID: corrID,
		})
	}

	_, err = s.store.GetForTenant(authCtx.TenantID, id)
	if err != nil {
		return s.writeLookupError(c, err, corrID)
	}

	var sinceLamport uint64
	if rawSince := strings.TrimSpace(c.QueryParam("since_lamport")); rawSince != "" {
		parsed, err := strconv.ParseUint(rawSince, 10, 64)
		if err != nil {
			return writeErrorEnvelope(c, http.StatusBadRequest, ErrorEnvelope{
				Code:          ErrorCodeValidationFailed,
				Message:       "since_lamport must be a non-negative integer",
				Retryable:     false,
				CorrelationID: corrID,
			})
		}
		sinceLamport = parsed
	}

	req := c.Request()
	if !strings.EqualFold(strings.TrimSpace(req.Header.Get("Upgrade")), "websocket") ||
		!hasConnectionUpgrade(req.Header.Values("Connection")) ||
		strings.TrimSpace(req.Header.Get("Sec-WebSocket-Version")) != "13" ||
		!isValidWSKey(req.Header.Get("Sec-WebSocket-Key")) {
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrorEnvelope{
			Code:          ErrorCodeValidationFailed,
			Message:       "valid RFC 6455 WebSocket upgrade headers are required",
			Retryable:     false,
			CorrelationID: corrID,
		})
	}

	if !s.hub.HasCapacity() {
		c.Response().Header().Set("Retry-After", defaultRetryAfterSeconds)
		return writeErrorEnvelope(c, http.StatusTooManyRequests, ErrorEnvelope{
			Code:          ErrorCodeBackpressure,
			Message:       "maximum WebSocket session limit reached",
			Retryable:     true,
			CorrelationID: corrID,
		})
	}

	rc := http.NewResponseController(c.Response())
	conn, rw, err := rc.Hijack()
	if err != nil {
		return writeErrorEnvelope(c, http.StatusInternalServerError, ErrorEnvelope{
			Code:          ErrorCodeProviderUnavailable,
			Message:       "failed to hijack HTTP connection for WebSocket upgrade",
			Retryable:     false,
			CorrelationID: corrID,
		})
	}

	acceptKey := computeWSAcceptKey(req.Header.Get("Sec-WebSocket-Key"))
	handshake := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + acceptKey + "\r\n\r\n"
	if _, err := rw.WriteString(handshake); err != nil {
		_ = conn.Close()
		return nil
	}
	if err := rw.Flush(); err != nil {
		_ = conn.Close()
		return nil
	}

	ws, err := s.hub.register(authCtx.TenantID, id, conn, func() ([]byte, error) {
		rec, getErr := s.store.GetForTenant(authCtx.TenantID, id)
		if getErr != nil {
			return nil, getErr
		}
		initialMsg := WSMessage{
			Kind:         "sync",
			PipelineID:   rec.ID,
			TenantID:     rec.TenantID,
			SinceLamport: sinceLamport,
			Snapshot:     rec.Snapshot,
			Deltas:       DeltasSince(rec, sinceLamport),
		}
		return json.Marshal(initialMsg)
	})
	if err != nil {
		_ = writeWSFrame(conn, WSOpcodeClose, nil, false)
		_ = conn.Close()
		return nil
	}
	if s.wsSessionsGauge != nil {
		s.wsSessionsGauge.Add(req.Context(), 1)
	}
	defer func() {
		s.hub.Unregister(ws)
		if s.wsSessionsGauge != nil {
			s.wsSessionsGauge.Add(context.Background(), -1)
		}
	}()

	for {
		opcode, payload, err := ReadWSFrame(rw.Reader, MaxWSFrameBytes, true)
		if err != nil {
			return nil
		}

		switch opcode {
		case WSOpcodeClose:
			_ = ws.writeControl(WSOpcodeClose, nil)
			return nil
		case WSOpcodePing:
			pongPayload := payload
			if len(pongPayload) > wsFrameMaxControlPayload {
				pongPayload = pongPayload[:wsFrameMaxControlPayload]
			}
			_ = ws.writeControl(WSOpcodePong, pongPayload)
		case WSOpcodeBinary:
			var clientMsg WSMessage
			if err := json.Unmarshal(payload, &clientMsg); err != nil {
				continue
			}
			if clientMsg.Kind == "sync_request" {
				latest, err := s.store.GetForTenant(authCtx.TenantID, id)
				if err != nil {
					continue
				}
				syncResp := WSMessage{
					Kind:         "sync",
					PipelineID:   latest.ID,
					TenantID:     latest.TenantID,
					SinceLamport: clientMsg.SinceLamport,
					Snapshot:     latest.Snapshot,
					Deltas:       DeltasSince(latest, clientMsg.SinceLamport),
				}
				if encoded, err := json.Marshal(syncResp); err == nil {
					ws.enqueue(encoded)
				}
			}
		}
	}
}

func (s *Service) executeDelivery(
	ctx context.Context,
	rec *StateRecord,
	req *PipelineRequest,
	canonicalPayload []byte,
	corrID string,
) error {
	if err := s.transitionAndBroadcast(rec, StatusDelivering, req.NodeID, "dispatching signed webhook", nil); err != nil {
		return err
	}

	result, err := s.adapter.Deliver(ctx, s.logger, rec, req, canonicalPayload, corrID)
	if err != nil {
		code := ErrorCodeProviderUnavailable
		msg := "signed webhook delivery failed"
		retryable := false

		var provErr *ProviderUnavailableError
		switch {
		case errors.Is(err, ErrSSRFBlocked):
			code = ErrorCodeSSRFBlocked
			msg = "webhook destination is not permitted"
		case errors.As(err, &provErr):
			code = provErr.Code
			msg = provErr.Message
			retryable = provErr.Retryable
		}

		rec.Error = &ErrorEnvelope{
			Code:                 code,
			Message:              msg,
			Retryable:            retryable,
			DegradedFallbackUsed: rec.DegradedFallbackUsed,
			CorrelationID:        corrID,
		}
		if saveErr := s.transitionAndBroadcast(rec, StatusFailed, req.NodeID, msg, map[string]string{
			"error_code": code,
		}); saveErr != nil {
			return errors.Join(err, saveErr)
		}
		return err
	}

	rec.DeliveryHTTPStatus = result.HTTPStatus
	rec.KeyID = result.KeyID
	rec.Signature = result.Signature
	rec.SignatureTimestamp = result.Timestamp

	if result.DegradedFallback {
		if result.OfflineReceipt == nil {
			return fmt.Errorf("missing fallback receipt: %w", ErrInvalidSchema)
		}
		rec.OfflineReceipt = result.OfflineReceipt
		if err := s.transitionAndBroadcast(rec, StatusDegradedFallback, req.NodeID, "downstream unavailable; queued deterministic offline receipt", map[string]string{
			"receipt_id": result.OfflineReceipt.ReceiptID,
		}); err != nil {
			return err
		}
		if s.fallbackCounter != nil {
			s.fallbackCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("gotenberg.signed_webhook_pipelines.tenant_id", rec.TenantID)))
		}
		return nil
	}

	return s.transitionAndBroadcast(rec, StatusDelivered, req.NodeID, "signed webhook delivered", map[string]string{
		"http_status": strconv.Itoa(result.HTTPStatus),
		"attempts":    strconv.Itoa(result.Attempts),
	})
}

func (s *Service) transitionAndBroadcast(
	rec *StateRecord,
	to PipelineStatus,
	nodeID, detail string,
	attrs map[string]string,
) error {
	now := s.now().UTC()
	delta, err := TransitionState(rec, to, nodeID, detail, attrs, now)
	if err != nil {
		return err
	}
	if len(rec.Deltas) > MaxDeltaHistory {
		if _, err := CompactSnapshot(rec, MaxDeltaHistory/2); err != nil {
			return err
		}
	}
	if err := s.store.Update(rec); err != nil {
		return err
	}

	ev := &CloudEvent{
		SpecVersion:          cloudEventSpecVersion,
		Type:                 EventTypeV1,
		Source:               cloudEventSource,
		ID:                   uuid.NewString(),
		Time:                 now,
		Subject:              rec.ID,
		TenantID:             rec.TenantID,
		CorrelationID:        rec.CorrelationID,
		Status:               rec.Status,
		Lamport:              rec.Lamport,
		VectorClock:          CloneVectorClock(rec.VectorClock),
		AuditChecksum:        rec.AuditChecksum,
		DegradedFallbackUsed: rec.DegradedFallbackUsed,
		Delta:                &delta,
		Snapshot:             cloneSnapshot(rec.Snapshot),
	}

	s.hub.Broadcast(rec.TenantID, rec.ID, WSMessage{
		Kind:       "delta",
		PipelineID: rec.ID,
		TenantID:   rec.TenantID,
		Event:      ev,
		Snapshot:   ev.Snapshot,
		Deltas:     []StateDelta{delta},
	})
	return nil
}

func (s *Service) recordRequestMetrics(ctx context.Context, status string, degraded bool, elapsed time.Duration) {
	attrs := metric.WithAttributes(
		attribute.String("gotenberg.signed_webhook_pipelines.status", status),
		attribute.Bool("gotenberg.signed_webhook_pipelines.degraded_fallback", degraded),
	)
	if s.reqCounter != nil {
		s.reqCounter.Add(ctx, 1, attrs)
	}
	if s.durationHist != nil {
		s.durationHist.Record(ctx, elapsed.Seconds(), attrs)
	}
}

func (s *Service) writeAuthError(c *echo.Context, err error, corrID string) error {
	if errors.Is(err, ErrForbidden) {
		return writeErrorEnvelope(c, http.StatusForbidden, ErrorEnvelope{
			Code:          ErrorCodeForbidden,
			Message:       "caller is not authorized for this tenant or action",
			Retryable:     false,
			CorrelationID: corrID,
		})
	}
	return writeErrorEnvelope(c, http.StatusUnauthorized, ErrorEnvelope{
		Code:          ErrorCodeUnauthorized,
		Message:       "authentication credentials are missing or invalid",
		Retryable:     false,
		CorrelationID: corrID,
	})
}

func (s *Service) writeLookupError(c *echo.Context, err error, corrID string) error {
	if errors.Is(err, ErrForbidden) {
		return writeErrorEnvelope(c, http.StatusForbidden, ErrorEnvelope{
			Code:          ErrorCodeForbidden,
			Message:       "access to this pipeline record is forbidden",
			Retryable:     false,
			CorrelationID: corrID,
		})
	}
	return writeErrorEnvelope(c, http.StatusNotFound, ErrorEnvelope{
		Code:          ErrorCodeNotFound,
		Message:       "signed webhook pipeline record not found",
		Retryable:     false,
		CorrelationID: corrID,
	})
}

func writeErrorEnvelope(c *echo.Context, status int, env ErrorEnvelope) error {
	return c.JSON(status, env)
}

func buildCreateResponse(c *echo.Context, rec *StateRecord) pipelineCreateResponse {
	root, _ := c.Get("rootPath").(string)
	base := strings.TrimRight(root, "/") + signedWebhookPipelinesBasePath + "/" + rec.ID
	return pipelineCreateResponse{
		Record:      rec,
		SnapshotURL: base + "/snapshot",
		DeltasURL:   base + "/deltas",
		WSURL:       base + "/ws",
	}
}

func resolveCorrelationID(c *echo.Context) string {
	if c == nil {
		return uuid.NewString()
	}
	if v, ok := c.Get("correlationId").(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	if hdr := strings.TrimSpace(c.Request().Header.Get("Gotenberg-Trace")); hdr != "" {
		return hdr
	}
	return uuid.NewString()
}

func canonicalIdempotencyKey(tenantID, idempotencyKey string) string {
	return tenantID + "\x00" + idempotencyKey
}

func wsSubKey(tenantID, pipelineID string) string {
	return tenantID + "\x00" + pipelineID
}

func isTerminalStatus(status PipelineStatus) bool {
	return status == StatusDelivered || status == StatusFailed
}

func canonicalJSONBytes(raw json.RawMessage) ([]byte, error) {
	var parsed any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&parsed); err != nil {
		return nil, err
	}
	return json.Marshal(parsed)
}

func cloneStateRecord(src *StateRecord) *StateRecord {
	if src == nil {
		return nil
	}
	cp := *src
	cp.VectorClock = CloneVectorClock(src.VectorClock)
	if len(src.PayloadJSON) > 0 {
		cp.PayloadJSON = append(json.RawMessage(nil), src.PayloadJSON...)
	}
	if src.OfflineReceipt != nil {
		rcpt := *src.OfflineReceipt
		cp.OfflineReceipt = &rcpt
	}
	if src.Snapshot != nil {
		cp.Snapshot = cloneSnapshot(src.Snapshot)
	}
	if len(src.Deltas) > 0 {
		cp.Deltas = make([]StateDelta, len(src.Deltas))
		for i := range src.Deltas {
			cp.Deltas[i] = cloneDelta(&src.Deltas[i])
		}
	}
	if src.Error != nil {
		errCopy := *src.Error
		cp.Error = &errCopy
	}
	return &cp
}
