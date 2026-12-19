package worker

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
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
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/labstack/echo/v5"
)

// Protocol headers, wire magic, and batching constants for [Service].
const (
	HeaderAPIVersion         = "X-API-Version"
	HeaderFallbackUsed       = "X-Fallback-Used"
	HeaderArrowSchemaVersion = "X-Arrow-Schema-Version"
	HeaderRetryAfter         = "Retry-After"

	ArrowBatchMagic = "ARWB"
	arrowBatchSize  = 16
	defaultRetrySec = "5"
)

var (
	redactionPattern = regexp.MustCompile(`(?i)(authorization|bearer|token)(?:\s*[:=]\s*|\s+)[^\s",}]+`)
	gqlJobIDPattern  = regexp.MustCompile(`jobStatus\s*\(\s*id\s*:\s*"([^"]+)"\s*\)`)
)

type tenantTokenEntry struct {
	tenantID string
	digest   [32]byte
}

// AuthPolicy enforces fail-closed authentication and tenant binding across
// local-rbac, oidc, and permissive-dev modes.
type AuthPolicy struct {
	verifyTenant func(context.Context, string) (string, error)
	Mode         string
	entries      []tenantTokenEntry
	OIDCIssuer   string
	OIDCAudience string
	OIDCSecret   []byte
	OIDCVerifier func(token string) (string, error)
	nowFn        func() time.Time
}

// NewAuthPolicy constructs an [AuthPolicy] from mode, comma-separated tenant=token
// bindings, and OIDC issuer/audience parameters.
func NewAuthPolicy(mode, rawTenantTokens, oidcIssuer, oidcAudience string) (*AuthPolicy, error) {
	if mode == "" {
		mode = AuthModeLocalRBAC
	}
	switch mode {
	case AuthModeLocalRBAC, AuthModeOIDC, AuthModePermissiveDev:
	default:
		return nil, fmt.Errorf("unsupported auth mode %q: %w", mode, ErrValidation)
	}

	var entries []tenantTokenEntry
	if strings.TrimSpace(rawTenantTokens) != "" {
		for pair := range strings.SplitSeq(rawTenantTokens, ",") {
			pair = strings.TrimSpace(pair)
			if pair == "" {
				continue
			}
			tenantID, token, ok := strings.Cut(pair, "=")
			tenantID = strings.TrimSpace(tenantID)
			token = strings.TrimSpace(token)
			if !ok || tenantID == "" || token == "" {
				return nil, fmt.Errorf("malformed tenant token binding: %w", ErrValidation)
			}
			if err := ValidateTenantID(tenantID); err != nil {
				return nil, err
			}
			digest := sha256.Sum256([]byte(token))
			for _, entry := range entries {
				if entry.digest == digest {
					return nil, fmt.Errorf("duplicate tenant credential: %w", ErrValidation)
				}
			}
			entries = append(entries, tenantTokenEntry{
				tenantID: tenantID,
				digest:   digest,
			})
		}
	}

	return &AuthPolicy{
		Mode:         mode,
		entries:      entries,
		OIDCIssuer:   oidcIssuer,
		OIDCAudience: oidcAudience,
		nowFn:        time.Now,
	}, nil
}

// Authenticate validates the incoming HTTP request and returns the bound tenant ID.
func (p *AuthPolicy) Authenticate(r *http.Request) (string, error) {
	if p == nil {
		return "", fmt.Errorf("auth policy not configured: %w", ErrUnauthorized)
	}

	headerTenant := strings.TrimSpace(r.Header.Get(HeaderTenantID))

	switch p.Mode {
	case AuthModePermissiveDev:
		if headerTenant == "" {
			return "dev-tenant", nil
		}
		if err := ValidateTenantID(headerTenant); err != nil {
			return "", err
		}
		return headerTenant, nil

	case AuthModeLocalRBAC:
		token, ok := extractBearerToken(r.Header.Get("Authorization"))
		if !ok {
			return "", fmt.Errorf("missing bearer token: %w", ErrUnauthorized)
		}
		gotDigest := sha256.Sum256([]byte(token))
		matchedTenant := ""
		matched := false
		for _, entry := range p.entries {
			if subtle.ConstantTimeCompare(entry.digest[:], gotDigest[:]) == 1 {
				matchedTenant = entry.tenantID
				matched = true
			}
		}
		if !matched {
			return "", fmt.Errorf("invalid credentials: %w", ErrUnauthorized)
		}
		if headerTenant != "" && headerTenant != matchedTenant {
			return "", fmt.Errorf("tenant header does not match authenticated token: %w", ErrForbidden)
		}
		return matchedTenant, nil

	case AuthModeOIDC:
		token, ok := extractBearerToken(r.Header.Get("Authorization"))
		if !ok {
			return "", fmt.Errorf("missing bearer token: %w", ErrUnauthorized)
		}
		var tenantID string
		var err error
		if p.verifyTenant != nil {
			tenantID, err = p.verifyTenant(r.Context(), token)
		} else {
			tenantID, err = p.verifyOIDCToken(token)
		}
		if err != nil {
			return "", err
		}
		if err := ValidateTenantID(tenantID); err != nil {
			return "", fmt.Errorf("invalid oidc tenant_id claim: %w", ErrUnauthorized)
		}
		if headerTenant != "" && headerTenant != tenantID {
			return "", fmt.Errorf("tenant header does not match oidc tenant_id claim: %w", ErrForbidden)
		}
		return tenantID, nil

	default:
		return "", fmt.Errorf("unsupported auth mode: %w", ErrUnauthorized)
	}
}

func (p *AuthPolicy) verifyOIDCToken(token string) (string, error) {
	if p.OIDCVerifier != nil {
		tenantID, err := p.OIDCVerifier(token)
		if err != nil {
			return "", fmt.Errorf("verify oidc token: %w", ErrUnauthorized)
		}
		return tenantID, nil
	}
	if len(p.OIDCSecret) == 0 {
		return "", fmt.Errorf("oidc verifier not configured: %w", ErrUnauthorized)
	}

	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", fmt.Errorf("malformed jwt: %w", ErrUnauthorized)
	}
	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", fmt.Errorf("decode jwt header: %w", ErrUnauthorized)
	}
	var hdr struct {
		Alg string `json:"alg"`
	}
	if err := json.Unmarshal(headerBytes, &hdr); err != nil || hdr.Alg != "HS256" {
		return "", fmt.Errorf("unsupported jwt alg: %w", ErrUnauthorized)
	}

	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", fmt.Errorf("decode jwt signature: %w", ErrUnauthorized)
	}
	mac := hmac.New(sha256.New, p.OIDCSecret)
	mac.Write([]byte(parts[0] + "." + parts[1]))
	if !hmac.Equal(sigBytes, mac.Sum(nil)) {
		return "", fmt.Errorf("jwt signature verification failed: %w", ErrUnauthorized)
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", fmt.Errorf("decode jwt payload: %w", ErrUnauthorized)
	}
	var claims struct {
		Iss      string `json:"iss"`
		Aud      any    `json:"aud"`
		Exp      int64  `json:"exp"`
		TenantID string `json:"tenant_id"`
	}
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return "", fmt.Errorf("unmarshal jwt claims: %w", ErrUnauthorized)
	}
	if p.OIDCIssuer != "" && claims.Iss != p.OIDCIssuer {
		return "", fmt.Errorf("jwt issuer mismatch: %w", ErrUnauthorized)
	}
	if p.OIDCAudience != "" && !audienceContains(claims.Aud, p.OIDCAudience) {
		return "", fmt.Errorf("jwt audience mismatch: %w", ErrUnauthorized)
	}
	if claims.Exp <= p.nowFn().Unix() {
		return "", fmt.Errorf("jwt expired: %w", ErrUnauthorized)
	}
	if claims.TenantID == "" {
		return "", fmt.Errorf("missing tenant_id claim: %w", ErrUnauthorized)
	}
	return claims.TenantID, nil
}

func audienceContains(aud any, target string) bool {
	switch v := aud.(type) {
	case string:
		return v == target
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s == target {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func extractBearerToken(authHeader string) (string, bool) {
	parts := strings.SplitN(strings.TrimSpace(authHeader), " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", false
	}
	token := strings.TrimSpace(parts[1])
	if token == "" {
		return "", false
	}
	return token, true
}

// StateStore persists [StateRecord] entries atomically with 0o600 permissions
// and enforces idempotent check-and-insert semantics.
type StateStore struct {
	mu               sync.Mutex
	stateDir         string
	filePath         string
	records          map[string]*StateRecord
	idempotencyIndex map[string]string
}

type persistedStateSnapshot struct {
	Records map[string]*StateRecord `json:"records"`
}

// NewStateStore initializes a durable [StateStore] rooted at stateDir.
func NewStateStore(stateDir string) (*StateStore, error) {
	if stateDir != "" && HasPathTraversal(stateDir) {
		return nil, fmt.Errorf("state directory %q rejected: %w", stateDir, ErrPathTraversal)
	}
	if stateDir == "" {
		dir, err := os.MkdirTemp("", "gootrjberg-f06-state-*")
		if err != nil {
			return nil, fmt.Errorf("create temp state dir: %w", err)
		}
		stateDir = dir
	} else {
		stateDir = filepath.Clean(stateDir)
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			return nil, fmt.Errorf("create state dir: %w", err)
		}
	}

	store := &StateStore{
		stateDir:         stateDir,
		filePath:         filepath.Join(stateDir, "state.json"),
		records:          make(map[string]*StateRecord),
		idempotencyIndex: make(map[string]string),
	}
	if err := store.Load(); err != nil {
		return nil, err
	}
	return store, nil
}

// Load reads persisted records from disk if state.json exists.
func (s *StateStore) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	info, err := os.Stat(s.filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat state file: %w", err)
	}
	if info.Size() > MaxStateFileBytes {
		return fmt.Errorf("state file size %d exceeds %d bytes: %w", info.Size(), MaxStateFileBytes, ErrValidation)
	}

	raw, err := os.ReadFile(s.filePath)
	if err != nil {
		return fmt.Errorf("read state file: %w", err)
	}
	if len(raw) == 0 {
		return nil
	}

	var snap persistedStateSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return fmt.Errorf("unmarshal state snapshot: %w", err)
	}
	s.records = make(map[string]*StateRecord, len(snap.Records))
	s.idempotencyIndex = make(map[string]string, len(snap.Records))
	for id, rec := range snap.Records {
		if rec == nil {
			continue
		}
		s.records[id] = rec
		if rec.IdempotencyKey != "" {
			s.idempotencyIndex[idempotencyCompositeKey(rec.TenantID, rec.IdempotencyKey)] = rec.ID
		}
	}
	return nil
}

// ReserveIdempotent atomically checks for an existing idempotency key for tenantID
// and either replays the matching record, returns [ErrIdempotencyConflict], or
// creates and persists a new record via createFn.
func (s *StateStore) ReserveIdempotent(
	tenantID string,
	idempotencyKey string,
	payloadSHA256 string,
	createFn func() (*StateRecord, error),
) (*StateRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	composite := idempotencyCompositeKey(tenantID, idempotencyKey)
	if idempotencyKey != "" {
		if existingID, ok := s.idempotencyIndex[composite]; ok {
			if existing, exists := s.records[existingID]; exists {
				if existing.PayloadSHA256 == payloadSHA256 {
					return cloneStateRecord(existing), true, nil
				}
				return nil, false, fmt.Errorf("idempotency key %q reused with different payload: %w", idempotencyKey, ErrIdempotencyConflict)
			}
		}
	}

	if len(s.records) >= MaxStateRecords {
		s.evictOldestTerminalLocked()
	}

	rec, err := createFn()
	if err != nil {
		return nil, false, err
	}
	rec.PayloadJSON = redactSensitiveText(rec.PayloadJSON)
	stored := cloneStateRecord(rec)
	s.records[stored.ID] = stored
	if idempotencyKey != "" {
		s.idempotencyIndex[composite] = stored.ID
	}
	if err := s.persistLocked(); err != nil {
		delete(s.records, stored.ID)
		if idempotencyKey != "" {
			delete(s.idempotencyIndex, composite)
		}
		return nil, false, err
	}
	return cloneStateRecord(stored), false, nil
}

// Get returns a deep copy of the [StateRecord] identified by id.
func (s *StateStore) Get(id string) (*StateRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rec, ok := s.records[id]
	if !ok {
		return nil, fmt.Errorf("state record %q: %w", id, ErrNotFound)
	}
	return cloneStateRecord(rec), nil
}

// Save updates and atomically persists rec to disk.
func (s *StateStore) Save(rec *StateRecord) error {
	if rec == nil || rec.ID == "" {
		return fmt.Errorf("invalid state record: %w", ErrValidation)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	stored := cloneStateRecord(rec)
	stored.PayloadJSON = redactSensitiveText(stored.PayloadJSON)
	s.records[stored.ID] = stored
	if stored.IdempotencyKey != "" {
		s.idempotencyIndex[idempotencyCompositeKey(stored.TenantID, stored.IdempotencyKey)] = stored.ID
	}
	return s.persistLocked()
}

func (s *StateStore) persistLocked() error {
	raw, err := json.Marshal(persistedStateSnapshot{Records: s.records})
	if err != nil {
		return fmt.Errorf("marshal state snapshot: %w", err)
	}
	if int64(len(raw)) > MaxStateFileBytes {
		return fmt.Errorf("serialized state size %d exceeds %d bytes: %w", len(raw), MaxStateFileBytes, ErrValidation)
	}

	tmp, err := os.CreateTemp(s.stateDir, "state-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp state file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp state file: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp state file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp state file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp state file: %w", err)
	}
	if err := os.Rename(tmpName, s.filePath); err != nil {
		return fmt.Errorf("atomic rename state file: %w", err)
	}
	cleanup = false
	return nil
}

func (s *StateStore) evictOldestTerminalLocked() {
	var oldestID string
	var oldestTime time.Time
	for id, rec := range s.records {
		if !IsTerminalStatus(rec.Status) {
			continue
		}
		if oldestID == "" || rec.UpdatedAt.Before(oldestTime) {
			oldestID = id
			oldestTime = rec.UpdatedAt
		}
	}
	if oldestID != "" {
		rec := s.records[oldestID]
		if rec.IdempotencyKey != "" {
			delete(s.idempotencyIndex, idempotencyCompositeKey(rec.TenantID, rec.IdempotencyKey))
		}
		delete(s.records, oldestID)
	}
}

func idempotencyCompositeKey(tenantID, key string) string {
	return tenantID + "\x00" + key
}

func redactSensitiveText(in string) string {
	if in == "" {
		return in
	}
	return redactionPattern.ReplaceAllString(in, "$1:[REDACTED]")
}

func cloneStateRecord(rec *StateRecord) *StateRecord {
	if rec == nil {
		return nil
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		cp := *rec
		return &cp
	}
	var out StateRecord
	if err := json.Unmarshal(raw, &out); err != nil {
		cp := *rec
		return &cp
	}
	return &out
}

// EventBroker manages bounded per-job CloudEvents 1.0 ring buffers and live SSE subscribers.
type EventBroker struct {
	mu          sync.Mutex
	maxPerJob   int
	seq         atomic.Uint64
	buffers     map[string][]CloudEvent
	subscribers map[string]map[chan CloudEvent]struct{}
}

// NewEventBroker creates a bounded [EventBroker] retaining up to maxPerJob events per job.
func NewEventBroker(maxPerJob int) *EventBroker {
	if maxPerJob <= 0 {
		maxPerJob = EventBufferSize
	}
	return &EventBroker{
		maxPerJob:   maxPerJob,
		buffers:     make(map[string][]CloudEvent),
		subscribers: make(map[string]map[chan CloudEvent]struct{}),
	}
}

// Publish wraps data in a CloudEvents 1.0 envelope, appends it to jobID's ring
// buffer, and broadcasts it to live subscribers.
func (b *EventBroker) Publish(jobID string, data any) CloudEvent {
	evt := CloudEvent{
		SpecVersion:     CloudEventsSpecVersion,
		ID:              fmt.Sprintf("evt-%d", b.seq.Add(1)),
		Source:          BaseRoute,
		Type:            EventTypeV1,
		Subject:         jobID,
		Time:            time.Now().UTC(),
		DataContentType: "application/json",
		Data:            data,
	}

	b.mu.Lock()
	b.buffers[jobID] = append(b.buffers[jobID], evt)
	if len(b.buffers[jobID]) > b.maxPerJob {
		b.buffers[jobID] = b.buffers[jobID][len(b.buffers[jobID])-b.maxPerJob:]
	}

	for ch := range b.subscribers[jobID] {
		select {
		case ch <- evt:
		default:
		}
	}
	b.mu.Unlock()

	return evt
}

// Subscribe returns buffered events occurring after lastEventID along with a
// live subscriber channel and an unsubscribe callback.
func (b *EventBroker) Subscribe(jobID, lastEventID string) ([]CloudEvent, chan CloudEvent, func()) {
	ch := make(chan CloudEvent, 64)

	b.mu.Lock()
	buf := b.buffers[jobID]
	start := 0
	if lastEventID != "" {
		for i, evt := range buf {
			if evt.ID == lastEventID {
				start = i + 1
				break
			}
		}
	}
	var replay []CloudEvent
	if start < len(buf) {
		replay = make([]CloudEvent, len(buf)-start)
		copy(replay, buf[start:])
	}

	if b.subscribers[jobID] == nil {
		b.subscribers[jobID] = make(map[chan CloudEvent]struct{})
	}
	b.subscribers[jobID][ch] = struct{}{}
	b.mu.Unlock()

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			b.mu.Lock()
			if subs, ok := b.subscribers[jobID]; ok {
				delete(subs, ch)
				if len(subs) == 0 {
					delete(b.subscribers, jobID)
				}
			}
			b.mu.Unlock()
		})
	}
	return replay, ch, unsubscribe
}

// SynthesizeTerminalEvent produces a CloudEvents 1.0 terminal event from a
// persisted [StateRecord] when in-memory history is absent after a restart.
func (b *EventBroker) SynthesizeTerminalEvent(rec *StateRecord) CloudEvent {
	ts := rec.UpdatedAt
	if rec.CompletedAt != nil {
		ts = *rec.CompletedAt
	}
	return CloudEvent{
		SpecVersion:     CloudEventsSpecVersion,
		ID:              fmt.Sprintf("evt-terminal-%s", rec.ID),
		Source:          BaseRoute,
		Type:            EventTypeV1,
		Subject:         rec.ID,
		Time:            ts.UTC(),
		DataContentType: "application/json",
		Data: map[string]any{
			"job_id":                 rec.ID,
			"tenant_id":              rec.TenantID,
			"status":                 rec.Status,
			"plan_checksum":          rec.PlanChecksum,
			"backend_used":           rec.BackendUsed,
			"degraded_fallback_used": rec.DegradedFallbackUsed,
			"audit_checksum":         rec.AuditChecksum,
			"terminal_replay":        true,
		},
	}
}

// ServiceConfig configures a worker pool isolation [Service].
type ServiceConfig struct {
	Auth                *AuthPolicy
	StateDir            string
	SpillDir            string
	MaxWorkersPerTenant int
	MaxGlobalWorkers    int
	MaxQueryMemoryBytes int64
	CursorSecret        []byte
	PrimaryExecutor     PoolExecutor
	Logger              *slog.Logger
}

// Service implements the R01-F06 HTTP, SSE, GraphQL, and Arrow-batch endpoints.
type Service struct {
	auth                *AuthPolicy
	authz               *R22BitmapAuthorizer
	index               *FederatedIndex
	planner             *QueryPlanner
	supervisor          *PoolSupervisor
	store               *StateStore
	broker              *EventBroker
	maxQueryMemoryBytes int64
	logger              *slog.Logger

	bgCtx    context.Context
	bgCancel context.CancelFunc
	wg       sync.WaitGroup
}

// NewService constructs a fully wired [Service].
func NewService(cfg ServiceConfig) (*Service, error) {
	if cfg.Auth == nil {
		auth, err := NewAuthPolicy(AuthModeLocalRBAC, "", "", "")
		if err != nil {
			return nil, err
		}
		cfg.Auth = auth
	}
	secret := cfg.CursorSecret
	if len(secret) == 0 {
		secret = make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return nil, fmt.Errorf("generate cursor secret: %w", err)
		}
	}
	if cfg.SpillDir != "" && HasPathTraversal(cfg.SpillDir) {
		return nil, fmt.Errorf("spill directory %q rejected: %w", cfg.SpillDir, ErrPathTraversal)
	}
	spillDir := cfg.SpillDir
	if spillDir == "" {
		dir, err := os.MkdirTemp("", "gootrjberg-f06-spill-*")
		if err != nil {
			return nil, fmt.Errorf("create temp spill dir: %w", err)
		}
		spillDir = dir
	} else {
		spillDir = filepath.Clean(spillDir)
		if err := os.MkdirAll(spillDir, 0o700); err != nil {
			return nil, fmt.Errorf("create spill dir: %w", err)
		}
	}

	store, err := NewStateStore(cfg.StateDir)
	if err != nil {
		return nil, fmt.Errorf("initialize state store: %w", err)
	}

	authz := NewR22BitmapAuthorizer()
	index := NewFederatedIndex(authz)
	planner := NewQueryPlanner(index, authz, secret, spillDir)
	supervisor := NewPoolSupervisor(index, planner, cfg.PrimaryExecutor, cfg.MaxWorkersPerTenant, cfg.MaxGlobalWorkers)
	broker := NewEventBroker(EventBufferSize)

	bgCtx, bgCancel := context.WithCancel(context.Background())

	return &Service{
		auth:                cfg.Auth,
		authz:               authz,
		index:               index,
		planner:             planner,
		supervisor:          supervisor,
		store:               store,
		broker:              broker,
		maxQueryMemoryBytes: cfg.MaxQueryMemoryBytes,
		logger:              cfg.Logger,
		bgCtx:               bgCtx,
		bgCancel:            bgCancel,
	}, nil
}

// Index returns the service's [FederatedIndex].
func (s *Service) Index() *FederatedIndex {
	return s.index
}

// Authorizer returns the service's [R22BitmapAuthorizer].
func (s *Service) Authorizer() *R22BitmapAuthorizer {
	return s.authz
}

// Supervisor returns the service's [PoolSupervisor].
func (s *Service) Supervisor() *PoolSupervisor {
	return s.supervisor
}

// Store returns the service's [StateStore].
func (s *Service) Store() *StateStore {
	return s.store
}

// Broker returns the service's [EventBroker].
func (s *Service) Broker() *EventBroker {
	return s.broker
}

// Close cancels background worker pool jobs and waits for them to drain.
func (s *Service) Close(ctx context.Context) error {
	s.bgCancel()
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wait for background worker pool jobs: %w", ctx.Err())
	}
}

// HandleCreateQuery handles POST /api/v2/gootrjberg/worker-pool-isolation.
func (s *Service) HandleCreateQuery(c *echo.Context) error {
	corrID := correlationIDFromRequest(c.Request())
	tenantID, err := s.auth.Authenticate(c.Request())
	if err != nil {
		return writeMappedError(c, corrID, err)
	}

	idempotencyKey := strings.TrimSpace(c.Request().Header.Get(HeaderIdempotencyKey))
	if idempotencyKey == "" {
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrorEnvelope{
			Code:          ErrCodeValidation,
			Message:       "missing required Idempotency-Key header",
			CorrelationID: corrID,
		})
	}
	if err := ValidateSafeIdentifier(idempotencyKey); err != nil {
		return writeMappedError(c, corrID, err)
	}

	body, err := readBoundedBody(c.Request().Body)
	if err != nil {
		return writeMappedError(c, corrID, err)
	}

	var req QueryRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrorEnvelope{
			Code:          ErrCodeValidation,
			Message:       "invalid JSON request body",
			CorrelationID: corrID,
		})
	}
	if req.ZedToken == "" {
		req.ZedToken = strings.TrimSpace(c.Request().Header.Get(HeaderZedToken))
	}
	if (req.MemoryBudgetBytes == 0 || req.MemoryBudgetBytes > s.maxQueryMemoryBytes) && s.maxQueryMemoryBytes > 0 && req.MemoryBudgetBytes <= MaxQueryMemoryBytes {
		req.MemoryBudgetBytes = s.maxQueryMemoryBytes
	}
	if err := req.NormalizeAndValidate(tenantID); err != nil {
		return writeMappedError(c, corrID, err)
	}

	digest, canonicalJSON, err := CanonicalQueryDigest(&req)
	if err != nil {
		return writeMappedError(c, corrID, err)
	}

	rec, replayed, err := s.store.ReserveIdempotent(tenantID, idempotencyKey, digest, func() (*StateRecord, error) {
		now := time.Now().UTC()
		newRec := &StateRecord{
			ID:             generateJobID(),
			Entity:         EntityName,
			TenantID:       tenantID,
			IdempotencyKey: idempotencyKey,
			PayloadSHA256:  digest,
			PayloadJSON:    string(canonicalJSON),
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		if transErr := TransitionState(newRec, JobStatusQueued, "query accepted", now); transErr != nil {
			return nil, transErr
		}
		return newRec, nil
	})
	if err != nil {
		return writeMappedError(c, corrID, err)
	}

	root, _ := c.Get("rootPath").(string)
	root = strings.TrimRight(root, "/")
	if replayed {
		s.setQueryResponseHeaders(c, corrID, tenantID, idempotencyKey, rec, true)
		return c.JSON(http.StatusOK, CreateQueryResponse{
			Record:              rec,
			EventsURL:           fmt.Sprintf("%s/%s/events", root+BaseRoute, rec.ID),
			StreamURL:           root + StreamRoute,
			IdempotencyReplayed: true,
		})
	}

	s.publishStatusEvent(rec, "query accepted")

	if req.Async {
		reqCopy := req
		s.wg.Add(1)
		go func(jobID string) {
			defer s.wg.Done()
			_, _ = s.runQueryRecord(s.bgCtx, jobID, &reqCopy)
		}(rec.ID)

		s.setQueryResponseHeaders(c, corrID, tenantID, idempotencyKey, rec, false)
		return c.JSON(http.StatusAccepted, CreateQueryResponse{
			Record:              rec,
			EventsURL:           fmt.Sprintf("%s/%s/events", root+BaseRoute, rec.ID),
			StreamURL:           root + StreamRoute,
			IdempotencyReplayed: false,
		})
	}

	updatedRec, execErr := s.runQueryRecord(c.Request().Context(), rec.ID, &req)
	if execErr != nil {
		return writeMappedError(c, corrID, execErr)
	}

	s.setQueryResponseHeaders(c, corrID, tenantID, idempotencyKey, updatedRec, false)
	return c.JSON(http.StatusOK, CreateQueryResponse{
		Record:              updatedRec,
		EventsURL:           fmt.Sprintf("%s/%s/events", root+BaseRoute, updatedRec.ID),
		StreamURL:           root + StreamRoute,
		IdempotencyReplayed: false,
	})
}

func (s *Service) runQueryRecord(ctx context.Context, jobID string, req *QueryRequest) (*StateRecord, error) {
	rec, err := s.store.Get(jobID)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	if err := TransitionState(rec, JobStatusPlanning, "cost-based query planning", now); err != nil {
		return nil, err
	}
	if err := s.store.Save(rec); err != nil {
		return nil, err
	}
	s.publishStatusEvent(rec, "cost-based query planning")

	now = time.Now().UTC()
	if err := TransitionState(rec, JobStatusExecuting, "executing tenant-isolated worker pool query", now); err != nil {
		return nil, err
	}
	if err := s.store.Save(rec); err != nil {
		return nil, err
	}
	s.publishStatusEvent(rec, "executing tenant-isolated worker pool query")

	res, execErr := s.supervisor.ExecuteQuery(ctx, req)
	now = time.Now().UTC()
	if execErr != nil {
		env := envelopeFromError(execErr, "")
		rec.Error = &env
		_ = TransitionState(rec, JobStatusFailed, env.Message, now)
		rec.CompletedAt = &now
		_ = s.store.Save(rec)
		s.publishStatusEvent(rec, env.Message)
		return rec, execErr
	}

	rec.Result = res
	rec.BackendUsed = res.BackendUsed
	rec.DegradedFallbackUsed = res.DegradedFallbackUsed
	rec.CursorToken = res.NextCursor
	spillCopy := res.Spill
	rec.SpillMetrics = &spillCopy
	if res.Plan != nil {
		rec.PlanChecksum = res.Plan.PlanChecksum
	}
	rec.CompletedAt = &now

	targetStatus := JobStatusCompleted
	detail := "query completed"
	if res.DegradedFallbackUsed {
		targetStatus = JobStatusDegradedCompleted
		detail = "query completed via offline fallback"
	}
	if err := TransitionState(rec, targetStatus, detail, now); err != nil {
		return nil, err
	}
	if err := s.store.Save(rec); err != nil {
		return nil, err
	}
	s.publishStatusEvent(rec, detail)
	return rec, nil
}

func (s *Service) publishStatusEvent(rec *StateRecord, detail string) {
	s.broker.Publish(rec.ID, map[string]any{
		"job_id":                 rec.ID,
		"tenant_id":              rec.TenantID,
		"status":                 rec.Status,
		"detail":                 detail,
		"plan_checksum":          rec.PlanChecksum,
		"backend_used":           rec.BackendUsed,
		"degraded_fallback_used": rec.DegradedFallbackUsed,
		"audit_checksum":         rec.AuditChecksum,
	})
}

func (s *Service) setQueryResponseHeaders(c *echo.Context, corrID, tenantID, idempotencyKey string, rec *StateRecord, replayed bool) {
	h := c.Response().Header()
	h.Set(HeaderAPIVersion, SchemaVersionV2)
	h.Set(HeaderTenantID, tenantID)
	h.Set(HeaderIdempotencyKey, idempotencyKey)
	h.Set(HeaderIdempotencyReplayed, strconv.FormatBool(replayed))
	h.Set(HeaderFallbackUsed, strconv.FormatBool(rec.DegradedFallbackUsed))
	if corrID != "" {
		h.Set(HeaderCorrelationID, corrID)
	}
	if rec.PlanChecksum != "" {
		h.Set(HeaderPlanChecksum, rec.PlanChecksum)
	}
	spilled := rec.SpillMetrics != nil && rec.SpillMetrics.SpilledToDisk
	h.Set(HeaderSpillUsed, strconv.FormatBool(spilled))
}

// HandleGetJob handles GET /api/v2/gootrjberg/worker-pool-isolation/:id.
func (s *Service) HandleGetJob(c *echo.Context) error {
	corrID := correlationIDFromRequest(c.Request())
	tenantID, err := s.auth.Authenticate(c.Request())
	if err != nil {
		return writeMappedError(c, corrID, err)
	}

	jobID := strings.TrimSpace(c.Param("id"))
	if err := ValidateSafeIdentifier(jobID); err != nil {
		return writeMappedError(c, corrID, err)
	}

	rec, err := s.store.Get(jobID)
	if err != nil {
		return writeMappedError(c, corrID, err)
	}
	if rec.TenantID != tenantID {
		return writeMappedError(c, corrID, fmt.Errorf("cross-tenant job access denied: %w", ErrForbidden))
	}
	if err := VerifyAuditChain(rec); err != nil {
		return writeErrorEnvelope(c, http.StatusInternalServerError, ErrorEnvelope{
			Code:          ErrCodeTamperDetected,
			Message:       "state record audit chain verification failed",
			CorrelationID: corrID,
		})
	}

	c.Response().Header().Set(HeaderAPIVersion, SchemaVersionV2)
	c.Response().Header().Set(HeaderTenantID, tenantID)
	return c.JSON(http.StatusOK, rec)
}

// HandleStreamEvents handles GET /api/v2/gootrjberg/worker-pool-isolation/:id/events.
func (s *Service) HandleStreamEvents(c *echo.Context) error {
	corrID := correlationIDFromRequest(c.Request())
	tenantID, err := s.auth.Authenticate(c.Request())
	if err != nil {
		return writeMappedError(c, corrID, err)
	}

	jobID := strings.TrimSpace(c.Param("id"))
	if err := ValidateSafeIdentifier(jobID); err != nil {
		return writeMappedError(c, corrID, err)
	}

	rec, err := s.store.Get(jobID)
	if err != nil {
		return writeMappedError(c, corrID, err)
	}
	if rec.TenantID != tenantID {
		return writeMappedError(c, corrID, fmt.Errorf("cross-tenant event stream denied: %w", ErrForbidden))
	}

	lastEventID := strings.TrimSpace(c.Request().Header.Get("Last-Event-ID"))
	replay, ch, unsubscribe := s.broker.Subscribe(jobID, lastEventID)
	defer unsubscribe()

	w := c.Response()
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	h.Set(HeaderAPIVersion, SchemaVersionV2)
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)

	// Post-restart terminal replay when in-memory ring buffer is empty.
	if len(replay) == 0 && IsTerminalStatus(rec.Status) && lastEventID != "" {
		return nil
	}
	if len(replay) == 0 && IsTerminalStatus(rec.Status) {
		evt := s.broker.SynthesizeTerminalEvent(rec)
		if err := writeSSEEvent(w, evt); err != nil {
			return nil
		}
		_ = rc.Flush()
		return nil
	}

	for _, evt := range replay {
		if err := writeSSEEvent(w, evt); err != nil {
			return nil
		}
		_ = rc.Flush()
		if isTerminalCloudEvent(evt) {
			return nil
		}
	}

	// Re-check persisted state in case the job finished between subscribe and replay.
	if current, getErr := s.store.Get(jobID); getErr == nil && IsTerminalStatus(current.Status) {
		terminalSent := false
		for {
			select {
			case evt := <-ch:
				if err := writeSSEEvent(w, evt); err != nil {
					return nil
				}
				_ = rc.Flush()
				if isTerminalCloudEvent(evt) {
					terminalSent = true
				}
			default:
				if !terminalSent {
					synth := s.broker.SynthesizeTerminalEvent(current)
					_ = writeSSEEvent(w, synth)
					_ = rc.Flush()
				}
				return nil
			}
		}
	}

	reqCtx := c.Request().Context()
	for {
		select {
		case <-reqCtx.Done():
			return nil
		case evt := <-ch:
			if err := writeSSEEvent(w, evt); err != nil {
				return nil
			}
			_ = rc.Flush()
			if isTerminalCloudEvent(evt) {
				return nil
			}
		}
	}
}

func writeSSEEvent(w io.Writer, evt CloudEvent) error {
	payload, err := json.Marshal(evt)
	if err != nil {
		return fmt.Errorf("marshal cloud event: %w", err)
	}
	_, err = fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", evt.ID, evt.Type, payload)
	return err
}

func isTerminalCloudEvent(evt CloudEvent) bool {
	m, ok := evt.Data.(map[string]any)
	if !ok {
		return false
	}
	switch v := m["status"].(type) {
	case JobStatus:
		return IsTerminalStatus(v)
	case string:
		return IsTerminalStatus(JobStatus(v))
	default:
		return false
	}
}

// HandleGraphQL handles POST /api/v2/gootrjberg/worker-pool-isolation/graphql.
func (s *Service) HandleGraphQL(c *echo.Context) error {
	corrID := correlationIDFromRequest(c.Request())
	tenantID, err := s.auth.Authenticate(c.Request())
	if err != nil {
		return writeMappedError(c, corrID, err)
	}

	body, err := readBoundedBody(c.Request().Body)
	if err != nil {
		return writeMappedError(c, corrID, err)
	}

	var gqlReq GraphQLRequest
	if err := json.Unmarshal(body, &gqlReq); err != nil || strings.TrimSpace(gqlReq.Query) == "" {
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrorEnvelope{
			Code:          ErrCodeValidation,
			Message:       "invalid GraphQL request payload",
			CorrelationID: corrID,
		})
	}

	data := make(map[string]any)
	var gqlErrors []GraphQLError
	handled := false

	if strings.Contains(gqlReq.Query, "workerPoolQuery") {
		handled = true
		qReq := buildQueryRequestFromGraphQL(gqlReq.Variables, c.Request().Header.Get(HeaderZedToken))
		if (qReq.MemoryBudgetBytes == 0 || qReq.MemoryBudgetBytes > s.maxQueryMemoryBytes) && s.maxQueryMemoryBytes > 0 && qReq.MemoryBudgetBytes <= MaxQueryMemoryBytes {
			qReq.MemoryBudgetBytes = s.maxQueryMemoryBytes
		}
		if err := qReq.NormalizeAndValidate(tenantID); err != nil {
			gqlErrors = append(gqlErrors, GraphQLError{
				Message:    err.Error(),
				Extensions: map[string]any{"code": ErrCodeValidation},
			})
		} else {
			res, execErr := s.supervisor.ExecuteQuery(c.Request().Context(), &qReq)
			if execErr != nil {
				env := envelopeFromError(execErr, corrID)
				gqlErrors = append(gqlErrors, GraphQLError{
					Message:    env.Message,
					Extensions: map[string]any{"code": env.Code},
				})
			} else {
				data["workerPoolQuery"] = map[string]any{
					"hits":         res.Hits,
					"plan":         res.Plan,
					"nextCursor":   res.NextCursor,
					"hasMore":      res.HasMore,
					"totalMatched": res.TotalMatched,
					"spillMetrics": res.Spill,
					"fallbackUsed": res.DegradedFallbackUsed,
					"backendUsed":  res.BackendUsed,
				}
			}
		}
	}

	if strings.Contains(gqlReq.Query, "poolStats") {
		handled = true
		data["poolStats"] = s.supervisor.Stats(tenantID)
	}

	if strings.Contains(gqlReq.Query, "jobStatus") {
		handled = true
		jobID := extractGraphQLJobID(gqlReq)
		if err := ValidateSafeIdentifier(jobID); err != nil {
			gqlErrors = append(gqlErrors, GraphQLError{
				Message:    "invalid jobStatus id argument",
				Extensions: map[string]any{"code": ErrCodeValidation},
			})
		} else {
			rec, getErr := s.store.Get(jobID)
			switch {
			case getErr != nil:
				gqlErrors = append(gqlErrors, GraphQLError{
					Message:    "job not found",
					Extensions: map[string]any{"code": ErrCodeNotFound},
				})
			case rec.TenantID != tenantID:
				return writeMappedError(c, corrID, fmt.Errorf("cross-tenant graphql jobStatus denied: %w", ErrForbidden))
			default:
				data["jobStatus"] = rec
			}
		}
	}

	if !handled {
		gqlErrors = append(gqlErrors, GraphQLError{
			Message:    "unsupported GraphQL field: expected workerPoolQuery, poolStats, or jobStatus",
			Extensions: map[string]any{"code": ErrCodeValidation},
		})
	}

	c.Response().Header().Set(HeaderAPIVersion, SchemaVersionV2)
	return c.JSON(http.StatusOK, GraphQLResponse{
		Data:   data,
		Errors: gqlErrors,
	})
}

func buildQueryRequestFromGraphQL(vars map[string]any, headerZedToken string) QueryRequest {
	req := QueryRequest{
		SchemaVersion: SchemaVersionV2,
		ZedToken:      strings.TrimSpace(headerZedToken),
	}
	if vars == nil {
		return req
	}
	if raw, err := json.Marshal(vars); err == nil {
		_ = json.Unmarshal(raw, &req)
	}
	if req.QueryText == "" {
		if v, ok := vars["queryText"].(string); ok {
			req.QueryText = v
		}
	}
	if req.ZedToken == "" {
		if v, ok := vars["zedToken"].(string); ok {
			req.ZedToken = v
		}
	}
	if req.SchemaVersion == "" {
		req.SchemaVersion = SchemaVersionV2
	}
	return req
}

func extractGraphQLJobID(req GraphQLRequest) string {
	if req.Variables != nil {
		if id, ok := req.Variables["id"].(string); ok && strings.TrimSpace(id) != "" {
			return strings.TrimSpace(id)
		}
	}
	if m := gqlJobIDPattern.FindStringSubmatch(req.Query); len(m) == 2 {
		return strings.TrimSpace(m[1])
	}
	return ""
}

// HandleStreamArrowBatch handles POST /api/v2/gootrjberg/worker-pool-isolation/stream.
func (s *Service) HandleStreamArrowBatch(c *echo.Context) error {
	corrID := correlationIDFromRequest(c.Request())
	tenantID, err := s.auth.Authenticate(c.Request())
	if err != nil {
		return writeMappedError(c, corrID, err)
	}

	body, err := readBoundedBody(c.Request().Body)
	if err != nil {
		return writeMappedError(c, corrID, err)
	}

	var req QueryRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrorEnvelope{
			Code:          ErrCodeValidation,
			Message:       "invalid JSON request body",
			CorrelationID: corrID,
		})
	}
	if req.ZedToken == "" {
		req.ZedToken = strings.TrimSpace(c.Request().Header.Get(HeaderZedToken))
	}
	if (req.MemoryBudgetBytes == 0 || req.MemoryBudgetBytes > s.maxQueryMemoryBytes) && s.maxQueryMemoryBytes > 0 && req.MemoryBudgetBytes <= MaxQueryMemoryBytes {
		req.MemoryBudgetBytes = s.maxQueryMemoryBytes
	}
	if err := req.NormalizeAndValidate(tenantID); err != nil {
		return writeMappedError(c, corrID, err)
	}

	res, err := s.supervisor.ExecuteQuery(c.Request().Context(), &req)
	if err != nil {
		return writeMappedError(c, corrID, err)
	}

	w := c.Response()
	h := w.Header()
	h.Set("Content-Type", HeaderArrowBatchFormat)
	h.Set(HeaderArrowSchemaVersion, SchemaVersionV2)
	h.Set(HeaderAPIVersion, SchemaVersionV2)
	h.Set(HeaderFallbackUsed, strconv.FormatBool(res.DegradedFallbackUsed))
	h.Set(HeaderSpillUsed, strconv.FormatBool(res.Spill.SpilledToDisk))
	if res.Plan != nil {
		h.Set(HeaderPlanChecksum, res.Plan.PlanChecksum)
	}
	w.WriteHeader(http.StatusOK)

	rc := http.NewResponseController(w)
	for start := 0; start < len(res.Hits); start += arrowBatchSize {
		end := min(start+arrowBatchSize, len(res.Hits))
		payload, marshalErr := json.Marshal(res.Hits[start:end])
		if marshalErr != nil {
			return marshalErr
		}
		if err := writeArrowBatchFrame(w, payload); err != nil {
			return err
		}
		_ = rc.Flush()
	}

	if err := writeArrowBatchFrame(w, nil); err != nil {
		return err
	}
	_ = rc.Flush()
	return nil
}

func writeArrowBatchFrame(w io.Writer, payload []byte) error {
	var hdr [8]byte
	copy(hdr[0:4], ArrowBatchMagic)
	binary.BigEndian.PutUint32(hdr[4:8], uint32(len(payload))) // #nosec G115 -- payload is bounded well below 4 GiB
	if _, err := w.Write(hdr[:]); err != nil {
		return fmt.Errorf("write arrow batch header: %w", err)
	}
	if len(payload) > 0 {
		if _, err := w.Write(payload); err != nil {
			return fmt.Errorf("write arrow batch payload: %w", err)
		}
	}
	return nil
}

// HandleIndexBatch handles POST /api/v2/gootrjberg/worker-pool-isolation/index.
func (s *Service) HandleIndexBatch(c *echo.Context) error {
	corrID := correlationIDFromRequest(c.Request())
	tenantID, err := s.auth.Authenticate(c.Request())
	if err != nil {
		return writeMappedError(c, corrID, err)
	}

	body, err := readBoundedBody(c.Request().Body)
	if err != nil {
		return writeMappedError(c, corrID, err)
	}

	var req IndexBatchRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return writeErrorEnvelope(c, http.StatusBadRequest, ErrorEnvelope{
			Code:          ErrCodeValidation,
			Message:       "invalid JSON index batch payload",
			CorrelationID: corrID,
		})
	}
	if req.SchemaVersion != "" && req.SchemaVersion != SchemaVersionV2 {
		return writeMappedError(c, corrID, fmt.Errorf("unsupported schema_version %q: %w", req.SchemaVersion, ErrValidation))
	}
	if len(req.Documents) == 0 {
		return writeMappedError(c, corrID, fmt.Errorf("documents must not be empty: %w", ErrValidation))
	}

	for i := range req.Documents {
		if req.Documents[i].TenantID != "" && req.Documents[i].TenantID != tenantID {
			return writeMappedError(c, corrID, fmt.Errorf("document[%d] tenant_id mismatch: %w", i, ErrForbidden))
		}
		req.Documents[i].TenantID = tenantID
		req.Documents[i].DocID = 0
	}

	indexed, err := s.index.IndexBatch(tenantID, req.Documents)
	if err != nil {
		return writeMappedError(c, corrID, err)
	}

	c.Response().Header().Set(HeaderAPIVersion, SchemaVersionV2)
	c.Response().Header().Set(HeaderTenantID, tenantID)
	return c.JSON(http.StatusCreated, map[string]any{
		"tenant_id":       tenantID,
		"indexed":         indexed,
		"indexed_count":   indexed,
		"total_documents": s.index.DocumentCountForTenant(tenantID),
	})
}

// HandleGetPoolStats handles GET /api/v2/gootrjberg/worker-pool-isolation/pools.
func (s *Service) HandleGetPoolStats(c *echo.Context) error {
	corrID := correlationIDFromRequest(c.Request())
	tenantID, err := s.auth.Authenticate(c.Request())
	if err != nil {
		return writeMappedError(c, corrID, err)
	}

	c.Response().Header().Set(HeaderAPIVersion, SchemaVersionV2)
	c.Response().Header().Set(HeaderTenantID, tenantID)
	return c.JSON(http.StatusOK, s.supervisor.Stats(tenantID))
}

func readBoundedBody(r io.Reader) ([]byte, error) {
	if r == nil {
		return nil, fmt.Errorf("empty request body: %w", ErrValidation)
	}
	data, err := io.ReadAll(io.LimitReader(r, MaxPayloadBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read request body: %w", ErrValidation)
	}
	if len(data) > MaxPayloadBytes {
		return nil, errPayloadTooLarge
	}
	return data, nil
}

var errPayloadTooLarge = errors.New("payload exceeds 16 MiB limit")

func writeMappedError(c *echo.Context, corrID string, err error) error {
	status := httpStatusFromError(err)
	if status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable {
		c.Response().Header().Set(HeaderRetryAfter, defaultRetrySec)
	}
	return writeErrorEnvelope(c, status, envelopeFromError(err, corrID))
}

func writeErrorEnvelope(c *echo.Context, status int, env ErrorEnvelope) error {
	c.Response().Header().Set(HeaderAPIVersion, SchemaVersionV2)
	return c.JSON(status, env)
}

func httpStatusFromError(err error) int {
	switch {
	case errors.Is(err, errPayloadTooLarge):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, ErrUnauthorized):
		return http.StatusUnauthorized
	case errors.Is(err, ErrForbidden):
		return http.StatusForbidden
	case errors.Is(err, ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, ErrIdempotencyConflict):
		return http.StatusConflict
	case errors.Is(err, ErrQuotaExceeded), errors.Is(err, ErrBackpressure):
		return http.StatusTooManyRequests
	case errors.Is(err, ErrProviderUnavailable):
		return http.StatusServiceUnavailable
	case errors.Is(err, ErrValidation), errors.Is(err, ErrInvalidCursor), errors.Is(err, ErrPathTraversal), errors.Is(err, ErrMemoryLimitExceeded):
		return http.StatusBadRequest
	case errors.Is(err, ErrAuditTampered):
		return http.StatusInternalServerError
	default:
		return http.StatusInternalServerError
	}
}

func envelopeFromError(err error, corrID string) ErrorEnvelope {
	switch {
	case errors.Is(err, errPayloadTooLarge):
		return ErrorEnvelope{Code: ErrCodeValidation, Message: "request payload exceeds 16 MiB limit", CorrelationID: corrID}
	case errors.Is(err, ErrUnauthorized):
		return ErrorEnvelope{Code: ErrCodeUnauthorized, Message: "authentication required", CorrelationID: corrID}
	case errors.Is(err, ErrForbidden):
		return ErrorEnvelope{Code: ErrCodeForbidden, Message: "access denied for tenant scope", CorrelationID: corrID}
	case errors.Is(err, ErrNotFound):
		return ErrorEnvelope{Code: ErrCodeNotFound, Message: "resource not found", CorrelationID: corrID}
	case errors.Is(err, ErrIdempotencyConflict):
		return ErrorEnvelope{Code: ErrCodeIdempotencyConflict, Message: "idempotency key reused with a different request payload", CorrelationID: corrID}
	case errors.Is(err, ErrQuotaExceeded):
		return ErrorEnvelope{Code: ErrCodeQuotaExceeded, Message: "tenant worker pool concurrency quota exceeded", Retryable: true, CorrelationID: corrID}
	case errors.Is(err, ErrBackpressure):
		return ErrorEnvelope{Code: ErrCodeBackpressure, Message: "global worker pool backpressure limit reached", Retryable: true, CorrelationID: corrID}
	case errors.Is(err, ErrMemoryLimitExceeded):
		return ErrorEnvelope{Code: ErrCodeMemoryLimitExceeded, Message: "query memory ceiling exceeded", CorrelationID: corrID}
	case errors.Is(err, ErrAuditTampered):
		return ErrorEnvelope{Code: ErrCodeTamperDetected, Message: "audit chain tamper detected", CorrelationID: corrID}
	case errors.Is(err, ErrProviderUnavailable):
		return ErrorEnvelope{Code: ErrCodeProviderUnavailable, Message: "worker pool backend unavailable", Retryable: true, CorrelationID: corrID}
	case errors.Is(err, ErrValidation), errors.Is(err, ErrInvalidCursor), errors.Is(err, ErrPathTraversal):
		return ErrorEnvelope{Code: ErrCodeValidation, Message: err.Error(), CorrelationID: corrID}
	default:
		return ErrorEnvelope{Code: ErrCodeProviderUnavailable, Message: err.Error(), Retryable: true, CorrelationID: corrID}
	}
}

func correlationIDFromRequest(r *http.Request) string {
	return strings.TrimSpace(r.Header.Get(HeaderCorrelationID))
}

func generateJobID() string {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("wpi-%d", time.Now().UTC().UnixNano())
	}
	return "wpi-" + hex.EncodeToString(buf[:])
}
