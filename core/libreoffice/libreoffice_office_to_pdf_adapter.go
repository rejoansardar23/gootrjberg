package libreoffice

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alexliesenfeld/health"
	litho "github.com/rejoansardar23/vendor-gootenberg-litho/pkg/pdf"
	flag "github.com/spf13/pflag"
	"go.opentelemetry.io/otel/attribute"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/gotenberg"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/modules/api"
	libreofficeapi "github.com/rejoansardar23/gootrjberg/v9/pkg/modules/libreoffice/api"
)

// CircuitState represents the state of a [CircuitBreaker].
type CircuitState string

// CircuitSnapshot captures a point-in-time view of a [CircuitBreaker].
type CircuitSnapshot struct {
	State               CircuitState  `json:"state"`
	ConsecutiveFailures int           `json:"consecutive_failures"`
	LastFailure         time.Time     `json:"last_failure"`
	OpenedAt            time.Time     `json:"opened_at"`
	FailureThreshold    int           `json:"failure_threshold"`
	FailureWindow       time.Duration `json:"failure_window"`
	ProbeInterval       time.Duration `json:"probe_interval"`
}

// CircuitBreaker protects downstream LibreOffice conversions from cascading
// failures by tripping open after consecutive failures within a sliding window.
type CircuitBreaker struct {
	mu                  sync.Mutex
	state               CircuitState
	failureThreshold    int
	failureWindow       time.Duration
	probeInterval       time.Duration
	consecutiveFailures int
	windowStart         time.Time
	lastFailure         time.Time
	openedAt            time.Time
	halfOpenInFlight    bool
	now                 func() time.Time
}

// ProviderUnavailableError indicates that the LibreOffice conversion backend
// is unavailable after retries or while the circuit breaker is open.
type ProviderUnavailableError struct {
	Code      string
	Message   string
	Retryable bool
	Cause     error
}

// RetryableError wraps a transient backend error that should be retried.
type RetryableError struct {
	Err error
}

// ConversionBackend defines the underlying Office-to-PDF conversion engine.
type ConversionBackend interface {
	ConvertToPDF(ctx context.Context, logger *slog.Logger, req *ConvertRequest) ([]byte, error)
	HealthCheck(ctx context.Context) error
}

// LibreOfficeConverterBackend adapts [libreofficeapi.Converter] to
// [ConversionBackend].
type LibreOfficeConverterBackend struct {
	converter libreofficeapi.Converter
	healthFn  func(context.Context) error
}

// AdapterConfig holds resilience and timeout parameters for [ResilientAdapter].
type AdapterConfig struct {
	ConnectTimeout   time.Duration
	SyncTimeout      time.Duration
	MediaPDFTimeout  time.Duration
	MaxRetries       int
	EnableFallback   bool
	ProbeInterval    time.Duration
	FailureThreshold int
	FailureWindow    time.Duration
}

// AdapterResult holds the output of a [ResilientAdapter.Convert] call.
type AdapterResult struct {
	PDFBytes         []byte
	DegradedFallback bool
	Attempts         int
	Duration         time.Duration
}

// ResilientAdapter wraps a [ConversionBackend] with circuit breaking, jittered
// retries, bounded timeouts, background health probing, and deterministic
// fallback PDF generation.
type ResilientAdapter struct {
	backend         ConversionBackend
	breaker         *CircuitBreaker
	logger          *slog.Logger
	connectTimeout  time.Duration
	syncTimeout     time.Duration
	mediaPDFTimeout time.Duration
	maxRetries      int
	enableFallback  bool
	probeInterval   time.Duration
	probeMu         sync.Mutex
	probeStarted    bool
	probeCancel     context.CancelFunc
	probeWG         sync.WaitGroup
	closed          atomic.Bool
	healthy         atomic.Bool
}

// Module registers the LibreOffice Office-to-PDF v2 service, HTTP routes,
// health checks, and optional gRPC bidirectional streaming server with
// Gotenberg.
type Module struct {
	disableRoutes     bool
	stateFile         string
	authMode          string
	rbacTokens        string
	enableFallback    bool
	maxConcurrentJobs int
	maxQueueDepth     int
	grpcAddr          string

	logger     *slog.Logger
	converter  libreofficeapi.Converter
	adapter    *ResilientAdapter
	service    *Service
	grpcServer *grpc.Server
	grpcLn     net.Listener
	grpcDone   chan struct{}
}

// Circuit breaker states and resilience timeout defaults.
const (
	// CircuitClosed allows conversion requests through normally.
	CircuitClosed CircuitState = "closed"
	// CircuitOpen rejects conversion requests until the probe interval elapses.
	CircuitOpen CircuitState = "open"
	// CircuitHalfOpen admits a single probe request to test backend recovery.
	CircuitHalfOpen CircuitState = "half_open"

	// DefaultConnectTimeout bounds backend health probe and connection checks.
	DefaultConnectTimeout = 1500 * time.Millisecond
	// DefaultSyncTimeout bounds synchronous control-plane operations.
	DefaultSyncTimeout = 5000 * time.Millisecond
	// DefaultMediaPDFTimeout bounds Office-to-PDF rendering attempts.
	DefaultMediaPDFTimeout = 30000 * time.Millisecond
	// DefaultFallbackTimeout bounds deterministic fallback PDF generation.
	DefaultFallbackTimeout = 500 * time.Millisecond
	// DefaultMaxRetries is the number of jittered retries on transient errors.
	DefaultMaxRetries = 3
	// DefaultCircuitFailureThreshold is consecutive failures required to open.
	DefaultCircuitFailureThreshold = 5
	// DefaultCircuitFailureWindow is the rolling window for failure counting.
	DefaultCircuitFailureWindow = 30 * time.Second
	// DefaultCircuitProbeInterval is the wait duration before half-open probes.
	DefaultCircuitProbeInterval = 15 * time.Second
	// DefaultRetryBaseDelay is the base delay before jittered retry backoff.
	DefaultRetryBaseDelay = 40 * time.Millisecond
	// DefaultRetryMaxDelay caps per-attempt retry backoff so fallback completes rapidly.
	DefaultRetryMaxDelay = 120 * time.Millisecond
)

// Interface guards for [Module] and [LibreOfficeConverterBackend].
var (
	_ gotenberg.Module        = (*Module)(nil)
	_ gotenberg.Provisioner   = (*Module)(nil)
	_ gotenberg.Validator     = (*Module)(nil)
	_ gotenberg.App           = (*Module)(nil)
	_ gotenberg.Reporter      = (*Module)(nil)
	_ api.Router              = (*Module)(nil)
	_ api.HealthChecker       = (*Module)(nil)
	_ api.AsynchronousCounter = (*Module)(nil)
	_ ConversionBackend       = (*LibreOfficeConverterBackend)(nil)
)

func init() {
	gotenberg.MustRegisterModule(new(Module))
}

// NewCircuitBreaker constructs a [CircuitBreaker] with the given failure
// threshold, failure window, and half-open probe interval.
func NewCircuitBreaker(failureThreshold int, failureWindow, probeInterval time.Duration) *CircuitBreaker {
	if failureThreshold <= 0 {
		failureThreshold = DefaultCircuitFailureThreshold
	}
	if failureWindow <= 0 {
		failureWindow = DefaultCircuitFailureWindow
	}
	if probeInterval <= 0 {
		probeInterval = DefaultCircuitProbeInterval
	}

	return &CircuitBreaker{
		state:            CircuitClosed,
		failureThreshold: failureThreshold,
		failureWindow:    failureWindow,
		probeInterval:    probeInterval,
		now:              time.Now,
	}
}

// Allow reports whether a request is permitted to call the backend.
func (cb *CircuitBreaker) Allow() bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	switch cb.state {
	case CircuitClosed:
		return true
	case CircuitOpen:
		if cb.now().Sub(cb.openedAt) >= cb.probeInterval {
			cb.state = CircuitHalfOpen
			cb.halfOpenInFlight = true
			return true
		}
		return false
	case CircuitHalfOpen:
		if !cb.halfOpenInFlight {
			cb.halfOpenInFlight = true
			return true
		}
		return false
	default:
		return false
	}
}

// RecordSuccess resets the breaker to [CircuitClosed].
func (cb *CircuitBreaker) RecordSuccess() {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	cb.state = CircuitClosed
	cb.consecutiveFailures = 0
	cb.windowStart = time.Time{}
	cb.openedAt = time.Time{}
	cb.halfOpenInFlight = false
}

// RecordFailure records a transient backend failure and opens the circuit when
// the failure threshold is reached within the configured window.
func (cb *CircuitBreaker) RecordFailure() {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	now := cb.now()
	cb.lastFailure = now

	if cb.state == CircuitHalfOpen {
		cb.state = CircuitOpen
		cb.openedAt = now
		cb.halfOpenInFlight = false
		cb.consecutiveFailures++
		return
	}

	if cb.windowStart.IsZero() || now.Sub(cb.windowStart) > cb.failureWindow {
		cb.windowStart = now
		cb.consecutiveFailures = 1
	} else {
		cb.consecutiveFailures++
	}

	if cb.consecutiveFailures >= cb.failureThreshold {
		cb.state = CircuitOpen
		cb.openedAt = now
		cb.halfOpenInFlight = false
	}
}

// ReleaseHalfOpen clears the in-flight probe guard when a half-open probe exits
// due to cancellation or a non-transient error.
func (cb *CircuitBreaker) ReleaseHalfOpen() {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	if cb.state == CircuitHalfOpen {
		cb.halfOpenInFlight = false
	}
}

// State returns the current [CircuitState].
func (cb *CircuitBreaker) State() CircuitState {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	if cb.state == CircuitOpen && cb.now().Sub(cb.openedAt) >= cb.probeInterval {
		return CircuitHalfOpen
	}

	return cb.state
}

// Snapshot returns a point-in-time [CircuitSnapshot].
func (cb *CircuitBreaker) Snapshot() CircuitSnapshot {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	state := cb.state
	if state == CircuitOpen && cb.now().Sub(cb.openedAt) >= cb.probeInterval {
		state = CircuitHalfOpen
	}

	return CircuitSnapshot{
		State:               state,
		ConsecutiveFailures: cb.consecutiveFailures,
		LastFailure:         cb.lastFailure,
		OpenedAt:            cb.openedAt,
		FailureThreshold:    cb.failureThreshold,
		FailureWindow:       cb.failureWindow,
		ProbeInterval:       cb.probeInterval,
	}
}

// Error implements the error interface.
func (e *ProviderUnavailableError) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.Cause)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// Unwrap returns the underlying cause error.
func (e *ProviderUnavailableError) Unwrap() error {
	return e.Cause
}

// Error implements the error interface.
func (e *RetryableError) Error() string {
	if e.Err == nil {
		return "retryable backend error"
	}
	return e.Err.Error()
}

// Unwrap returns the underlying error.
func (e *RetryableError) Unwrap() error {
	return e.Err
}

// NewLibreOfficeConverterBackend constructs a [LibreOfficeConverterBackend]
// wrapping converter.
func NewLibreOfficeConverterBackend(converter libreofficeapi.Converter) *LibreOfficeConverterBackend {
	return &LibreOfficeConverterBackend{
		converter: converter,
	}
}

// ConvertToPDF decodes input documents, extracts safe ZIP archives, converts
// each Office document via LibreOffice, and merges multiple PDFs
// deterministically when requested or when multiple inputs are produced.
func (b *LibreOfficeConverterBackend) ConvertToPDF(ctx context.Context, logger *slog.Logger, req *ConvertRequest) ([]byte, error) {
	if b.converter == nil {
		return nil, &RetryableError{Err: errors.New("LibreOffice converter is not initialized")}
	}
	if req == nil || len(req.Documents) == 0 {
		return nil, fmt.Errorf("convert request has no documents: %w", ErrInvalidSchema)
	}
	if logger == nil {
		logger = slog.Default()
	}

	ctx, span := gotenberg.Tracer().Start(ctx, "libreoffice_office_to_pdf.convert",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(
			semconv.ServerAddress("libreoffice"),
			attribute.Int("gotenberg.libreoffice_office_to_pdf.documents", len(req.Documents)),
			attribute.Bool("gotenberg.libreoffice_office_to_pdf.merge", req.Merge),
		),
	)
	defer span.End()

	tmpDir, err := os.MkdirTemp("", "gootrjberg-f02-*")
	if err != nil {
		return nil, gotenberg.SetSpanStatus(span, fmt.Errorf("create temp conversion directory: %w", err), gotenberg.ErrorTypeOther)
	}
	defer func() {
		_ = os.RemoveAll(tmpDir)
	}()

	opts := mapConvertOptions(req.Options)
	inputPaths := make([]string, 0, len(req.Documents))

	for idx, doc := range req.Documents {
		cleanName, sanitizeErr := SanitizeFilename(doc.Filename)
		if sanitizeErr != nil {
			return nil, gotenberg.SetSpanStatus(span, fmt.Errorf("sanitize filename %q: %w", doc.Filename, sanitizeErr), gotenberg.ErrorTypeInvalidInput)
		}

		srcDir := filepath.Join(tmpDir, fmt.Sprintf("in-%03d", idx))
		if mkErr := os.MkdirAll(srcDir, 0o700); mkErr != nil {
			return nil, gotenberg.SetSpanStatus(span, fmt.Errorf("create input subdir: %w", mkErr), gotenberg.ErrorTypeOther)
		}

		dstPath := filepath.Join(srcDir, cleanName)
		reader := strings.NewReader(strings.TrimSpace(doc.ContentBase64))
		if _, _, decErr := StreamDecodeBase64ToFile(reader, dstPath, MaxDocumentBytes); decErr != nil {
			return nil, gotenberg.SetSpanStatus(span, fmt.Errorf("decode document %q: %w", cleanName, decErr), gotenberg.ErrorTypeInvalidInput)
		}

		if strings.EqualFold(filepath.Ext(cleanName), ".zip") {
			extractDir := filepath.Join(srcDir, "extracted")
			extracted, archErr := ExtractSafeArchive(dstPath, extractDir, MaxArchiveEntries, MaxArchiveRatio, req.Options.AllowMacros)
			if archErr != nil {
				return nil, gotenberg.SetSpanStatus(span, fmt.Errorf("extract archive %q: %w", cleanName, archErr), gotenberg.ErrorTypeInvalidInput)
			}
			sort.Strings(extracted)
			inputPaths = append(inputPaths, extracted...)
			continue
		}

		inputPaths = append(inputPaths, dstPath)
	}

	if len(inputPaths) == 0 {
		return nil, gotenberg.SetSpanStatus(span, fmt.Errorf("no convertible documents found: %w", ErrInvalidSchema), gotenberg.ErrorTypeInvalidInput)
	}

	pdfPaths := make([]string, 0, len(inputPaths))
	for idx, inPath := range inputPaths {
		outPath := filepath.Join(tmpDir, fmt.Sprintf("out-%03d.pdf", idx))
		if convErr := b.converter.Pdf(ctx, logger, inPath, outPath, opts); convErr != nil {
			wrapped := classifyLibreOfficeConversionError(filepath.Base(inPath), convErr)
			return nil, gotenberg.SetSpanStatus(span, wrapped, gotenberg.ClassifyError(convErr))
		}
		pdfPaths = append(pdfPaths, outPath)
	}

	if len(pdfPaths) == 1 {
		data, readErr := os.ReadFile(filepath.Clean(pdfPaths[0])) //nolint:gosec
		if readErr != nil {
			return nil, gotenberg.SetSpanStatus(span, fmt.Errorf("read converted PDF: %w", readErr), gotenberg.ErrorTypeOther)
		}
		return data, nil
	}

	merged, mergeErr := mergePDFPathsDeterministically(ctx, pdfPaths)
	if mergeErr != nil {
		return nil, gotenberg.SetSpanStatus(span, fmt.Errorf("merge converted PDFs: %w", mergeErr), gotenberg.ErrorTypeOther)
	}

	return merged, nil
}

// HealthCheck verifies that the underlying LibreOffice converter is available.
func (b *LibreOfficeConverterBackend) HealthCheck(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("health check context: %w", err)
	}
	if b.healthFn != nil {
		return b.healthFn(ctx)
	}
	if b.converter == nil {
		return errors.New("LibreOffice converter is nil")
	}
	if len(b.converter.Extensions()) == 0 {
		return errors.New("LibreOffice converter reports zero supported extensions")
	}
	return nil
}

// NewResilientAdapter creates a [ResilientAdapter] with default resilience
// settings applied for any zero-valued fields in cfg.
func NewResilientAdapter(backend ConversionBackend, logger *slog.Logger, cfg AdapterConfig) *ResilientAdapter {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = DefaultConnectTimeout
	}
	if cfg.SyncTimeout <= 0 {
		cfg.SyncTimeout = DefaultSyncTimeout
	}
	if cfg.MediaPDFTimeout <= 0 {
		cfg.MediaPDFTimeout = DefaultMediaPDFTimeout
	}
	if cfg.MaxRetries <= 0 {
		cfg.MaxRetries = DefaultMaxRetries
	}
	if cfg.ProbeInterval <= 0 {
		cfg.ProbeInterval = DefaultCircuitProbeInterval
	}
	if cfg.FailureThreshold <= 0 {
		cfg.FailureThreshold = DefaultCircuitFailureThreshold
	}
	if cfg.FailureWindow <= 0 {
		cfg.FailureWindow = DefaultCircuitFailureWindow
	}

	if cfg.EnableFallback {
		fallbackResources()
	}
	adapter := &ResilientAdapter{
		backend:         backend,
		breaker:         NewCircuitBreaker(cfg.FailureThreshold, cfg.FailureWindow, cfg.ProbeInterval),
		logger:          logger,
		connectTimeout:  cfg.ConnectTimeout,
		syncTimeout:     cfg.SyncTimeout,
		mediaPDFTimeout: cfg.MediaPDFTimeout,
		maxRetries:      cfg.MaxRetries,
		enableFallback:  cfg.EnableFallback,
		probeInterval:   cfg.ProbeInterval,
	}
	adapter.healthy.Store(backend != nil)

	return adapter
}

// SyncTimeout returns the configured synchronous control-plane timeout.
func (a *ResilientAdapter) SyncTimeout() time.Duration {
	return a.syncTimeout
}

// ConnectTimeout returns the configured connect and health probe timeout.
func (a *ResilientAdapter) ConnectTimeout() time.Duration {
	return a.connectTimeout
}

// MediaPDFTimeout returns the configured Office-to-PDF conversion timeout.
func (a *ResilientAdapter) MediaPDFTimeout() time.Duration {
	return a.mediaPDFTimeout
}

// Breaker returns the adapter's [CircuitBreaker].
func (a *ResilientAdapter) Breaker() *CircuitBreaker {
	return a.breaker
}

// Healthy reports whether the latest backend health check succeeded.
func (a *ResilientAdapter) Healthy() bool {
	return a.healthy.Load()
}

// StartProbeLoop starts the background health probe loop at the configured
// probe interval until [ResilientAdapter.Close] or parent context cancellation.
// Calling StartProbeLoop more than once is a no-op.
func (a *ResilientAdapter) StartProbeLoop(parentCtx context.Context) {
	a.probeMu.Lock()
	if a.closed.Load() || a.probeStarted {
		a.probeMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(parentCtx)
	a.probeCancel = cancel
	a.probeStarted = true
	a.probeWG.Add(1)
	a.probeMu.Unlock()

	go func() {
		defer a.probeWG.Done()
		ticker := time.NewTicker(a.probeInterval)
		defer ticker.Stop()

		a.runHealthProbe(ctx)

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				a.runHealthProbe(ctx)
			}
		}
	}()
}

// Close stops the background health probe loop and waits for it to exit.
func (a *ResilientAdapter) Close() {
	if !a.closed.CompareAndSwap(false, true) {
		return
	}

	a.probeMu.Lock()
	cancel := a.probeCancel
	a.probeMu.Unlock()

	if cancel != nil {
		cancel()
	}
	a.probeWG.Wait()
}

// Convert executes a conversion request through the circuit breaker and
// jittered retry loop, falling back to deterministic PDF generation when
// enabled and the backend is unavailable.
func (a *ResilientAdapter) Convert(ctx context.Context, req *ConvertRequest, jobID string) (*AdapterResult, error) {
	start := time.Now()
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("conversion context canceled before start: %w", err)
	}

	if a.backend == nil {
		return a.handleUnavailable(ctx, req, jobID, 0, start, errors.New("conversion backend is nil"))
	}

	if !a.breaker.Allow() {
		a.logger.WarnContext(ctx, "LibreOffice circuit breaker is open", slog.String("job_id", jobID))
		return a.handleUnavailable(ctx, req, jobID, 0, start, ErrCircuitOpen)
	}

	// Backoff and conversion share the caller's deadline. Reserve time for
	// a validated summary without detaching from cancellation.
	convertCtx := ctx
	if deadline, ok := ctx.Deadline(); ok && a.enableFallback {
		reserve := min(DefaultFallbackTimeout, time.Until(deadline)/2)
		var cancel context.CancelFunc
		convertCtx, cancel = context.WithDeadline(ctx, deadline.Add(-reserve))
		defer cancel()
	}
	var lastErr error
	attempts := 0

	for attempt := 0; attempt <= a.maxRetries; attempt++ {
		if attempt > 0 {
			if err := sleepWithJitter(convertCtx, attempt); err != nil {
				a.breaker.ReleaseHalfOpen()
				if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
					return a.handleUnavailable(ctx, req, jobID, attempts, start, lastErr)
				}
				return nil, fmt.Errorf("retry backoff canceled: %w", err)
			}
			if !a.breaker.Allow() {
				a.logger.WarnContext(ctx, "LibreOffice circuit breaker opened during retries", slog.String("job_id", jobID))
				return a.handleUnavailable(ctx, req, jobID, attempts, start, ErrCircuitOpen)
			}
		}

		attempts++
		attemptCtx, cancel := context.WithTimeout(convertCtx, a.mediaPDFTimeout)
		pdfBytes, err := a.backend.ConvertToPDF(attemptCtx, a.logger, req)
		if err == nil {
			err = attemptCtx.Err()
		}
		cancel()

		if err == nil {
			a.breaker.RecordSuccess()
			a.healthy.Store(true)
			return &AdapterResult{
				PDFBytes:         pdfBytes,
				DegradedFallback: false,
				Attempts:         attempts,
				Duration:         time.Since(start),
			}, nil
		}

		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			a.breaker.ReleaseHalfOpen()
			return nil, fmt.Errorf("conversion canceled: %w", context.Canceled)
		}

		if isImmediateUnavailableError(err) {
			a.breaker.RecordFailure()
			a.healthy.Store(false)
			a.logger.WarnContext(ctx, "LibreOffice binary unavailable; short-circuiting retries",
				slog.String("job_id", jobID),
				slog.Int("attempt", attempts),
				slog.Any("error", err),
			)
			return a.handleUnavailable(ctx, req, jobID, attempts, start, err)
		}

		if !isTransientConversionError(err) {
			a.breaker.ReleaseHalfOpen()
			return nil, err
		}

		lastErr = err
		a.breaker.RecordFailure()
		a.logger.WarnContext(ctx, "transient LibreOffice conversion failure",
			slog.String("job_id", jobID),
			slog.Int("attempt", attempts),
			slog.Any("error", err),
		)

		if !a.Healthy() || convertCtx.Err() != nil {
			return a.handleUnavailable(ctx, req, jobID, attempts, start, lastErr)
		}
	}

	return a.handleUnavailable(ctx, req, jobID, attempts, start, lastErr)
}

// Descriptor returns the Gotenberg module descriptor for [Module].
func (mod *Module) Descriptor() gotenberg.ModuleDescriptor {
	return gotenberg.ModuleDescriptor{
		ID: "libreoffice_office_to_pdf",
		FlagSet: func() *flag.FlagSet {
			fs := flag.NewFlagSet("libreoffice_office_to_pdf", flag.ExitOnError)
			fs.Bool("libreoffice-office-to-pdf-disable-routes", false, "Disable the LibreOffice Office-to-PDF v2 routes")
			fs.String("libreoffice-office-to-pdf-state-file", "", "Optional path to persist LibreOffice Office-to-PDF v2 job state")
			fs.String("libreoffice-office-to-pdf-auth-mode", string(AuthModeLocalRBAC), "Authentication mode for v2 routes: local-rbac, oidc, or permissive-dev")
			fs.String("libreoffice-office-to-pdf-rbac-tokens", "", "Comma-separated token:tenant_id:role entries for v2 RBAC authentication")
			fs.Lookup("libreoffice-office-to-pdf-rbac-tokens").Annotations = map[string][]string{"sensitive": {"true"}}
			fs.Bool("libreoffice-office-to-pdf-enable-fallback", true, "Generate deterministic fallback PDFs when LibreOffice is unavailable")
			fs.Int("libreoffice-office-to-pdf-max-concurrent-jobs", 16, "Maximum concurrent Office-to-PDF conversion jobs")
			fs.Int("libreoffice-office-to-pdf-max-queue-depth", 64, "Maximum queued Office-to-PDF conversion jobs before rejecting with 429")
			fs.String("libreoffice-office-to-pdf-grpc-addr", "", "Optional gRPC listen address for bidirectional streaming conversions (for example :9092)")
			return fs
		}(),
		New: func() gotenberg.Module { return new(Module) },
	}
}

// Provision initializes [Module] dependencies from flags and the Gotenberg
// module context.
func (mod *Module) Provision(ctx *gotenberg.Context) error {
	flags := ctx.ParsedFlags()
	mod.disableRoutes = flags.MustBool("libreoffice-office-to-pdf-disable-routes") || (flags.Lookup("libreoffice-disable-routes") != nil && flags.MustBool("libreoffice-disable-routes"))
	mod.stateFile = flags.MustString("libreoffice-office-to-pdf-state-file")
	mod.authMode = flags.MustString("libreoffice-office-to-pdf-auth-mode")
	mod.rbacTokens = flags.MustString("libreoffice-office-to-pdf-rbac-tokens")
	mod.enableFallback = flags.MustBool("libreoffice-office-to-pdf-enable-fallback")
	mod.maxConcurrentJobs = flags.MustInt("libreoffice-office-to-pdf-max-concurrent-jobs")
	mod.maxQueueDepth = flags.MustInt("libreoffice-office-to-pdf-max-queue-depth")
	mod.grpcAddr = flags.MustString("libreoffice-office-to-pdf-grpc-addr")

	mod.logger = gotenberg.Logger(mod)

	provider, err := ctx.Module(new(libreofficeapi.Provider))
	if err != nil {
		return fmt.Errorf("get LibreOffice converter provider: %w", err)
	}

	converter, err := provider.(libreofficeapi.Provider).LibreOffice()
	if err != nil {
		return fmt.Errorf("get LibreOffice converter: %w", err)
	}
	mod.converter = converter

	authPolicy, err := NewAuthPolicy(mod.authMode, mod.rbacTokens)
	if err != nil {
		return fmt.Errorf("initialize auth policy: %w", err)
	}

	store, err := NewStateStore(mod.stateFile, defaultMaxStateRecords)
	if err != nil {
		return fmt.Errorf("initialize state store: %w", err)
	}

	backend := NewLibreOfficeConverterBackend(mod.converter)
	mod.adapter = NewResilientAdapter(backend, mod.logger, AdapterConfig{
		ConnectTimeout:   DefaultConnectTimeout,
		SyncTimeout:      DefaultSyncTimeout,
		MediaPDFTimeout:  DefaultMediaPDFTimeout,
		MaxRetries:       DefaultMaxRetries,
		EnableFallback:   mod.enableFallback,
		ProbeInterval:    DefaultCircuitProbeInterval,
		FailureThreshold: DefaultCircuitFailureThreshold,
		FailureWindow:    DefaultCircuitFailureWindow,
	})

	bp := NewBackpressureController(1, mod.maxConcurrentJobs, mod.maxQueueDepth, defaultTargetLatency)
	cache := NewDeterministicCache(defaultCacheMaxEntries, defaultCacheMaxBytes)
	broker := NewEventBroker(defaultMaxEventHistories)

	svc, err := NewService(ServiceConfig{
		Store:        store,
		Adapter:      mod.adapter,
		Backpressure: bp,
		Cache:        cache,
		Broker:       broker,
		Auth:         authPolicy,
		Logger:       mod.logger,
	})
	if err != nil {
		return fmt.Errorf("initialize LibreOffice v2 service: %w", err)
	}
	mod.service = svc

	return nil
}

// Validate checks [Module] configuration values.
func (mod *Module) Validate() error {
	var err error

	switch AuthMode(mod.authMode) {
	case AuthModeLocalRBAC, AuthModeOIDC, AuthModePermissiveDev:
	default:
		err = errors.Join(err, fmt.Errorf("--libreoffice-office-to-pdf-auth-mode must be local-rbac, oidc, or permissive-dev; got %q", mod.authMode))
	}

	if mod.maxConcurrentJobs <= 0 {
		err = errors.Join(err, fmt.Errorf("--libreoffice-office-to-pdf-max-concurrent-jobs must be > 0; got %d", mod.maxConcurrentJobs))
	}
	if mod.maxQueueDepth < 0 {
		err = errors.Join(err, fmt.Errorf("--libreoffice-office-to-pdf-max-queue-depth must be >= 0; got %d", mod.maxQueueDepth))
	}

	return err
}

// Start launches the background health probe loop and optional gRPC server.
func (mod *Module) Start() error {
	if mod.adapter != nil {
		mod.adapter.StartProbeLoop(context.Background())
	}

	if mod.grpcAddr == "" {
		return nil
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", mod.grpcAddr)
	if err != nil {
		return fmt.Errorf("listen gRPC on %q: %w", mod.grpcAddr, err)
	}

	srv := grpc.NewServer(grpc.MaxRecvMsgSize(MaxPayloadBytes + (1 << 20)))
	RegisterGRPCServer(srv, mod.service)

	mod.grpcLn = ln
	mod.grpcServer = srv
	mod.grpcDone = make(chan struct{})

	go func() {
		defer close(mod.grpcDone)
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, grpc.ErrServerStopped) {
			mod.logger.ErrorContext(context.Background(), "gRPC server exited with error", slog.Any("error", serveErr))
		}
	}()

	return nil
}

// Stop gracefully shuts down the optional gRPC server, service workers, and
// adapter health probe loop.
func (mod *Module) Stop(ctx context.Context) error {
	if mod.grpcServer != nil {
		stopped := make(chan struct{})
		go func() {
			mod.grpcServer.GracefulStop()
			close(stopped)
		}()

		select {
		case <-stopped:
		case <-ctx.Done():
			mod.grpcServer.Stop()
		}

		if mod.grpcDone != nil {
			<-mod.grpcDone
		}
	}

	if mod.service != nil {
		mod.service.Close()
	}
	if mod.adapter != nil {
		mod.adapter.Close()
	}

	return nil
}

// Report returns the startup summary for [Module].
func (mod *Module) Report() gotenberg.Report {
	routesText := "enabled"
	if mod.disableRoutes {
		routesText = "disabled"
	}

	fields := []gotenberg.ReportField{
		{Key: "routes", Value: !mod.disableRoutes, Text: routesText},
		{Key: "auth_mode", Value: mod.authMode, Text: mod.authMode},
		{Key: "fallback", Value: mod.enableFallback},
	}
	if mod.grpcAddr != "" {
		fields = append(fields, gotenberg.ReportField{Key: "grpc_addr", Value: mod.grpcAddr, Text: mod.grpcAddr})
	}

	return gotenberg.Report{
		Name:   "LibreOffice Office-to-PDF v2",
		Fields: fields,
	}
}

// Routes returns the four v2 HTTP routes for Office-to-PDF conversion.
func (mod *Module) Routes() ([]api.Route, error) {
	if mod.disableRoutes {
		return nil, nil
	}

	return []api.Route{
		{
			Method:      http.MethodPost,
			Path:        "/api/v2/gootrjberg/libreoffice-office-to-pdf",
			IsMultipart: false,
			Handler:     mod.service.HandleCreate,
		},
		{
			Method:      http.MethodGet,
			Path:        "/api/v2/gootrjberg/libreoffice-office-to-pdf/:id",
			IsMultipart: false,
			Handler:     mod.service.HandleGet,
		},
		{
			Method:      http.MethodGet,
			Path:        "/api/v2/gootrjberg/libreoffice-office-to-pdf/:id/events",
			IsMultipart: false,
			Handler:     mod.service.HandleEvents,
		},
		{
			Method:      http.MethodGet,
			Path:        "/api/v2/gootrjberg/libreoffice-office-to-pdf/:id/artifact",
			IsMultipart: false,
			Handler:     mod.service.HandleArtifact,
		},
	}, nil
}

// Checks registers a health check for the resilient LibreOffice adapter.
func (mod *Module) Checks() ([]health.CheckerOption, error) {
	return []health.CheckerOption{
		health.WithCheck(health.Check{
			Name: "libreoffice_office_to_pdf",
			Check: func(_ context.Context) error {
				if mod.adapter == nil {
					return errors.New("LibreOffice Office-to-PDF adapter is not initialized")
				}
				if mod.adapter.Breaker().State() == CircuitOpen && !mod.enableFallback {
					return errors.New("LibreOffice Office-to-PDF circuit breaker is open")
				}
				return nil
			},
		}),
	}, nil
}

// Ready reports readiness for [Module].
func (mod *Module) Ready(ctx context.Context) error {
	return ctx.Err()
}

// AsyncCount returns the number of active asynchronous conversion jobs.
func (mod *Module) AsyncCount() int64 {
	if mod.service == nil {
		return 0
	}
	return mod.service.AsyncCount()
}

func (a *ResilientAdapter) runHealthProbe(parentCtx context.Context) {
	if a.backend == nil {
		a.healthy.Store(false)
		return
	}

	probeCtx, cancel := context.WithTimeout(parentCtx, a.connectTimeout)
	defer cancel()

	if err := a.backend.HealthCheck(probeCtx); err != nil {
		a.healthy.Store(false)
		a.logger.DebugContext(parentCtx, "LibreOffice health probe failed", slog.Any("error", err))
		return
	}

	a.healthy.Store(true)
	if a.breaker.State() == CircuitHalfOpen {
		a.breaker.RecordSuccess()
	}
}

func (a *ResilientAdapter) handleUnavailable(ctx context.Context, req *ConvertRequest, jobID string, attempts int, start time.Time, cause error) (*AdapterResult, error) {
	if !a.enableFallback {
		return nil, &ProviderUnavailableError{
			Code:      ErrorCodeProviderUnavailable,
			Message:   "LibreOffice conversion provider is temporarily unavailable",
			Retryable: true,
			Cause:     cause,
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("fallback interrupted: %w", err)
	}
	fbCtx, cancel := context.WithTimeout(ctx, DefaultFallbackTimeout)
	defer cancel()

	fbBytes, fbErr := GenerateDeterministicFallbackPDF(fbCtx, req, jobID)
	if fbErr != nil {
		return nil, &ProviderUnavailableError{
			Code:      ErrorCodeProviderUnavailable,
			Message:   "LibreOffice provider unavailable and fallback generation failed",
			Retryable: true,
			Cause:     errors.Join(cause, fbErr),
		}
	}

	return &AdapterResult{
		PDFBytes:         fbBytes,
		DegradedFallback: true,
		Attempts:         attempts,
		Duration:         time.Since(start),
	}, nil
}

func mapConvertOptions(in ConvertOptions) libreofficeapi.Options {
	opts := libreofficeapi.DefaultOptions()
	opts.Landscape = in.Landscape
	if in.PageRanges != "" {
		opts.PageRanges = in.PageRanges
	}
	if in.PDFProfile != "" {
		opts.PdfFormats.PdfA = in.PDFProfile
	}
	opts.PdfFormats.PdfUa = in.PDFUA
	if in.PaperWidth > 0 {
		opts.PaperWidth = in.PaperWidth
	}
	if in.PaperHeight > 0 {
		opts.PaperHeight = in.PaperHeight
	}
	if in.Quality > 0 {
		opts.Quality = in.Quality
	}
	opts.LosslessImageCompression = in.LosslessImageCompression
	opts.SinglePageSheets = in.SinglePageSheets
	opts.SkipEmptyPages = in.SkipEmptyPages
	opts.ExportBookmarks = in.ExportBookmarks
	opts.FailOnMissingFonts = in.FailOnMissingFonts
	if in.Locale != "" {
		opts.Locale = in.Locale
	}
	return opts
}

func mergePDFPathsDeterministically(ctx context.Context, pdfPaths []string) ([]byte, error) {
	readers := make([]*litho.Reader, 0, len(pdfPaths))
	defer func() {
		for _, r := range readers {
			_ = r.Close()
		}
	}()

	for _, p := range pdfPaths {
		r, err := litho.OpenFile(ctx, p)
		if err != nil {
			return nil, fmt.Errorf("open PDF %q for merge: %w", filepath.Base(p), err)
		}
		readers = append(readers, r)
	}

	var buf bytes.Buffer
	if err := litho.Merge(ctx, readers, &buf); err != nil {
		return nil, fmt.Errorf("litho merge: %w", err)
	}

	return buf.Bytes(), nil
}

func classifyLibreOfficeConversionError(filename string, err error) error {
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("convert %q to PDF: %w", filename, err)
	}
	if isClientDocumentError(err) {
		return fmt.Errorf("convert %q to PDF: %w", filename, err)
	}
	return &RetryableError{
		Err: fmt.Errorf("libreoffice pool failure for %q: %w", filename, err),
	}
}

func isClientDocumentError(err error) bool {
	var missingFonts *libreofficeapi.MissingFontsError
	return errors.Is(err, libreofficeapi.ErrInvalidPdfFormats) ||
		errors.Is(err, libreofficeapi.ErrInvalidPassword) ||
		errors.Is(err, libreofficeapi.ErrLoadFailed) ||
		errors.As(err, &missingFonts)
}

func isImmediateUnavailableError(err error) bool {
	if err == nil {
		return false
	}
	var exitErr *exec.ExitError
	if errors.Is(err, libreofficeapi.ErrStartFailed) || errors.Is(err, os.ErrNotExist) || errors.Is(err, exec.ErrNotFound) || errors.As(err, &exitErr) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "start lok") || strings.Contains(msg, "unexpected lok")
}

func isTransientConversionError(err error) bool {
	if err == nil {
		return false
	}
	var retryable *RetryableError
	if errors.As(err, &retryable) {
		return true
	}
	var unavailable *ProviderUnavailableError
	if errors.As(err, &unavailable) {
		return unavailable.Retryable
	}
	return errors.Is(err, libreofficeapi.ErrCrashed) ||
		errors.Is(err, libreofficeapi.ErrMemoryLimitExceeded) ||
		errors.Is(err, gotenberg.ErrMaximumQueueSizeExceeded) ||
		errors.Is(err, gotenberg.ErrProcessAlreadyRestarting) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ErrCircuitOpen)
}

func sleepWithJitter(ctx context.Context, attempt int) error {
	base := min(DefaultRetryBaseDelay*time.Duration(attempt), DefaultRetryMaxDelay)
	jitter := cryptoJitter(base / 4)
	timer := time.NewTimer(base + jitter)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func cryptoJitter(maxDuration time.Duration) time.Duration {
	if maxDuration <= 0 {
		return 0
	}
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return maxDuration / 2
	}
	n := binary.LittleEndian.Uint64(raw[:])
	return time.Duration(n % uint64(maxDuration)) //nolint:gosec
}
