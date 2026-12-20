package worker

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	flag "github.com/spf13/pflag"
	"go.opentelemetry.io/otel/metric"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/gotenberg"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/modules/api"
)

// Auth modes, circuit breaker states, and [SES-2] resilience timing constants.
const (
	AuthModeLocalRBAC     = "local-rbac"
	AuthModeOIDC          = "oidc"
	AuthModePermissiveDev = "permissive-dev"

	CircuitStateClosed   = "closed"
	CircuitStateOpen     = "open"
	CircuitStateHalfOpen = "half_open"

	RetryBaseBackoff          = 25 * time.Millisecond
	RetryMaxBackoff           = 500 * time.Millisecond
	DefaultAttemptTimeout     = DefaultFallbackTimeout
	CircuitBreakerOpenWindow  = DefaultBreakerWindow
	CircuitBreakerProbeWindow = DefaultBreakerProbeInterval
)

// Interface guards for [Module].
var (
	_ gotenberg.Module      = (*Module)(nil)
	_ gotenberg.Provisioner = (*Module)(nil)
	_ gotenberg.Validator   = (*Module)(nil)
	_ gotenberg.App         = (*Module)(nil)
	_ gotenberg.Reporter    = (*Module)(nil)
	_ api.Router            = (*Module)(nil)
)

func init() {
	gotenberg.MustRegisterModule(new(Module))
}

// PoolExecutor executes a federated worker-pool query against a primary pool backend.
type PoolExecutor interface {
	Execute(ctx context.Context, req *QueryRequest) (*QueryResult, error)
}

type localPoolExecutor struct {
	planner *QueryPlanner
}

func (e *localPoolExecutor) Execute(ctx context.Context, req *QueryRequest) (*QueryResult, error) {
	if e.planner == nil {
		return nil, fmt.Errorf("local pool planner not initialized: %w", ErrProviderUnavailable)
	}
	return e.planner.Execute(ctx, req, "primary_worker_pool", false)
}

// CircuitBreaker implements a [SES-2] three-state circuit breaker with a
// single-probe concurrency gate during half-open recovery.
type CircuitBreaker struct {
	mu                  sync.Mutex
	threshold           int
	openWindow          time.Duration
	probeWindow         time.Duration
	consecutiveFailures int
	state               string
	openedAt            time.Time
	probeStartedAt      time.Time
	probeInFlight       bool
}

// NewCircuitBreaker creates a [CircuitBreaker] with the given failure threshold,
// open cooldown window, and half-open probe window.
func NewCircuitBreaker(threshold int, openWindow, probeWindow time.Duration) *CircuitBreaker {
	if threshold <= 0 {
		threshold = DefaultBreakerFailures
	}
	if openWindow <= 0 {
		openWindow = CircuitBreakerOpenWindow
	}
	if probeWindow <= 0 {
		probeWindow = CircuitBreakerProbeWindow
	}
	return &CircuitBreaker{
		threshold:   threshold,
		openWindow:  openWindow,
		probeWindow: probeWindow,
		state:       CircuitStateClosed,
	}
}

// Allow reports whether a request may proceed at now and the remaining retry
// delay when the circuit is open or a half-open probe is already in flight.
func (cb *CircuitBreaker) Allow(now time.Time) (bool, time.Duration) {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	switch cb.state {
	case CircuitStateClosed:
		return true, 0
	case CircuitStateOpen:
		elapsed := now.Sub(cb.openedAt)
		if elapsed < cb.openWindow {
			return false, cb.openWindow - elapsed
		}
		cb.state = CircuitStateHalfOpen
		cb.probeInFlight = true
		cb.probeStartedAt = now
		return true, 0
	case CircuitStateHalfOpen:
		if cb.probeInFlight {
			elapsed := now.Sub(cb.probeStartedAt)
			if elapsed < cb.probeWindow {
				return false, cb.probeWindow - elapsed
			}
		}
		cb.probeInFlight = true
		cb.probeStartedAt = now
		return true, 0
	default:
		cb.state = CircuitStateClosed
		return true, 0
	}
}

// ReleaseHalfOpen releases the single-probe concurrency gate if a half-open
// probe exits without recording a success or failure.
func (cb *CircuitBreaker) ReleaseHalfOpen() {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	if cb.state == CircuitStateHalfOpen && cb.probeInFlight {
		cb.probeInFlight = false
	}
}

// RecordSuccess closes the circuit and resets consecutive failure tracking.
func (cb *CircuitBreaker) RecordSuccess() {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	cb.consecutiveFailures = 0
	cb.state = CircuitStateClosed
	cb.probeInFlight = false
	cb.openedAt = time.Time{}
	cb.probeStartedAt = time.Time{}
}

// RecordFailure increments the failure count and opens the circuit once the
// threshold is reached or a half-open probe fails.
func (cb *CircuitBreaker) RecordFailure(now time.Time) {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	cb.consecutiveFailures++
	if cb.state == CircuitStateHalfOpen || cb.consecutiveFailures >= cb.threshold {
		cb.state = CircuitStateOpen
		cb.openedAt = now
		cb.probeInFlight = false
	}
}

// State returns the effective circuit breaker state ("closed", "open", or "half_open") at now.
func (cb *CircuitBreaker) State(now time.Time) string {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	if cb.state == CircuitStateOpen && now.Sub(cb.openedAt) >= cb.openWindow {
		return CircuitStateHalfOpen
	}
	return cb.state
}

// PoolSupervisor enforces per-tenant and global worker concurrency quotas,
// [SES-2] retry/timeout/circuit-breaker protection, and deterministic offline fallback.
type PoolSupervisor struct {
	planner             *QueryPlanner
	index               *FederatedIndex
	primary             PoolExecutor
	breaker             *CircuitBreaker
	maxWorkersPerTenant int
	maxGlobalWorkers    int
	maxRetries          int
	attemptTimeout      time.Duration
	fallbackTimeout     time.Duration
	globalSem           chan struct{}

	mu             sync.Mutex
	tenantSems     map[string]chan struct{}
	tenantInFlight map[string]int
	globalInFlight int

	completedCount atomic.Int64
	rejectedCount  atomic.Int64
	fallbackCount  atomic.Int64
	spillCount     atomic.Int64
	nowFn          func() time.Time
}

// NewPoolSupervisor constructs a tenant-isolated [PoolSupervisor].
func NewPoolSupervisor(
	index *FederatedIndex,
	planner *QueryPlanner,
	primary PoolExecutor,
	maxWorkersPerTenant int,
	maxGlobalWorkers int,
) *PoolSupervisor {
	if maxWorkersPerTenant <= 0 {
		maxWorkersPerTenant = DefaultTenantMaxConcurrency
	}
	if maxGlobalWorkers <= 0 {
		maxGlobalWorkers = DefaultGlobalMaxConcurrency
	}
	if maxGlobalWorkers < maxWorkersPerTenant {
		maxGlobalWorkers = maxWorkersPerTenant
	}
	if primary == nil {
		primary = &localPoolExecutor{planner: planner}
	}
	return &PoolSupervisor{
		planner:             planner,
		index:               index,
		primary:             primary,
		breaker:             NewCircuitBreaker(DefaultBreakerFailures, CircuitBreakerOpenWindow, CircuitBreakerProbeWindow),
		maxWorkersPerTenant: maxWorkersPerTenant,
		maxGlobalWorkers:    maxGlobalWorkers,
		maxRetries:          DefaultMaxRetries,
		attemptTimeout:      DefaultAttemptTimeout,
		fallbackTimeout:     DefaultFallbackTimeout,
		globalSem:           make(chan struct{}, maxGlobalWorkers),
		tenantSems:          make(map[string]chan struct{}),
		tenantInFlight:      make(map[string]int),
		nowFn:               time.Now,
	}
}

// SetPrimaryExecutor replaces the primary [PoolExecutor] implementation.
func (s *PoolSupervisor) SetPrimaryExecutor(exec PoolExecutor) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if exec == nil {
		s.primary = &localPoolExecutor{planner: s.planner}
		return
	}
	s.primary = exec
}

// SetBreaker replaces the [CircuitBreaker] used by the supervisor.
func (s *PoolSupervisor) SetBreaker(cb *CircuitBreaker) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if cb != nil {
		s.breaker = cb
	}
}

// ExecuteQuery executes req under tenant and global concurrency isolation,
// applying retries, per-attempt timeouts, circuit breaker checks, and
// deterministic offline fallback.
func (s *PoolSupervisor) ExecuteQuery(ctx context.Context, req *QueryRequest) (*QueryResult, error) {
	if req == nil {
		return nil, fmt.Errorf("nil query request: %w", ErrValidation)
	}
	release, err := s.acquireSlot(req.TenantID)
	if err != nil {
		s.rejectedCount.Add(1)
		return nil, err
	}
	defer release()

	if req.ForceFallback {
		return s.executeOfflineFallback(ctx, req)
	}

	s.mu.Lock()
	primary := s.primary
	breaker := s.breaker
	s.mu.Unlock()

	allowed, _ := breaker.Allow(s.nowFn())
	if !allowed {
		return s.executeOfflineFallback(ctx, req)
	}

	outcomeRecorded := false
	defer func() {
		if !outcomeRecorded {
			breaker.ReleaseHalfOpen()
		}
	}()

	var lastErr error
	for attempt := range s.maxRetries {
		if ctx.Err() != nil {
			lastErr = ctx.Err()
			break
		}

		attemptCtx, cancel := context.WithTimeout(ctx, s.attemptTimeout)
		res, execErr := primary.Execute(attemptCtx, req)
		cancel()

		if execErr == nil {
			breaker.RecordSuccess()
			outcomeRecorded = true
			s.recordCompletion(res, false)
			return res, nil
		}

		if isNonRetryableError(execErr) {
			breaker.ReleaseHalfOpen()
			outcomeRecorded = true
			return nil, execErr
		}

		lastErr = execErr
		if attempt+1 < s.maxRetries {
			backoff := computeBackoffWithJitter(attempt)
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				lastErr = ctx.Err()
			case <-timer.C:
			}
			if ctx.Err() != nil {
				break
			}
		}
	}

	breaker.RecordFailure(s.nowFn())
	outcomeRecorded = true

	res, fbErr := s.executeOfflineFallback(ctx, req)
	if fbErr != nil {
		if lastErr != nil {
			return nil, fmt.Errorf("primary failed (%w) and offline fallback failed: %w", lastErr, fbErr)
		}
		return nil, fbErr
	}
	return res, nil
}

func (s *PoolSupervisor) executeOfflineFallback(ctx context.Context, req *QueryRequest) (*QueryResult, error) {
	if s.planner == nil {
		return nil, fmt.Errorf("offline fallback planner unavailable: %w", ErrProviderUnavailable)
	}

	// Derive from a background context only if the parent is not already canceled
	// so the fallback stays strictly bounded under DefaultFallbackTimeout (400ms).
	baseCtx := ctx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	fbCtx, cancel := context.WithTimeout(baseCtx, s.fallbackTimeout)
	defer cancel()

	res, err := s.planner.Execute(fbCtx, req, "offline_fallback", true)
	if err != nil {
		return nil, fmt.Errorf("execute offline fallback: %w", err)
	}
	res.BackendUsed = "offline_fallback"
	res.DegradedFallbackUsed = true
	s.recordCompletion(res, true)
	return res, nil
}

func (s *PoolSupervisor) recordCompletion(res *QueryResult, fallback bool) {
	s.completedCount.Add(1)
	if fallback {
		s.fallbackCount.Add(1)
	}
	if res != nil && res.Spill.SpilledToDisk {
		s.spillCount.Add(1)
	}
}

func (s *PoolSupervisor) acquireSlot(tenantID string) (func(), error) {
	s.mu.Lock()
	tenantSem, ok := s.tenantSems[tenantID]
	if !ok {
		tenantSem = make(chan struct{}, s.maxWorkersPerTenant)
		s.tenantSems[tenantID] = tenantSem
	}
	s.mu.Unlock()

	select {
	case tenantSem <- struct{}{}:
	default:
		return nil, fmt.Errorf("tenant %q reached concurrency quota %d: %w", tenantID, s.maxWorkersPerTenant, ErrQuotaExceeded)
	}

	select {
	case s.globalSem <- struct{}{}:
	default:
		<-tenantSem
		return nil, fmt.Errorf("global worker pool reached capacity %d: %w", s.maxGlobalWorkers, ErrBackpressure)
	}

	s.mu.Lock()
	s.tenantInFlight[tenantID]++
	s.globalInFlight++
	s.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			if s.tenantInFlight[tenantID] > 0 {
				s.tenantInFlight[tenantID]--
			}
			if s.globalInFlight > 0 {
				s.globalInFlight--
			}
			s.mu.Unlock()
			<-s.globalSem
			<-tenantSem
		})
	}, nil
}

// Stats returns a point-in-time [PoolStats] snapshot scoped to tenantID when non-empty.
func (s *PoolSupervisor) Stats(tenantID string) PoolStats {
	s.mu.Lock()
	globalInFlight := s.globalInFlight
	breaker := s.breaker
	tenantMap := make(map[string]int, len(s.tenantInFlight))
	if tenantID != "" {
		tenantMap[tenantID] = s.tenantInFlight[tenantID]
	} else {
		maps.Copy(tenantMap, s.tenantInFlight)
	}
	s.mu.Unlock()

	var docCount uint64
	if s.index != nil {
		if tenantID != "" {
			docCount = s.index.DocumentCountForTenant(tenantID)
		} else {
			docCount = s.index.DocumentCount()
		}
	}

	return PoolStats{
		GlobalInFlight:   globalInFlight,
		GlobalCapacity:   s.maxGlobalWorkers,
		TenantInFlight:   tenantMap,
		TenantQuota:      s.maxWorkersPerTenant,
		CircuitState:     breaker.State(s.nowFn()),
		IndexedDocuments: docCount,
	}
}

// MetricsSnapshot returns cumulative completed, rejected, fallback, and spill counts.
func (s *PoolSupervisor) MetricsSnapshot() (completed, rejected, fallbacks, spills int64) {
	return s.completedCount.Load(), s.rejectedCount.Load(), s.fallbackCount.Load(), s.spillCount.Load()
}

func isNonRetryableError(err error) bool {
	return errors.Is(err, ErrValidation) ||
		errors.Is(err, ErrUnauthorized) ||
		errors.Is(err, ErrForbidden) ||
		errors.Is(err, ErrInvalidCursor) ||
		errors.Is(err, ErrMemoryLimitExceeded) ||
		errors.Is(err, ErrPathTraversal) ||
		errors.Is(err, ErrNotFound)
}

func computeBackoffWithJitter(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	if attempt > 6 {
		attempt = 6
	}
	base := min(RetryBaseBackoff<<uint(attempt), RetryMaxBackoff)
	jitterRange := base / 4
	if jitterRange <= 0 {
		return base
	}
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return base
	}
	jitter := time.Duration(binary.BigEndian.Uint64(buf[:]) % uint64(jitterRange)) // #nosec G115 -- jitterRange is positive and <= 125ms
	return base + jitter
}

// Module integrates R01-F06 worker pool isolation into Gotenberg v9.
type Module struct {
	flightAddr          string
	flight              *flightEndpoint
	disableRoutes       bool
	authMode            string
	tenantTokens        string
	oidcIssuer          string
	oidcAudience        string
	stateDir            string
	spillDir            string
	maxWorkersPerTenant int
	maxGlobalWorkers    int
	maxQueryMemoryBytes int64
	cursorSecret        string

	logger  *slog.Logger
	service *Service
	reg     metric.Registration
}

// Descriptor returns the Gotenberg v9 [gotenberg.ModuleDescriptor] for R01-F06.
func (m *Module) Descriptor() gotenberg.ModuleDescriptor {
	return gotenberg.ModuleDescriptor{
		ID: ModuleID,
		FlagSet: func() *flag.FlagSet {
			fs := flag.NewFlagSet(ModuleID, flag.ExitOnError)
			fs.Bool("worker-pool-isolation-disable-routes", false, "Disable the worker pool isolation HTTP routes")
			fs.String("worker-pool-isolation-flight-addr", "", "Loopback address for authenticated Arrow Flight DoGet, disabled when empty")
			fs.String("worker-pool-isolation-auth-mode", AuthModeLocalRBAC, "Set authentication mode for worker pool isolation (local-rbac, oidc, permissive-dev)")
			fs.String("worker-pool-isolation-tenant-tokens", "", "Comma-separated tenant=token pairs for local-rbac authentication")
			fs.Lookup("worker-pool-isolation-tenant-tokens").Annotations = map[string][]string{"sensitive": {"true"}}
			fs.String("worker-pool-isolation-oidc-issuer", "", "Expected OIDC issuer claim when auth mode is oidc")
			fs.String("worker-pool-isolation-oidc-audience", "", "Expected OIDC audience claim when auth mode is oidc")
			fs.String("worker-pool-isolation-state-dir", "", "Directory for durable 0o600 worker pool state persistence")
			fs.String("worker-pool-isolation-spill-dir", "", "Directory for deterministic 0o600 query spill files")
			fs.Int("worker-pool-isolation-max-workers-per-tenant", DefaultTenantMaxConcurrency, "Maximum concurrent workers allocated per tenant")
			fs.Int("worker-pool-isolation-max-global-workers", 32, "Maximum concurrent workers across all tenants")
			fs.Int64("worker-pool-isolation-max-query-memory-bytes", MaxQueryMemoryBytes, "Hard per-query memory ceiling in bytes")
			fs.String("worker-pool-isolation-cursor-secret", "", "HMAC secret used to sign tenant-scoped pagination cursors")
			fs.Lookup("worker-pool-isolation-cursor-secret").Annotations = map[string][]string{"sensitive": {"true"}}
			return fs
		}(),
		New: func() gotenberg.Module { return new(Module) },
	}
}

// Provision configures the module from CLI flags and initializes the worker pool [Service].
func (m *Module) Provision(ctx *gotenberg.Context) error {
	flags := ctx.ParsedFlags()
	m.disableRoutes = flags.MustBool("worker-pool-isolation-disable-routes")
	m.authMode = strings.TrimSpace(flags.MustString("worker-pool-isolation-auth-mode"))
	m.flightAddr = strings.TrimSpace(flags.MustString("worker-pool-isolation-flight-addr"))
	m.tenantTokens = flags.MustString("worker-pool-isolation-tenant-tokens")
	m.oidcIssuer = strings.TrimSpace(flags.MustString("worker-pool-isolation-oidc-issuer"))
	m.oidcAudience = strings.TrimSpace(flags.MustString("worker-pool-isolation-oidc-audience"))
	m.stateDir = strings.TrimSpace(flags.MustString("worker-pool-isolation-state-dir"))
	m.spillDir = strings.TrimSpace(flags.MustString("worker-pool-isolation-spill-dir"))
	m.maxWorkersPerTenant = flags.MustInt("worker-pool-isolation-max-workers-per-tenant")
	m.maxGlobalWorkers = flags.MustInt("worker-pool-isolation-max-global-workers")
	m.maxQueryMemoryBytes = flags.MustInt64("worker-pool-isolation-max-query-memory-bytes")
	m.cursorSecret = flags.MustString("worker-pool-isolation-cursor-secret")
	m.logger = gotenberg.Logger(m)

	authPolicy, err := NewAuthPolicy(m.authMode, m.tenantTokens, m.oidcIssuer, m.oidcAudience)
	if err != nil {
		return fmt.Errorf("build worker pool isolation auth policy: %w", err)
	}

	if m.authMode == AuthModeOIDC && m.oidcIssuer != "" && m.oidcAudience != "" {
		jwks := ""
		if flags.Lookup("api-oidc-jwks-url") != nil {
			jwks = flags.MustString("api-oidc-jwks-url")
		}
		verifier, err := api.NewOIDCVerifier(m.oidcIssuer, m.oidcAudience, jwks)
		if err != nil {
			return fmt.Errorf("configure worker OIDC: %w", err)
		}
		authPolicy.verifyTenant = func(ctx context.Context, raw string) (string, error) {
			tok, err := verifier.Verify(ctx, raw)
			if err != nil || tok.Subject == "" {
				return "", ErrUnauthorized
			}
			var claims struct {
				TenantID string `json:"tenant_id"`
			}
			if err := tok.Claims(&claims); err != nil || claims.TenantID == "" {
				return "", ErrUnauthorized
			}
			return claims.TenantID, nil
		}
	}
	var secret []byte
	if m.cursorSecret != "" {
		secret = []byte(m.cursorSecret)
	}

	svc, err := NewService(ServiceConfig{
		Auth:                authPolicy,
		StateDir:            m.stateDir,
		SpillDir:            m.spillDir,
		MaxWorkersPerTenant: m.maxWorkersPerTenant,
		MaxGlobalWorkers:    m.maxGlobalWorkers,
		MaxQueryMemoryBytes: m.maxQueryMemoryBytes,
		CursorSecret:        secret,
		Logger:              m.logger,
	})
	if err != nil {
		return fmt.Errorf("initialize worker pool isolation service: %w", err)
	}
	m.service = svc

	if err := m.registerMetrics(); err != nil {
		return fmt.Errorf("register worker pool isolation metrics: %w", err)
	}
	return nil
}

func (m *Module) registerMetrics() error {
	meter := gotenberg.Meter()
	queriesCounter, err := meter.Int64ObservableCounter(
		"gotenberg_worker_pool_isolation_queries_total",
		metric.WithDescription("Total completed worker pool isolation queries"),
	)
	if err != nil {
		return fmt.Errorf("create queries counter: %w", err)
	}
	activeGauge, err := meter.Int64ObservableGauge(
		"gotenberg_worker_pool_isolation_active_workers",
		metric.WithDescription("Current active worker pool isolation workers"),
	)
	if err != nil {
		return fmt.Errorf("create active workers gauge: %w", err)
	}
	spillsCounter, err := meter.Int64ObservableCounter(
		"gotenberg_worker_pool_isolation_spills_total",
		metric.WithDescription("Total worker pool isolation queries spilled to disk"),
	)
	if err != nil {
		return fmt.Errorf("create spills counter: %w", err)
	}
	fallbackCounter, err := meter.Int64ObservableCounter(
		"gotenberg_worker_pool_isolation_fallback_total",
		metric.WithDescription("Total worker pool isolation queries served via offline fallback"),
	)
	if err != nil {
		return fmt.Errorf("create fallback counter: %w", err)
	}

	reg, err := meter.RegisterCallback(
		func(_ context.Context, o metric.Observer) error {
			if m.service == nil || m.service.Supervisor() == nil {
				return nil
			}
			completed, _, fallbacks, spills := m.service.Supervisor().MetricsSnapshot()
			stats := m.service.Supervisor().Stats("")
			o.ObserveInt64(queriesCounter, completed)
			o.ObserveInt64(activeGauge, int64(stats.GlobalInFlight))
			o.ObserveInt64(spillsCounter, spills)
			o.ObserveInt64(fallbackCounter, fallbacks)
			return nil
		},
		queriesCounter,
		activeGauge,
		spillsCounter,
		fallbackCounter,
	)
	if err != nil {
		return fmt.Errorf("register metric callback: %w", err)
	}
	m.reg = reg
	return nil
}

// Validate checks the module configuration after provisioning.
func (m *Module) Validate() error {
	var err error
	switch m.authMode {
	case AuthModeLocalRBAC, AuthModeOIDC, AuthModePermissiveDev:
	default:
		err = errors.Join(err, fmt.Errorf("invalid --worker-pool-isolation-auth-mode %q: must be %s, %s, or %s",
			m.authMode, AuthModeLocalRBAC, AuthModeOIDC, AuthModePermissiveDev))
	}
	if m.authMode == AuthModeOIDC {
		if m.oidcIssuer == "" {
			err = errors.Join(err, errors.New("--worker-pool-isolation-oidc-issuer must be set when auth mode is oidc"))
		}
		if m.oidcAudience == "" {
			err = errors.Join(err, errors.New("--worker-pool-isolation-oidc-audience must be set when auth mode is oidc"))
		}
	}
	if m.maxWorkersPerTenant <= 0 {
		err = errors.Join(err, fmt.Errorf("--worker-pool-isolation-max-workers-per-tenant must be positive, got %d", m.maxWorkersPerTenant))
	}
	if m.maxGlobalWorkers <= 0 {
		err = errors.Join(err, fmt.Errorf("--worker-pool-isolation-max-global-workers must be positive, got %d", m.maxGlobalWorkers))
	}
	if m.maxQueryMemoryBytes <= 0 || m.maxQueryMemoryBytes > MaxQueryMemoryBytes {
		err = errors.Join(err, fmt.Errorf("--worker-pool-isolation-max-query-memory-bytes must be within [1, %d], got %d",
			MaxQueryMemoryBytes, m.maxQueryMemoryBytes))
	}
	if m.stateDir != "" && HasPathTraversal(m.stateDir) {
		err = errors.Join(err, fmt.Errorf("--worker-pool-isolation-state-dir %q contains unsafe path traversal", m.stateDir))
	}
	if m.spillDir != "" && HasPathTraversal(m.spillDir) {
		err = errors.Join(err, fmt.Errorf("--worker-pool-isolation-spill-dir %q contains unsafe path traversal", m.spillDir))
	}
	return err
}

// Routes returns the seven unique-path HTTP routes for R01-F06.
func (m *Module) Routes() ([]api.Route, error) {
	if m.disableRoutes || m.service == nil {
		return nil, nil
	}
	return []api.Route{
		{
			Method:  "POST",
			Path:    BaseRoute,
			Handler: m.service.HandleCreateQuery,
		},
		{
			Method:  "GET",
			Path:    BaseRoute + "/:id",
			Handler: m.service.HandleGetJob,
		},
		{
			Method:  "GET",
			Path:    BaseRoute + "/:id/events",
			Handler: m.service.HandleStreamEvents,
		},
		{
			Method:  "POST",
			Path:    GraphQLRoute,
			Handler: m.service.HandleGraphQL,
		},
		{
			Method:  "POST",
			Path:    StreamRoute,
			Handler: m.service.HandleStreamArrowBatch,
		},
		{
			Method:  "POST",
			Path:    IndexRoute,
			Handler: m.service.HandleIndexBatch,
		},
		{
			Method:  "GET",
			Path:    PoolsStatsRoute,
			Handler: m.service.HandleGetPoolStats,
		},
	}, nil
}

// Start prepares the module for serving requests.
func (m *Module) Start() error {
	if m.flightAddr == "" || m.disableRoutes {
		return nil
	}
	server, err := startFlight(m.flightAddr, m.service)
	if err != nil {
		return fmt.Errorf("start worker Flight: %w", err)
	}
	m.flight = server
	return nil
}

// Stop drains in-flight background worker pool jobs and unregisters metrics.
func (m *Module) Stop(ctx context.Context) error {
	if m.flight != nil {
		m.flight.server.Stop()
	}
	var err error
	if m.reg != nil {
		if regErr := m.reg.Unregister(); regErr != nil {
			err = errors.Join(err, fmt.Errorf("unregister worker pool metrics: %w", regErr))
		}
	}
	if m.service != nil {
		if closeErr := m.service.Close(ctx); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close worker pool service: %w", closeErr))
		}
	}
	return err
}

// Report describes the module state in Gotenberg's startup summary.
func (m *Module) Report() gotenberg.Report {
	return gotenberg.Report{
		Name: "Worker Pool Isolation",
		Fields: []gotenberg.ReportField{
			{Key: "auth_mode", Value: m.authMode},
			{Key: "max_workers_per_tenant", Value: m.maxWorkersPerTenant},
			{Key: "max_global_workers", Value: m.maxGlobalWorkers},
			{Key: "routes_disabled", Value: m.disableRoutes},
		},
	}
}

// Service returns the underlying [Service] instance managed by the module.
func (m *Module) Service() *Service {
	return m.service
}
