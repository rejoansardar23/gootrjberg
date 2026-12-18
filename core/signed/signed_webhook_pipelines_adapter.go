package signed

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alexliesenfeld/health"
	"github.com/dlclark/regexp2/v2"
	flag "github.com/spf13/pflag"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/gotenberg"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/modules/api"
)

// CircuitState represents the current state of a [CircuitBreaker].
type CircuitState string

// CircuitSnapshot captures a point-in-time view of a [CircuitBreaker].
type CircuitSnapshot struct {
	State               CircuitState `json:"state"`
	ConsecutiveFailures int          `json:"consecutive_failures"`
	OpenedAt            time.Time    `json:"opened_at"`
	LastFailureAt       time.Time    `json:"last_failure_at"`
	HalfOpenInFlight    bool         `json:"half_open_in_flight"`
}

// CircuitBreaker protects outbound signed webhook deliveries against cascading
// downstream outages by opening after consecutive failures within a sliding
// window and probing after a cooldown interval.
type CircuitBreaker struct {
	mu               sync.Mutex
	state            CircuitState
	failureThreshold int
	failureWindow    time.Duration
	halfOpenInterval time.Duration
	failures         int
	windowStart      time.Time
	openedAt         time.Time
	lastFailureAt    time.Time
	halfOpenInFlight bool
	now              func() time.Time
}

// RetryableError wraps a transient outbound delivery error or retryable HTTP
// response status (429 or 5xx).
type RetryableError struct {
	HTTPStatus int
	Message    string
	Err        error
}

// ProviderUnavailableError indicates that outbound delivery could not be
// completed because the circuit breaker is open or retries were exhausted.
type ProviderUnavailableError struct {
	Code      string
	Message   string
	Retryable bool
	Err       error
}

// DeliveryResult summarizes the outcome of a signed webhook delivery attempt,
// including signature metadata and any deterministic offline fallback receipt.
type DeliveryResult struct {
	HTTPStatus       int             `json:"http_status"`
	Signature        string          `json:"signature"`
	KeyID            string          `json:"key_id"`
	Timestamp        int64           `json:"timestamp"`
	DegradedFallback bool            `json:"degraded_fallback"`
	OfflineReceipt   *OfflineReceipt `json:"offline_receipt,omitempty"`
	Attempts         int             `json:"attempts"`
}

// WebhookTransport abstracts outbound HTTP delivery and health probing for
// signed webhook pipelines.
type WebhookTransport interface {
	Deliver(ctx context.Context, logger *slog.Logger, req *PipelineRequest, keyID, signature string, timestamp int64, correlationID string) (int, error)
	HealthCheck(ctx context.Context) error
}

// OutboundWebhookTransport delivers signed webhook payloads over HTTP with
// strict SSRF filtering, OpenTelemetry tracing, and URL redaction.
type OutboundWebhookTransport struct {
	allowList              []*regexp2.Regexp
	denyList               []*regexp2.Regexp
	allowPrivateIPs        bool
	enableEnvironmentProxy bool
	connectTimeout         time.Duration
	requestTimeout         time.Duration
}

// ResilientAdapter wraps a [WebhookTransport] with HMAC signing, jittered
// retries, circuit breaking, background health probing, and deterministic
// offline receipt fallback.
type ResilientAdapter struct {
	transport       WebhookTransport
	signer          *HMACSigner
	breaker         *CircuitBreaker
	enableFallback  bool
	connectTimeout  time.Duration
	syncTimeout     time.Duration
	mediaPDFTimeout time.Duration
	fallbackTimeout time.Duration
	probeInterval   time.Duration
	now             func() time.Time

	probeMu      sync.Mutex
	probeStarted bool
	closed       bool
	probeCancel  context.CancelFunc
	probeWg      sync.WaitGroup
}

// Module integrates Feature R01-F03 (Signed Webhook Pipelines) into Gotenberg's
// module lifecycle, HTTP API router, health checks, and async request counter.
type Module struct {
	disableRoutes   bool
	stateFile       string
	authMode        string
	rbacTokens      string
	signingKeyID    string
	signingSecret   string
	rotatedKeys     string
	enableFallback  bool
	allowPrivateIPs bool
	maxWSSessions   int

	logger  *slog.Logger
	store   *StateStore
	signer  *HMACSigner
	adapter *ResilientAdapter
	hub     *WSHub
	service *Service
}

const (
	// CircuitClosed indicates normal outbound delivery operation.
	CircuitClosed CircuitState = "closed"

	// CircuitOpen indicates outbound delivery is tripped and short-circuited.
	CircuitOpen CircuitState = "open"

	// CircuitHalfOpen indicates a single probe delivery is permitted.
	CircuitHalfOpen CircuitState = "half_open"

	// DefaultConnectTimeout bounds outbound connection establishment.
	DefaultConnectTimeout = 1500 * time.Millisecond

	// DefaultSyncTimeout bounds synchronous control-plane and delivery calls.
	DefaultSyncTimeout = 5000 * time.Millisecond

	// DefaultMediaPDFTimeout bounds asynchronous pipeline delivery execution.
	DefaultMediaPDFTimeout = 30000 * time.Millisecond

	// DefaultFallbackTimeout bounds local deterministic offline receipt creation.
	DefaultFallbackTimeout = 500 * time.Millisecond

	// DefaultProbeInterval is the cooldown and background probe interval.
	DefaultProbeInterval = 15 * time.Second

	defaultBreakerFailureThreshold = 5
	defaultBreakerFailureWindow    = 30 * time.Second
	defaultBreakerHalfOpenInterval = 15 * time.Second
	defaultMaxRetryAttempts        = 3
	defaultDrainLimitBytes         = 4096
	defaultMaxWSSessions           = 256
	defaultSigningKeyID            = "k1"
	signedWebhookPipelinesBasePath = "/api/v2/gootrjberg/signed-webhook-pipelines"
)

var (
	defaultRetryBackoffs = [defaultMaxRetryAttempts]time.Duration{
		40 * time.Millisecond,
		80 * time.Millisecond,
		120 * time.Millisecond,
	}

	_ WebhookTransport        = (*OutboundWebhookTransport)(nil)
	_ gotenberg.Module        = (*Module)(nil)
	_ gotenberg.Provisioner   = (*Module)(nil)
	_ gotenberg.Validator     = (*Module)(nil)
	_ gotenberg.App           = (*Module)(nil)
	_ gotenberg.Reporter      = (*Module)(nil)
	_ api.Router              = (*Module)(nil)
	_ api.HealthChecker       = (*Module)(nil)
	_ api.AsynchronousCounter = (*Module)(nil)
)

func init() {
	gotenberg.MustRegisterModule(new(Module))
}

// NewCircuitBreaker constructs a [CircuitBreaker] with the given failure
// threshold, sliding failure window, and half-open probe interval. Non-positive
// parameters fall back to defaults (5 failures in 30s, 15s half-open interval).
func NewCircuitBreaker(failureThreshold int, failureWindow, halfOpenInterval time.Duration) *CircuitBreaker {
	if failureThreshold <= 0 {
		failureThreshold = defaultBreakerFailureThreshold
	}
	if failureWindow <= 0 {
		failureWindow = defaultBreakerFailureWindow
	}
	if halfOpenInterval <= 0 {
		halfOpenInterval = defaultBreakerHalfOpenInterval
	}

	return &CircuitBreaker{
		state:            CircuitClosed,
		failureThreshold: failureThreshold,
		failureWindow:    failureWindow,
		halfOpenInterval: halfOpenInterval,
		now:              time.Now,
	}
}

// Allow reports whether an outbound delivery attempt is permitted under the
// current circuit breaker state.
func (cb *CircuitBreaker) Allow() bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	now := cb.now()
	switch cb.state {
	case CircuitClosed:
		return true
	case CircuitOpen:
		if now.Sub(cb.openedAt) >= cb.halfOpenInterval {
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
		cb.state = CircuitClosed
		return true
	}
}

// RecordSuccess resets the failure counter and closes the circuit breaker.
func (cb *CircuitBreaker) RecordSuccess() {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	cb.state = CircuitClosed
	cb.failures = 0
	cb.windowStart = time.Time{}
	cb.openedAt = time.Time{}
	cb.halfOpenInFlight = false
}

// RecordFailure records a transient outbound delivery failure and trips the
// circuit open when the failure threshold is reached within the sliding window.
func (cb *CircuitBreaker) RecordFailure() {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	now := cb.now()
	cb.lastFailureAt = now

	if cb.state == CircuitHalfOpen {
		cb.state = CircuitOpen
		cb.openedAt = now
		cb.halfOpenInFlight = false
		cb.failures = cb.failureThreshold
		return
	}

	if cb.windowStart.IsZero() || now.Sub(cb.windowStart) > cb.failureWindow {
		cb.windowStart = now
		cb.failures = 1
	} else {
		cb.failures++
	}

	if cb.failures >= cb.failureThreshold {
		cb.state = CircuitOpen
		cb.openedAt = now
		cb.halfOpenInFlight = false
	}
}

// ReleaseHalfOpen releases an in-flight half-open probe slot without counting a
// failure, used when a probe is canceled or rejected by local SSRF policy.
func (cb *CircuitBreaker) ReleaseHalfOpen() {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	if cb.state == CircuitHalfOpen {
		cb.halfOpenInFlight = false
	}
}

// State returns the current [CircuitState] of the circuit breaker.
func (cb *CircuitBreaker) State() CircuitState {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	if cb.state == CircuitOpen && cb.now().Sub(cb.openedAt) >= cb.halfOpenInterval {
		return CircuitHalfOpen
	}
	return cb.state
}

// Snapshot returns a thread-safe [CircuitSnapshot] describing the breaker.
func (cb *CircuitBreaker) Snapshot() CircuitSnapshot {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	state := cb.state
	if state == CircuitOpen && cb.now().Sub(cb.openedAt) >= cb.halfOpenInterval {
		state = CircuitHalfOpen
	}

	return CircuitSnapshot{
		State:               state,
		ConsecutiveFailures: cb.failures,
		OpenedAt:            cb.openedAt,
		LastFailureAt:       cb.lastFailureAt,
		HalfOpenInFlight:    cb.halfOpenInFlight,
	}
}

// Error returns the human-readable description of a [RetryableError].
func (e *RetryableError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err != nil && e.Message != "" {
		return fmt.Sprintf("%s: %v", e.Message, e.Err)
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("retryable webhook delivery failure (status %d)", e.HTTPStatus)
}

// Unwrap returns the underlying error wrapped by [RetryableError].
func (e *RetryableError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Error returns the formatted error message for [ProviderUnavailableError].
func (e *ProviderUnavailableError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.Err)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// Unwrap returns the underlying error wrapped by [ProviderUnavailableError].
func (e *ProviderUnavailableError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Is reports whether target matches the error wrapped by [ProviderUnavailableError].
func (e *ProviderUnavailableError) Is(target error) bool {
	if e == nil {
		return false
	}
	return errors.Is(e.Err, target)
}

// NewOutboundWebhookTransport creates an [OutboundWebhookTransport] configured
// with SSRF filtering and timeout bounds.
func NewOutboundWebhookTransport(
	allowList, denyList []*regexp2.Regexp,
	allowPrivateIPs, enableEnvironmentProxy bool,
	connectTimeout, requestTimeout time.Duration,
) *OutboundWebhookTransport {
	if connectTimeout <= 0 {
		connectTimeout = DefaultConnectTimeout
	}
	if requestTimeout <= 0 {
		requestTimeout = DefaultSyncTimeout
	}

	return &OutboundWebhookTransport{
		allowList:              allowList,
		denyList:               denyList,
		allowPrivateIPs:        allowPrivateIPs,
		enableEnvironmentProxy: enableEnvironmentProxy,
		connectTimeout:         connectTimeout,
		requestTimeout:         requestTimeout,
	}
}

// ValidateTargetURL enforces SSRF URL and IP filtering on rawURL without
// performing an HTTP request, returning [ErrSSRFBlocked] on refusal.
func (t *OutboundWebhookTransport) ValidateTargetURL(ctx context.Context, rawURL string) error {
	if err := gotenberg.RequireWebURL(rawURL); err != nil {
		return fmt.Errorf("webhook destination blocked: %w", ErrSSRFBlocked)
	}

	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		deadline = time.Now().Add(t.requestTimeout)
	}

	filterOpt := gotenberg.WithDenyPrivateIPs(!t.allowPrivateIPs)
	if err := gotenberg.FilterOutboundURL(ctx, rawURL, t.allowList, t.denyList, deadline, filterOpt); err != nil {
		return fmt.Errorf("webhook destination blocked: %w", ErrSSRFBlocked)
	}
	return nil
}

// Deliver enforces SSRF URL filtering, signs and sends the webhook request over
// a traced outbound HTTP client, and classifies transient failures as
// [RetryableError].
func (t *OutboundWebhookTransport) Deliver(
	ctx context.Context,
	logger *slog.Logger,
	req *PipelineRequest,
	keyID, signature string,
	timestamp int64,
	correlationID string,
) (status int, retErr error) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	if req == nil {
		return 0, fmt.Errorf("pipeline request is nil: %w", ErrInvalidSchema)
	}

	redactedURL := gotenberg.RedactURL(req.WebhookURL)
	ctx, span := gotenberg.Tracer().Start(ctx, "signed_webhook_pipelines.deliver",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(semconv.URLFull(redactedURL)),
	)
	defer func() {
		_ = gotenberg.SetSpanStatus(span, retErr, gotenberg.ClassifyError(retErr))
		span.End()
	}()

	if err := gotenberg.RequireWebURL(req.WebhookURL); err != nil {
		gotenberg.LogOutboundRefusal(ctx, logger, "signed webhook outbound URL rejected", req.WebhookURL, err)
		return 0, fmt.Errorf("webhook destination blocked: %w", ErrSSRFBlocked)
	}

	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		deadline = time.Now().Add(t.requestTimeout)
	}

	filterOpt := gotenberg.WithDenyPrivateIPs(!t.allowPrivateIPs)
	if err := gotenberg.FilterOutboundURL(ctx, req.WebhookURL, t.allowList, t.denyList, deadline, filterOpt); err != nil {
		gotenberg.LogOutboundRefusal(ctx, logger, "signed webhook outbound URL filtered", req.WebhookURL, err)
		return 0, fmt.Errorf("webhook destination blocked: %w", ErrSSRFBlocked)
	}

	timeout := t.requestTimeout
	if remaining := time.Until(deadline); remaining > 0 && remaining < timeout {
		timeout = remaining
	}

	httpClient := gotenberg.NewOutboundHttpClient(timeout, t.allowList, t.denyList, t.enableEnvironmentProxy, filterOpt)
	httpClient.Transport = gotenberg.NewTracingTransport(httpClient.Transport)

	method := req.Method
	if method == "" {
		method = http.MethodPost
	}

	httpReq, err := http.NewRequestWithContext(ctx, method, req.WebhookURL, bytes.NewReader(req.EventPayload))
	if err != nil {
		return 0, fmt.Errorf("create signed webhook request to '%s': %w", redactedURL, gotenberg.RedactURLError(err))
	}

	httpReq.Header.Set("User-Agent", "Gotenberg")
	for k, v := range req.ExtraHeaders {
		httpReq.Header.Set(k, v)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set(SignatureHeader, signature)
	httpReq.Header.Set(TimestampHeader, strconv.FormatInt(timestamp, 10))
	httpReq.Header.Set(KeyIDHeader, keyID)
	if correlationID != "" {
		httpReq.Header.Set("Gotenberg-Trace", correlationID)
	}
	httpReq.Header.Set("Gotenberg-Version", gotenberg.Version)

	resp, err := httpClient.Do(httpReq)
	if err != nil {
		if errors.Is(err, gotenberg.ErrFiltered) {
			gotenberg.LogOutboundRefusal(ctx, logger, "signed webhook outbound dial filtered", req.WebhookURL, err)
			return 0, fmt.Errorf("webhook destination blocked: %w", ErrSSRFBlocked)
		}
		if errors.Is(err, context.Canceled) {
			return 0, fmt.Errorf("deliver signed webhook to '%s': %w", redactedURL, gotenberg.RedactURLError(err))
		}
		return 0, &RetryableError{
			Message: fmt.Sprintf("deliver signed webhook to '%s'", redactedURL),
			Err:     gotenberg.RedactURLError(err),
		}
	}

	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, defaultDrainLimitBytes))
		if closeErr := resp.Body.Close(); closeErr != nil {
			logger.ErrorContext(ctx, "close signed webhook response body",
				slog.String("webhook_url", redactedURL),
				slog.Any("error", closeErr),
			)
		}
	}()

	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError {
		return resp.StatusCode, &RetryableError{
			HTTPStatus: resp.StatusCode,
			Message:    fmt.Sprintf("signed webhook target '%s' returned status %d", redactedURL, resp.StatusCode),
		}
	}

	if resp.StatusCode >= http.StatusBadRequest {
		return resp.StatusCode, fmt.Errorf("signed webhook target '%s' rejected payload with status %d", redactedURL, resp.StatusCode)
	}

	logger.InfoContext(ctx, "signed webhook delivered",
		slog.String("webhook_url", redactedURL),
		slog.String("method", method),
		slog.Int("http_status", resp.StatusCode),
		slog.String("key_id", keyID),
	)

	return resp.StatusCode, nil
}

// HealthCheck verifies that the outbound webhook transport is ready to serve.
func (t *OutboundWebhookTransport) HealthCheck(_ context.Context) error {
	return nil
}

// NewResilientAdapter builds a [ResilientAdapter] around transport and signer
// using default timeouts and circuit breaker thresholds.
func NewResilientAdapter(transport WebhookTransport, signer *HMACSigner, enableFallback bool) *ResilientAdapter {
	return &ResilientAdapter{
		transport:       transport,
		signer:          signer,
		breaker:         NewCircuitBreaker(defaultBreakerFailureThreshold, defaultBreakerFailureWindow, defaultBreakerHalfOpenInterval),
		enableFallback:  enableFallback,
		connectTimeout:  DefaultConnectTimeout,
		syncTimeout:     DefaultSyncTimeout,
		mediaPDFTimeout: DefaultMediaPDFTimeout,
		fallbackTimeout: DefaultFallbackTimeout,
		probeInterval:   DefaultProbeInterval,
		now:             time.Now,
	}
}

// SyncTimeout returns the configured synchronous execution timeout.
func (a *ResilientAdapter) SyncTimeout() time.Duration {
	if a == nil || a.syncTimeout <= 0 {
		return DefaultSyncTimeout
	}
	return a.syncTimeout
}

// Breaker returns the underlying [CircuitBreaker] for inspection and health checks.
func (a *ResilientAdapter) Breaker() *CircuitBreaker {
	if a == nil {
		return nil
	}
	return a.breaker
}

// ValidateTargetURL performs SSRF pre-flight URL validation when the configured
// transport supports it, returning [ErrSSRFBlocked] on disallowed targets.
func (a *ResilientAdapter) ValidateTargetURL(ctx context.Context, rawURL string) error {
	if a == nil || a.transport == nil {
		return nil
	}
	validator, ok := a.transport.(interface {
		ValidateTargetURL(context.Context, string) error
	})
	if !ok {
		return nil
	}
	return validator.ValidateTargetURL(ctx, rawURL)
}

// Deliver signs the payload and executes up to three jittered delivery attempts
// through the circuit breaker, falling back to a deterministic offline receipt
// when configured and downstream delivery is unavailable.
func (a *ResilientAdapter) Deliver(
	ctx context.Context,
	logger *slog.Logger,
	rec *StateRecord,
	req *PipelineRequest,
	payload []byte,
	correlationID string,
) (*DeliveryResult, error) {
	if a == nil || a.transport == nil || a.signer == nil {
		return nil, &ProviderUnavailableError{
			Code:      ErrorCodeProviderUnavailable,
			Message:   "signed webhook adapter is not initialized",
			Retryable: true,
		}
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	now := a.now().UTC()
	ts := now.Unix()
	usedKeyID, signature, err := a.signer.Sign(req.KeyID, ts, payload)
	if err != nil {
		return nil, fmt.Errorf("sign webhook payload: %w", err)
	}

	if !a.breaker.Allow() {
		return a.handleUnavailable(rec, payload, usedKeyID, signature, ts, 0, 0, "circuit_breaker_open", ErrCircuitOpen)
	}

	var (
		lastStatus int
		lastErr    error
		attempts   int
	)

	for attempt := range defaultMaxRetryAttempts {
		attempts = attempt + 1
		status, deliverErr := a.transport.Deliver(ctx, logger, req, usedKeyID, signature, ts, correlationID)
		if deliverErr == nil {
			a.breaker.RecordSuccess()
			return &DeliveryResult{
				HTTPStatus: status,
				Signature:  signature,
				KeyID:      usedKeyID,
				Timestamp:  ts,
				Attempts:   attempts,
			}, nil
		}

		lastStatus = status
		lastErr = deliverErr

		if errors.Is(deliverErr, context.Canceled) || errors.Is(deliverErr, ErrSSRFBlocked) {
			a.breaker.ReleaseHalfOpen()
			return nil, deliverErr
		}

		var retryErr *RetryableError
		isTransient := errors.As(deliverErr, &retryErr) || errors.Is(deliverErr, context.DeadlineExceeded)
		if !isTransient {
			a.breaker.ReleaseHalfOpen()
			return nil, deliverErr
		}

		if attempt < defaultMaxRetryAttempts-1 {
			wait := jitterDuration(defaultRetryBackoffs[attempt])
			if err := sleepWithContext(ctx, wait); err != nil {
				if errors.Is(err, context.Canceled) {
					a.breaker.ReleaseHalfOpen()
					return nil, fmt.Errorf("wait between webhook delivery attempts: %w", err)
				}
				lastErr = err
				break
			}
		}
	}

	a.breaker.RecordFailure()
	return a.handleUnavailable(rec, payload, usedKeyID, signature, ts, lastStatus, attempts, "downstream_delivery_unavailable", lastErr)
}

func (a *ResilientAdapter) handleUnavailable(
	rec *StateRecord,
	payload []byte,
	keyID, signature string,
	timestamp int64,
	lastStatus, attempts int,
	reason string,
	cause error,
) (*DeliveryResult, error) {
	if !a.enableFallback {
		return nil, &ProviderUnavailableError{
			Code:      ErrorCodeProviderUnavailable,
			Message:   "signed webhook downstream delivery unavailable",
			Retryable: true,
			Err:       cause,
		}
	}

	receipt, err := BuildDeterministicOfflineReceipt(a.signer, rec, payload, reason, a.now().UTC())
	if err != nil {
		return nil, &ProviderUnavailableError{
			Code:      ErrorCodeProviderUnavailable,
			Message:   "build deterministic offline receipt failed",
			Retryable: true,
			Err:       err,
		}
	}

	return &DeliveryResult{
		HTTPStatus:       lastStatus,
		Signature:        signature,
		KeyID:            keyID,
		Timestamp:        timestamp,
		DegradedFallback: true,
		OfflineReceipt:   receipt,
		Attempts:         attempts,
	}, nil
}

// StartProbeLoop starts the idempotent background health-probe loop that
// recovers an open circuit breaker once downstream health checks succeed.
func (a *ResilientAdapter) StartProbeLoop(ctx context.Context) {
	if a == nil {
		return
	}

	a.probeMu.Lock()
	if a.probeStarted || a.closed {
		a.probeMu.Unlock()
		return
	}
	probeCtx, cancel := context.WithCancel(ctx)
	a.probeCancel = cancel
	a.probeStarted = true
	interval := a.probeInterval
	if interval <= 0 {
		interval = DefaultProbeInterval
	}
	a.probeWg.Add(1)
	a.probeMu.Unlock()

	go func() {
		defer a.probeWg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-probeCtx.Done():
				return
			case <-ticker.C:
				state := a.breaker.State()
				if state != CircuitOpen && state != CircuitHalfOpen {
					continue
				}
				checkCtx, checkCancel := context.WithTimeout(probeCtx, a.connectTimeout)
				err := a.transport.HealthCheck(checkCtx)
				checkCancel()
				if err == nil {
					a.breaker.RecordSuccess()
				}
			}
		}
	}()
}

// Close stops the background probe loop and waits for it to exit cleanly.
func (a *ResilientAdapter) Close() {
	if a == nil {
		return
	}

	a.probeMu.Lock()
	if a.closed {
		a.probeMu.Unlock()
		return
	}
	a.closed = true
	cancel := a.probeCancel
	a.probeMu.Unlock()

	if cancel != nil {
		cancel()
	}
	a.probeWg.Wait()
}

// Descriptor returns the Gotenberg [gotenberg.ModuleDescriptor] for the signed
// webhook pipelines module.
func (m *Module) Descriptor() gotenberg.ModuleDescriptor {
	return gotenberg.ModuleDescriptor{
		ID: "signed_webhook_pipelines",
		FlagSet: func() *flag.FlagSet {
			fs := flag.NewFlagSet("signed_webhook_pipelines", flag.ExitOnError)
			fs.Bool("signed-webhook-pipelines-disable-routes", false, "Disable the signed webhook pipelines HTTP and WebSocket routes")
			fs.String("signed-webhook-pipelines-state-file", "", "Set the local JSON file path for persisting signed webhook pipeline state records")
			fs.String("signed-webhook-pipelines-auth-mode", AuthModeLocalRBAC, "Set the authentication mode for signed webhook pipelines: local-rbac, oidc, or permissive-dev")
			fs.String("signed-webhook-pipelines-rbac-tokens", "", "Set comma-separated RBAC token entries formatted as token:tenant_id:role")
			fs.Lookup("signed-webhook-pipelines-rbac-tokens").Annotations = map[string][]string{"sensitive": {"true"}}
			fs.String("signed-webhook-pipelines-signing-key-id", defaultSigningKeyID, "Set the primary HMAC-SHA256 signing key identifier")
			fs.String("signed-webhook-pipelines-signing-secret", "", "Set the primary HMAC-SHA256 signing secret")
			fs.Lookup("signed-webhook-pipelines-signing-secret").Annotations = map[string][]string{"sensitive": {"true"}}
			fs.String("signed-webhook-pipelines-rotated-keys", "", "Set comma-separated rotated verification keys formatted as key_id:secret")
			fs.Lookup("signed-webhook-pipelines-rotated-keys").Annotations = map[string][]string{"sensitive": {"true"}}
			fs.Bool("signed-webhook-pipelines-enable-fallback", true, "Enable deterministic offline receipt fallback when downstream webhook delivery is unavailable")
			fs.Bool("signed-webhook-pipelines-allow-private-ips", false, "Allow signed webhook deliveries to private or loopback IP addresses")
			fs.Int("signed-webhook-pipelines-max-ws-sessions", defaultMaxWSSessions, "Set the maximum number of concurrent WebSocket sync sessions")

			return fs
		}(),
		New: func() gotenberg.Module { return new(Module) },
	}
}

// Provision initializes the module configuration, state store, signer,
// resilient adapter, WebSocket hub, and HTTP service from parsed CLI flags.
func (m *Module) Provision(ctx *gotenberg.Context) error {
	flags := ctx.ParsedFlags()
	m.disableRoutes = flags.MustBool("signed-webhook-pipelines-disable-routes")
	m.stateFile = strings.TrimSpace(flags.MustString("signed-webhook-pipelines-state-file"))
	m.authMode = strings.TrimSpace(flags.MustString("signed-webhook-pipelines-auth-mode"))
	m.rbacTokens = strings.TrimSpace(flags.MustString("signed-webhook-pipelines-rbac-tokens"))
	m.signingKeyID = strings.TrimSpace(flags.MustString("signed-webhook-pipelines-signing-key-id"))
	m.signingSecret = flags.MustString("signed-webhook-pipelines-signing-secret")
	m.rotatedKeys = strings.TrimSpace(flags.MustString("signed-webhook-pipelines-rotated-keys"))
	m.enableFallback = flags.MustBool("signed-webhook-pipelines-enable-fallback")
	m.allowPrivateIPs = flags.MustBool("signed-webhook-pipelines-allow-private-ips")
	m.maxWSSessions = flags.MustInt("signed-webhook-pipelines-max-ws-sessions")
	m.logger = gotenberg.Logger(m)
	// An unconfigured installation must never deliver with a shared default key.
	if m.disableRoutes || (flags.Lookup("webhook-disable") != nil && flags.MustBool("webhook-disable")) ||
		(m.signingSecret == "" && m.rbacTokens == "" && m.authMode == AuthModeLocalRBAC && m.rotatedKeys == "") {
		m.disableRoutes = true
		return nil
	}

	authPolicy, err := NewAuthPolicy(m.authMode, m.rbacTokens)
	if err != nil {
		return fmt.Errorf("configure --signed-webhook-pipelines-auth-mode / --signed-webhook-pipelines-rbac-tokens: %w", err)
	}

	rotatedMap, err := parseRotatedKeys(m.rotatedKeys)
	if err != nil {
		return fmt.Errorf("parse --signed-webhook-pipelines-rotated-keys: %w", err)
	}

	signer, err := NewHMACSigner(m.signingKeyID, m.signingSecret, rotatedMap, DefaultReplayWindow)
	if err != nil {
		return fmt.Errorf("configure --signed-webhook-pipelines-signing-key-id / --signed-webhook-pipelines-signing-secret: %w", err)
	}

	store, err := NewStateStore(m.stateFile, defaultMaxStoreRecords)
	if err != nil {
		return fmt.Errorf("initialize --signed-webhook-pipelines-state-file %q: %w", m.stateFile, err)
	}

	transport := NewOutboundWebhookTransport(nil, nil, m.allowPrivateIPs, false, DefaultConnectTimeout, DefaultSyncTimeout)
	adapter := NewResilientAdapter(transport, signer, m.enableFallback)
	hub := NewWSHub(m.maxWSSessions)
	service := NewService(store, adapter, signer, hub, authPolicy, m.logger)

	m.store = store
	m.signer = signer
	m.adapter = adapter
	m.hub = hub
	m.service = service

	return nil
}

// Validate checks the provisioned module configuration for invalid bounds.
func (m *Module) Validate() error {
	if m.disableRoutes {
		return nil
	}
	var err error

	switch m.authMode {
	case AuthModeLocalRBAC, AuthModeOIDC, AuthModePermissiveDev:
	default:
		err = errors.Join(err, fmt.Errorf("--signed-webhook-pipelines-auth-mode must be one of %s, %s, or %s; got %q", AuthModeLocalRBAC, AuthModeOIDC, AuthModePermissiveDev, m.authMode))
	}

	if m.signingKeyID == "" {
		err = errors.Join(err, errors.New("--signed-webhook-pipelines-signing-key-id must not be empty"))
	}
	if m.signingSecret == "" {
		err = errors.Join(err, errors.New("--signed-webhook-pipelines-signing-secret must not be empty"))
	}
	if m.maxWSSessions <= 0 {
		err = errors.Join(err, fmt.Errorf("--signed-webhook-pipelines-max-ws-sessions must be positive; got %d", m.maxWSSessions))
	}

	return err
}

// Start launches the resilient adapter background health-probe loop.
func (m *Module) Start() error {
	if m.adapter != nil {
		m.adapter.StartProbeLoop(context.Background())
	}
	return nil
}

// Stop shuts down active WebSocket sessions, async deliveries, and probe loops.
func (m *Module) Stop(ctx context.Context) error {
	if m.service != nil {
		m.service.Close(ctx)
	}
	if m.adapter != nil {
		m.adapter.Close()
	}
	return nil
}

// Report returns the startup summary fields for the signed webhook pipelines module.
func (m *Module) Report() gotenberg.Report {
	routesText := "enabled"
	if m.disableRoutes {
		routesText = "disabled"
	}

	return gotenberg.Report{
		Name: "Signed Webhook Pipelines",
		Fields: []gotenberg.ReportField{
			{Key: "routes", Value: !m.disableRoutes, Text: routesText},
			{Key: "auth_mode", Value: m.authMode, Text: fmt.Sprintf("auth %s", m.authMode)},
			{Key: "signing_key_id", Value: m.signingKeyID, Text: fmt.Sprintf("key %s", m.signingKeyID)},
			{Key: "max_ws_sessions", Value: m.maxWSSessions, Text: fmt.Sprintf("max ws sessions %d", m.maxWSSessions)},
		},
	}
}

// Routes returns the five non-multipart HTTP and WebSocket routes exposed by
// the signed webhook pipelines module.
func (m *Module) Routes() ([]api.Route, error) {
	if m.disableRoutes || m.service == nil {
		return nil, nil
	}

	return []api.Route{
		{
			Method:      http.MethodPost,
			Path:        signedWebhookPipelinesBasePath,
			IsMultipart: false,
			Handler:     m.service.HandleCreate,
		},
		{
			Method:      http.MethodGet,
			Path:        signedWebhookPipelinesBasePath + "/:id",
			IsMultipart: false,
			Handler:     m.service.HandleGet,
		},
		{
			Method:      http.MethodGet,
			Path:        signedWebhookPipelinesBasePath + "/:id/snapshot",
			IsMultipart: false,
			Handler:     m.service.HandleSnapshot,
		},
		{
			Method:      http.MethodGet,
			Path:        signedWebhookPipelinesBasePath + "/:id/deltas",
			IsMultipart: false,
			Handler:     m.service.HandleDeltas,
		},
		{
			Method:      http.MethodGet,
			Path:        signedWebhookPipelinesBasePath + "/:id/ws",
			IsMultipart: false,
			Handler:     m.service.HandleWebSocket,
		},
	}, nil
}

// Checks registers the signed webhook pipelines health check with the API.
func (m *Module) Checks() ([]health.CheckerOption, error) {
	if m.disableRoutes {
		return nil, nil
	}
	return []health.CheckerOption{
		health.WithCheck(health.Check{
			Name: "signed_webhook_pipelines",
			Check: func(_ context.Context) error {
				if m.service == nil || m.store == nil || m.signer == nil {
					return errors.New("signed webhook pipelines module is not provisioned")
				}
				return nil
			},
		}),
	}, nil
}

// Ready reports immediately when the module is provisioned and ready.
func (m *Module) Ready(_ context.Context) error {
	if m.disableRoutes {
		return nil
	}
	if m.service == nil {
		return errors.New("signed webhook pipelines service is not initialized")
	}
	return nil
}

// AsyncCount returns the number of active asynchronous pipeline deliveries.
func (m *Module) AsyncCount() int64 {
	if m.service == nil {
		return 0
	}
	return m.service.AsyncCount()
}

// Service returns the provisioned [Service] instance owned by the module.
func (m *Module) Service() *Service {
	return m.service
}

func parseRotatedKeys(raw string) (map[string]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	out := make(map[string]string, len(parts))
	for _, entry := range parts {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			continue
		}
		keyID, secret, ok := strings.Cut(trimmed, ":")
		if !ok || strings.TrimSpace(keyID) == "" || secret == "" {
			return nil, fmt.Errorf("invalid rotated key entry %q; expected key_id:secret", trimmed)
		}
		out[strings.TrimSpace(keyID)] = secret
	}
	return out, nil
}

func jitterDuration(base time.Duration) time.Duration {
	if base <= 0 {
		return 0
	}
	maxJitter := base / 4
	if maxJitter <= 0 {
		return base
	}
	var b [1]byte
	if _, err := crand.Read(b[:]); err != nil {
		return base
	}
	jitter := time.Duration(int64(b[0]) * int64(maxJitter) / 255)
	return base + jitter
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
