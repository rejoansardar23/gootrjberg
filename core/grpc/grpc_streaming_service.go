package grpc

import (
	"bytes"
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/gotenberg"
)

// AuthPolicy enforces fail-closed authentication and tenant binding for gRPC streaming endpoints.
type AuthPolicy struct {
	Mode              string
	TenantTokenHashes map[string][32]byte
	OIDCIssuer        string
	OIDCAudience      string
	OIDCSecret        string
	OIDCPublicKey     *rsa.PublicKey
	OIDCVerifier      func(ctx context.Context, rawToken string) (string, error)
	Now               func() time.Time
}

// StateStore provides bounded, thread-safe, optionally atomic-fsynced storage for job records.
type StateStore struct {
	mu          sync.RWMutex
	stateDir    string
	stateFile   string
	records     map[string]*StateRecord
	idempotency map[string]string
}

// BrokerEvent wraps a published CloudEvent with its per-job sequence number and terminal marker.
type BrokerEvent struct {
	Seq      uint64
	Event    CloudEvent
	Terminal bool
}

// EventBroker fans out bounded CloudEvents 1.0 streams per job with Last-Event-ID replay.
type EventBroker struct {
	mu        sync.RWMutex
	maxEvents int
	history   map[string][]BrokerEvent
	subs      map[string]map[uint64]chan BrokerEvent
	nextSubID uint64
	nextSeq   map[string]uint64
}

// ServiceConfig wires dependencies for a [Service].
type ServiceConfig struct {
	Auth                *AuthPolicy
	Store               *StateStore
	Broker              *EventBroker
	Scheduler           *DurableScheduler
	Dispatcher          *ResilientDispatcher
	Breakers            *TargetBreakerRegistry
	AllowPrivateTargets bool
	Logger              *slog.Logger
	Metrics             *StreamingMetrics
	Now                 func() time.Time
}

// Service implements HTTP and streaming handlers for R01-F07 gRPC streaming jobs.
type Service struct {
	auth                *AuthPolicy
	store               *StateStore
	broker              *EventBroker
	scheduler           *DurableScheduler
	dispatcher          *ResilientDispatcher
	breakers            *TargetBreakerRegistry
	allowPrivateTargets bool
	logger              *slog.Logger
	metrics             *StreamingMetrics
	now                 func() time.Time

	bgCtx          context.Context
	bgCancel       context.CancelFunc
	wg             sync.WaitGroup
	closeOnce      sync.Once
	webhookSecrets sync.Map
}

type persistedStateSnapshot struct {
	Entity      string                  `json:"entity"`
	Records     map[string]*StateRecord `json:"records"`
	Idempotency map[string]string       `json:"idempotency"`
}

type jwtHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ,omitempty"`
}

type jwtClaims struct {
	Iss      string `json:"iss"`
	Sub      string `json:"sub"`
	TenantID string `json:"tenant_id"`
	Aud      any    `json:"aud"`
	Exp      int64  `json:"exp"`
	Nbf      int64  `json:"nbf"`
}

type streamLookupRequest struct {
	JobID string `json:"job_id,omitempty"`
}

const (
	defaultDevTenantID       = "dev-tenant"
	maxRequestBodyOverhead   = 64 << 10
	defaultRetryAfterSeconds = 5
	stateFileName            = "state.json"
	subscriberChannelCap     = 64
)

// NewAuthPolicy builds a fail-closed [AuthPolicy] from mode, tenant token bindings, and OIDC settings.
func NewAuthPolicy(mode, tenantTokensSpec, oidcIssuer, oidcAudience string) (*AuthPolicy, error) {
	normalizedMode := strings.TrimSpace(mode)
	if normalizedMode == "" {
		normalizedMode = AuthModeLocalRBAC
	}

	switch normalizedMode {
	case AuthModeLocalRBAC, AuthModeOIDC, AuthModePermissiveDev:
	default:
		return nil, fmt.Errorf("%w: unsupported auth mode %q", ErrValidation, normalizedMode)
	}

	hashes, err := parseTenantTokenHashes(tenantTokensSpec)
	if err != nil {
		return nil, err
	}

	return &AuthPolicy{
		Mode:              normalizedMode,
		TenantTokenHashes: hashes,
		OIDCIssuer:        strings.TrimSpace(oidcIssuer),
		OIDCAudience:      strings.TrimSpace(oidcAudience),
		Now:               time.Now,
	}, nil
}

// Authenticate verifies caller credentials and enforces tenant binding, returning the authenticated tenant ID.
func (p *AuthPolicy) Authenticate(req *http.Request) (string, error) {
	if p == nil || req == nil {
		return "", ErrAuthRequired
	}

	requestedTenant := strings.TrimSpace(req.Header.Get(HeaderTenantID))

	switch p.Mode {
	case AuthModePermissiveDev:
		if requestedTenant == "" {
			return defaultDevTenantID, nil
		}
		if err := ValidateTenantID(requestedTenant); err != nil {
			return "", err
		}
		return requestedTenant, nil

	case AuthModeLocalRBAC:
		token, ok := extractBearerToken(req.Header.Get("Authorization"))
		if !ok || len(p.TenantTokenHashes) == 0 {
			return "", ErrAuthRequired
		}

		boundTenant, matched := p.matchLocalToken(token)
		if !matched {
			return "", ErrAuthRequired
		}
		if requestedTenant != "" && requestedTenant != boundTenant {
			return "", fmt.Errorf("%w: X-Tenant-ID does not match authenticated tenant", ErrForbidden)
		}
		return boundTenant, nil

	case AuthModeOIDC:
		token, ok := extractBearerToken(req.Header.Get("Authorization"))
		if !ok {
			return "", ErrAuthRequired
		}

		boundTenant, err := p.verifyOIDCToken(req.Context(), token)
		if err != nil {
			return "", err
		}
		if err := ValidateTenantID(boundTenant); err != nil {
			return "", fmt.Errorf("%w: invalid token tenant claim", ErrAuthRequired)
		}
		if requestedTenant != "" && requestedTenant != boundTenant {
			return "", fmt.Errorf("%w: X-Tenant-ID does not match authenticated tenant", ErrForbidden)
		}
		return boundTenant, nil

	default:
		return "", ErrAuthRequired
	}
}

func (p *AuthPolicy) matchLocalToken(rawToken string) (string, bool) {
	gotHash := sha256.Sum256([]byte(rawToken))
	matchedTenant := ""
	matched := false

	for tenant, expectedHash := range p.TenantTokenHashes {
		if subtle.ConstantTimeCompare(gotHash[:], expectedHash[:]) == 1 {
			matchedTenant = tenant
			matched = true
		}
	}

	return matchedTenant, matched
}

func (p *AuthPolicy) verifyOIDCToken(ctx context.Context, rawToken string) (string, error) {
	if p.OIDCVerifier != nil {
		tenant, err := p.OIDCVerifier(ctx, rawToken)
		if err != nil || strings.TrimSpace(tenant) == "" {
			return "", ErrAuthRequired
		}
		return strings.TrimSpace(tenant), nil
	}

	parts := strings.Split(rawToken, ".")
	if len(parts) != 3 {
		return "", ErrAuthRequired
	}

	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", ErrAuthRequired
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", ErrAuthRequired
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", ErrAuthRequired
	}

	var hdr jwtHeader
	if err := json.Unmarshal(headerBytes, &hdr); err != nil {
		return "", ErrAuthRequired
	}

	signingInput := parts[0] + "." + parts[1]
	switch hdr.Alg {
	case "HS256":
		if p.OIDCSecret == "" {
			return "", ErrAuthRequired
		}
		mac := hmac.New(sha256.New, []byte(p.OIDCSecret))
		_, _ = mac.Write([]byte(signingInput))
		expected := mac.Sum(nil)
		if subtle.ConstantTimeCompare(sigBytes, expected) != 1 {
			return "", ErrAuthRequired
		}
	case "RS256":
		if p.OIDCPublicKey == nil {
			return "", ErrAuthRequired
		}
		digest := sha256.Sum256([]byte(signingInput))
		if err := rsa.VerifyPKCS1v15(p.OIDCPublicKey, crypto.SHA256, digest[:], sigBytes); err != nil {
			return "", ErrAuthRequired
		}
	default:
		return "", ErrAuthRequired
	}

	var claims jwtClaims
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return "", ErrAuthRequired
	}

	nowFn := p.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	nowUnix := nowFn().UTC().Unix()

	if claims.Exp <= nowUnix {
		return "", ErrAuthRequired
	}
	if claims.Nbf > 0 && claims.Nbf > nowUnix {
		return "", ErrAuthRequired
	}
	if p.OIDCIssuer != "" && claims.Iss != p.OIDCIssuer {
		return "", ErrAuthRequired
	}
	if p.OIDCAudience != "" && !jwtAudienceMatches(claims.Aud, p.OIDCAudience) {
		return "", ErrAuthRequired
	}

	tenant := strings.TrimSpace(claims.TenantID)
	if tenant == "" {
		tenant = strings.TrimSpace(claims.Sub)
	}
	if tenant == "" {
		return "", ErrAuthRequired
	}

	return tenant, nil
}

func parseTenantTokenHashes(spec string) (map[string][32]byte, error) {
	hashes := make(map[string][32]byte)
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return hashes, nil
	}

	for entry := range strings.SplitSeq(trimmed, ",") {
		pair := strings.TrimSpace(entry)
		if pair == "" {
			continue
		}
		tenant, token, ok := strings.Cut(pair, "=")
		if !ok {
			return nil, fmt.Errorf("%w: tenant token entry must be formatted as tenant=token", ErrValidation)
		}
		tenant = strings.TrimSpace(tenant)
		token = strings.TrimSpace(token)
		if err := ValidateTenantID(tenant); err != nil {
			return nil, err
		}
		if token == "" {
			return nil, fmt.Errorf("%w: token for tenant %q must not be empty", ErrValidation, tenant)
		}
		digest := sha256.Sum256([]byte(token))
		for owner, existing := range hashes {
			if owner == tenant || existing == digest {
				return nil, fmt.Errorf("%w: duplicate tenant or bearer token", ErrValidation)
			}
		}
		hashes[tenant] = digest
	}

	return hashes, nil
}

func extractBearerToken(authHeader string) (string, bool) {
	trimmed := strings.TrimSpace(authHeader)
	if trimmed == "" {
		return "", false
	}
	scheme, token, ok := strings.Cut(trimmed, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return "", false
	}
	return token, true
}

func jwtAudienceMatches(aud any, expected string) bool {
	switch v := aud.(type) {
	case string:
		return v == expected
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s == expected {
				return true
			}
		}
	}
	return false
}

// NewStateStore creates a [StateStore], optionally backed by atomic 0o600 persistence inside stateDir.
func NewStateStore(stateDir string) (*StateStore, error) {
	trimmed := strings.TrimSpace(stateDir)
	store := &StateStore{
		records:     make(map[string]*StateRecord),
		idempotency: make(map[string]string),
	}

	if trimmed == "" {
		return store, nil
	}
	if HasPathTraversal(trimmed) {
		return nil, fmt.Errorf("%w: state_dir contains path traversal", ErrPathTraversal)
	}

	cleaned := filepath.Clean(trimmed)
	if err := os.MkdirAll(cleaned, 0o700); err != nil {
		return nil, fmt.Errorf("create state directory: %w", err)
	}

	store.stateDir = cleaned
	store.stateFile = filepath.Join(cleaned, stateFileName)

	if err := store.Load(); err != nil {
		return nil, err
	}

	return store, nil
}

// Load reads persisted records from state.json when disk persistence is enabled.
func (s *StateStore) Load() error {
	if s.stateFile == "" {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	info, err := os.Stat(s.stateFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat state file: %w", err)
	}
	if info.Size() > MaxStateFileBytes {
		return fmt.Errorf("%w: state file size %d exceeds %d bytes", ErrValidation, info.Size(), MaxStateFileBytes)
	}

	raw, err := os.ReadFile(s.stateFile) //nolint:gosec // Path is validated against traversal during NewStateStore.
	if err != nil {
		return fmt.Errorf("read state file: %w", err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}

	var snap persistedStateSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return fmt.Errorf("unmarshal state snapshot: %w", err)
	}

	s.records = make(map[string]*StateRecord, len(snap.Records))
	s.idempotency = make(map[string]string, len(snap.Idempotency))
	for id, rec := range snap.Records {
		if rec == nil {
			continue
		}
		rec.PayloadJSON = redactPayloadJSON(rec.PayloadJSON)
		s.records[id] = cloneStateRecord(rec)
		if rec.IdempotencyKey != "" {
			s.idempotency[stateIdempotencyKey(rec.TenantID, rec.IdempotencyKey)] = rec.ID
		}
	}
	for k, id := range snap.Idempotency {
		if _, exists := s.records[id]; exists {
			s.idempotency[k] = id
		}
	}

	return nil
}

// ReserveIdempotent atomically checks or creates a record for (tenantID, idempotencyKey, payloadSHA256).
func (s *StateStore) ReserveIdempotent(
	tenantID, idempotencyKey, payloadSHA256 string,
	createFn func() (*StateRecord, error),
) (*StateRecord, bool, error) {
	if createFn == nil {
		return nil, false, fmt.Errorf("%w: createFn is required", ErrValidation)
	}

	key := stateIdempotencyKey(tenantID, idempotencyKey)

	s.mu.Lock()
	defer s.mu.Unlock()

	if existingID, ok := s.idempotency[key]; ok {
		existing, exists := s.records[existingID]
		if exists {
			if existing.PayloadSHA256 != payloadSHA256 {
				return nil, false, fmt.Errorf("%w: idempotency key already bound to a different payload", ErrIdempotencyConflict)
			}
			return cloneStateRecord(existing), true, nil
		}
	}

	rec, err := createFn()
	if err != nil {
		return nil, false, err
	}
	if rec == nil || rec.ID == "" {
		return nil, false, fmt.Errorf("%w: created record must have an ID", ErrValidation)
	}

	stored := cloneStateRecord(rec)
	stored.PayloadJSON = redactPayloadJSON(stored.PayloadJSON)

	s.records[stored.ID] = stored
	if idempotencyKey != "" {
		s.idempotency[key] = stored.ID
	}

	if err := s.persistLocked(); err != nil {
		delete(s.records, stored.ID)
		if idempotencyKey != "" {
			delete(s.idempotency, key)
		}
		return nil, false, err
	}

	return cloneStateRecord(stored), false, nil
}

// Get returns a deep copy of the record identified by id, or [ErrNotFound].
func (s *StateStore) Get(id string) (*StateRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rec, ok := s.records[id]
	if !ok {
		return nil, ErrNotFound
	}
	return cloneStateRecord(rec), nil
}

// Save stores a deep copy of rec with sensitive payload fields redacted and persists atomically.
func (s *StateStore) Save(rec *StateRecord) error {
	if rec == nil || rec.ID == "" {
		return fmt.Errorf("%w: state record and ID are required", ErrValidation)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	stored := cloneStateRecord(rec)
	stored.PayloadJSON = redactPayloadJSON(stored.PayloadJSON)
	old, hadRecord := s.records[stored.ID]
	key := stateIdempotencyKey(stored.TenantID, stored.IdempotencyKey)
	oldID, hadKey := s.idempotency[key]
	s.records[stored.ID] = stored
	if stored.IdempotencyKey != "" {
		s.idempotency[key] = stored.ID
	}
	if err := s.persistLocked(); err != nil {
		if hadRecord {
			s.records[stored.ID] = old
		} else {
			delete(s.records, stored.ID)
		}
		if hadKey {
			s.idempotency[key] = oldID
		} else {
			delete(s.idempotency, key)
		}
		return err
	}
	return nil
}

// ListByTenantAndStatus returns deep copies of records belonging to tenantID matching status (or all when status is empty).
func (s *StateStore) ListByTenantAndStatus(tenantID string, status JobStatus) []*StateRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]*StateRecord, 0)
	for _, rec := range s.records {
		if rec.TenantID != tenantID {
			continue
		}
		if status != "" && rec.Status != status {
			continue
		}
		out = append(out, cloneStateRecord(rec))
	}

	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})

	return out
}

// ListPending returns deep copies of queued or scheduled records for restart recovery.
func (s *StateStore) ListPending() []*StateRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]*StateRecord, 0)
	for _, rec := range s.records {
		if rec.Status == JobStatusQueued || rec.Status == JobStatusScheduled {
			out = append(out, cloneStateRecord(rec))
		}
	}

	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})

	return out
}

func (s *StateStore) persistLocked() error {
	if s.stateFile == "" {
		return nil
	}

	snap := persistedStateSnapshot{
		Entity:      EntityName,
		Records:     s.records,
		Idempotency: s.idempotency,
	}

	raw, err := json.Marshal(snap)
	if err != nil {
		return fmt.Errorf("marshal state snapshot: %w", err)
	}
	if len(raw) > MaxStateFileBytes {
		return fmt.Errorf("%w: state snapshot size %d exceeds %d bytes", ErrValidation, len(raw), MaxStateFileBytes)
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
	if err := os.Rename(tmpName, s.stateFile); err != nil {
		return fmt.Errorf("rename state file: %w", err)
	}

	cleanup = false
	return nil
}

func stateIdempotencyKey(tenantID, idempotencyKey string) string {
	return tenantID + "\x00" + idempotencyKey
}

func cloneStateRecord(rec *StateRecord) *StateRecord {
	if rec == nil {
		return nil
	}

	cp := *rec
	if rec.ScheduledFor != nil {
		t := *rec.ScheduledFor
		cp.ScheduledFor = &t
	}
	if rec.DispatchedAt != nil {
		t := *rec.DispatchedAt
		cp.DispatchedAt = &t
	}
	if rec.OfflineReceipt != nil {
		rcpt := *rec.OfflineReceipt
		cp.OfflineReceipt = &rcpt
	}
	if len(rec.Attempts) > 0 {
		cp.Attempts = make([]DeliveryAttempt, len(rec.Attempts))
		copy(cp.Attempts, rec.Attempts)
	}
	if len(rec.Checkpoints) > 0 {
		cp.Checkpoints = make([]AuditCheckpoint, len(rec.Checkpoints))
		copy(cp.Checkpoints, rec.Checkpoints)
	}
	if len(rec.Chunks) > 0 {
		cp.Chunks = make([]StreamChunk, len(rec.Chunks))
		copy(cp.Chunks, rec.Chunks)
	}

	return &cp
}

func redactPayloadJSON(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}

	var decoded any
	if err := decodePayloadJSON([]byte(trimmed), &decoded); err != nil {
		return raw
	}

	redacted := redactSensitiveValue(decoded)
	out, err := json.Marshal(redacted)
	if err != nil {
		return raw
	}
	return string(out)
}

func redactSensitiveValue(val any) any {
	switch typed := val.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for k, v := range typed {
			if isSensitiveFieldKey(k) {
				out[k] = "[REDACTED]"
				continue
			}
			out[k] = redactSensitiveValue(v)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = redactSensitiveValue(item)
		}
		return out
	default:
		return val
	}
}

func isSensitiveFieldKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	switch {
	case lower == "authorization",
		lower == "bearer",
		lower == "token",
		lower == "webhook_secret",
		strings.Contains(lower, "authorization"),
		strings.Contains(lower, "bearer"),
		strings.Contains(lower, "token"),
		strings.Contains(lower, "webhook_secret"):
		return true
	default:
		return false
	}
}

// NewEventBroker constructs a bounded per-job [EventBroker] with ring buffer capacity maxEvents.
func NewEventBroker(maxEvents int) *EventBroker {
	if maxEvents <= 0 {
		maxEvents = EventBufferSize
	}
	return &EventBroker{
		maxEvents: maxEvents,
		history:   make(map[string][]BrokerEvent),
		subs:      make(map[string]map[uint64]chan BrokerEvent),
		nextSeq:   make(map[string]uint64),
	}
}

// Publish records event in the job's ring buffer and fans it out non-blockingly to active subscribers.
func (b *EventBroker) Publish(jobID string, event CloudEvent, terminal bool) uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()

	seq := b.nextSeq[jobID] + 1
	b.nextSeq[jobID] = seq

	be := BrokerEvent{
		Seq:      seq,
		Event:    event,
		Terminal: terminal,
	}

	b.history[jobID] = append(b.history[jobID], be)
	if len(b.history[jobID]) > b.maxEvents {
		b.history[jobID] = b.history[jobID][len(b.history[jobID])-b.maxEvents:]
	}

	for _, ch := range b.subs[jobID] {
		select {
		case ch <- be:
		default:
			if terminal {
				select {
				case <-ch:
				default:
				}
				select {
				case ch <- be:
				default:
				}
			}
		}
	}

	return seq
}

// Subscribe returns buffered events with sequence greater than afterSeq, a live event channel, and an unsubscribe hook.
func (b *EventBroker) Subscribe(jobID string, afterSeq uint64) ([]BrokerEvent, <-chan BrokerEvent, func()) {
	b.mu.Lock()
	defer b.mu.Unlock()

	hist := b.history[jobID]
	backlog := make([]BrokerEvent, 0)
	for _, ev := range hist {
		if ev.Seq > afterSeq {
			backlog = append(backlog, ev)
		}
	}

	b.nextSubID++
	subID := b.nextSubID
	ch := make(chan BrokerEvent, subscriberChannelCap)
	if b.subs[jobID] == nil {
		b.subs[jobID] = make(map[uint64]chan BrokerEvent)
	}
	b.subs[jobID][subID] = ch

	unsubscribe := func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if jobSubs, ok := b.subs[jobID]; ok {
			if subCh, exists := jobSubs[subID]; exists {
				delete(jobSubs, subID)
				close(subCh)
			}
			if len(jobSubs) == 0 {
				delete(b.subs, jobID)
			}
		}
	}

	return backlog, ch, unsubscribe
}

// NewService constructs a [Service] wired to its auth policy, state store, broker, scheduler, and dispatcher.
func NewService(cfg ServiceConfig) (*Service, error) {
	if cfg.Auth == nil {
		auth, err := NewAuthPolicy(AuthModeLocalRBAC, "", "", "")
		if err != nil {
			return nil, err
		}
		cfg.Auth = auth
	}
	if cfg.Store == nil {
		store, err := NewStateStore("")
		if err != nil {
			return nil, err
		}
		cfg.Store = store
	}
	if cfg.Broker == nil {
		cfg.Broker = NewEventBroker(EventBufferSize)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())

	svc := &Service{
		auth:                cfg.Auth,
		store:               cfg.Store,
		broker:              cfg.Broker,
		scheduler:           cfg.Scheduler,
		dispatcher:          cfg.Dispatcher,
		breakers:            cfg.Breakers,
		allowPrivateTargets: cfg.AllowPrivateTargets,
		logger:              cfg.Logger,
		metrics:             cfg.Metrics,
		now:                 cfg.Now,
		bgCtx:               bgCtx,
		bgCancel:            bgCancel,
	}

	if svc.breakers == nil && svc.dispatcher != nil {
		svc.breakers = svc.dispatcher.Breakers()
	}
	if svc.breakers == nil && svc.scheduler != nil {
		svc.breakers = svc.scheduler.Breakers()
	}
	if svc.breakers == nil {
		svc.breakers = NewTargetBreakerRegistry(
			CircuitBreakerFailureThreshold,
			CircuitBreakerOpenWindow,
			CircuitBreakerProbeWindow,
			nil,
		)
	}

	return svc, nil
}

// LookupWebhookSecret returns any ephemeral per-request webhook secret retained in memory for jobID.
func (s *Service) LookupWebhookSecret(jobID string) string {
	if s == nil || jobID == "" {
		return ""
	}
	if val, ok := s.webhookSecrets.Load(jobID); ok {
		if secret, isStr := val.(string); isStr {
			return secret
		}
	}
	return ""
}

// OnRecordUpdated persists an updated job record, publishes its CloudEvent, and updates OTel metrics.
func (s *Service) OnRecordUpdated(rec *StateRecord) {
	if s == nil || rec == nil {
		return
	}

	if err := s.store.Save(rec); err != nil {
		s.logger.ErrorContext(s.bgCtx, "failed to persist updated streaming record",
			slog.String("job_id", rec.ID),
			slog.String("error", err.Error()),
		)
		return
	}

	s.publishStatusEvent(rec)

	if s.metrics != nil {
		if rec.DispatchLagMs > 0 {
			s.metrics.RecordDispatchLag(s.bgCtx, rec.DispatchLagMs)
		}
		switch rec.Status {
		case JobStatusDelivered:
			s.metrics.IncDelivered(s.bgCtx)
		case JobStatusDegradedFallback:
			s.metrics.IncFallback(s.bgCtx)
		case JobStatusDeadLettered:
			s.metrics.IncDLQ(s.bgCtx)
		case JobStatusQueued, JobStatusScheduled, JobStatusDispatching, JobStatusCanceled:
		}
	}

	if IsTerminalStatus(rec.Status) {
		s.webhookSecrets.Delete(rec.ID)
	}
}

// RecoverPending re-enqueues any queued or scheduled records loaded from persistent storage.
func (s *Service) RecoverPending() error {
	if s == nil || s.store == nil || s.scheduler == nil {
		return nil
	}

	pending := s.store.ListPending()
	for _, rec := range pending {
		if err := s.scheduler.Enqueue(cloneStateRecord(rec)); err != nil {
			return fmt.Errorf("recover pending job %s: %w", rec.ID, err)
		}
	}
	return nil
}

// Close stops the durable scheduler, cancels background work, and waits for active goroutines to finish.
func (s *Service) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}

	var stopErr error
	s.closeOnce.Do(func() {
		s.bgCancel()
		if s.scheduler != nil {
			stopErr = s.scheduler.Stop(ctx)
		}

		done := make(chan struct{})
		go func() {
			s.wg.Wait()
			close(done)
		}()

		select {
		case <-done:
		case <-ctx.Done():
			if stopErr == nil {
				stopErr = fmt.Errorf("wait for streaming service shutdown: %w", ctx.Err())
			}
		}
	})

	return stopErr
}

// Check capacity only when creating a new job. A retry of an accepted key
// must keep working even when that job occupies the last available slot.
func (s *Service) admit(queued bool, tenant, key, digest, secret string, create func() (*StateRecord, error)) (*StateRecord, bool, error) {
	if queued {
		if s.scheduler == nil {
			return nil, false, ErrQueueFull
		}
		s.scheduler.mu.Lock()
		defer s.scheduler.mu.Unlock()
	}
	rec, replayed, err := s.store.ReserveIdempotent(tenant, key, digest, func() (*StateRecord, error) {
		if queued {
			if err := s.scheduler.canEnqueueLocked(); err != nil {
				return nil, err
			}
		}
		return create()
	})
	if err != nil || replayed {
		return rec, replayed, err
	}
	if secret != "" {
		s.webhookSecrets.Store(rec.ID, secret)
	}
	s.publishStatusEvent(rec)
	if queued {
		s.scheduler.enqueueLocked(cloneStateRecord(rec))
	}
	return rec, false, nil
}

func (s *Service) admitReplay(rec *StateRecord, prior string) error {
	if s.scheduler == nil {
		return ErrQueueFull
	}
	s.scheduler.mu.Lock()
	defer s.scheduler.mu.Unlock()
	latest, err := s.store.Get(rec.ID)
	if err != nil {
		return err
	}
	if latest.HeadChecksum != prior {
		return ErrInvalidTransition
	}
	if err := s.scheduler.canEnqueueLocked(); err != nil {
		return err
	}
	if err := s.store.Save(rec); err != nil {
		return err
	}
	s.publishStatusEvent(rec)
	s.scheduler.enqueueLocked(cloneStateRecord(rec))
	return nil
}

// HandleSubmit accepts a new gRPC streaming job with idempotency, SSRF validation, and sync/async dispatch.
func (s *Service) HandleSubmit(c *echo.Context) error {
	tenantID, err := s.auth.Authenticate(c.Request())
	if err != nil {
		return s.writeError(c, err, "")
	}

	idempotencyKey := strings.TrimSpace(c.Request().Header.Get(HeaderIdempotencyKey))
	if err := ValidateSafeIdentifier(idempotencyKey); err != nil {
		return s.writeError(c, fmt.Errorf("%w: missing or invalid Idempotency-Key header", ErrValidation), tenantID)
	}

	var req SubmitStreamRequest
	if err := decodeStreamRequest(c.Request().Body, &req); err != nil {
		return s.writeError(c, err, tenantID)
	}

	scheduledFor, err := req.NormalizeAndValidate(tenantID, s.allowPrivateTargets)
	if err != nil {
		return s.writeError(c, err, tenantID)
	}

	digest, _, err := CanonicalRequestDigest(&req)
	if err != nil {
		return s.writeError(c, err, tenantID)
	}

	now := s.now().UTC()
	initialStatus := JobStatusQueued
	if scheduledFor != nil && scheduledFor.After(now) {
		initialStatus = JobStatusScheduled
	}

	rawPayloadJSON := ""
	if len(req.Payload) > 0 {
		rawPayloadJSON = string(req.Payload)
	}

	rec, replayed, err := s.admit(scheduledFor != nil || req.Async, tenantID, idempotencyKey, digest, req.WebhookSecret, func() (*StateRecord, error) {
		jobID, idErr := generateJobID()
		if idErr != nil {
			return nil, fmt.Errorf("generate job ID: %w", idErr)
		}
		record := &StateRecord{
			ID:             jobID,
			TenantID:       tenantID,
			IdempotencyKey: idempotencyKey,
			PayloadSHA256:  digest,
			PayloadJSON:    rawPayloadJSON,
			SchemaVersion:  req.SchemaVersion,
			StreamTopic:    req.StreamTopic,
			TargetURL:      req.TargetURL,
			HealthzURL:     req.HealthzURL,
			ScheduledFor:   scheduledFor,
			Priority:       req.Priority,
			ForceFallback:  req.ForceFallback,
			CreatedAt:      now,
			UpdatedAt:      now,
			Chunks:         req.Chunks,
		}
		if tErr := TransitionState(record, initialStatus, "job accepted", now); tErr != nil {
			return nil, tErr
		}
		return record, nil
	})
	if err != nil {
		return s.writeError(c, err, tenantID)
	}

	if replayed {
		if rec.Status == JobStatusDeadLettered {
			return s.writeDeadLetter(c, rec, true)
		}
		s.setRecordHeaders(c, rec, true)
		return c.JSON(http.StatusOK, buildSubmitResponse(c, rec, true))
	}

	if s.metrics != nil {
		s.metrics.IncSubmitted(c.Request().Context())
	}
	if scheduledFor != nil || req.Async {
		s.setRecordHeaders(c, rec, false)
		return c.JSON(http.StatusAccepted, buildSubmitResponse(c, rec, false))
	}

	if s.dispatcher != nil {
		dispatchedAt := s.now().UTC()
		rec.DispatchedAt = &dispatchedAt
		dispatchErr := s.dispatcher.Dispatch(c.Request().Context(), rec)
		fresh, getErr := s.store.Get(rec.ID)
		if getErr != nil || fresh.HeadChecksum != rec.HeadChecksum {
			return s.writeError(c, ErrProviderUnavailable, tenantID)
		}
		rec = fresh
		if rec.Status == JobStatusDeadLettered {
			return s.writeDeadLetter(c, rec, false)
		}
		if dispatchErr != nil {
			return s.writeError(c, dispatchErr, tenantID)
		}
	}

	s.setRecordHeaders(c, rec, false)
	return c.JSON(http.StatusOK, buildSubmitResponse(c, rec, false))
}

func (s *Service) writeDeadLetter(c *echo.Context, rec *StateRecord, replayed bool) error {
	s.setRecordHeaders(c, rec, replayed)
	c.Response().Header().Set(HeaderRetryAfter, strconv.Itoa(defaultRetryAfterSeconds))
	return c.JSON(http.StatusServiceUnavailable, ErrorEnvelope{
		Code:                 CodeProviderUnavailable,
		Message:              "downstream delivery failed permanently and was moved to DLQ",
		CorrelationID:        correlationIDFromRequest(c.Request()),
		Retryable:            false,
		DegradedFallbackUsed: rec.FallbackUsed,
		RetryAfterSeconds:    defaultRetryAfterSeconds,
	})
}

// HandleGetJob retrieves a tenant-owned job record after verifying its audit chain.
func (s *Service) HandleGetJob(c *echo.Context) error {
	tenantID, err := s.auth.Authenticate(c.Request())
	if err != nil {
		return s.writeError(c, err, "")
	}

	jobID := strings.TrimSpace(c.Param("id"))
	if err := ValidateSafeIdentifier(jobID); err != nil {
		return s.writeError(c, err, tenantID)
	}

	rec, err := s.store.Get(jobID)
	if err != nil {
		return s.writeError(c, err, tenantID)
	}
	if rec.TenantID != tenantID {
		return s.writeError(c, ErrForbidden, tenantID)
	}
	if err := VerifyAuditChain(rec); err != nil {
		return s.writeError(c, err, tenantID)
	}

	s.setRecordHeaders(c, rec, false)
	return c.JSON(http.StatusOK, rec)
}

// HandleStreamEvents streams CloudEvents 1.0 SSE frames for a tenant-owned job with Last-Event-ID and post-restart terminal replay.
func (s *Service) HandleStreamEvents(c *echo.Context) error {
	tenantID, err := s.auth.Authenticate(c.Request())
	if err != nil {
		return s.writeError(c, err, "")
	}

	jobID := strings.TrimSpace(c.Param("id"))
	if err := ValidateSafeIdentifier(jobID); err != nil {
		return s.writeError(c, err, tenantID)
	}

	rec, err := s.store.Get(jobID)
	if err != nil {
		return s.writeError(c, err, tenantID)
	}
	if rec.TenantID != tenantID {
		return s.writeError(c, ErrForbidden, tenantID)
	}

	afterSeq := parseLastEventID(c.Request().Header.Get(HeaderLastEventID))
	backlog, ch, unsubscribe := s.broker.Subscribe(jobID, afterSeq)
	defer unsubscribe()

	res := c.Response()
	res.Header().Set("Content-Type", "text/event-stream")
	res.Header().Set("Cache-Control", "no-cache")
	res.Header().Set("Connection", "keep-alive")
	res.Header().Set(HeaderAPIVersion, SchemaVersionV2)
	res.Header().Set(HeaderTenantID, tenantID)
	res.WriteHeader(http.StatusOK)

	flusher, _ := res.(http.Flusher)

	var lastSeq uint64
	emittedTerminal := false
	for _, ev := range backlog {
		if err := writeSSEEvent(res, ev); err != nil {
			return nil
		}
		if flusher != nil {
			flusher.Flush()
		}
		lastSeq = ev.Seq
		if ev.Terminal {
			emittedTerminal = true
		}
	}
	if emittedTerminal {
		return nil
	}

	// Re-check persisted state for post-restart terminal replay, draining ch non-blockingly first.
	if fresh, getErr := s.store.Get(jobID); getErr == nil && IsTerminalStatus(fresh.Status) {
		for {
			select {
			case ev, ok := <-ch:
				if !ok {
					goto drained
				}
				if ev.Seq <= lastSeq {
					continue
				}
				if err := writeSSEEvent(res, ev); err != nil {
					return nil
				}
				if flusher != nil {
					flusher.Flush()
				}
				lastSeq = ev.Seq
				if ev.Terminal {
					return nil
				}
			default:
				goto drained
			}
		}

	drained:
		if afterSeq > 0 && len(backlog) == 0 {
			return nil
		}
		synthetic := BrokerEvent{
			Seq:      lastSeq + 1,
			Event:    buildStatusCloudEvent(fresh, fresh.UpdatedAt),
			Terminal: true,
		}
		_ = writeSSEEvent(res, synthetic)
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}

	ctx := c.Request().Context()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-s.bgCtx.Done():
			return nil
		case ev, ok := <-ch:
			if !ok {
				return nil
			}
			if ev.Seq <= lastSeq {
				continue
			}
			if err := writeSSEEvent(res, ev); err != nil {
				return nil
			}
			if flusher != nil {
				flusher.Flush()
			}
			lastSeq = ev.Seq
			if ev.Terminal {
				return nil
			}
		}
	}
}

// HandleCancelJob cancels a queued or scheduled job owned by the authenticated tenant.
func (s *Service) HandleCancelJob(c *echo.Context) error {
	tenantID, err := s.auth.Authenticate(c.Request())
	if err != nil {
		return s.writeError(c, err, "")
	}

	jobID := strings.TrimSpace(c.Param("id"))
	if err := ValidateSafeIdentifier(jobID); err != nil {
		return s.writeError(c, err, tenantID)
	}

	rec, err := s.store.Get(jobID)
	if err != nil {
		return s.writeError(c, err, tenantID)
	}
	if rec.TenantID != tenantID {
		return s.writeError(c, ErrForbidden, tenantID)
	}
	if IsTerminalStatus(rec.Status) {
		return s.writeError(c, fmt.Errorf("%w: job %q is already in terminal status %q", ErrInvalidTransition, jobID, rec.Status), tenantID)
	}

	if s.scheduler != nil {
		s.scheduler.Cancel(rec.ID)
	}

	now := s.now().UTC()
	if err := TransitionState(rec, JobStatusCanceled, "canceled by tenant request", now); err != nil {
		return s.writeError(c, err, tenantID)
	}
	if err := s.store.Save(rec); err != nil {
		return s.writeError(c, err, tenantID)
	}
	s.webhookSecrets.Delete(rec.ID)
	s.publishStatusEvent(rec)

	s.setRecordHeaders(c, rec, false)
	return c.JSON(http.StatusOK, rec)
}

// HandleReplayJob replays a dead-lettered or degraded-fallback job through the durable scheduler.
func (s *Service) HandleReplayJob(c *echo.Context) error {
	tenantID, err := s.auth.Authenticate(c.Request())
	if err != nil {
		return s.writeError(c, err, "")
	}

	jobID := strings.TrimSpace(c.Param("id"))
	if err := ValidateSafeIdentifier(jobID); err != nil {
		return s.writeError(c, err, tenantID)
	}

	rec, err := s.store.Get(jobID)
	if err != nil {
		return s.writeError(c, err, tenantID)
	}
	if rec.TenantID != tenantID {
		return s.writeError(c, ErrForbidden, tenantID)
	}
	if rec.Status != JobStatusDeadLettered && rec.Status != JobStatusDegradedFallback {
		return s.writeError(c, fmt.Errorf("%w: only dead_lettered or degraded_fallback jobs can be replayed", ErrInvalidTransition), tenantID)
	}

	prior := rec.HeadChecksum
	now := s.now().UTC()
	rec.LastError = ""
	rec.FallbackUsed = false
	rec.OfflineReceipt = nil
	rec.ScheduledFor = nil
	rec.ForceFallback = false

	if err := TransitionState(rec, JobStatusQueued, "replayed by tenant request", now); err != nil {
		return s.writeError(c, err, tenantID)
	}
	if err := s.admitReplay(rec, prior); err != nil {
		return s.writeError(c, err, tenantID)
	}

	s.setRecordHeaders(c, rec, false)
	return c.JSON(http.StatusAccepted, buildSubmitResponse(c, rec, false))
}

// HandleListDLQ returns dead-lettered jobs and target circuit states scoped strictly to the authenticated tenant.
func (s *Service) HandleListDLQ(c *echo.Context) error {
	tenantID, err := s.auth.Authenticate(c.Request())
	if err != nil {
		return s.writeError(c, err, "")
	}

	dlqRecords := s.store.ListByTenantAndStatus(tenantID, JobStatusDeadLettered)
	allTenantRecords := s.store.ListByTenantAndStatus(tenantID, "")

	tenantTargetKeys := make(map[string]struct{}, len(allTenantRecords))
	for _, rec := range allTenantRecords {
		tenantTargetKeys[canonicalTargetKey(rec.TargetURL)] = struct{}{}
	}

	var tenantTargets []TargetCircuitStatus
	if s.breakers != nil && len(tenantTargetKeys) > 0 {
		allSnapshots := s.breakers.Snapshots(s.now().UTC())
		for _, snap := range allSnapshots {
			if _, owned := tenantTargetKeys[snap.TargetURL]; owned {
				tenantTargets = append(tenantTargets, snap)
			}
		}
	}

	c.Response().Header().Set(HeaderAPIVersion, SchemaVersionV2)
	c.Response().Header().Set(HeaderTenantID, tenantID)

	return c.JSON(http.StatusOK, DLQSnapshot{
		TenantID: tenantID,
		Count:    len(dlqRecords),
		Records:  dlqRecords,
		Targets:  tenantTargets,
	})
}

// HandleGRPCStream writes length-prefixed gRPC stream frames for chunked payloads or live job state updates.
func (s *Service) HandleGRPCStream(c *echo.Context) error {
	tenantID, err := s.auth.Authenticate(c.Request())
	if err != nil {
		return s.writeError(c, err, "")
	}

	rawBody, err := io.ReadAll(io.LimitReader(c.Request().Body, MaxPayloadBytes+maxRequestBodyOverhead+1))
	if len(rawBody) > MaxPayloadBytes+maxRequestBodyOverhead {
		return s.writeError(c, ErrValidation, tenantID)
	}
	if err != nil {
		return s.writeError(c, fmt.Errorf("%w: read request body: %w", ErrValidation, err), tenantID)
	}

	jobID := strings.TrimSpace(c.QueryParam("job_id"))
	if jobID == "" && len(bytes.TrimSpace(rawBody)) > 0 {
		var lookup streamLookupRequest
		if json.Unmarshal(rawBody, &lookup) == nil && strings.TrimSpace(lookup.JobID) != "" {
			jobID = strings.TrimSpace(lookup.JobID)
		}
	}

	if jobID != "" {
		return s.streamExistingJobFrames(c, tenantID, jobID)
	}

	var req SubmitStreamRequest
	if err := decodeStreamRequest(bytes.NewReader(rawBody), &req); err != nil {
		return s.writeError(c, fmt.Errorf("%w: invalid JSON request body: %w", ErrValidation, err), tenantID)
	}

	if _, err := req.NormalizeAndValidate(tenantID, s.allowPrivateTargets); err != nil {
		return s.writeError(c, err, tenantID)
	}

	digest, _, err := CanonicalRequestDigest(&req)
	if err != nil {
		return s.writeError(c, err, tenantID)
	}

	streamID, err := generateJobID()
	if err != nil {
		return s.writeError(c, fmt.Errorf("generate stream ID: %w", err), tenantID)
	}

	now := s.now().UTC()
	frames, fallback := s.streamFrames(streamID, &req, digest, now)
	c.Response().Header().Set(HeaderFallbackUsed, strconv.FormatBool(fallback))

	res := c.Response()
	res.Header().Set("Content-Type", GRPCStreamContentType)
	res.Header().Set(HeaderAPIVersion, SchemaVersionV2)
	res.Header().Set(HeaderTenantID, tenantID)
	res.Header().Set(HeaderAuditChecksum, digest)
	res.WriteHeader(http.StatusOK)

	flusher, _ := res.(http.Flusher)
	for _, frame := range frames {
		encoded, marshalErr := json.Marshal(frame)
		if marshalErr != nil {
			return nil
		}
		if err := EncodeGRPCFrame(res, encoded); err != nil {
			return nil
		}
		if flusher != nil {
			flusher.Flush()
		}
	}

	return nil
}

func (s *Service) streamExistingJobFrames(c *echo.Context, tenantID, jobID string) error {
	if err := ValidateSafeIdentifier(jobID); err != nil {
		return s.writeError(c, err, tenantID)
	}

	rec, err := s.store.Get(jobID)
	if err != nil {
		return s.writeError(c, err, tenantID)
	}
	if rec.TenantID != tenantID {
		return s.writeError(c, ErrForbidden, tenantID)
	}

	backlog, ch, unsubscribe := s.broker.Subscribe(jobID, 0)
	defer unsubscribe()

	res := c.Response()
	res.Header().Set("Content-Type", GRPCStreamContentType)
	res.Header().Set(HeaderAPIVersion, SchemaVersionV2)
	res.Header().Set(HeaderTenantID, tenantID)
	res.Header().Set(HeaderAuditChecksum, rec.HeadChecksum)
	res.WriteHeader(http.StatusOK)

	flusher, _ := res.(http.Flusher)
	seq := 0

	for _, chunk := range rec.Chunks {
		seq++
		chunkPayload, _ := json.Marshal(chunk)
		frame := GRPCStreamFrame{
			StreamID:      rec.ID,
			Sequence:      seq,
			Topic:         rec.StreamTopic,
			Status:        string(rec.Status),
			PayloadSHA256: chunk.ChecksumSHA256,
			Payload:       chunkPayload,
			Final:         false,
			Timestamp:     rec.UpdatedAt,
		}
		if err := writeGRPCFrameJSON(res, flusher, frame); err != nil {
			return nil
		}
	}

	var lastBrokerSeq uint64
	for _, ev := range backlog {
		seq++
		evPayload, _ := json.Marshal(ev.Event)
		frame := GRPCStreamFrame{
			StreamID:      rec.ID,
			Sequence:      seq,
			Topic:         rec.StreamTopic,
			Status:        statusFromCloudEvent(ev.Event, rec.Status),
			PayloadSHA256: rec.PayloadSHA256,
			Payload:       evPayload,
			Final:         ev.Terminal,
			Timestamp:     ev.Event.Time,
		}
		if err := writeGRPCFrameJSON(res, flusher, frame); err != nil {
			return nil
		}
		lastBrokerSeq = ev.Seq
		if ev.Terminal {
			return nil
		}
	}

	if fresh, getErr := s.store.Get(jobID); getErr == nil && IsTerminalStatus(fresh.Status) {
		seq++
		evPayload, _ := json.Marshal(buildStatusCloudEvent(fresh, fresh.UpdatedAt))
		_ = writeGRPCFrameJSON(res, flusher, GRPCStreamFrame{
			StreamID:      fresh.ID,
			Sequence:      seq,
			Topic:         fresh.StreamTopic,
			Status:        string(fresh.Status),
			PayloadSHA256: fresh.PayloadSHA256,
			Payload:       evPayload,
			Final:         true,
			Timestamp:     fresh.UpdatedAt,
		})
		return nil
	}

	ctx := c.Request().Context()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-s.bgCtx.Done():
			return nil
		case ev, ok := <-ch:
			if !ok {
				return nil
			}
			if ev.Seq <= lastBrokerSeq {
				continue
			}
			seq++
			evPayload, _ := json.Marshal(ev.Event)
			frame := GRPCStreamFrame{
				StreamID:      rec.ID,
				Sequence:      seq,
				Topic:         rec.StreamTopic,
				Status:        statusFromCloudEvent(ev.Event, rec.Status),
				PayloadSHA256: rec.PayloadSHA256,
				Payload:       evPayload,
				Final:         ev.Terminal,
				Timestamp:     ev.Event.Time,
			}
			if err := writeGRPCFrameJSON(res, flusher, frame); err != nil {
				return nil
			}
			lastBrokerSeq = ev.Seq
			if ev.Terminal {
				return nil
			}
		}
	}
}

func (s *Service) publishStatusEvent(rec *StateRecord) {
	if s.broker == nil || rec == nil {
		return
	}
	ev := buildStatusCloudEvent(rec, s.now().UTC())
	s.broker.Publish(rec.ID, ev, IsTerminalStatus(rec.Status))
}

func (s *Service) setRecordHeaders(c *echo.Context, rec *StateRecord, replayed bool) {
	h := c.Response().Header()
	h.Set(HeaderAPIVersion, SchemaVersionV2)
	if rec.TenantID != "" {
		h.Set(HeaderTenantID, rec.TenantID)
	}
	if rec.IdempotencyKey != "" {
		h.Set(HeaderIdempotencyKey, rec.IdempotencyKey)
	}
	if rec.HeadChecksum != "" {
		h.Set(HeaderAuditChecksum, rec.HeadChecksum)
	}
	h.Set(HeaderFallbackUsed, strconv.FormatBool(rec.FallbackUsed))
	if replayed {
		h.Set(HeaderIdempotencyReplayed, "true")
	}
}

func (s *Service) writeError(c *echo.Context, err error, tenantID string) error {
	status, code, msg, retryable, retryAfter := mapServiceError(err)

	h := c.Response().Header()
	h.Set(HeaderAPIVersion, SchemaVersionV2)
	if tenantID != "" {
		h.Set(HeaderTenantID, tenantID)
	}
	if retryAfter > 0 {
		h.Set(HeaderRetryAfter, strconv.Itoa(retryAfter))
	}

	return c.JSON(status, ErrorEnvelope{
		Code:              code,
		Message:           msg,
		CorrelationID:     correlationIDFromRequest(c.Request()),
		Retryable:         retryable,
		RetryAfterSeconds: retryAfter,
	})
}

func mapServiceError(err error) (status int, code, msg string, retryable bool, retryAfter int) {
	switch {
	case errors.Is(err, ErrAuthRequired):
		return http.StatusUnauthorized, CodeAuthRequired, "authentication credentials are missing or invalid", false, 0
	case errors.Is(err, ErrForbidden):
		return http.StatusForbidden, CodeTenantForbidden, "access to the requested tenant resource is forbidden", false, 0
	case errors.Is(err, ErrSSRFBlocked):
		return http.StatusBadRequest, CodeSSRFBlocked, "target URL is blocked by outbound security policy", false, 0
	case errors.Is(err, ErrPathTraversal), errors.Is(err, ErrValidation):
		return http.StatusBadRequest, CodeValidationFailed, err.Error(), false, 0
	case errors.Is(err, ErrIdempotencyConflict):
		return http.StatusConflict, CodeIdempotencyConflict, "idempotency key was already used with a different request payload", false, 0
	case errors.Is(err, ErrNotFound):
		return http.StatusNotFound, CodeNotFound, "requested streaming job was not found", false, 0
	case errors.Is(err, ErrInvalidTransition):
		return http.StatusConflict, CodeInvalidState, err.Error(), false, 0
	case errors.Is(err, ErrQueueFull):
		return http.StatusTooManyRequests, CodeQueueFull, "scheduler queue capacity reached; retry later", true, defaultRetryAfterSeconds
	case errors.Is(err, ErrCircuitOpen), errors.Is(err, ErrProviderUnavailable):
		return http.StatusServiceUnavailable, CodeProviderUnavailable, "downstream target is temporarily unavailable", true, defaultRetryAfterSeconds
	case errors.Is(err, ErrAuditTampered):
		return http.StatusInternalServerError, CodeInternalError, "audit chain integrity verification failed", false, 0
	default:
		return http.StatusInternalServerError, CodeInternalError, "internal streaming service error", false, 0
	}
}

func buildSubmitResponse(c *echo.Context, rec *StateRecord, replayed bool) SubmitStreamResponse {
	root, _ := c.Get("rootPath").(string)
	root = strings.TrimRight(root, "/")
	return SubmitStreamResponse{
		Record:              rec,
		EventsURL:           fmt.Sprintf("%s/%s/events", root+RouteBase, rec.ID),
		StreamURL:           fmt.Sprintf("%s?job_id=%s", root+RouteStream, rec.ID),
		CancelURL:           fmt.Sprintf("%s/%s/cancel", root+RouteBase, rec.ID),
		ReplayURL:           fmt.Sprintf("%s/%s/replay", root+RouteBase, rec.ID),
		IdempotencyReplayed: replayed,
	}
}

func buildStatusCloudEvent(rec *StateRecord, ts time.Time) CloudEvent {
	data := map[string]any{
		"job_id":         rec.ID,
		"tenant_id":      rec.TenantID,
		"stream_topic":   rec.StreamTopic,
		"status":         string(rec.Status),
		"schema_version": rec.SchemaVersion,
		"payload_sha256": rec.PayloadSHA256,
		"head_checksum":  rec.HeadChecksum,
		"fallback_used":  rec.FallbackUsed,
		"target_url":     gotenberg.RedactURL(rec.TargetURL),
	}
	if rec.OfflineReceipt != nil {
		data["offline_receipt"] = rec.OfflineReceipt
	}
	if rec.LastError != "" {
		data["last_error"] = rec.LastError
	}

	return CloudEvent{
		SpecVersion:     CloudEventsSpecVersion,
		ID:              fmt.Sprintf("%s-cp-%d", rec.ID, len(rec.Checkpoints)),
		Source:          CloudEventSource,
		Type:            CloudEventType,
		Subject:         rec.StreamTopic,
		DataContentType: "application/json",
		Time:            ts.UTC(),
		Data:            data,
	}
}

func buildFramesFromRequest(streamID string, req *SubmitStreamRequest, digest string, now time.Time) []GRPCStreamFrame {
	if len(req.Chunks) > 0 {
		frames := make([]GRPCStreamFrame, 0, len(req.Chunks))
		for i, chunk := range req.Chunks {
			chunkJSON, _ := json.Marshal(chunk)
			frames = append(frames, GRPCStreamFrame{
				StreamID:      streamID,
				Sequence:      chunk.Sequence,
				Topic:         req.StreamTopic,
				Status:        string(JobStatusDelivered),
				PayloadSHA256: chunk.ChecksumSHA256,
				Payload:       chunkJSON,
				Final:         chunk.Final || i == len(req.Chunks)-1,
				Timestamp:     now,
			})
		}
		return frames
	}

	return []GRPCStreamFrame{
		{
			StreamID:      streamID,
			Sequence:      1,
			Topic:         req.StreamTopic,
			Status:        string(JobStatusDelivered),
			PayloadSHA256: digest,
			Payload:       req.Payload,
			Final:         true,
			Timestamp:     now,
		},
	}
}

func writeSSEEvent(w io.Writer, ev BrokerEvent) error {
	raw, err := json.Marshal(ev.Event)
	if err != nil {
		return fmt.Errorf("marshal SSE CloudEvent: %w", err)
	}
	_, err = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.Seq, ev.Event.Type, raw)
	return err
}

func writeGRPCFrameJSON(w io.Writer, flusher http.Flusher, frame GRPCStreamFrame) error {
	raw, err := json.Marshal(frame)
	if err != nil {
		return fmt.Errorf("marshal gRPC stream frame: %w", err)
	}
	if err := EncodeGRPCFrame(w, raw); err != nil {
		return err
	}
	if flusher != nil {
		flusher.Flush()
	}
	return nil
}

func statusFromCloudEvent(ev CloudEvent, fallback JobStatus) string {
	if ev.Data != nil {
		if st, ok := ev.Data["status"].(string); ok && st != "" {
			return st
		}
	}
	return string(fallback)
}

func parseLastEventID(raw string) uint64 {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0
	}
	v, err := strconv.ParseUint(trimmed, 10, 64)
	if err != nil {
		return 0
	}
	return v
}

func correlationIDFromRequest(req *http.Request) string {
	if req == nil {
		return ""
	}
	if id := strings.TrimSpace(req.Header.Get(HeaderCorrelationID)); id != "" {
		return id
	}
	return strings.TrimSpace(req.Header.Get("Gotenberg-Trace"))
}

func generateJobID() (string, error) {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("read random bytes: %w", err)
	}
	return "job_" + hex.EncodeToString(buf[:]), nil
}

func decodeStreamRequest(r io.Reader, req *SubmitStreamRequest) error {
	limited := &io.LimitedReader{R: r, N: MaxPayloadBytes + maxRequestBodyOverhead + 1}
	d := json.NewDecoder(limited)
	d.DisallowUnknownFields()
	if err := d.Decode(req); err != nil || !errors.Is(d.Decode(new(any)), io.EOF) || limited.N == 0 {
		return fmt.Errorf("%w: expected one bounded JSON request", ErrValidation)
	}
	return nil
}

func (s *Service) streamFrames(id string, req *SubmitStreamRequest, digest string, now time.Time) ([]GRPCStreamFrame, bool) {
	if !req.ForceFallback && (s.breakers == nil || s.breakers.State(req.TargetURL, now) != CircuitStateOpen) {
		return buildFramesFromRequest(id, req, digest, now), false
	}
	// Content-derived IDs and an unset live timestamp make retry frames
	// byte-identical when no downstream transport is available.
	frames := buildFramesFromRequest("offline_"+digest[:32], req, digest, time.Time{})
	for i := range frames {
		frames[i].Status = string(JobStatusDegradedFallback)
	}
	return frames, true
}
