package pdfua

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/alexliesenfeld/health"
	"github.com/labstack/echo/v5"
	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/models"
	litho "github.com/rejoansardar23/vendor-gootenberg-litho/pkg/pdf"
	flag "github.com/spf13/pflag"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/gotenberg"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/modules/api"
)

// CircuitState represents the current operating state of a [CircuitBreaker].
type CircuitState string

// CircuitBreakerSnapshot captures an immutable point-in-time view of breaker state.
type CircuitBreakerSnapshot struct {
	State                CircuitState `json:"state"`
	ConsecutiveFailures  int          `json:"consecutive_failures"`
	FailureWindowSeconds int          `json:"failure_window_seconds"`
	OpenedAt             time.Time    `json:"opened_at"`
	HalfOpenInFlight     bool         `json:"half_open_in_flight"`
}

// CircuitBreaker protects upstream calls by opening after repeated failures
// within a sliding window and probing after a cooldown interval.
type CircuitBreaker struct {
	mu               sync.Mutex
	state            CircuitState
	failureThreshold int
	failureWindow    time.Duration
	openTimeout      time.Duration
	failureTimes     []time.Time
	openedAt         time.Time
	halfOpenInFlight bool
	nowFunc          func() time.Time
}

// RetryableError wraps a transient upstream error eligible for retry.
type RetryableError struct {
	Err        error
	StatusCode int
}

// ProviderUnavailableError indicates the upstream enrichment provider could not
// satisfy the request and fallback was disabled.
type ProviderUnavailableError struct {
	Err    error
	Reason string
}

// R38Client defines the interface for optional R38 AI accessibility enrichment.
type R38Client interface {
	Enrich(ctx context.Context, logger *slog.Logger, base *AccessibilityReport, opts AnalysisOptions) (*R38Enrichment, error)
	HealthCheck(ctx context.Context) error
	Configured() bool
}

// HTTPR38Client calls an HTTP R38 AI enrichment endpoint with SSRF filtering,
// OpenTelemetry client spans, and bounded response draining.
type HTTPR38Client struct {
	endpointURL     string
	apiKey          string
	allowPrivateIPs bool
	connectTimeout  time.Duration
	syncTimeout     time.Duration
}

type r38EnrichRequest struct {
	SchemaVersion   string              `json:"schema_version"`
	Profile         string              `json:"profile"`
	PageCount       int                 `json:"page_count"`
	Language        string              `json:"language"`
	Tagged          bool                `json:"tagged"`
	BaseScore       float64             `json:"base_score"`
	FindingsSummary []r38FindingSummary `json:"findings_summary"`
	Options         map[string]any      `json:"options,omitempty"`
}

type r38FindingSummary struct {
	RuleID   string   `json:"rule_id"`
	Category string   `json:"category"`
	Severity Severity `json:"severity"`
	Passed   bool     `json:"passed"`
}

// WebhookCallbackDispatcher signs and delivers CloudEvents to tenant webhook
// endpoints with pre-flight and dial-time SSRF enforcement.
type WebhookCallbackDispatcher struct {
	secret          string
	allowPrivateIPs bool
	timeout         time.Duration
}

// ResilientAdapter coordinates deterministic PDF/UA analysis, optional litho
// remediation, and circuit-broken R38 enrichment with bounded fallback.
type ResilientAdapter struct {
	r38            R38Client
	breaker        *CircuitBreaker
	dispatcher     *WebhookCallbackDispatcher
	enableFallback bool
	syncTimeout    time.Duration
	logger         *slog.Logger

	mu           sync.Mutex
	probeCancel  context.CancelFunc
	probeDone    chan struct{}
	probeStarted bool
	closed       bool
}

// Module integrates the PDF/UA accessibility engine, API routes, health checks,
// and background lifecycle into Gotenberg.
type Module struct {
	disableRoutes   bool
	stateFile       string
	authMode        string
	rbacTokens      string
	r38URL          string
	r38APIKey       string
	callbackSecret  string
	enableFallback  bool
	allowPrivateIPs bool

	logger  *slog.Logger
	adapter *ResilientAdapter
	service *Service
	appCtx  context.Context
	cancel  context.CancelFunc
}

const (
	// CircuitClosed allows outbound calls to proceed normally.
	CircuitClosed CircuitState = "closed"
	// CircuitOpen short-circuits outbound calls during cooldown.
	CircuitOpen CircuitState = "open"
	// CircuitHalfOpen permits a single probe call to test upstream recovery.
	CircuitHalfOpen CircuitState = "half_open"

	// DefaultConnectTimeout bounds outbound connection and DNS checks.
	DefaultConnectTimeout = 1500 * time.Millisecond
	// DefaultSyncTimeout bounds synchronous analysis requests.
	DefaultSyncTimeout = 5000 * time.Millisecond
	// DefaultMediaPDFTimeout bounds media-heavy PDF processing budgets.
	DefaultMediaPDFTimeout = 30000 * time.Millisecond
	// DefaultFallbackTimeout bounds degraded fallback completion.
	DefaultFallbackTimeout = 500 * time.Millisecond

	defaultBreakerFailureThreshold = 5
	defaultBreakerFailureWindow    = 30 * time.Second
	defaultBreakerOpenTimeout      = 15 * time.Second
	defaultMaxR38ResponseBytes     = 1 << 20
	defaultMaxWebhookResponseBytes = 64 << 10
	defaultR38MaxAttempts          = 3

	apiBasePath = "/api/v2/gootrjberg/pdf-ua-accessibility"
)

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

func init() {
	gotenberg.MustRegisterModule(new(Module))
}

// Error returns the error message for a [RetryableError].
func (e *RetryableError) Error() string {
	if e == nil {
		return "retryable upstream error"
	}
	if e.StatusCode > 0 {
		return fmt.Sprintf("retryable upstream status %d: %v", e.StatusCode, e.Err)
	}
	return fmt.Sprintf("retryable upstream error: %v", e.Err)
}

// Unwrap returns the underlying error of a [RetryableError].
func (e *RetryableError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Error returns the error message for a [ProviderUnavailableError].
func (e *ProviderUnavailableError) Error() string {
	if e == nil {
		return "provider unavailable"
	}
	if e.Err != nil {
		return fmt.Sprintf("provider unavailable (%s): %v", e.Reason, e.Err)
	}
	return fmt.Sprintf("provider unavailable: %s", e.Reason)
}

// Unwrap returns the underlying error of a [ProviderUnavailableError].
func (e *ProviderUnavailableError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// NewCircuitBreaker constructs a [CircuitBreaker] with bounded failure tracking.
func NewCircuitBreaker(failureThreshold int, failureWindow, openTimeout time.Duration) *CircuitBreaker {
	if failureThreshold <= 0 {
		failureThreshold = defaultBreakerFailureThreshold
	}
	if failureWindow <= 0 {
		failureWindow = defaultBreakerFailureWindow
	}
	if openTimeout <= 0 {
		openTimeout = defaultBreakerOpenTimeout
	}

	return &CircuitBreaker{
		state:            CircuitClosed,
		failureThreshold: failureThreshold,
		failureWindow:    failureWindow,
		openTimeout:      openTimeout,
		nowFunc:          time.Now,
	}
}

// Allow checks whether an outbound call may proceed, transitioning from open to
// half-open for a single probe once the cooldown interval has elapsed.
func (cb *CircuitBreaker) Allow() error {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	now := cb.now()
	switch cb.state {
	case CircuitClosed:
		return nil
	case CircuitOpen:
		if now.Sub(cb.openedAt) >= cb.openTimeout {
			cb.state = CircuitHalfOpen
			cb.halfOpenInFlight = true
			return nil
		}
		return ErrCircuitOpen
	case CircuitHalfOpen:
		if cb.halfOpenInFlight {
			return ErrCircuitOpen
		}
		cb.halfOpenInFlight = true
		return nil
	default:
		return nil
	}
}

// RecordSuccess resets consecutive failures and closes the circuit.
func (cb *CircuitBreaker) RecordSuccess() {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	cb.state = CircuitClosed
	cb.failureTimes = cb.failureTimes[:0]
	cb.openedAt = time.Time{}
	cb.halfOpenInFlight = false
}

// RecordFailure records an upstream failure and opens the circuit when the
// threshold is reached within the configured sliding window.
func (cb *CircuitBreaker) RecordFailure() {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	now := cb.now()
	if cb.state == CircuitHalfOpen {
		cb.state = CircuitOpen
		cb.openedAt = now
		cb.halfOpenInFlight = false
		return
	}

	cutoff := now.Add(-cb.failureWindow)
	pruned := cb.failureTimes[:0]
	for _, ts := range cb.failureTimes {
		if !ts.Before(cutoff) {
			pruned = append(pruned, ts)
		}
	}
	pruned = append(pruned, now)
	cb.failureTimes = pruned

	if len(cb.failureTimes) >= cb.failureThreshold {
		cb.state = CircuitOpen
		cb.openedAt = now
		cb.halfOpenInFlight = false
	}
}

// ReleaseHalfOpen releases an in-flight half-open probe slot without counting
// the aborted call as an upstream failure.
func (cb *CircuitBreaker) ReleaseHalfOpen() {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	if cb.state == CircuitHalfOpen && cb.halfOpenInFlight {
		cb.halfOpenInFlight = false
		cb.state = CircuitOpen
	}
}

// State returns the current [CircuitState].
func (cb *CircuitBreaker) State() CircuitState {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	if cb.state == CircuitOpen && cb.now().Sub(cb.openedAt) >= cb.openTimeout {
		return CircuitHalfOpen
	}
	return cb.state
}

// Snapshot returns a thread-safe copy of the breaker's counters and state.
func (cb *CircuitBreaker) Snapshot() CircuitBreakerSnapshot {
	cb.mu.Lock()
	defer cb.mu.Unlock()

	now := cb.now()
	cutoff := now.Add(-cb.failureWindow)
	recent := 0
	for _, ts := range cb.failureTimes {
		if !ts.Before(cutoff) {
			recent++
		}
	}

	state := cb.state
	if state == CircuitOpen && now.Sub(cb.openedAt) >= cb.openTimeout {
		state = CircuitHalfOpen
	}

	return CircuitBreakerSnapshot{
		State:                state,
		ConsecutiveFailures:  recent,
		FailureWindowSeconds: int(cb.failureWindow / time.Second),
		OpenedAt:             cb.openedAt,
		HalfOpenInFlight:     cb.halfOpenInFlight,
	}
}

func (cb *CircuitBreaker) now() time.Time {
	if cb.nowFunc != nil {
		return cb.nowFunc()
	}
	return time.Now()
}

// NewHTTPR38Client constructs an HTTP client for optional R38 enrichment.
func NewHTTPR38Client(
	endpointURL, apiKey string,
	allowPrivateIPs bool,
	connectTimeout, syncTimeout time.Duration,
) *HTTPR38Client {
	if connectTimeout <= 0 {
		connectTimeout = DefaultConnectTimeout
	}
	if syncTimeout <= 0 {
		syncTimeout = DefaultSyncTimeout
	}

	return &HTTPR38Client{
		endpointURL:     strings.TrimSpace(endpointURL),
		apiKey:          strings.TrimSpace(apiKey),
		allowPrivateIPs: allowPrivateIPs,
		connectTimeout:  connectTimeout,
		syncTimeout:     syncTimeout,
	}
}

// Configured reports whether an R38 endpoint URL has been configured.
func (c *HTTPR38Client) Configured() bool {
	return c != nil && c.endpointURL != ""
}

// Enrich posts a structured report summary to the configured R38 endpoint and
// decodes the resulting [R38Enrichment].
func (c *HTTPR38Client) Enrich(
	ctx context.Context,
	logger *slog.Logger,
	base *AccessibilityReport,
	opts AnalysisOptions,
) (_ *R38Enrichment, err error) {
	if !c.Configured() {
		return nil, &ProviderUnavailableError{Reason: "r38 endpoint not configured"}
	}
	if base == nil {
		return nil, fmt.Errorf("base accessibility report is nil: %w", ErrInvalidSchema)
	}

	redactedURL := gotenberg.RedactURL(c.endpointURL)
	ctx, span := gotenberg.Tracer().Start(
		ctx,
		"pdf_ua_accessibility.r38.enrich",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(semconv.URLFull(redactedURL)),
	)
	defer func() {
		_ = gotenberg.SetSpanStatus(span, err, gotenberg.ClassifyError(err))
		span.End()
	}()

	if err = c.filterURL(ctx, logger, c.endpointURL); err != nil {
		return nil, err
	}

	summary := make([]r38FindingSummary, 0, len(base.Findings))
	for _, f := range base.Findings {
		summary = append(summary, r38FindingSummary{
			RuleID:   f.RuleID,
			Category: f.Category,
			Severity: f.Severity,
			Passed:   f.Passed,
		})
	}

	reqBody := r38EnrichRequest{
		SchemaVersion:   SchemaVersionV2,
		Profile:         base.Profile,
		PageCount:       base.PageCount,
		Language:        base.Language,
		Tagged:          base.Tagged,
		BaseScore:       base.Score,
		FindingsSummary: summary,
		Options: map[string]any{
			"check_contrast": opts.CheckContrast,
			"min_confidence": opts.MinConfidence,
		},
	}

	payload, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("marshal r38 enrichment request: %w", err)
	}

	httpClient := c.buildHTTPClient(c.syncTimeout)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpointURL, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("create r38 request to '%s': %w", redactedURL, gotenberg.RedactURLError(err))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Gotenberg-Version", gotenberg.Version)
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := httpClient.Do(req) //nolint:gosec // Outbound URL is validated and pinned via gotenberg.NewOutboundHttpClient.
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, context.Canceled
		}
		if errors.Is(err, ErrSSRFBlocked) || gotenberg.FilterRule(err) != "" {
			if logger != nil {
				gotenberg.LogOutboundRefusal(ctx, logger, "r38 outbound request blocked", c.endpointURL, err)
			}
			return nil, fmt.Errorf("r38 outbound request refused: %w", ErrSSRFBlocked)
		}
		return nil, &RetryableError{Err: fmt.Errorf("call r38 endpoint '%s': %w", redactedURL, gotenberg.RedactURLError(err))}
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, defaultMaxR38ResponseBytes))
		_ = resp.Body.Close()
	}()

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, defaultMaxR38ResponseBytes+1))
	if err != nil {
		return nil, &RetryableError{Err: fmt.Errorf("read r38 response from '%s': %w", redactedURL, err)}
	}
	if len(bodyBytes) > defaultMaxR38ResponseBytes {
		return nil, fmt.Errorf("r38 response from '%s' exceeds max size: %w", redactedURL, ErrInvalidSchema)
	}

	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError {
		return nil, &RetryableError{
			StatusCode: resp.StatusCode,
			Err:        fmt.Errorf("r38 endpoint '%s' returned status %d", redactedURL, resp.StatusCode),
		}
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("r38 endpoint '%s' returned non-2xx status %d", redactedURL, resp.StatusCode)
	}

	var enrichment R38Enrichment
	if err = json.Unmarshal(bodyBytes, &enrichment); err != nil {
		return nil, fmt.Errorf("decode r38 enrichment response: %w", err)
	}
	if err := validateProviderResult(&enrichment); err != nil {
		return nil, err
	}
	return &enrichment, nil
}

// A successful transport status alone does not establish that the router
// supplied structured analysis. Only count a usable response as healthy.
func validateProviderResult(result *R38Enrichment) error {
	if result == nil || strings.TrimSpace(result.ModelID) == "" || strings.TrimSpace(result.Summary) == "" {
		return fmt.Errorf("r38 requires model_id and summary: %w", ErrInvalidSchema)
	}
	return nil
}

// HealthCheck verifies connectivity to the configured R38 /healthz endpoint.
func (c *HTTPR38Client) HealthCheck(ctx context.Context) (err error) {
	if !c.Configured() {
		return nil
	}

	healthURL, err := deriveHealthzURL(c.endpointURL)
	if err != nil {
		return err
	}

	redactedURL := gotenberg.RedactURL(healthURL)
	ctx, span := gotenberg.Tracer().Start(
		ctx,
		"pdf_ua_accessibility.r38.health",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(semconv.URLFull(redactedURL)),
	)
	defer func() {
		_ = gotenberg.SetSpanStatus(span, err, gotenberg.ClassifyError(err))
		span.End()
	}()

	if err = c.filterURL(ctx, nil, healthURL); err != nil {
		return err
	}

	probeCtx, cancel := context.WithTimeout(ctx, c.connectTimeout)
	defer cancel()

	httpClient := c.buildHTTPClient(c.connectTimeout)
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, healthURL, nil)
	if err != nil {
		return fmt.Errorf("create r38 health request to '%s': %w", redactedURL, gotenberg.RedactURLError(err))
	}
	req.Header.Set("Gotenberg-Version", gotenberg.Version)
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := httpClient.Do(req) //nolint:gosec // Outbound URL is validated and pinned via gotenberg.NewOutboundHttpClient.
	if err != nil {
		if errors.Is(err, ErrSSRFBlocked) || gotenberg.FilterRule(err) != "" {
			return fmt.Errorf("r38 health check refused: %w", ErrSSRFBlocked)
		}
		return fmt.Errorf("probe r38 endpoint '%s': %w", redactedURL, gotenberg.RedactURLError(err))
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, defaultMaxWebhookResponseBytes))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("r38 health endpoint '%s' returned status %d", redactedURL, resp.StatusCode)
	}
	return nil
}

func (c *HTTPR38Client) filterURL(ctx context.Context, logger *slog.Logger, targetURL string) error {
	if err := rejectEmbeddedUserinfo(targetURL); err != nil {
		if logger != nil {
			gotenberg.LogOutboundRefusal(ctx, logger, "r38 endpoint URL rejected", targetURL, err)
		}
		return err
	}
	if err := gotenberg.RequireWebURL(targetURL); err != nil {
		if logger != nil {
			gotenberg.LogOutboundRefusal(ctx, logger, "r38 endpoint URL rejected", targetURL, err)
		}
		return fmt.Errorf("r38 endpoint URL is not permitted: %w", ErrSSRFBlocked)
	}
	deadline := time.Now().Add(c.connectTimeout)
	if err := gotenberg.FilterOutboundURL(
		ctx,
		targetURL,
		nil,
		nil,
		deadline,
		gotenberg.WithDenyPrivateIPs(!c.allowPrivateIPs),
	); err != nil {
		if logger != nil {
			gotenberg.LogOutboundRefusal(ctx, logger, "r38 endpoint URL blocked by outbound policy", targetURL, err)
		}
		return fmt.Errorf("r38 endpoint URL blocked: %w", ErrSSRFBlocked)
	}
	return nil
}

func (c *HTTPR38Client) buildHTTPClient(timeout time.Duration) *http.Client {
	client := gotenberg.NewOutboundHttpClient(
		timeout,
		nil,
		nil,
		false,
		gotenberg.WithDenyPrivateIPs(!c.allowPrivateIPs),
	)
	client.Transport = gotenberg.NewTracingTransport(client.Transport)
	wrapNoUserinfoRedirect(client)
	return client
}

// NewWebhookCallbackDispatcher constructs a signed webhook dispatcher with SSRF protection.
func NewWebhookCallbackDispatcher(secret string, allowPrivateIPs bool, timeout time.Duration) *WebhookCallbackDispatcher {
	if timeout <= 0 {
		timeout = DefaultSyncTimeout
	}

	return &WebhookCallbackDispatcher{
		secret:          secret,
		allowPrivateIPs: allowPrivateIPs,
		timeout:         timeout,
	}
}

// ValidateURL performs pre-flight web scheme and IP-filtering checks on rawURL.
func (d *WebhookCallbackDispatcher) ValidateURL(ctx context.Context, rawURL string) error {
	if strings.TrimSpace(rawURL) == "" {
		return nil
	}
	if strings.TrimSpace(d.secret) == "" {
		return fmt.Errorf("signed callbacks require a configured key: %w", ErrSSRFBlocked)
	}
	if err := rejectEmbeddedUserinfo(rawURL); err != nil {
		return err
	}
	if err := gotenberg.RequireWebURL(rawURL); err != nil {
		return fmt.Errorf("webhook URL is not permitted: %w", ErrSSRFBlocked)
	}
	deadline := time.Now().Add(DefaultConnectTimeout)
	if err := gotenberg.FilterOutboundURL(
		ctx,
		rawURL,
		nil,
		nil,
		deadline,
		gotenberg.WithDenyPrivateIPs(!d.allowPrivateIPs),
	); err != nil {
		return fmt.Errorf("webhook URL is not permitted: %w", ErrSSRFBlocked)
	}
	return nil
}

// Dispatch signs event with HMAC-SHA256 and delivers it to rawURL.
func (d *WebhookCallbackDispatcher) Dispatch(
	ctx context.Context,
	logger *slog.Logger,
	rawURL string,
	correlationID string,
	event CloudEvent,
) (statusCode int, err error) {
	redactedURL := gotenberg.RedactURL(rawURL)

	ctx, span := gotenberg.Tracer().Start(
		ctx,
		"pdf_ua_accessibility.webhook.dispatch",
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(semconv.URLFull(redactedURL)),
	)
	defer func() {
		_ = gotenberg.SetSpanStatus(span, err, gotenberg.ClassifyError(err))
		span.End()
	}()

	if err = d.ValidateURL(ctx, rawURL); err != nil {
		if logger != nil {
			gotenberg.LogOutboundRefusal(ctx, logger, "webhook callback URL blocked", rawURL, err)
		}
		return 0, err
	}

	body, err := json.Marshal(event)
	if err != nil {
		return 0, fmt.Errorf("marshal callback event: %w", err)
	}

	ts := time.Now().UTC().Unix()
	signature := SignCallbackPayload(d.secret, ts, body)

	deliveryCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), d.timeout)
	defer cancel()

	httpClient := gotenberg.NewOutboundHttpClient(
		d.timeout,
		nil,
		nil,
		false,
		gotenberg.WithDenyPrivateIPs(!d.allowPrivateIPs),
	)
	httpClient.Transport = gotenberg.NewTracingTransport(httpClient.Transport)
	wrapNoUserinfoRedirect(httpClient)

	req, err := http.NewRequestWithContext(deliveryCtx, http.MethodPost, rawURL, bytes.NewReader(body))
	if err != nil {
		return 0, fmt.Errorf("create callback request to '%s': %w", redactedURL, gotenberg.RedactURLError(err))
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Gotenberg")
	// Set security and correlation headers last so they cannot be overridden.
	req.Header.Set(CallbackSignatureHeader, signature)
	req.Header.Set(CallbackTimestampHeader, strconv.FormatInt(ts, 10))
	if correlationID != "" {
		req.Header.Set("Gotenberg-Trace", correlationID)
	}
	req.Header.Set("Gotenberg-Version", gotenberg.Version)

	resp, err := httpClient.Do(req) //nolint:gosec // Outbound URL is validated and pinned via gotenberg.NewOutboundHttpClient.
	if err != nil {
		if errors.Is(err, ErrSSRFBlocked) || gotenberg.FilterRule(err) != "" {
			if logger != nil {
				gotenberg.LogOutboundRefusal(deliveryCtx, logger, "webhook callback blocked at dial", rawURL, err)
			}
			return 0, fmt.Errorf("webhook callback blocked: %w", ErrSSRFBlocked)
		}
		return 0, fmt.Errorf("deliver callback to '%s': %w", redactedURL, gotenberg.RedactURLError(err))
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, defaultMaxWebhookResponseBytes))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode >= http.StatusBadRequest {
		return resp.StatusCode, fmt.Errorf("callback endpoint '%s' returned status %d", redactedURL, resp.StatusCode)
	}
	return resp.StatusCode, nil
}

// NewResilientAdapter builds a [ResilientAdapter] combining deterministic
// analysis, litho remediation, R38 enrichment, and webhook dispatch.
func NewResilientAdapter(
	r38 R38Client,
	dispatcher *WebhookCallbackDispatcher,
	enableFallback bool,
	syncTimeout time.Duration,
	logger *slog.Logger,
) *ResilientAdapter {
	if syncTimeout <= 0 {
		syncTimeout = DefaultSyncTimeout
	}
	if dispatcher == nil {
		dispatcher = NewWebhookCallbackDispatcher("", false, syncTimeout)
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	return &ResilientAdapter{
		r38:            r38,
		breaker:        NewCircuitBreaker(defaultBreakerFailureThreshold, defaultBreakerFailureWindow, defaultBreakerOpenTimeout),
		dispatcher:     dispatcher,
		enableFallback: enableFallback,
		syncTimeout:    syncTimeout,
		logger:         logger,
	}
}

// SyncTimeout returns the configured synchronous processing budget.
func (a *ResilientAdapter) SyncTimeout() time.Duration {
	if a == nil || a.syncTimeout <= 0 {
		return DefaultSyncTimeout
	}
	return a.syncTimeout
}

// CircuitBreaker returns the adapter's underlying [CircuitBreaker].
func (a *ResilientAdapter) CircuitBreaker() *CircuitBreaker {
	if a == nil {
		return nil
	}
	return a.breaker
}

// Dispatcher returns the adapter's [WebhookCallbackDispatcher].
func (a *ResilientAdapter) Dispatcher() *WebhookCallbackDispatcher {
	if a == nil {
		return nil
	}
	return a.dispatcher
}

// ValidateWebhookURL validates rawURL against the adapter's SSRF policy.
func (a *ResilientAdapter) ValidateWebhookURL(ctx context.Context, rawURL string) error {
	if a == nil || a.dispatcher == nil {
		return nil
	}
	return a.dispatcher.ValidateURL(ctx, rawURL)
}

// Analyze evaluates PDF/UA compliance, optionally remediates the PDF via litho,
// and optionally enriches findings through the R38 AI router with circuit
// breaking and deterministic offline fallback.
func (a *ResilientAdapter) Analyze(
	ctx context.Context,
	logger *slog.Logger,
	pdfBytes []byte,
	opts AnalysisOptions,
) (*AccessibilityReport, []byte, bool, error) {
	if logger == nil {
		logger = a.logger
	}

	base, err := AnalyzeDeterministicHeuristic(ctx, pdfBytes, opts, time.Now().UTC())
	if err != nil {
		return nil, nil, false, err
	}

	var remediatedBytes []byte
	if opts.Remediate {
		remediatedBytes = remediatePDFWithLitho(ctx, logger, pdfBytes, opts.Profile)
	}

	if !opts.UseR38Router {
		return base, remediatedBytes, false, nil
	}
	if a.r38 == nil || !a.r38.Configured() {
		if a.enableFallback {
			return base, remediatedBytes, true, nil
		}
		return nil, nil, false, &ProviderUnavailableError{Reason: "r38 endpoint not configured"}
	}

	if err := a.breaker.Allow(); err != nil {
		if a.enableFallback {
			return base, remediatedBytes, true, nil
		}
		return nil, nil, false, &ProviderUnavailableError{
			Err:    err,
			Reason: "r38 circuit breaker open",
		}
	}

	isHalfOpenProbe := a.breaker.State() == CircuitHalfOpen
	maxAttempts := defaultR38MaxAttempts
	if isHalfOpenProbe {
		maxAttempts = 1
	}

	backoffSchedule := []time.Duration{
		10 * time.Millisecond,
		20 * time.Millisecond,
		30 * time.Millisecond,
	}

	var lastErr error
	for attempt := range maxAttempts {
		enrichment, callErr := a.r38.Enrich(ctx, logger, base, opts)
		if callErr == nil {
			callErr = validateProviderResult(enrichment)
		}
		if callErr == nil {
			merged, mergeErr := mergeR38Enrichment(base, enrichment, pdfBytes)
			if mergeErr == nil {
				a.breaker.RecordSuccess()
				return merged, remediatedBytes, false, nil
			}
			callErr = mergeErr
		}

		if errors.Is(callErr, context.Canceled) || errors.Is(callErr, ErrSSRFBlocked) {
			a.breaker.ReleaseHalfOpen()
			return nil, nil, false, callErr
		}

		lastErr = callErr

		var retryableErr *RetryableError
		if isHalfOpenProbe || !errors.As(callErr, &retryableErr) || attempt >= maxAttempts-1 {
			break
		}

		delay := jitteredDuration(backoffSchedule[attempt])
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			a.breaker.ReleaseHalfOpen()
			return nil, nil, false, ctx.Err()
		case <-timer.C:
		}
	}

	// Record one failure per logical Analyze call (or immediately re-open a failed half-open probe).
	a.breaker.RecordFailure()

	if a.enableFallback {
		logger.WarnContext(ctx, "r38 enrichment unavailable, using deterministic heuristic fallback", slog.Any("error", lastErr))
		return base, remediatedBytes, true, nil
	}
	return nil, nil, false, &ProviderUnavailableError{
		Err:    lastErr,
		Reason: "r38 enrichment exhausted retries",
	}
}

// StartProbeLoop starts an idempotent background health probe loop for R38.
func (a *ResilientAdapter) StartProbeLoop(ctx context.Context) {
	if a == nil || a.r38 == nil || !a.r38.Configured() {
		return
	}

	a.mu.Lock()
	if a.probeStarted || a.closed {
		a.mu.Unlock()
		return
	}
	probeCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	a.probeCancel = cancel
	a.probeDone = done
	a.probeStarted = true
	a.mu.Unlock()

	go func() {
		defer close(done)
		ticker := time.NewTicker(defaultBreakerOpenTimeout)
		defer ticker.Stop()

		for {
			select {
			case <-probeCtx.Done():
				return
			case <-ticker.C:
				if a.breaker.State() == CircuitClosed {
					continue
				}
				if err := a.r38.HealthCheck(probeCtx); err == nil {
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

	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	a.closed = true
	cancel := a.probeCancel
	done := a.probeDone
	a.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func remediatePDFWithLitho(ctx context.Context, logger *slog.Logger, pdfBytes []byte, profile string) []byte {
	r, err := litho.Open(ctx, bytes.NewReader(pdfBytes), int64(len(pdfBytes)))
	if err != nil {
		if logger != nil {
			logger.DebugContext(ctx, "litho open skipped during remediation", slog.Any("error", err))
		}
		return nil
	}
	defer func() {
		_ = r.Close()
	}()

	w := litho.NewWriter(r)
	defer func() {
		_ = w.Close()
	}()

	w.AutoTag()

	targetProfile := models.PDFUA1
	if profile == "PDF/UA-2" {
		targetProfile = models.PDFUA2
	}

	if _, err = w.RemediatePDFUA(ctx, targetProfile, litho.WithSystemFonts()); err != nil {
		if logger != nil {
			logger.DebugContext(ctx, "litho pdf/ua remediation degraded gracefully", slog.Any("error", err))
		}
		return nil
	}

	var out bytes.Buffer
	if err = w.WriteTo(ctx, &out); err != nil {
		if logger != nil {
			logger.DebugContext(ctx, "litho write degraded gracefully", slog.Any("error", err))
		}
		return nil
	}
	if out.Len() == 0 {
		return nil
	}
	return out.Bytes()
}

func jitteredDuration(base time.Duration) time.Duration {
	if base <= 0 {
		return 0
	}
	maxJitter := base / 4
	if maxJitter <= 0 {
		return base
	}
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return base
	}
	n := binary.LittleEndian.Uint64(raw[:])
	jitter := time.Duration(n % uint64(maxJitter+1)) //nolint:gosec // maxJitter is positive and bounded by base/4.
	return base + jitter
}

func deriveHealthzURL(endpointURL string) (string, error) {
	if err := rejectEmbeddedUserinfo(endpointURL); err != nil {
		return "", err
	}
	parsed, err := url.Parse(endpointURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf("invalid r38 endpoint URL: %w", ErrSSRFBlocked)
	}
	healthURL := &url.URL{
		Scheme: parsed.Scheme,
		Host:   parsed.Host,
		Path:   "/healthz",
	}
	return healthURL.String(), nil
}

func rejectEmbeddedUserinfo(rawURL string) error {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid outbound URL: %w", ErrSSRFBlocked)
	}
	if parsed.User != nil {
		return fmt.Errorf("outbound URL must not contain embedded credentials: %w", ErrSSRFBlocked)
	}
	return nil
}

func wrapNoUserinfoRedirect(client *http.Client) {
	if client == nil {
		return
	}
	prev := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req != nil && req.URL != nil && req.URL.User != nil {
			return fmt.Errorf("redirect URL must not contain embedded credentials: %w", ErrSSRFBlocked)
		}
		if prev != nil {
			return prev(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
}

// Descriptor returns the Gotenberg [gotenberg.ModuleDescriptor] for [Module].
func (*Module) Descriptor() gotenberg.ModuleDescriptor {
	return gotenberg.ModuleDescriptor{
		ID: "pdf_ua_accessibility",
		FlagSet: func() *flag.FlagSet {
			fs := flag.NewFlagSet("pdf_ua_accessibility", flag.ExitOnError)
			fs.Bool("pdf-ua-accessibility-disable-routes", false, "Disable PDF/UA accessibility v2 routes")
			fs.String("pdf-ua-accessibility-state-file", "", "Optional path to persist PDF/UA accessibility state")
			fs.String("pdf-ua-accessibility-auth-mode", AuthModeLocalRBAC, "Authentication mode for PDF/UA accessibility routes (local-rbac, oidc, permissive-dev)")
			fs.String("pdf-ua-accessibility-rbac-tokens", "", "Comma-separated token:tenant_id:role entries for local RBAC")
			fs.Lookup("pdf-ua-accessibility-rbac-tokens").Annotations = map[string][]string{"sensitive": {"true"}}
			fs.String("pdf-ua-accessibility-r38-url", "", "Optional R38 AI router endpoint URL for accessibility enrichment")
			fs.String("pdf-ua-accessibility-r38-api-key", "", "Optional BYOK API key for the R38 AI router")
			fs.Lookup("pdf-ua-accessibility-r38-api-key").Annotations = map[string][]string{"sensitive": {"true"}}
			fs.String("pdf-ua-accessibility-callback-secret", "", "HMAC-SHA256 secret used to sign webhook callbacks")
			fs.Lookup("pdf-ua-accessibility-callback-secret").Annotations = map[string][]string{"sensitive": {"true"}}
			fs.Bool("pdf-ua-accessibility-enable-fallback", true, "Fall back to offline heuristic scoring when R38 is unavailable")
			fs.Bool("pdf-ua-accessibility-allow-private-ips", false, "Allow outbound R38 and webhook requests to private IP ranges")
			return fs
		}(),
		New: func() gotenberg.Module { return new(Module) },
	}
}

// Provision configures the PDF/UA accessibility module from parsed CLI flags.
func (m *Module) Provision(ctx *gotenberg.Context) error {
	flags := ctx.ParsedFlags()
	m.disableRoutes = flags.MustBool("pdf-ua-accessibility-disable-routes")
	m.stateFile = strings.TrimSpace(flags.MustString("pdf-ua-accessibility-state-file"))
	m.authMode = strings.TrimSpace(flags.MustString("pdf-ua-accessibility-auth-mode"))
	m.rbacTokens = flags.MustString("pdf-ua-accessibility-rbac-tokens")
	m.r38URL = strings.TrimSpace(flags.MustString("pdf-ua-accessibility-r38-url"))
	m.r38APIKey = strings.TrimSpace(flags.MustString("pdf-ua-accessibility-r38-api-key"))
	if flags.Lookup("webhook-disable") == nil || !flags.MustBool("webhook-disable") {
		m.callbackSecret = flags.MustString("pdf-ua-accessibility-callback-secret")
	}
	m.enableFallback = flags.MustBool("pdf-ua-accessibility-enable-fallback")
	m.allowPrivateIPs = flags.MustBool("pdf-ua-accessibility-allow-private-ips")

	m.logger = gotenberg.Logger(m)

	authPolicy, err := NewAuthPolicy(m.authMode, m.rbacTokens)
	if err != nil {
		return fmt.Errorf("configure --pdf-ua-accessibility-auth-mode / --pdf-ua-accessibility-rbac-tokens: %w", err)
	}

	store, err := NewStateStore(m.stateFile, m.logger)
	if err != nil {
		return fmt.Errorf("initialize --pdf-ua-accessibility-state-file: %w", err)
	}

	var r38Client R38Client
	if m.r38URL != "" {
		r38Client = NewHTTPR38Client(
			m.r38URL,
			m.r38APIKey,
			m.allowPrivateIPs,
			DefaultConnectTimeout,
			DefaultSyncTimeout,
		)
	}

	dispatcher := NewWebhookCallbackDispatcher(m.callbackSecret, m.allowPrivateIPs, DefaultSyncTimeout)
	m.adapter = NewResilientAdapter(r38Client, dispatcher, m.enableFallback, DefaultSyncTimeout, m.logger)
	m.service = NewService(m.adapter, store, NewEventBroker(EventBufferSize), authPolicy, m.logger)
	return nil
}

// Validate checks module configuration invariants after provisioning.
func (m *Module) Validate() error {
	switch m.authMode {
	case AuthModeLocalRBAC, AuthModeOIDC, AuthModePermissiveDev:
	default:
		return fmt.Errorf("invalid --pdf-ua-accessibility-auth-mode %q: must be local-rbac, oidc, or permissive-dev", m.authMode)
	}

	if m.stateFile != "" && hasPathTraversal(m.stateFile) {
		return fmt.Errorf("invalid --pdf-ua-accessibility-state-file: path traversal is not allowed")
	}

	if m.r38URL != "" {
		if err := rejectEmbeddedUserinfo(m.r38URL); err != nil {
			return fmt.Errorf("invalid --pdf-ua-accessibility-r38-url %q: %w", gotenberg.RedactURL(m.r38URL), err)
		}
		if err := gotenberg.RequireWebURL(m.r38URL); err != nil {
			return fmt.Errorf("invalid --pdf-ua-accessibility-r38-url %q: %w", gotenberg.RedactURL(m.r38URL), err)
		}
	}
	return nil
}

// Start launches background R38 probe monitoring when configured.
func (m *Module) Start() error {
	m.appCtx, m.cancel = context.WithCancel(context.Background())
	if m.adapter != nil {
		m.adapter.StartProbeLoop(m.appCtx)
	}
	return nil
}

// Stop shuts down background probes and drains in-flight asynchronous jobs.
func (m *Module) Stop(ctx context.Context) error {
	if m.cancel != nil {
		m.cancel()
	}
	if m.adapter != nil {
		m.adapter.Close()
	}
	if m.service != nil {
		return m.service.Shutdown(ctx)
	}
	return nil
}

// Report returns the module's startup summary fields.
func (m *Module) Report() gotenberg.Report {
	r38Status := "disabled"
	if m.r38URL != "" {
		r38Status = "configured"
	}

	return gotenberg.Report{
		Name: "PDF/UA Accessibility",
		Fields: []gotenberg.ReportField{
			{Key: "auth_mode", Value: m.authMode, Text: "auth " + m.authMode},
			{Key: "r38_router", Value: r38Status, Text: "r38 " + r38Status},
			{Key: "fallback_enabled", Value: m.enableFallback, Text: fmt.Sprintf("fallback %t", m.enableFallback)},
		},
	}
}

// Routes registers the five non-multipart PDF/UA accessibility v2 endpoints.
func (m *Module) Routes() ([]api.Route, error) {
	if m.disableRoutes {
		return nil, nil
	}

	return []api.Route{
		{
			Method:      http.MethodPost,
			Path:        apiBasePath,
			IsMultipart: false,
			Handler: func(c *echo.Context) error {
				return m.service.HandleCreate(c)
			},
		},
		{
			Method:      http.MethodGet,
			Path:        apiBasePath + "/:id",
			IsMultipart: false,
			Handler: func(c *echo.Context) error {
				return m.service.HandleGet(c)
			},
		},
		{
			Method:      http.MethodGet,
			Path:        apiBasePath + "/:id/report",
			IsMultipart: false,
			Handler: func(c *echo.Context) error {
				return m.service.HandleReport(c)
			},
		},
		{
			Method:      http.MethodGet,
			Path:        apiBasePath + "/:id/events",
			IsMultipart: false,
			Handler: func(c *echo.Context) error {
				return m.service.HandleEvents(c)
			},
		},
		{
			Method:      http.MethodGet,
			Path:        apiBasePath + "/:id/artifact",
			IsMultipart: false,
			Handler: func(c *echo.Context) error {
				return m.service.HandleArtifact(c)
			},
		},
	}, nil
}

// Checks returns the health checks for the PDF/UA accessibility module.
func (m *Module) Checks() ([]health.CheckerOption, error) {
	return []health.CheckerOption{
		health.WithCheck(health.Check{
			Name: "pdf_ua_accessibility",
			Check: func(_ context.Context) error {
				if m.service == nil || m.adapter == nil {
					return errors.New("pdf_ua_accessibility module is not initialized")
				}
				return nil
			},
		}),
	}, nil
}

// Ready reports immediate readiness once provisioned.
func (m *Module) Ready(_ context.Context) error {
	if m.service == nil || m.adapter == nil {
		return errors.New("pdf_ua_accessibility module is not initialized")
	}
	return nil
}

// AsyncCount returns the number of active asynchronous analysis jobs.
func (m *Module) AsyncCount() int64 {
	if m.service == nil {
		return 0
	}
	return m.service.ActiveAsyncJobs()
}
