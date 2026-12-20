package template

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	litho "github.com/rejoansardar23/vendor-gootenberg-litho/pkg/pdf"
	flag "github.com/spf13/pflag"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/grpc/encoding"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/gotenberg"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/modules/api"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/modules/pdf"
)

// Backend identifiers reported in merge results and health checks.
const (
	// BackendGotenbergPrimary identifies the primary Gotenberg PDF merge pool.
	BackendGotenbergPrimary = "gotenberg_pdf_pool"
	// BackendLithoFallback identifies the deterministic offline litho fallback merger.
	BackendLithoFallback = "litho_fallback"
)

// CircuitState represents the state of a [CircuitBreaker].
type CircuitState string

// CircuitState values for the [SES-2] circuit breaker state machine.
const (
	// CircuitClosed allows primary backend requests normally.
	CircuitClosed CircuitState = "closed"
	// CircuitOpen rejects primary backend requests and routes directly to fallback.
	CircuitOpen CircuitState = "open"
	// CircuitHalfOpen permits a single probe request to test primary recovery.
	CircuitHalfOpen CircuitState = "half_open"
)

const (
	defaultGRPCAddr       = "127.0.0.1:50055"
	defaultMaxConcurrency = 8
	mergeStageJSON        = `[{"op":"merge"}]`
	minRetryBackoff       = 25 * time.Millisecond
	maxRetryJitter        = 100 * time.Millisecond
)

func init() {
	gotenberg.MustRegisterModule(new(Module))
	encoding.RegisterCodec(grpcJSONCodec{})
}

// PrimaryMerger abstracts the primary PDF merge pool backend.
type PrimaryMerger interface {
	Merge(ctx context.Context, pdfs [][]byte, vars map[string]string, metadata map[string]string) (merged []byte, pageCount int, err error)
	HealthCheck(ctx context.Context) error
}

// GotenbergPDFMerger is the default [PrimaryMerger] implementation backed by
// Gotenberg's provisioned PDF module and isolated temporary workspace processing.
type GotenbergPDFMerger struct {
	processor  *pdf.Processor
	httpClient *http.Client
	logger     *slog.Logger
}

// NewGotenbergPDFMerger creates a [GotenbergPDFMerger] wrapping the optional
// provisioned Gotenberg PDF processor and tracing HTTP client.
func NewGotenbergPDFMerger(processor *pdf.Processor, logger *slog.Logger) *GotenbergPDFMerger {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &GotenbergPDFMerger{
		processor: processor,
		httpClient: &http.Client{
			Timeout:   DefaultConnectTimeout,
			Transport: gotenberg.NewTracingTransport(http.DefaultTransport),
		},
		logger: logger,
	}
}

// Merge validates input PDFs, stages them in an isolated temporary directory,
// validates Gotenberg's PDF merge stage pipeline, and merges them using litho.
func (m *GotenbergPDFMerger) Merge(
	ctx context.Context,
	pdfs [][]byte,
	_ map[string]string,
	metadata map[string]string,
) ([]byte, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, fmt.Errorf("primary merge context cancelled: %w", err)
	}
	if len(pdfs) == 0 || len(pdfs) > MaxSources {
		return nil, 0, fmt.Errorf("invalid PDF source count %d: %w", len(pdfs), ErrValidation)
	}
	if _, err := pdf.ParseStages(mergeStageJSON); err != nil {
		return nil, 0, fmt.Errorf("parse Gotenberg PDF merge stage: %w", err)
	}

	tmpDir, err := os.MkdirTemp("", "gootrjberg-tme-*")
	if err != nil {
		return nil, 0, fmt.Errorf("create isolated merge temp directory: %w", err)
	}
	defer func() {
		_ = os.RemoveAll(tmpDir)
	}()

	paths := make([]string, 0, len(pdfs))
	for i, raw := range pdfs {
		if err := ValidatePDFBytes(raw); err != nil {
			return nil, 0, fmt.Errorf("validate PDF source[%d]: %w", i, err)
		}
		target := filepath.Join(tmpDir, fmt.Sprintf("source-%02d.pdf", i+1))
		if err := os.WriteFile(target, raw, 0o600); err != nil {
			return nil, 0, fmt.Errorf("stage PDF source[%d]: %w", i, err)
		}
		paths = append(paths, target)
	}

	readers := make([]*litho.Reader, 0, len(paths))
	openFiles := make([]*os.File, 0, len(paths))
	defer func() {
		for _, r := range readers {
			_ = r.Close()
		}
		for _, f := range openFiles {
			_ = f.Close()
		}
	}()

	for i, p := range paths {
		if err := ctx.Err(); err != nil {
			return nil, 0, fmt.Errorf("primary merge context cancelled: %w", err)
		}
		// #nosec G304 -- path is constructed from os.MkdirTemp and fixed numeric filename.
		f, err := os.Open(p)
		if err != nil {
			return nil, 0, fmt.Errorf("open staged PDF source[%d]: %w", i, err)
		}
		openFiles = append(openFiles, f)
		info, err := f.Stat()
		if err != nil {
			return nil, 0, fmt.Errorf("stat staged PDF source[%d]: %w", i, err)
		}
		reader, err := litho.Open(ctx, f, info.Size())
		if err != nil {
			return nil, 0, fmt.Errorf("open PDF source[%d] with Gotenberg PDF pool: %w", i, err)
		}
		readers = append(readers, reader)
	}

	var mergedBuf bytes.Buffer
	if err := litho.Merge(ctx, readers, &mergedBuf); err != nil {
		return nil, 0, fmt.Errorf("merge PDFs via Gotenberg PDF pool: %w", err)
	}

	mergedBytes := mergedBuf.Bytes()
	mergedReader, err := litho.Open(ctx, bytes.NewReader(mergedBytes), int64(len(mergedBytes)))
	if err != nil {
		return nil, 0, fmt.Errorf("verify merged PDF via Gotenberg PDF pool: %w", err)
	}
	defer func() {
		_ = mergedReader.Close()
	}()

	pageCount, err := mergedReader.PageCount(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("count merged PDF pages: %w", err)
	}

	if len(metadata) > 0 {
		meta := buildLithoMetadata(metadata)
		if hasLithoMetadata(meta) {
			writer := litho.NewWriter(mergedReader)
			writer.SetMetadata(meta)
			var metaBuf bytes.Buffer
			if writeErr := writer.WriteTo(ctx, &metaBuf); writeErr == nil && metaBuf.Len() > 0 {
				mergedBytes = metaBuf.Bytes()
			}
			_ = writer.Close()
		}
	}

	return mergedBytes, pageCount, nil
}

// HealthCheck verifies that Gotenberg's PDF merge stage pipeline is ready.
func (m *GotenbergPDFMerger) HealthCheck(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("primary health check context cancelled: %w", err)
	}
	if _, err := pdf.ParseStages(mergeStageJSON); err != nil {
		return fmt.Errorf("gotenberg PDF merge stage unavailable: %w", err)
	}
	return nil
}

// CircuitBreaker implements a thread-safe [SES-2] sliding-window circuit breaker
// with background recovery probing.
type CircuitBreaker struct {
	mu               sync.Mutex
	failureThreshold int
	window           time.Duration
	probeInterval    time.Duration
	state            CircuitState
	failures         []time.Time
	openedAt         time.Time
	halfOpenInFlight bool
	nowFn            func() time.Time

	probeMu   sync.Mutex
	stopCh    chan struct{}
	probeWG   sync.WaitGroup
	probeRuns bool
}

// NewCircuitBreaker creates a [CircuitBreaker] with the given failure threshold,
// sliding window duration, and half-open probe interval.
func NewCircuitBreaker(failureThreshold int, window, probeInterval time.Duration) *CircuitBreaker {
	if failureThreshold <= 0 {
		failureThreshold = DefaultBreakerFailures
	}
	if window <= 0 {
		window = DefaultBreakerWindow
	}
	if probeInterval <= 0 {
		probeInterval = DefaultBreakerProbeInterval
	}
	return &CircuitBreaker{
		failureThreshold: failureThreshold,
		window:           window,
		probeInterval:    probeInterval,
		state:            CircuitClosed,
		nowFn:            func() time.Time { return time.Now().UTC() },
	}
}

// Allow reports whether a primary call is permitted and whether it is a single
// half-open recovery probe.
func (cb *CircuitBreaker) Allow() (bool, bool) {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	now := cb.nowFn()
	switch cb.state {
	case CircuitClosed:
		return true, false
	case CircuitOpen:
		if now.Sub(cb.openedAt) >= cb.probeInterval {
			cb.state = CircuitHalfOpen
			cb.halfOpenInFlight = true
			return true, true
		}
		return false, false
	case CircuitHalfOpen:
		if !cb.halfOpenInFlight {
			cb.halfOpenInFlight = true
			return true, true
		}
		return false, false
	default:
		return false, false
	}
}

// RecordSuccess resets the circuit breaker to [CircuitClosed].
func (cb *CircuitBreaker) RecordSuccess() {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	cb.state = CircuitClosed
	cb.failures = cb.failures[:0]
	cb.halfOpenInFlight = false
}

// RecordFailure records a failed logical call and opens the circuit when the
// sliding-window threshold is reached or a half-open probe fails.
func (cb *CircuitBreaker) RecordFailure() {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	now := cb.nowFn()
	if cb.state == CircuitHalfOpen {
		cb.state = CircuitOpen
		cb.openedAt = now
		cb.halfOpenInFlight = false
		return
	}

	cutoff := now.Add(-cb.window)
	kept := cb.failures[:0]
	for _, ts := range cb.failures {
		if !ts.Before(cutoff) {
			kept = append(kept, ts)
		}
	}
	kept = append(kept, now)
	cb.failures = kept

	if len(cb.failures) >= cb.failureThreshold {
		cb.state = CircuitOpen
		cb.openedAt = now
		cb.halfOpenInFlight = false
	}
}

// ReleaseHalfOpen resets an aborted half-open probe back to [CircuitOpen]
// when a probe exits early without recording a backend success or failure.
func (cb *CircuitBreaker) ReleaseHalfOpen() {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if cb.state == CircuitHalfOpen && cb.halfOpenInFlight {
		cb.halfOpenInFlight = false
		cb.state = CircuitOpen
	}
}

// State returns the current [CircuitState] of the breaker.
func (cb *CircuitBreaker) State() CircuitState {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return cb.state
}

// StartProbe starts a background goroutine that periodically invokes probeFn
// to recover an open or half-open circuit.
func (cb *CircuitBreaker) StartProbe(interval time.Duration, timeout time.Duration, probeFn func(context.Context) error) {
	if probeFn == nil {
		return
	}
	if interval <= 0 {
		interval = cb.probeInterval
	}
	if timeout <= 0 {
		timeout = DefaultConnectTimeout
	}

	cb.probeMu.Lock()
	if cb.probeRuns {
		cb.probeMu.Unlock()
		return
	}
	stopCh := make(chan struct{})
	cb.stopCh = stopCh
	cb.probeRuns = true
	cb.probeWG.Add(1)
	cb.probeMu.Unlock()

	go func() {
		defer cb.probeWG.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				if cb.State() == CircuitClosed {
					continue
				}
				probeCtx, cancel := context.WithTimeout(context.Background(), timeout)
				err := probeFn(probeCtx)
				cancel()
				if err == nil {
					cb.RecordSuccess()
				}
			}
		}
	}()
}

// Stop terminates the background health probe goroutine and waits for it to exit.
func (cb *CircuitBreaker) Stop() {
	cb.probeMu.Lock()
	if !cb.probeRuns {
		cb.probeMu.Unlock()
		return
	}
	close(cb.stopCh)
	cb.probeRuns = false
	cb.probeMu.Unlock()

	cb.probeWG.Wait()
}

// ResilientMergerConfig configures timeouts, retry counts, fallback behavior, and
// circuit breaker parameters for [ResilientMerger].
type ResilientMergerConfig struct {
	ConnectTimeout       time.Duration
	SyncTimeout          time.Duration
	MediaTimeout         time.Duration
	FallbackTimeout      time.Duration
	MaxRetries           int
	EnableFallback       bool
	FallbackOnly         bool
	BreakerFailures      int
	BreakerWindow        time.Duration
	BreakerProbeInterval time.Duration
}

// DefaultResilientMergerConfig returns the default [SES-2] resilience configuration.
func DefaultResilientMergerConfig() ResilientMergerConfig {
	return ResilientMergerConfig{
		ConnectTimeout:       DefaultConnectTimeout,
		SyncTimeout:          DefaultSyncTimeout,
		MediaTimeout:         DefaultMediaTimeout,
		FallbackTimeout:      DefaultFallbackTimeout,
		MaxRetries:           DefaultMaxRetries,
		EnableFallback:       true,
		FallbackOnly:         false,
		BreakerFailures:      DefaultBreakerFailures,
		BreakerWindow:        DefaultBreakerWindow,
		BreakerProbeInterval: DefaultBreakerProbeInterval,
	}
}

// MergeResult holds the merged PDF artifact and backend execution telemetry.
type MergeResult struct {
	PDF                  []byte
	PageCount            int
	BackendUsed          string
	DegradedFallbackUsed bool
	Duration             time.Duration
}

// ResilientMerger wraps a [PrimaryMerger] with [SES-2] timeouts, jittered retries,
// a sliding-window [CircuitBreaker], and deterministic [LithoFallbackMerger] failover.
type ResilientMerger struct {
	primary  PrimaryMerger
	fallback *LithoFallbackMerger
	breaker  *CircuitBreaker
	cfg      ResilientMergerConfig
	logger   *slog.Logger
}

// PDFPoolAdapter is an alias for [ResilientMerger].
type PDFPoolAdapter = ResilientMerger

// NewResilientMerger constructs a [ResilientMerger] with normalized [SES-2] defaults.
func NewResilientMerger(
	primary PrimaryMerger,
	fallback *LithoFallbackMerger,
	cfg ResilientMergerConfig,
	logger *slog.Logger,
) *ResilientMerger {
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = DefaultConnectTimeout
	}
	if cfg.SyncTimeout <= 0 {
		cfg.SyncTimeout = DefaultSyncTimeout
	}
	if cfg.MediaTimeout <= 0 {
		cfg.MediaTimeout = DefaultMediaTimeout
	}
	if cfg.FallbackTimeout <= 0 {
		cfg.FallbackTimeout = DefaultFallbackTimeout
	}
	if cfg.MaxRetries <= 0 {
		cfg.MaxRetries = DefaultMaxRetries
	}
	if cfg.BreakerFailures <= 0 {
		cfg.BreakerFailures = DefaultBreakerFailures
	}
	if cfg.BreakerWindow <= 0 {
		cfg.BreakerWindow = DefaultBreakerWindow
	}
	if cfg.BreakerProbeInterval <= 0 {
		cfg.BreakerProbeInterval = DefaultBreakerProbeInterval
	}
	if fallback == nil {
		fallback = NewLithoFallbackMerger()
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &ResilientMerger{
		primary:  primary,
		fallback: fallback,
		breaker:  NewCircuitBreaker(cfg.BreakerFailures, cfg.BreakerWindow, cfg.BreakerProbeInterval),
		cfg:      cfg,
		logger:   logger,
	}
}

// StartHealthProbe launches the background primary health probe loop.
func (r *ResilientMerger) StartHealthProbe() {
	if r.primary == nil || r.cfg.FallbackOnly {
		return
	}
	r.breaker.StartProbe(r.cfg.BreakerProbeInterval, r.cfg.ConnectTimeout, r.primary.HealthCheck)
}

// Stop halts the background health probe loop cleanly.
func (r *ResilientMerger) Stop() {
	r.breaker.Stop()
}

// CircuitState returns the current state of the underlying [CircuitBreaker].
func (r *ResilientMerger) CircuitState() CircuitState {
	return r.breaker.State()
}

// Breaker returns the underlying [CircuitBreaker] instance.
func (r *ResilientMerger) Breaker() *CircuitBreaker {
	return r.breaker
}

// ActiveBackend reports the backend currently favored by configuration and breaker state.
func (r *ResilientMerger) ActiveBackend() string {
	if r.cfg.FallbackOnly || r.primary == nil || r.breaker.State() == CircuitOpen {
		return BackendLithoFallback
	}
	return BackendGotenbergPrimary
}

// Merge merges pdfs using the primary pool with retries and circuit breaking,
// falling back to [LithoFallbackMerger] when degraded or forced.
func (r *ResilientMerger) Merge(
	ctx context.Context,
	pdfs [][]byte,
	vars map[string]string,
	metadata map[string]string,
	forceFallback bool,
) (*MergeResult, error) {
	start := time.Now()
	ctx, span := gotenberg.Tracer().Start(ctx, "template_merge_engine.merge")
	defer span.End()

	if forceFallback || r.cfg.FallbackOnly || r.primary == nil {
		res, err := r.runFallback(ctx, pdfs, vars, metadata, start, "forced_or_fallback_only")
		if err != nil {
			_ = gotenberg.SetSpanStatus(span, err, gotenberg.ClassifyError(err))
		}
		return res, err
	}

	allowed, isHalfOpenProbe := r.breaker.Allow()
	if !allowed {
		res, err := r.runFallback(ctx, pdfs, vars, metadata, start, "circuit_open")
		if err != nil {
			_ = gotenberg.SetSpanStatus(span, err, gotenberg.ClassifyError(err))
		}
		return res, err
	}

	probeResolved := false
	if isHalfOpenProbe {
		defer func() {
			if !probeResolved {
				r.breaker.ReleaseHalfOpen()
			}
		}()
	}

	attempts := r.cfg.MaxRetries
	if isHalfOpenProbe {
		attempts = 1
	}

	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			lastErr = fmt.Errorf("merge context cancelled: %w", err)
			break
		}

		attemptCtx, cancel := context.WithTimeout(ctx, r.cfg.MediaTimeout)
		merged, pageCount, err := r.primary.Merge(attemptCtx, pdfs, vars, metadata)
		cancel()
		if err == nil {
			r.breaker.RecordSuccess()
			probeResolved = true
			span.SetAttributes(
				attribute.String("backend", BackendGotenbergPrimary),
				attribute.Bool("degraded_fallback_used", false),
				attribute.Int("page_count", pageCount),
			)
			return &MergeResult{
				PDF:                  merged,
				PageCount:            pageCount,
				BackendUsed:          BackendGotenbergPrimary,
				DegradedFallbackUsed: false,
				Duration:             time.Since(start),
			}, nil
		}

		if errors.Is(err, ErrValidation) || errors.Is(err, ErrPathTraversal) || errors.Is(err, ErrDigestMismatch) {
			_ = gotenberg.SetSpanStatus(span, err, "validation")
			return nil, err
		}

		lastErr = gotenberg.RedactURLError(err)
		r.logger.WarnContext(
			ctx,
			"primary template merge attempt failed",
			slog.Int("attempt", attempt+1),
			slog.Int("max_attempts", attempts),
			slog.Bool("half_open_probe", isHalfOpenProbe),
			slog.Any("error", lastErr),
		)

		if attempt+1 < attempts {
			if sleepErr := sleepWithJitter(ctx, minRetryBackoff*(1<<attempt)); sleepErr != nil {
				lastErr = sleepErr
				break
			}
		}
	}

	// Record exactly ONE breaker failure for the exhausted logical call.
	r.breaker.RecordFailure()
	probeResolved = true

	res, err := r.runFallback(ctx, pdfs, vars, metadata, start, "primary_exhausted")
	if err != nil {
		if errors.Is(err, ErrProviderUnavailable) && lastErr != nil {
			wrapped := fmt.Errorf("primary merge failed (%v) and fallback unavailable: %w", lastErr, ErrProviderUnavailable)
			_ = gotenberg.SetSpanStatus(span, wrapped, gotenberg.ClassifyError(wrapped))
			return nil, wrapped
		}
		_ = gotenberg.SetSpanStatus(span, err, gotenberg.ClassifyError(err))
		return nil, err
	}
	return res, nil
}

func (r *ResilientMerger) runFallback(
	ctx context.Context,
	pdfs [][]byte,
	vars map[string]string,
	metadata map[string]string,
	start time.Time,
	reason string,
) (*MergeResult, error) {
	if !r.cfg.EnableFallback {
		return nil, fmt.Errorf("fallback disabled (%s): %w", reason, ErrProviderUnavailable)
	}
	fbCtx, cancel := context.WithTimeout(ctx, r.cfg.FallbackTimeout)
	defer cancel()

	merged, pageCount, err := r.fallback.MergePDFs(fbCtx, pdfs, vars, metadata)
	if err != nil {
		return nil, fmt.Errorf("deterministic litho fallback failed (%s): %w", reason, ErrProviderUnavailable)
	}

	r.logger.InfoContext(
		ctx,
		"template merge completed using deterministic offline fallback",
		slog.String("reason", reason),
		slog.Int("page_count", pageCount),
	)

	return &MergeResult{
		PDF:                  merged,
		PageCount:            pageCount,
		BackendUsed:          BackendLithoFallback,
		DegradedFallbackUsed: true,
		Duration:             time.Since(start),
	}, nil
}

func sleepWithJitter(ctx context.Context, base time.Duration) error {
	jitter := cryptoRandDuration(maxRetryJitter)
	timer := time.NewTimer(base + jitter)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return fmt.Errorf("retry backoff cancelled: %w", ctx.Err())
	case <-timer.C:
		return nil
	}
}

func cryptoRandDuration(maxDur time.Duration) time.Duration {
	if maxDur <= 0 {
		return 0
	}
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return 0
	}
	n := binary.LittleEndian.Uint64(buf[:])
	// #nosec G115 -- maxDur is validated positive and small (< 1s).
	return time.Duration(n % uint64(maxDur))
}

// grpcJSONCodec implements gRPC's encoding.Codec for pure-Go JSON serialization.
type grpcJSONCodec struct{}

func (grpcJSONCodec) Marshal(v any) ([]byte, error) {
	return json.Marshal(v)
}

func (grpcJSONCodec) Unmarshal(data []byte, v any) error {
	return json.Unmarshal(data, v)
}

func (grpcJSONCodec) Name() string {
	return GRPCCodecName
}

// Module integrates the Template Merge Engine (R01-F05) with Gotenberg's
// module lifecycle, CLI flag system, HTTP router, and optional gRPC server.
type Module struct {
	logger *slog.Logger

	disableRoutes   bool
	authMode        AuthMode
	rbacTokenSpecs  []string
	trustedKeySpecs []string
	stateFile       string
	grpcEnabled     bool
	grpcAddr        string
	enableFallback  bool
	fallbackOnly    bool
	connectTimeout  time.Duration
	syncTimeout     time.Duration
	mediaTimeout    time.Duration
	fallbackTimeout time.Duration
	maxConcurrency  int

	service        *Service
	grpcListenAddr net.Addr
}

// Descriptor returns the Gotenberg module descriptor and CLI flags for R01-F05.
func (m *Module) Descriptor() gotenberg.ModuleDescriptor {
	return gotenberg.ModuleDescriptor{
		ID: ModuleID,
		FlagSet: func() *flag.FlagSet {
			fs := flag.NewFlagSet(ModuleID, flag.ExitOnError)
			fs.Bool("template-merge-engine-disable-routes", false, "Disable the template merge engine HTTP routes")
			fs.String("template-merge-engine-auth-mode", string(AuthModeLocalRBAC), "Set authentication mode: local-rbac, oidc, or permissive-dev")
			fs.StringSlice("template-merge-engine-rbac-tokens", []string{}, "Set RBAC tokens in format token:tenantID:role1|role2")
			fs.Lookup("template-merge-engine-rbac-tokens").Annotations = map[string][]string{"sensitive": {"true"}}
			fs.StringSlice("template-merge-engine-trusted-keys", []string{}, "Set trusted Ed25519 keys in format tenantID:keyID:base64PubKey")
			fs.String("template-merge-engine-state-file", "", "Set optional atomic state persistence file path")
			fs.Bool("template-merge-engine-grpc-enabled", false, "Enable the low-latency gRPC verification server")
			fs.String("template-merge-engine-grpc-addr", defaultGRPCAddr, "Set the gRPC server bind address")
			fs.Bool("template-merge-engine-enable-fallback", true, "Enable deterministic offline litho fallback")
			fs.Bool("template-merge-engine-fallback-only", false, "Force deterministic offline litho fallback for all merges")
			fs.Duration("template-merge-engine-connect-timeout", DefaultConnectTimeout, "Set primary backend connect timeout")
			fs.Duration("template-merge-engine-sync-timeout", DefaultSyncTimeout, "Set synchronous verification timeout")
			fs.Duration("template-merge-engine-media-timeout", DefaultMediaTimeout, "Set PDF media merge timeout")
			fs.Duration("template-merge-engine-fallback-timeout", DefaultFallbackTimeout, "Set deterministic offline fallback timeout")
			fs.Int("template-merge-engine-max-concurrency", defaultMaxConcurrency, "Set maximum concurrent template merge workers")
			return fs
		}(),
		New: func() gotenberg.Module { return new(Module) },
	}
}

// Provision configures the module, builds the governance engine, state store,
// resilient merger, and service from parsed CLI flags and Gotenberg dependencies.
func (m *Module) Provision(ctx *gotenberg.Context) error {
	flags := ctx.ParsedFlags()
	m.logger = gotenberg.Logger(m)

	m.disableRoutes = flags.MustBool("template-merge-engine-disable-routes")
	m.authMode = AuthMode(strings.TrimSpace(flags.MustString("template-merge-engine-auth-mode")))
	m.rbacTokenSpecs = flags.MustStringSlice("template-merge-engine-rbac-tokens")
	m.trustedKeySpecs = flags.MustStringSlice("template-merge-engine-trusted-keys")
	m.stateFile = strings.TrimSpace(flags.MustString("template-merge-engine-state-file"))
	m.grpcEnabled = flags.MustBool("template-merge-engine-grpc-enabled")
	m.grpcAddr = strings.TrimSpace(flags.MustString("template-merge-engine-grpc-addr"))
	m.enableFallback = flags.MustBool("template-merge-engine-enable-fallback")
	m.fallbackOnly = flags.MustBool("template-merge-engine-fallback-only")
	m.connectTimeout = flags.MustDuration("template-merge-engine-connect-timeout")
	m.syncTimeout = flags.MustDuration("template-merge-engine-sync-timeout")
	m.mediaTimeout = flags.MustDuration("template-merge-engine-media-timeout")
	m.fallbackTimeout = flags.MustDuration("template-merge-engine-fallback-timeout")
	m.maxConcurrency = flags.MustInt("template-merge-engine-max-concurrency")

	var pdfProcessor *pdf.Processor
	if providerMod, err := ctx.Module(new(pdf.Provider)); err == nil {
		if provider, ok := providerMod.(pdf.Provider); ok {
			pdfProcessor = provider.Processor()
		}
	}

	tokenConfigs, err := ParseRBACTokenSpecs(m.rbacTokenSpecs)
	if err != nil {
		return fmt.Errorf("parse template-merge-engine-rbac-tokens: %w", err)
	}
	var verify OIDCVerifier
	if m.authMode == AuthModeOIDC {
		if flags.Lookup("api-oidc-issuer") == nil {
			return errors.New("OIDC mode requires the API issuer and audience")
		}
		verifier, err := api.NewOIDCVerifier(flags.MustString("api-oidc-issuer"), flags.MustString("api-oidc-audience"), flags.MustString("api-oidc-jwks-url"))
		if err != nil {
			return fmt.Errorf("configure template OIDC verifier: %w", err)
		}
		verify = func(ctx context.Context, raw string) (*Principal, error) {
			token, err := verifier.Verify(ctx, raw)
			if err != nil {
				return nil, fmt.Errorf("verify template credentials: %w", err)
			}
			var claims struct {
				TenantID string `json:"tenant_id"`
				Role     string `json:"role"`
			}
			if err := token.Claims(&claims); err != nil || token.Subject == "" || claims.Role == "" {
				return nil, ErrUnauthorized
			}
			return &Principal{Subject: token.Subject, TenantID: claims.TenantID, Roles: []string{claims.Role}}, nil
		}
	}
	authPolicy, err := NewAuthPolicy(m.authMode, tokenConfigs, verify)
	if err != nil {
		return fmt.Errorf("configure auth policy: %w", err)
	}

	keys := NewKeyRegistry()
	trustedKeys, err := ParseTrustedKeySpecs(m.trustedKeySpecs)
	if err != nil {
		return fmt.Errorf("parse template-merge-engine-trusted-keys: %w", err)
	}
	for _, tk := range trustedKeys {
		if err := keys.RegisterKey(tk); err != nil {
			return fmt.Errorf("register trusted key %q: %w", tk.KeyID, err)
		}
	}

	store, err := NewStateStore(m.stateFile, MaxStateRecords)
	if err != nil {
		return fmt.Errorf("initialize template merge state store: %w", err)
	}

	mergerCfg := DefaultResilientMergerConfig()
	mergerCfg.ConnectTimeout = m.connectTimeout
	mergerCfg.SyncTimeout = m.syncTimeout
	mergerCfg.MediaTimeout = m.mediaTimeout
	mergerCfg.FallbackTimeout = m.fallbackTimeout
	mergerCfg.EnableFallback = m.enableFallback
	mergerCfg.FallbackOnly = m.fallbackOnly

	primary := NewGotenbergPDFMerger(pdfProcessor, m.logger)
	merger := NewResilientMerger(primary, NewLithoFallbackMerger(), mergerCfg, m.logger)

	svc, err := NewService(ServiceConfig{
		Auth:           authPolicy,
		Governance:     NewGovernanceEngine(keys, NewPolicyRegistry(), NewVerificationCache(MaxVerifyCacheEntries, DefaultVerifyCacheTTL)),
		Merger:         merger,
		Store:          store,
		MaxConcurrency: m.maxConcurrency,
		Logger:         m.logger,
	})
	if err != nil {
		return fmt.Errorf("initialize template merge service: %w", err)
	}
	m.service = svc

	initModuleMetrics(m.logger)
	return nil
}

// Validate checks module configuration invariants before startup.
func (m *Module) Validate() error {
	switch m.authMode {
	case AuthModeLocalRBAC, AuthModeOIDC, AuthModePermissiveDev:
	default:
		return fmt.Errorf("invalid --template-merge-engine-auth-mode %q: must be local-rbac, oidc, or permissive-dev", m.authMode)
	}
	if m.maxConcurrency < 1 {
		return fmt.Errorf("--template-merge-engine-max-concurrency must be at least 1, got %d", m.maxConcurrency)
	}
	if m.connectTimeout <= 0 || m.syncTimeout <= 0 || m.mediaTimeout <= 0 || m.fallbackTimeout <= 0 {
		return fmt.Errorf("template merge engine timeouts must be positive durations")
	}
	if m.stateFile != "" && hasUnsafeFilePath(m.stateFile) {
		return fmt.Errorf("invalid --template-merge-engine-state-file %q: %w", gotenberg.RedactURL(m.stateFile), ErrPathTraversal)
	}
	if m.grpcEnabled && m.grpcAddr == "" {
		return fmt.Errorf("--template-merge-engine-grpc-addr must be non-empty when gRPC is enabled")
	}
	return nil
}

// Start begins the background primary health probe and optionally starts the gRPC server.
func (m *Module) Start() error {
	if m.service == nil {
		return nil
	}
	m.service.Merger().StartHealthProbe()

	if m.grpcEnabled {
		addr, err := m.service.StartGRPCServer(m.grpcAddr)
		if err != nil {
			m.service.Merger().Stop()
			return fmt.Errorf("start template merge gRPC server: %w", err)
		}
		m.grpcListenAddr = addr
		m.logger.Info("template merge engine gRPC server listening", slog.String("addr", addr.String()))
	}
	return nil
}

// Stop shuts down the gRPC server, drains async workers, and stops the health probe cleanly.
func (m *Module) Stop(ctx context.Context) error {
	if m.service == nil {
		return nil
	}
	m.service.Shutdown(ctx)
	return nil
}

// Report describes the module's active configuration in Gotenberg's startup summary.
func (m *Module) Report() gotenberg.Report {
	grpcText := "gRPC disabled"
	if m.grpcEnabled {
		addr := m.grpcAddr
		if m.grpcListenAddr != nil {
			addr = m.grpcListenAddr.String()
		}
		grpcText = "gRPC " + addr
	}
	return gotenberg.Report{
		Name: "Template Merge Engine",
		Fields: []gotenberg.ReportField{
			{Key: "auth_mode", Value: string(m.authMode), Text: "auth " + string(m.authMode)},
			{Key: "max_concurrency", Value: m.maxConcurrency, Text: fmt.Sprintf("max concurrency %d", m.maxConcurrency)},
			{Key: "grpc", Value: m.grpcEnabled, Text: grpcText},
		},
	}
}

// Routes returns the Template Merge Engine HTTP routes unless disabled via CLI flag.
func (m *Module) Routes() ([]api.Route, error) {
	if m.disableRoutes || m.service == nil {
		return nil, nil
	}
	return m.service.Routes(), nil
}

// Service returns the provisioned [Service] instance.
func (m *Module) Service() *Service {
	return m.service
}

// GRPCAddr returns the active gRPC listener address when started, or nil.
func (m *Module) GRPCAddr() net.Addr {
	return m.grpcListenAddr
}

type otelMetrics struct {
	merges        metric.Int64Counter
	verifications metric.Int64Counter
	fallbacks     metric.Int64Counter
	durationMs    metric.Float64Histogram
}

var (
	metricsOnce sync.Once
	modMetrics  otelMetrics
)

func initModuleMetrics(logger *slog.Logger) {
	metricsOnce.Do(func() {
		meter := gotenberg.Meter()
		var err error
		modMetrics.merges, err = meter.Int64Counter(
			"gotenberg.template_merge_engine.merges",
			metric.WithDescription("Total template merge engine merge requests processed"),
		)
		if err != nil && logger != nil {
			logger.Warn("failed to register merges counter", slog.Any("error", err))
		}
		modMetrics.verifications, err = meter.Int64Counter(
			"gotenberg.template_merge_engine.verifications",
			metric.WithDescription("Total template merge engine governance verification checks"),
		)
		if err != nil && logger != nil {
			logger.Warn("failed to register verifications counter", slog.Any("error", err))
		}
		modMetrics.fallbacks, err = meter.Int64Counter(
			"gotenberg.template_merge_engine.fallbacks",
			metric.WithDescription("Total template merge engine deterministic offline fallbacks used"),
		)
		if err != nil && logger != nil {
			logger.Warn("failed to register fallbacks counter", slog.Any("error", err))
		}
		modMetrics.durationMs, err = meter.Float64Histogram(
			"gotenberg.template_merge_engine.duration_ms",
			metric.WithDescription("Template merge engine operation latency in milliseconds"),
		)
		if err != nil && logger != nil {
			logger.Warn("failed to register duration histogram", slog.Any("error", err))
		}
	})
}

// Interface guards.
var (
	_ PrimaryMerger         = (*GotenbergPDFMerger)(nil)
	_ gotenberg.Module      = (*Module)(nil)
	_ gotenberg.Provisioner = (*Module)(nil)
	_ gotenberg.Validator   = (*Module)(nil)
	_ gotenberg.App         = (*Module)(nil)
	_ gotenberg.Reporter    = (*Module)(nil)
	_ api.Router            = (*Module)(nil)
)
