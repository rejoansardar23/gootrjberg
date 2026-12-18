package chromium

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/alexliesenfeld/health"
	"github.com/labstack/echo/v5"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/models"
	litho "github.com/rejoansardar23/vendor-gootenberg-litho/pkg/pdf"
	flag "github.com/spf13/pflag"
	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/gotenberg"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/modules/api"
	modchromium "github.com/rejoansardar23/gootrjberg/v9/pkg/modules/chromium"
)

const (
	// DefaultConnectTimeout is the connection and health probe timeout per SES-2.
	DefaultConnectTimeout = 1500 * time.Millisecond
	// DefaultSyncTimeout is the synchronous control-plane timeout per SES-2.
	DefaultSyncTimeout = 5000 * time.Millisecond
	// DefaultMediaPDFTimeout is the overall Chromium PDF/A-2b render timeout per SES-2.
	DefaultMediaPDFTimeout = 30000 * time.Millisecond
	// DefaultCircuitFailureThreshold is the consecutive failure threshold to open the breaker.
	DefaultCircuitFailureThreshold = 5
	// DefaultCircuitOpenWindow is the sliding failure window for opening the circuit breaker.
	DefaultCircuitOpenWindow = 30 * time.Second
	// DefaultCircuitProbeInterval is the half-open probe interval for the circuit breaker.
	DefaultCircuitProbeInterval = 15 * time.Second
	// DefaultMaxRetries is the maximum number of jittered retry attempts on transient errors.
	DefaultMaxRetries = 3

	// CircuitStateClosed indicates requests flow normally to the backend.
	CircuitStateClosed = "closed"
	// CircuitStateOpen indicates requests fail fast or fall back without calling the backend.
	CircuitStateOpen = "open"
	// CircuitStateHalfOpen indicates a single probe request is permitted to test recovery.
	CircuitStateHalfOpen = "half_open"

	// RouteBasePath is the versioned API path for R01-F01 Chromium PDF/A-2b jobs.
	RouteBasePath = "/api/v2/gootrjberg/chromium-pdf-a-2b"
)

func init() {
	gotenberg.MustRegisterModule(new(Module))
}

// CircuitBreakerSnapshot captures an immutable view of a [CircuitBreaker] state.
type CircuitBreakerSnapshot struct {
	State               string    `json:"state"`
	ConsecutiveFailures int       `json:"consecutive_failures"`
	OpenedAt            time.Time `json:"opened_at"`
	LastFailureAt       time.Time `json:"last_failure_at"`
	LastSuccessAt       time.Time `json:"last_success_at"`
}

// CircuitBreaker implements a thread-safe failure-window circuit breaker per SES-2.
// It opens after failureThreshold consecutive failures within openWindow and allows
// half-open recovery probes after probeInterval.
type CircuitBreaker struct {
	mu               sync.Mutex
	failureThreshold int
	openWindow       time.Duration
	probeInterval    time.Duration
	state            string
	failureTimes     []time.Time
	openedAt         time.Time
	lastProbeAt      time.Time
	lastFailureAt    time.Time
	lastSuccessAt    time.Time
	probeInFlight    bool
	now              func() time.Time
}

// NewCircuitBreaker constructs a [CircuitBreaker] with the given thresholds, applying
// SES-2 defaults for any non-positive values.
func NewCircuitBreaker(failureThreshold int, openWindow, probeInterval time.Duration) *CircuitBreaker {
	if failureThreshold <= 0 {
		failureThreshold = DefaultCircuitFailureThreshold
	}
	if openWindow <= 0 {
		openWindow = DefaultCircuitOpenWindow
	}
	if probeInterval <= 0 {
		probeInterval = DefaultCircuitProbeInterval
	}

	return &CircuitBreaker{
		failureThreshold: failureThreshold,
		openWindow:       openWindow,
		probeInterval:    probeInterval,
		state:            CircuitStateClosed,
		now:              time.Now,
	}
}

// Allow reports whether a request is permitted through the circuit breaker.
func (cb *CircuitBreaker) Allow() bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	now := cb.now()
	switch cb.state {
	case CircuitStateClosed:
		return true
	case CircuitStateOpen:
		if now.Sub(cb.openedAt) >= cb.probeInterval {
			cb.state = CircuitStateHalfOpen
			cb.probeInFlight = true
			cb.lastProbeAt = now
			return true
		}
		return false
	case CircuitStateHalfOpen:
		if !cb.probeInFlight && now.Sub(cb.lastProbeAt) >= cb.probeInterval {
			cb.probeInFlight = true
			cb.lastProbeAt = now
			return true
		}
		return false
	default:
		cb.state = CircuitStateClosed
		return true
	}
}

// RecordSuccess resets the circuit breaker to the closed state.
func (cb *CircuitBreaker) RecordSuccess() {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	cb.state = CircuitStateClosed
	cb.failureTimes = nil
	cb.probeInFlight = false
	cb.lastSuccessAt = cb.now()
}

// RecordFailure records a backend failure and opens the circuit when the
// consecutive failure threshold is reached within the open window.
func (cb *CircuitBreaker) RecordFailure() {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	now := cb.now()
	cb.lastFailureAt = now

	if cb.state == CircuitStateHalfOpen {
		cb.state = CircuitStateOpen
		cb.openedAt = now
		cb.probeInFlight = false
		return
	}

	cutoff := now.Add(-cb.openWindow)
	kept := cb.failureTimes[:0]
	for _, ts := range cb.failureTimes {
		if !ts.Before(cutoff) {
			kept = append(kept, ts)
		}
	}
	kept = append(kept, now)
	cb.failureTimes = kept

	if len(cb.failureTimes) >= cb.failureThreshold {
		cb.state = CircuitStateOpen
		cb.openedAt = now
		cb.probeInFlight = false
	}
}

// State returns the current circuit breaker state ("closed", "open", or "half_open").
func (cb *CircuitBreaker) State() string {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	return cb.state
}

// Snapshot returns a thread-safe snapshot of the circuit breaker metrics.
func (cb *CircuitBreaker) Snapshot() CircuitBreakerSnapshot {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	return CircuitBreakerSnapshot{
		State:               cb.state,
		ConsecutiveFailures: len(cb.failureTimes),
		OpenedAt:            cb.openedAt,
		LastFailureAt:       cb.lastFailureAt,
		LastSuccessAt:       cb.lastSuccessAt,
	}
}

// RenderBackend abstracts Chromium PDF rendering and PDF/A-2b remediation.
type RenderBackend interface {
	RenderPDFA2b(ctx context.Context, logger *slog.Logger, req *RenderRequest) ([]byte, error)
	HealthCheck(ctx context.Context) error
}

// RetryableError marks an error as eligible for jittered retry by [ResilientAdapter].
type RetryableError interface {
	error
	Retryable() bool
}

// IsTransientError reports whether err should be retried by [ResilientAdapter].
func IsTransientError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if errors.Is(err, modchromium.ErrChromiumCrashed) ||
		errors.Is(err, modchromium.ErrChromiumMemoryLimitExceeded) ||
		errors.Is(err, gotenberg.ErrMaximumQueueSizeExceeded) ||
		errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	var retryable RetryableError
	if errors.As(err, &retryable) {
		return retryable.Retryable()
	}

	return false
}

// ProviderUnavailableError wraps an SES-2 [ErrorEnvelope] when the backend is
// unavailable and deterministic fallback is disabled.
type ProviderUnavailableError struct {
	envelope ErrorEnvelope
	cause    error
}

// Error returns the human-readable error message.
func (e *ProviderUnavailableError) Error() string {
	if e.cause != nil {
		return fmt.Sprintf("%s: %s: %v", e.envelope.Code, e.envelope.Message, e.cause)
	}
	return fmt.Sprintf("%s: %s", e.envelope.Code, e.envelope.Message)
}

// Unwrap returns the underlying cause error.
func (e *ProviderUnavailableError) Unwrap() error {
	return e.cause
}

// Envelope returns the structured SES-2 [ErrorEnvelope].
func (e *ProviderUnavailableError) Envelope() ErrorEnvelope {
	return e.envelope
}

// ChromiumLithoBackend implements [RenderBackend] by rendering HTML or URL inputs
// with [modchromium.Api] and remediating the output to PDF/A-2b with vendored litho.
type ChromiumLithoBackend struct {
	api modchromium.Api
}

// NewChromiumLithoBackend constructs a [ChromiumLithoBackend] wrapping chromiumAPI.
func NewChromiumLithoBackend(chromiumAPI modchromium.Api) *ChromiumLithoBackend {
	return &ChromiumLithoBackend{api: chromiumAPI}
}

// HealthCheck verifies that the underlying Chromium API is provisioned and ctx is active.
func (b *ChromiumLithoBackend) HealthCheck(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("chromium health check canceled: %w", err)
	}
	if b == nil || b.api == nil {
		return fmt.Errorf("chromium API is not configured: %w", ErrCircuitOpen)
	}
	if h, ok := b.api.(interface{ Healthy() bool }); ok && !h.Healthy() {
		return fmt.Errorf("chromium supervisor unhealthy: %w", ErrCircuitOpen)
	}
	return nil
}

// RenderPDFA2b renders req through Chromium and remediates the resulting PDF to
// ISO 19005-2 PDF/A-2b using litho.
func (b *ChromiumLithoBackend) RenderPDFA2b(ctx context.Context, logger *slog.Logger, req *RenderRequest) ([]byte, error) {
	if b == nil || b.api == nil {
		return nil, fmt.Errorf("chromium API is not configured: %w", ErrCircuitOpen)
	}
	if req == nil {
		return nil, fmt.Errorf("render request is nil: %w", ErrInvalidSchema)
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	tmpDir, err := os.MkdirTemp("", "gootrjberg-pdfa2b-*")
	if err != nil {
		return nil, fmt.Errorf("create temp render dir: %w", err)
	}
	defer func() {
		if rmErr := os.RemoveAll(tmpDir); rmErr != nil {
			logger.WarnContext(ctx, "remove temp render dir failed", slog.String("error", rmErr.Error()))
		}
	}()

	opts, err := mapRenderOptions(req.Options)
	if err != nil {
		return nil, fmt.Errorf("map render options: %w", err)
	}

	var targetURL string
	switch req.SourceType {
	case "html":
		htmlPath := filepath.Join(tmpDir, "index.html")
		if writeErr := os.WriteFile(htmlPath, []byte(req.HTML), 0o600); writeErr != nil {
			return nil, fmt.Errorf("write index.html: %w", writeErr)
		}
		targetURL = fmt.Sprintf("file://%s", htmlPath)
		opts.AllowedFilePrefixes = []string{tmpDir}
		opts.LocalPage = targetURL
	case "url":
		targetURL = req.URL
	default:
		return nil, fmt.Errorf("unsupported source_type %q: %w", req.SourceType, ErrInvalidSchema)
	}

	rawPDFPath := filepath.Join(tmpDir, "rendered.pdf")

	chromCtx, chromSpan := gotenberg.Tracer().Start(
		ctx,
		"chromium.pdf",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			semconv.ServerAddress("chromium"),
			attribute.String("gotenberg.feature_id", FeatureID),
			attribute.String("gotenberg.source_type", req.SourceType),
		),
	)
	if pdfErr := b.api.Pdf(modchromium.WithTenantIsolation(chromCtx), logger, targetURL, rawPDFPath, opts); pdfErr != nil {
		_ = gotenberg.SetSpanStatus(chromSpan, pdfErr, "chromium_render_failed")
		chromSpan.End()
		return nil, fmt.Errorf("chromium render PDF: %w", pdfErr)
	}
	chromSpan.End()

	if before, ok := ctx.Value(remediationKey{}).(func() error); ok {
		if err := before(); err != nil {
			return nil, err
		}
	}
	lithoCtx, lithoSpan := gotenberg.Tracer().Start(
		ctx,
		"litho.remediate_pdfa2b",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			semconv.ServerAddress("litho"),
			attribute.String("gotenberg.feature_id", FeatureID),
			attribute.String("gotenberg.pdf_profile", PDFProfilePDFA2b),
		),
	)
	remediated, remErr := remediatePDFFileToPDFA2b(lithoCtx, rawPDFPath)
	if remErr != nil {
		_ = gotenberg.SetSpanStatus(lithoSpan, remErr, "litho_remediation_failed")
		lithoSpan.End()
		return nil, fmt.Errorf("litho remediate PDF/A-2b: %w", remErr)
	}
	lithoSpan.End()

	return remediated, nil
}

func mapRenderOptions(src RenderOptions) (modchromium.PdfOptions, error) {
	opts := modchromium.DefaultPdfOptions()
	opts.FailOnHttpStatusCodes = []int64{499, 599}
	if src.PaperWidth > 0 {
		opts.PaperWidth = src.PaperWidth
	}
	if src.PaperHeight > 0 {
		opts.PaperHeight = src.PaperHeight
	}
	if src.MarginTop > 0 {
		opts.MarginTop = src.MarginTop
	}
	if src.MarginBottom > 0 {
		opts.MarginBottom = src.MarginBottom
	}
	if src.MarginLeft > 0 {
		opts.MarginLeft = src.MarginLeft
	}
	if src.MarginRight > 0 {
		opts.MarginRight = src.MarginRight
	}
	opts.Landscape = src.Landscape
	opts.PrintBackground = src.PrintBackground
	opts.PreferCssPageSize = src.PreferCSSPageSize
	if src.WaitDelay != "" {
		d, err := time.ParseDuration(src.WaitDelay)
		if err != nil {
			return modchromium.PdfOptions{}, fmt.Errorf("parse wait_delay: %w", err)
		}
		opts.WaitDelay = d
	}

	return opts, nil
}

func remediatePDFFileToPDFA2b(ctx context.Context, pdfPath string) ([]byte, error) {
	r, err := litho.OpenFile(ctx, pdfPath)
	if err != nil {
		return nil, fmt.Errorf("open rendered PDF: %w", err)
	}
	defer func() {
		_ = r.Close()
	}()

	w := litho.NewWriter(r)
	defer func() {
		_ = w.Close()
	}()

	if _, err := w.RemediatePDFA(ctx, models.PDFA2b, remediationFonts); err != nil {
		return nil, fmt.Errorf("remediate PDF/A-2b: %w", err)
	}

	var out bytes.Buffer
	if err := w.WriteTo(ctx, &out); err != nil {
		return nil, fmt.Errorf("write remediated PDF/A-2b: %w", err)
	}

	return validatedPDFA2b(ctx, out.Bytes())
}

// ResilientAdapterConfig configures timeouts, retry behavior, circuit breaker
// thresholds, and deterministic fallback behavior for [ResilientAdapter].
type ResilientAdapterConfig struct {
	ConnectTimeout   time.Duration
	SyncTimeout      time.Duration
	MediaPDFTimeout  time.Duration
	MaxRetries       int
	EnableFallback   bool
	FailureThreshold int
	OpenWindow       time.Duration
	ProbeInterval    time.Duration
}

// DefaultResilientAdapterConfig returns the SES-2 default configuration.
func DefaultResilientAdapterConfig() ResilientAdapterConfig {
	return ResilientAdapterConfig{
		ConnectTimeout:   DefaultConnectTimeout,
		SyncTimeout:      DefaultSyncTimeout,
		MediaPDFTimeout:  DefaultMediaPDFTimeout,
		MaxRetries:       DefaultMaxRetries,
		EnableFallback:   true,
		FailureThreshold: DefaultCircuitFailureThreshold,
		OpenWindow:       DefaultCircuitOpenWindow,
		ProbeInterval:    DefaultCircuitProbeInterval,
	}
}

// ResilientAdapter wraps a [RenderBackend] with SES-2 timeouts, jittered retries,
// a [CircuitBreaker], background health probing, and deterministic PDF/A-2b fallback.
type ResilientAdapter struct {
	backend         RenderBackend
	logger          *slog.Logger
	breaker         *CircuitBreaker
	connectTimeout  time.Duration
	syncTimeout     time.Duration
	mediaPDFTimeout time.Duration
	maxRetries      int
	enableFallback  bool
	probeInterval   time.Duration

	mu        sync.Mutex
	started   bool
	closed    bool
	probeCtx  context.Context
	cancel    context.CancelFunc
	probeWG   sync.WaitGroup
	sleepFunc func(ctx context.Context, d time.Duration) error
}

// NewResilientAdapter constructs a [ResilientAdapter] for backend.
func NewResilientAdapter(backend RenderBackend, logger *slog.Logger, cfg ResilientAdapterConfig) *ResilientAdapter {
	defaults := DefaultResilientAdapterConfig()
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = defaults.ConnectTimeout
	}
	if cfg.SyncTimeout <= 0 {
		cfg.SyncTimeout = defaults.SyncTimeout
	}
	if cfg.MediaPDFTimeout <= 0 {
		cfg.MediaPDFTimeout = defaults.MediaPDFTimeout
	}
	if cfg.MaxRetries <= 0 {
		cfg.MaxRetries = defaults.MaxRetries
	}
	if cfg.FailureThreshold <= 0 {
		cfg.FailureThreshold = defaults.FailureThreshold
	}
	if cfg.OpenWindow <= 0 {
		cfg.OpenWindow = defaults.OpenWindow
	}
	if cfg.ProbeInterval <= 0 {
		cfg.ProbeInterval = defaults.ProbeInterval
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	if cfg.EnableFallback {
		fallbackResources()
	}

	return &ResilientAdapter{
		backend:         backend,
		logger:          logger,
		breaker:         NewCircuitBreaker(cfg.FailureThreshold, cfg.OpenWindow, cfg.ProbeInterval),
		connectTimeout:  cfg.ConnectTimeout,
		syncTimeout:     cfg.SyncTimeout,
		mediaPDFTimeout: cfg.MediaPDFTimeout,
		maxRetries:      cfg.MaxRetries,
		enableFallback:  cfg.EnableFallback,
		probeInterval:   cfg.ProbeInterval,
		sleepFunc:       sleepWithContext,
	}
}

// Start launches the background health probe loop that tests recovery every probeInterval.
func (a *ResilientAdapter) Start() {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.started || a.closed {
		return
	}
	a.started = true
	a.probeCtx, a.cancel = context.WithCancel(context.Background())

	a.probeWG.Add(1)
	go a.probeLoop()
}

// Close stops the background health probe loop and waits for it to exit.
func (a *ResilientAdapter) Close() {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	a.closed = true
	cancel := a.cancel
	a.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	a.probeWG.Wait()
}

func (a *ResilientAdapter) probeLoop() {
	defer a.probeWG.Done()

	ticker := time.NewTicker(a.probeInterval)
	defer ticker.Stop()

	for {
		select {
		case <-a.probeCtx.Done():
			return
		case <-ticker.C:
			if a.breaker.State() == CircuitStateClosed {
				continue
			}
			if !a.breaker.Allow() {
				continue
			}
			probeCtx, cancel := context.WithTimeout(a.probeCtx, a.connectTimeout)
			err := a.HealthCheck(probeCtx)
			cancel()
			if err != nil {
				a.breaker.RecordFailure()
				a.logger.WarnContext(a.probeCtx, "chromium PDF/A-2b health probe failed", slog.String("error", err.Error()))
				continue
			}
			a.breaker.RecordSuccess()
			a.logger.InfoContext(a.probeCtx, "chromium PDF/A-2b circuit breaker recovered")
		}
	}
}

// CircuitBreaker returns the adapter's underlying [CircuitBreaker].
func (a *ResilientAdapter) CircuitBreaker() *CircuitBreaker {
	return a.breaker
}

// SyncTimeout returns the synchronous control-plane timeout configured for the adapter.
func (a *ResilientAdapter) SyncTimeout() time.Duration {
	if a == nil || a.syncTimeout <= 0 {
		return DefaultSyncTimeout
	}
	return a.syncTimeout
}

// HealthCheck checks the underlying backend within the adapter's connect timeout.
func (a *ResilientAdapter) HealthCheck(ctx context.Context) error {
	if a.backend == nil {
		return fmt.Errorf("render backend is not configured: %w", ErrCircuitOpen)
	}
	checkCtx, cancel := context.WithTimeout(ctx, a.connectTimeout)
	defer cancel()

	if err := a.backend.HealthCheck(checkCtx); err != nil {
		return fmt.Errorf("backend health check: %w", err)
	}
	return nil
}

// Render executes a PDF/A-2b render with circuit breaker protection, jittered retries,
// and deterministic fallback when enabled.
func (a *ResilientAdapter) Render(ctx context.Context, req *RenderRequest, correlationID string) ([]byte, bool, error) {
	return a.RenderForJob(ctx, correlationID, req, correlationID)
}

// RenderForJob executes a PDF/A-2b render for jobID with circuit breaker protection,
// jittered retries, and deterministic fallback when enabled.
func (a *ResilientAdapter) RenderForJob(ctx context.Context, jobID string, req *RenderRequest, correlationID string) ([]byte, bool, error) {
	ctx, cancelBudget := context.WithTimeout(ctx, a.mediaPDFTimeout)
	defer cancelBudget()
	// Reserve part of the overall deadline for generating a validated summary.
	// Both contexts remain children of the caller, including on early cancellation.
	renderCtx := ctx
	if a.enableFallback {
		deadline, _ := ctx.Deadline()
		reserve := min(500*time.Millisecond, time.Until(deadline)/2)
		var cancelRender context.CancelFunc
		renderCtx, cancelRender = context.WithDeadline(ctx, deadline.Add(-reserve))
		defer cancelRender()
	}
	if !a.breaker.Allow() {
		return a.handleUnavailable(ctx, jobID, req, correlationID, "circuit breaker is open", ErrCircuitOpen)
	}

	if a.backend == nil {
		a.breaker.RecordFailure()
		return a.handleUnavailable(ctx, jobID, req, correlationID, "render backend is not configured", ErrCircuitOpen)
	}

	var lastErr error
	for attempt := 1; attempt <= a.maxRetries+1; attempt++ {
		if attempt > 1 && !a.breaker.Allow() {
			return a.handleUnavailable(ctx, jobID, req, correlationID, "circuit breaker is open", ErrCircuitOpen)
		}

		attemptCtx, cancel := context.WithCancel(renderCtx)
		pdfBytes, err := a.backend.RenderPDFA2b(attemptCtx, a.logger, req)
		cancel()

		if err == nil {
			a.breaker.RecordSuccess()
			return pdfBytes, false, nil
		}

		if errors.Is(err, context.Canceled) || errors.Is(err, gotenberg.ErrFiltered) || errors.Is(err, ErrInvalidSchema) || errors.Is(err, errJobCheckpoint) || (errors.Is(err, modchromium.ErrInvalidHttpStatusCode) && !IsTransientError(err)) {
			a.breaker.mu.Lock()
			a.breaker.probeInFlight = false
			a.breaker.mu.Unlock()
			return nil, false, fmt.Errorf("render stopped: %w", err)
		}

		lastErr = err
		a.breaker.RecordFailure()

		if !IsTransientError(err) || attempt == a.maxRetries+1 {
			break
		}

		delay := jitteredBackoff(attempt)
		a.logger.WarnContext(
			ctx,
			"transient chromium PDF/A-2b failure, retrying",
			slog.Int("attempt", attempt),
			slog.Duration("backoff", delay),
			slog.String("error", err.Error()),
		)
		if sleepErr := a.sleepFunc(renderCtx, delay); sleepErr != nil {
			if errors.Is(sleepErr, context.Canceled) {
				return nil, false, fmt.Errorf("retry backoff canceled: %w", sleepErr)
			}
			lastErr = fmt.Errorf("retry backoff canceled: %w", sleepErr)
			break
		}
	}

	return a.handleUnavailable(ctx, jobID, req, correlationID, "chromium PDF/A-2b backend unavailable", lastErr)
}

func (a *ResilientAdapter) handleUnavailable(ctx context.Context, jobID string, req *RenderRequest, correlationID, reason string, cause error) ([]byte, bool, error) {
	if a.enableFallback {
		fbCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()

		fallbackID := strings.TrimSpace(jobID)
		if fallbackID == "" {
			fallbackID = correlationID
		}
		fbBytes, fbErr := GenerateDeterministicFallbackPDFA2b(fbCtx, req, fallbackID)
		if fbErr == nil {
			a.logger.WarnContext(
				ctx,
				"serving deterministic PDF/A-2b fallback",
				slog.String("job_id", fallbackID),
				slog.String("reason", reason),
				slog.String("correlation_id", correlationID),
			)
			return fbBytes, true, nil
		}
		cause = errors.Join(cause, fmt.Errorf("deterministic fallback failed: %w", fbErr))
	}

	return nil, false, &ProviderUnavailableError{
		envelope: ErrorEnvelope{
			Code:                 ErrorCodeProviderUnavailable,
			Message:              reason,
			Retryable:            true,
			DegradedFallbackUsed: false,
			CorrelationID:        correlationID,
		},
		cause: cause,
	}
}

func jitteredBackoff(attempt int) time.Duration {
	base := time.Duration(attempt) * 10 * time.Millisecond
	jitterMax := big.NewInt(10)
	n, err := rand.Int(rand.Reader, jitterMax)
	if err != nil {
		return base
	}
	return base + time.Duration(n.Int64())*time.Millisecond
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Module registers the R01-F01 Chromium PDF/A-2b service as a Gotenberg module.
type Module struct {
	disableRoutes     bool
	stateFile         string
	authMode          string
	rbacTokensRaw     string
	enableFallback    bool
	maxConcurrentJobs int

	logger  *slog.Logger
	adapter *ResilientAdapter
	service *Service
}

// Descriptor returns the Gotenberg module descriptor for the Chromium PDF/A-2b module.
func (mod *Module) Descriptor() gotenberg.ModuleDescriptor {
	return gotenberg.ModuleDescriptor{
		ID: "chromium_pdf_a_2b",
		FlagSet: func() *flag.FlagSet {
			fs := flag.NewFlagSet("chromium_pdf_a_2b", flag.ExitOnError)
			fs.Bool("chromium-pdf-a-2b-disable-routes", false, "Disable the R01-F01 Chromium PDF/A-2b API routes")
			fs.String("chromium-pdf-a-2b-state-file", "", "Optional durable JSON file path for gootrjberg_core_f01_state_f01 state persistence")
			fs.String("chromium-pdf-a-2b-auth-mode", "local-rbac", "Authentication mode for R01-F01 routes: local-rbac, oidc, or permissive-dev")
			fs.String("chromium-pdf-a-2b-rbac-tokens", "", "Optional comma-separated token:tenant_id:role entries for standalone local RBAC")
			fs.Lookup("chromium-pdf-a-2b-rbac-tokens").Annotations = map[string][]string{"sensitive": {"true"}}
			fs.Bool("chromium-pdf-a-2b-enable-fallback", true, "Enable deterministic PDF/A-2b fallback when Chromium is unavailable")
			fs.Int("chromium-pdf-a-2b-max-concurrent-jobs", 4, "Maximum number of concurrent R01-F01 PDF/A-2b render jobs")
			return fs
		}(),
		New: func() gotenberg.Module { return new(Module) },
	}
}

// Provision initializes the module configuration, backend adapter, state store, and service.
func (mod *Module) Provision(ctx *gotenberg.Context) error {
	flags := ctx.ParsedFlags()
	mod.disableRoutes = flags.MustBool("chromium-pdf-a-2b-disable-routes")
	if flags.Lookup("chromium-disable-routes") != nil && flags.MustBool("chromium-disable-routes") {
		mod.disableRoutes = true
	}
	mod.stateFile = flags.MustString("chromium-pdf-a-2b-state-file")
	mod.authMode = strings.ToLower(strings.TrimSpace(flags.MustString("chromium-pdf-a-2b-auth-mode")))
	mod.rbacTokensRaw = flags.MustString("chromium-pdf-a-2b-rbac-tokens")
	mod.enableFallback = flags.MustBool("chromium-pdf-a-2b-enable-fallback")
	mod.maxConcurrentJobs = flags.MustInt("chromium-pdf-a-2b-max-concurrent-jobs")

	mod.logger = gotenberg.Logger(mod)

	tokens, err := ParseRBACTokens(mod.rbacTokensRaw)
	if err != nil {
		return fmt.Errorf("parse --chromium-pdf-a-2b-rbac-tokens: %w", err)
	}

	if len(tokens) > 0 && mod.authMode != AuthModeLocalRBAC {
		return errors.New("--chromium-pdf-a-2b-rbac-tokens requires --chromium-pdf-a-2b-auth-mode=local-rbac")
	}
	if mod.authMode == AuthModeOIDC && (flags.Lookup("api-enable-oidc-auth") == nil || !flags.MustBool("api-enable-oidc-auth")) && !mod.disableRoutes {
		return errors.New("--chromium-pdf-a-2b-auth-mode=oidc requires --api-enable-oidc-auth")
	}
	var chromiumAPI modchromium.Api
	providerMod, err := ctx.Module(new(modchromium.Provider))
	if err != nil {
		return fmt.Errorf("resolve chromium provider: %w", err)
	}
	provider, ok := providerMod.(modchromium.Provider)
	if !ok {
		return errors.New("invalid chromium provider")
	}
	chromiumAPI, err = provider.Chromium()
	if err != nil {
		return fmt.Errorf("get chromium API from provider: %w", err)
	}

	backend := NewChromiumLithoBackend(chromiumAPI)
	cfg := DefaultResilientAdapterConfig()
	cfg.EnableFallback = mod.enableFallback
	mod.adapter = NewResilientAdapter(backend, mod.logger, cfg)

	store, err := NewStateStore(mod.stateFile)
	if err != nil {
		return fmt.Errorf("initialize state store: %w", err)
	}

	broker := NewEventBroker()
	authPolicy := NewAuthPolicy(mod.authMode, tokens)

	mod.service = NewService(mod.adapter, store, broker, authPolicy, mod.logger, mod.maxConcurrentJobs)
	return nil
}

// Validate checks the provisioned module configuration.
func (mod *Module) Validate() error {
	var err error

	switch mod.authMode {
	case AuthModeLocalRBAC, AuthModeOIDC, AuthModePermissiveDev:
	default:
		err = errors.Join(err, fmt.Errorf("invalid --chromium-pdf-a-2b-auth-mode %q: must be local-rbac, oidc, or permissive-dev", mod.authMode))
	}

	if mod.maxConcurrentJobs <= 0 {
		err = errors.Join(err, fmt.Errorf("--chromium-pdf-a-2b-max-concurrent-jobs must be positive, got %d", mod.maxConcurrentJobs))
	}

	if _, parseErr := ParseRBACTokens(mod.rbacTokensRaw); parseErr != nil {
		err = errors.Join(err, fmt.Errorf("invalid --chromium-pdf-a-2b-rbac-tokens: %w", parseErr))
	}

	return err
}

// Start starts the background health probe loop for the resilient adapter.
func (mod *Module) Start() error {
	if mod.adapter != nil {
		mod.adapter.Start()
	}
	return nil
}

// Stop stops the background probe loop and drains in-flight asynchronous jobs.
func (mod *Module) Stop(ctx context.Context) error {
	if mod.service != nil {
		if err := mod.service.Shutdown(ctx); err != nil {
			if mod.adapter != nil {
				mod.adapter.Close()
			}
			return fmt.Errorf("drain chromium PDF/A-2b service: %w", err)
		}
	}
	if mod.adapter != nil {
		mod.adapter.Close()
	}
	return nil
}

// Report returns the startup summary fields for the Chromium PDF/A-2b module.
func (mod *Module) Report() gotenberg.Report {
	fields := []gotenberg.ReportField{
		{Key: "auth_mode", Value: mod.authMode},
		{Key: "fallback_enabled", Value: mod.enableFallback},
		{Key: "max_concurrent_jobs", Value: mod.maxConcurrentJobs},
	}
	if mod.stateFile != "" {
		fields = append(fields, gotenberg.ReportField{Key: "state_file", Value: mod.stateFile})
	}
	return gotenberg.Report{
		Name:   "Chromium PDF/A-2b",
		Fields: fields,
	}
}

// HandleUnauthorized formats a rejection from the shared authentication middleware.
func (mod *Module) HandleUnauthorized(c *echo.Context) error {
	return writeAuthError(c, correlationIDFromContext(c), ErrUnauthorized)
}

// Routes registers the R01-F01 JSON and SSE API endpoints on the Gotenberg HTTP server.
func (mod *Module) Routes() ([]api.Route, error) {
	if mod.disableRoutes || mod.service == nil {
		return nil, nil
	}

	return []api.Route{
		{
			Method:      http.MethodPost,
			Path:        RouteBasePath,
			IsMultipart: false,
			Handler:     mod.service.HandleCreate,
		},
		{
			Method:      http.MethodGet,
			Path:        RouteBasePath + "/:id",
			IsMultipart: false,
			Handler:     mod.service.HandleGet,
		},
		{
			Method:      http.MethodGet,
			Path:        RouteBasePath + "/:id/events",
			IsMultipart: false,
			Handler:     mod.service.HandleEvents,
		},
		{
			Method:      http.MethodGet,
			Path:        RouteBasePath + "/:id/artifact",
			IsMultipart: false,
			Handler:     mod.service.HandleArtifact,
		},
	}, nil
}

// Checks returns the health checks exposed on /health and /healthz.
func (mod *Module) Checks() ([]health.CheckerOption, error) {
	return []health.CheckerOption{
		health.WithCheck(health.Check{
			Name: "chromium_pdf_a_2b",
			Check: func(ctx context.Context) error {
				if mod.adapter == nil {
					return errors.New("chromium PDF/A-2b adapter not provisioned")
				}
				if mod.adapter.CircuitBreaker().State() == CircuitStateOpen && !mod.enableFallback {
					return ErrCircuitOpen
				}
				return nil
			},
		}),
	}, nil
}

// Ready reports module readiness immediately once provisioned.
func (mod *Module) Ready(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("chromium PDF/A-2b readiness canceled: %w", err)
	}
	return nil
}

// AsyncCount returns the number of currently active asynchronous render jobs.
func (mod *Module) AsyncCount() int64 {
	if mod.service == nil {
		return 0
	}
	return mod.service.AsyncCount()
}

// Interface guards.
var (
	_ gotenberg.Module        = (*Module)(nil)
	_ gotenberg.Provisioner   = (*Module)(nil)
	_ gotenberg.Validator     = (*Module)(nil)
	_ gotenberg.App           = (*Module)(nil)
	_ gotenberg.Reporter      = (*Module)(nil)
	_ api.Router              = (*Module)(nil)
	_ api.HealthChecker       = (*Module)(nil)
	_ api.AsynchronousCounter = (*Module)(nil)
)
