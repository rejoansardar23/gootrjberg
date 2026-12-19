package grpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	flag "github.com/spf13/pflag"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	gogrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/gotenberg"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/modules/api"
)

// Module is the self-registering Gotenberg v9 module for R01-F07 gRPC streaming.
type Module struct {
	disableRoutes       bool
	authMode            string
	tenantTokens        string
	oidcIssuer          string
	oidcAudience        string
	stateDir            string
	allowPrivateTargets bool
	maxWorkers          int
	maxQueueDepth       int
	webhookSecret       string
	grpcListenAddr      string

	logger    *slog.Logger
	metrics   *StreamingMetrics
	deliverer *WebhookDeliverer
	service   *Service

	grpcMu     sync.Mutex
	grpcServer *gogrpc.Server
	grpcLn     net.Listener
}

// StreamingMetrics records OpenTelemetry counters, histograms, and atomic snapshots for gRPC streaming.
type StreamingMetrics struct {
	submittedCounter metric.Int64Counter
	deliveredCounter metric.Int64Counter
	fallbackCounter  metric.Int64Counter
	dlqCounter       metric.Int64Counter
	dispatchLagHist  metric.Int64Histogram

	submittedTotal atomic.Int64
	deliveredTotal atomic.Int64
	fallbackTotal  atomic.Int64
	dlqTotal       atomic.Int64
}

// WebhookDeliverer sends SSRF-validated CloudEvents 1.0 HTTP requests with OTel tracing and HMAC signing.
type WebhookDeliverer struct {
	client        *http.Client
	allowPrivate  bool
	defaultSecret string
	secretLookup  func(jobID string) string
	logger        *slog.Logger
}

// GRPCStreamingServer defines the native gRPC server-streaming service interface.
type GRPCStreamingServer interface {
	StreamJobs(req *SubmitStreamRequest, stream gogrpc.ServerStream) error
}

type nativeGRPCServer struct {
	service *Service
}

type jsonGRPCCodec struct{}

const (
	flagDisableRoutes       = "grpc-streaming-disable-routes"
	flagAuthMode            = "grpc-streaming-auth-mode"
	flagTenantTokens        = "grpc-streaming-tenant-tokens" //nolint:gosec // CLI flag name, not a credential.
	flagOIDCIssuer          = "grpc-streaming-oidc-issuer"
	flagOIDCAudience        = "grpc-streaming-oidc-audience"
	flagStateDir            = "grpc-streaming-state-dir"
	flagAllowPrivateTargets = "grpc-streaming-allow-private-targets"
	flagMaxWorkers          = "grpc-streaming-max-workers"
	flagMaxQueueDepth       = "grpc-streaming-max-queue-depth"
	flagWebhookSecret       = "grpc-streaming-webhook-secret" //nolint:gosec // CLI flag name, not a credential.
	flagGRPCListenAddr      = "grpc-streaming-grpc-listen-addr"

	cloudEventsContentType = "application/cloudevents+json"
	maxWebhookRedirects    = 5
	jsonGRPCCodecName      = "json"
)

var (
	// GRPCStreamingServiceDesc describes the native google.golang.org/grpc streaming service.
	GRPCStreamingServiceDesc = gogrpc.ServiceDesc{
		ServiceName: "gootrjberg.r01.v2.GRPCStreamingService",
		HandlerType: (*GRPCStreamingServer)(nil),
		Streams: []gogrpc.StreamDesc{
			{
				StreamName:    "StreamJobs",
				Handler:       streamJobsHandler,
				ServerStreams: true,
			},
		},
		Metadata: "grpc_streaming.proto",
	}

	// Interface guards.
	_ gotenberg.Module      = (*Module)(nil)
	_ gotenberg.Provisioner = (*Module)(nil)
	_ gotenberg.Validator   = (*Module)(nil)
	_ api.Router            = (*Module)(nil)
	_ gotenberg.App         = (*Module)(nil)
	_ gotenberg.Reporter    = (*Module)(nil)
	_ gotenberg.Debuggable  = (*Module)(nil)
)

func init() {
	gotenberg.MustRegisterModule(new(Module))
	encoding.RegisterCodec(jsonGRPCCodec{})
}

// Descriptor returns the Gotenberg v9 module descriptor and CLI flags for gRPC streaming.
func (m *Module) Descriptor() gotenberg.ModuleDescriptor {
	return gotenberg.ModuleDescriptor{
		ID: ModuleID,
		FlagSet: func() *flag.FlagSet {
			fs := flag.NewFlagSet(ModuleID, flag.ExitOnError)
			fs.Bool(flagDisableRoutes, false, "Disable gRPC streaming HTTP routes")
			fs.String(flagAuthMode, AuthModeLocalRBAC, "Authentication mode for gRPC streaming (local-rbac, oidc, permissive-dev)")
			fs.String(flagTenantTokens, "", "Comma-separated tenant=token bindings for local-rbac mode")
			fs.String(flagOIDCIssuer, "", "Expected OIDC issuer URL for oidc auth mode")
			fs.String(flagOIDCAudience, "", "Expected OIDC audience for oidc auth mode")
			fs.String(flagStateDir, "", "Optional directory for atomic 0o600 gRPC streaming state persistence")
			fs.Bool(flagAllowPrivateTargets, false, "Allow webhook targets pointing to private or loopback networks")
			fs.Int(flagMaxWorkers, MaxConcurrentDispatchesDefault, "Maximum concurrent dispatch workers for gRPC streaming")
			fs.Int(flagMaxQueueDepth, MaxQueueDepthDefault, "Maximum pending queue depth for the durable scheduler")
			fs.String(flagWebhookSecret, "", "Default HMAC-SHA256 secret for signing outbound CloudEvents webhooks")
			for _, name := range []string{flagTenantTokens, flagWebhookSecret} {
				fs.Lookup(name).Annotations = map[string][]string{"sensitive": {"true"}}
			}
			fs.String(flagGRPCListenAddr, "", "Optional TCP listen address for native google.golang.org/grpc streaming server")
			return fs
		}(),
		New: func() gotenberg.Module { return new(Module) },
	}
}

// Provision initializes module dependencies from parsed flags and the Gotenberg context.
func (m *Module) Provision(ctx *gotenberg.Context) error {
	flags := ctx.ParsedFlags()

	m.disableRoutes = flags.MustBool(flagDisableRoutes) || (flags.Lookup("webhook-disable") != nil && flags.MustBool("webhook-disable"))
	m.authMode = flags.MustString(flagAuthMode)
	m.tenantTokens = flags.MustString(flagTenantTokens)
	m.oidcIssuer = flags.MustString(flagOIDCIssuer)
	m.oidcAudience = flags.MustString(flagOIDCAudience)
	m.stateDir = flags.MustString(flagStateDir)
	m.allowPrivateTargets = flags.MustBool(flagAllowPrivateTargets)
	m.maxWorkers = flags.MustInt(flagMaxWorkers)
	m.maxQueueDepth = flags.MustInt(flagMaxQueueDepth)
	m.webhookSecret = flags.MustString(flagWebhookSecret)
	m.grpcListenAddr = flags.MustString(flagGRPCListenAddr)

	m.logger = gotenberg.Logger(m)
	m.metrics = NewStreamingMetrics(gotenberg.Meter())

	authPolicy, err := NewAuthPolicy(m.authMode, m.tenantTokens, m.oidcIssuer, m.oidcAudience)
	if err != nil {
		return fmt.Errorf("configure auth policy: %w", err)
	}

	if m.authMode == AuthModeOIDC {
		jwks := ""
		if flags.Lookup("api-oidc-jwks-url") != nil {
			jwks = flags.MustString("api-oidc-jwks-url")
		}
		verifier, err := api.NewOIDCVerifier(m.oidcIssuer, m.oidcAudience, jwks)
		if err != nil {
			return fmt.Errorf("configure streaming OIDC: %w", err)
		}
		authPolicy.OIDCVerifier = func(ctx context.Context, raw string) (string, error) {
			tok, err := verifier.Verify(ctx, raw)
			if err != nil || tok.Subject == "" {
				return "", ErrAuthRequired
			}
			var claims struct {
				TenantID string `json:"tenant_id"`
			}
			if err := tok.Claims(&claims); err != nil || claims.TenantID == "" {
				return "", ErrAuthRequired
			}
			return claims.TenantID, nil
		}
	}
	store, err := NewStateStore(m.stateDir)
	if err != nil {
		return fmt.Errorf("initialize state store: %w", err)
	}

	broker := NewEventBroker(EventBufferSize)

	var svc *Service
	deliverer := NewWebhookDeliverer(
		m.allowPrivateTargets,
		m.webhookSecret,
		func(jobID string) string {
			if svc == nil {
				return ""
			}
			return svc.LookupWebhookSecret(jobID)
		},
		m.logger,
	)

	breakers := NewTargetBreakerRegistry(
		CircuitBreakerFailureThreshold,
		CircuitBreakerOpenWindow,
		CircuitBreakerProbeWindow,
		deliverer.ProbeHealthz,
	)

	dispatcher := NewResilientDispatcher(DispatcherConfig{
		Deliver:        deliverer.Deliver,
		Breakers:       breakers,
		MaxRetries:     MaxRetries,
		BaseBackoff:    RetryBaseBackoff,
		MaxBackoff:     RetryMaxBackoff,
		AttemptTimeout: AttemptTimeout,
		FallbackBudget: OfflineFallbackBudget,
		OnUpdate: func(rec *StateRecord) {
			if svc != nil {
				svc.OnRecordUpdated(rec)
			}
		},
	})

	scheduler := NewDurableScheduler(SchedulerConfig{
		WorkerCount:   m.maxWorkers,
		MaxQueueDepth: m.maxQueueDepth,
		Dispatcher:    dispatcher,
		Breakers:      breakers,
	})

	svc, err = NewService(ServiceConfig{
		Auth:                authPolicy,
		Store:               store,
		Broker:              broker,
		Scheduler:           scheduler,
		Dispatcher:          dispatcher,
		Breakers:            breakers,
		AllowPrivateTargets: m.allowPrivateTargets,
		Logger:              m.logger,
		Metrics:             m.metrics,
	})
	if err != nil {
		return fmt.Errorf("initialize gRPC streaming service: %w", err)
	}

	m.deliverer = deliverer
	m.service = svc

	return nil
}

// Validate checks provisioned flag values before startup.
func (m *Module) Validate() error {
	var err error
	if m.grpcListenAddr != "" {
		host, _, splitErr := net.SplitHostPort(m.grpcListenAddr)
		if splitErr != nil || !net.ParseIP(host).IsLoopback() || m.authMode == AuthModePermissiveDev {
			err = errors.Join(err, errors.New("native streaming requires a loopback address and authenticated access"))
		}
	}

	switch strings.TrimSpace(m.authMode) {
	case AuthModeLocalRBAC, AuthModeOIDC, AuthModePermissiveDev:
	default:
		err = errors.Join(err, fmt.Errorf("--%s must be %s, %s, or %s", flagAuthMode, AuthModeLocalRBAC, AuthModeOIDC, AuthModePermissiveDev))
	}

	if m.maxWorkers <= 0 {
		err = errors.Join(err, fmt.Errorf("--%s must be greater than 0, got %d", flagMaxWorkers, m.maxWorkers))
	}

	if m.maxQueueDepth <= 0 {
		err = errors.Join(err, fmt.Errorf("--%s must be greater than 0, got %d", flagMaxQueueDepth, m.maxQueueDepth))
	}

	if m.stateDir != "" && HasPathTraversal(m.stateDir) {
		err = errors.Join(err, fmt.Errorf("--%s must not contain path traversal", flagStateDir))
	}

	return err
}

// Routes returns the 7 unique-path HTTP routes for gRPC streaming unless disabled.
func (m *Module) Routes() ([]api.Route, error) {
	if m.disableRoutes || m.service == nil {
		return nil, nil
	}

	return []api.Route{
		{
			Method:  http.MethodPost,
			Path:    RouteBase,
			Handler: m.service.HandleSubmit,
		},
		{
			Method:  http.MethodGet,
			Path:    RouteJobByID,
			Handler: m.service.HandleGetJob,
		},
		{
			Method:  http.MethodGet,
			Path:    RouteJobEvents,
			Handler: m.service.HandleStreamEvents,
		},
		{
			Method:  http.MethodPost,
			Path:    RouteJobCancel,
			Handler: m.service.HandleCancelJob,
		},
		{
			Method:  http.MethodPost,
			Path:    RouteJobReplay,
			Handler: m.service.HandleReplayJob,
		},
		{
			Method:  http.MethodGet,
			Path:    RouteDLQ,
			Handler: m.service.HandleListDLQ,
		},
		{
			Method:  http.MethodPost,
			Path:    RouteStream,
			Handler: m.service.HandleGRPCStream,
		},
	}, nil
}

// Start launches the durable scheduler, recovers pending records, and optionally starts the native gRPC listener.
func (m *Module) Start() error {
	if m.disableRoutes {
		return nil
	}
	if m.service == nil {
		return errors.New("gRPC streaming module is not provisioned")
	}

	if m.service.scheduler != nil {
		m.service.scheduler.Start()
	}

	if err := m.service.RecoverPending(); err != nil {
		return fmt.Errorf("recover pending gRPC streaming jobs: %w", err)
	}

	if strings.TrimSpace(m.grpcListenAddr) != "" {
		ln, err := net.Listen("tcp", m.grpcListenAddr)
		if err != nil {
			return fmt.Errorf("listen native gRPC server on %q: %w", m.grpcListenAddr, err)
		}

		srv := gogrpc.NewServer(gogrpc.MaxRecvMsgSize(MaxPayloadBytes+maxRequestBodyOverhead), gogrpc.StreamInterceptor(m.service.authorizeStream))
		RegisterGRPCStreamingServer(srv, &nativeGRPCServer{service: m.service})

		m.grpcMu.Lock()
		m.grpcLn = ln
		m.grpcServer = srv
		m.grpcMu.Unlock()

		go func() {
			if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, gogrpc.ErrServerStopped) {
				m.logger.ErrorContext(context.Background(), "native gRPC server stopped with error",
					slog.String("error", serveErr.Error()),
				)
			}
		}()
	}

	return nil
}

// StartupMessage returns a human-readable summary of the gRPC streaming module configuration.
func (m *Module) StartupMessage() string {
	return fmt.Sprintf("gRPC streaming ready (auth=%s, workers=%d, queue=%d)", m.authMode, m.maxWorkers, m.maxQueueDepth)
}

// Stop gracefully stops the optional native gRPC listener and drains the streaming service.
func (m *Module) Stop(ctx context.Context) error {
	m.grpcMu.Lock()
	srv := m.grpcServer
	m.grpcServer = nil
	m.grpcLn = nil
	m.grpcMu.Unlock()

	if srv != nil {
		stopped := make(chan struct{})
		go func() {
			srv.GracefulStop()
			close(stopped)
		}()

		select {
		case <-stopped:
		case <-ctx.Done():
			srv.Stop()
		}
	}

	if m.service != nil {
		if err := m.service.Close(ctx); err != nil {
			return fmt.Errorf("close gRPC streaming service: %w", err)
		}
	}

	return nil
}

// Report returns the module's startup summary fields.
func (m *Module) Report() gotenberg.Report {
	fields := []gotenberg.ReportField{
		{Key: "auth_mode", Value: m.authMode},
		{Key: "max_workers", Value: m.maxWorkers},
		{Key: "max_queue_depth", Value: m.maxQueueDepth},
		{Key: "routes_disabled", Value: m.disableRoutes},
	}
	if m.grpcListenAddr != "" {
		fields = append(fields, gotenberg.ReportField{Key: "grpc_listen_addr", Value: m.grpcListenAddr})
	}
	return gotenberg.Report{
		Name:   "gRPC Streaming",
		Fields: fields,
	}
}

// Debug returns non-sensitive runtime configuration for the Gotenberg debug endpoint.
func (m *Module) Debug() map[string]any {
	return map[string]any{
		"disable_routes":        m.disableRoutes,
		"auth_mode":             m.authMode,
		"oidc_issuer":           m.oidcIssuer,
		"oidc_audience":         m.oidcAudience,
		"allow_private_targets": m.allowPrivateTargets,
		"max_workers":           m.maxWorkers,
		"max_queue_depth":       m.maxQueueDepth,
		"grpc_listen_addr":      m.grpcListenAddr,
	}
}

// Service returns the provisioned [Service] instance for testing or direct integration.
func (m *Module) Service() *Service {
	return m.service
}

// GRPCAddr returns the bound TCP address of the optional native gRPC listener, or empty if not started.
func (m *Module) GRPCAddr() string {
	m.grpcMu.Lock()
	defer m.grpcMu.Unlock()
	if m.grpcLn == nil {
		return ""
	}
	return m.grpcLn.Addr().String()
}

// NewStreamingMetrics creates OpenTelemetry instruments on meter for gRPC streaming observability.
func NewStreamingMetrics(meter metric.Meter) *StreamingMetrics {
	sm := &StreamingMetrics{}
	if meter == nil {
		return sm
	}

	sm.submittedCounter, _ = meter.Int64Counter(
		"gotenberg.grpc_streaming.submitted",
		metric.WithDescription("Total gRPC streaming jobs submitted."),
	)
	sm.deliveredCounter, _ = meter.Int64Counter(
		"gotenberg.grpc_streaming.delivered",
		metric.WithDescription("Total gRPC streaming jobs delivered to downstream targets."),
	)
	sm.fallbackCounter, _ = meter.Int64Counter(
		"gotenberg.grpc_streaming.fallback",
		metric.WithDescription("Total gRPC streaming jobs served via offline fallback receipts."),
	)
	sm.dlqCounter, _ = meter.Int64Counter(
		"gotenberg.grpc_streaming.dlq",
		metric.WithDescription("Total gRPC streaming jobs moved to the dead-letter queue."),
	)
	sm.dispatchLagHist, _ = meter.Int64Histogram(
		"gotenberg.grpc_streaming.dispatch_lag_ms",
		metric.WithDescription("Scheduler dispatch lag in milliseconds."),
		metric.WithUnit("ms"),
	)

	return sm
}

// IncSubmitted increments the submitted job counter.
func (sm *StreamingMetrics) IncSubmitted(ctx context.Context) {
	if sm == nil {
		return
	}
	sm.submittedTotal.Add(1)
	if sm.submittedCounter != nil {
		sm.submittedCounter.Add(ctx, 1)
	}
}

// IncDelivered increments the delivered job counter.
func (sm *StreamingMetrics) IncDelivered(ctx context.Context) {
	if sm == nil {
		return
	}
	sm.deliveredTotal.Add(1)
	if sm.deliveredCounter != nil {
		sm.deliveredCounter.Add(ctx, 1)
	}
}

// IncFallback increments the offline fallback job counter.
func (sm *StreamingMetrics) IncFallback(ctx context.Context) {
	if sm == nil {
		return
	}
	sm.fallbackTotal.Add(1)
	if sm.fallbackCounter != nil {
		sm.fallbackCounter.Add(ctx, 1)
	}
}

// IncDLQ increments the dead-lettered job counter.
func (sm *StreamingMetrics) IncDLQ(ctx context.Context) {
	if sm == nil {
		return
	}
	sm.dlqTotal.Add(1)
	if sm.dlqCounter != nil {
		sm.dlqCounter.Add(ctx, 1)
	}
}

// RecordDispatchLag records a scheduler dispatch lag observation in milliseconds.
func (sm *StreamingMetrics) RecordDispatchLag(ctx context.Context, lagMs int64) {
	if sm == nil || lagMs < 0 {
		return
	}
	if sm.dispatchLagHist != nil {
		sm.dispatchLagHist.Record(ctx, lagMs)
	}
}

// NewWebhookDeliverer creates an SSRF-hardened, OTel-traced CloudEvents 1.0 HTTP deliverer.
func NewWebhookDeliverer(
	allowPrivate bool,
	defaultSecret string,
	secretLookup func(jobID string) string,
	logger *slog.Logger,
) *WebhookDeliverer {
	if logger == nil {
		logger = slog.Default()
	}

	// Use the same pinned, proxy-free dial path for delivery and probes.
	client := gotenberg.NewOutboundHttpClient(MediaPDFTimeout, nil, nil, false, gotenberg.WithDenyPrivateIPs(!allowPrivate))
	client.Transport = gotenberg.NewTracingTransport(client.Transport)
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxWebhookRedirects {
			return fmt.Errorf("%w: too many redirects", ErrSSRFBlocked)
		}
		if _, err := ValidateWebhookTargetURL(req.URL.String(), allowPrivate); err != nil {
			return fmt.Errorf("invalid redirect: %w", err)
		}
		if len(via) > 0 && (req.URL.Scheme != via[0].URL.Scheme || !strings.EqualFold(req.URL.Host, via[0].URL.Host) || req.Method != via[0].Method) {
			return fmt.Errorf("%w: refusing cross-origin or method-changing redirect", ErrSSRFBlocked)
		}
		return nil
	}
	return &WebhookDeliverer{
		client:        client,
		allowPrivate:  allowPrivate,
		defaultSecret: defaultSecret,
		secretLookup:  secretLookup,
		logger:        logger,
	}
}

// Deliver posts a CloudEvents 1.0 payload to rec.TargetURL after re-validating SSRF rules.
func (d *WebhookDeliverer) Deliver(
	ctx context.Context,
	rec *StateRecord,
	event CloudEvent,
) (int, bool, error) {
	if rec == nil {
		return 0, false, fmt.Errorf("%w: state record is nil", ErrValidation)
	}

	redactedTarget := gotenberg.RedactURL(rec.TargetURL)
	if _, err := ValidateWebhookTargetURL(rec.TargetURL, d.allowPrivate); err != nil {
		d.logger.WarnContext(ctx, "blocked outbound webhook delivery due to SSRF policy",
			slog.String("job_id", rec.ID),
			slog.String("target_url", redactedTarget),
		)
		return 0, false, fmt.Errorf("validate webhook target %s: %w", redactedTarget, err)
	}

	ctx, span := gotenberg.Tracer().Start(ctx, "grpc_streaming.deliver",
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(
			attribute.String("url.full", redactedTarget),
			attribute.String("gotenberg.grpc_streaming.job_id", rec.ID),
		),
	)
	defer span.End()

	body, err := json.Marshal(event)
	if err != nil {
		return 0, false, fmt.Errorf("marshal CloudEvent: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rec.TargetURL, bytes.NewReader(body))
	if err != nil {
		return 0, false, fmt.Errorf("build webhook request for %s: %w", redactedTarget, gotenberg.RedactURLError(err))
	}

	req.Header.Set("Content-Type", cloudEventsContentType)
	req.Header.Set("ce-specversion", CloudEventsSpecVersion)
	req.Header.Set("ce-type", CloudEventType)
	req.Header.Set("ce-source", CloudEventSource)
	req.Header.Set("ce-id", event.ID)
	// Receivers can deduplicate transport retries and recovery after restart.
	req.Header.Set(HeaderIdempotencyKey, rec.ID)
	req.Header.Set("ce-subject", event.Subject)

	secret := d.defaultSecret
	if d.secretLookup != nil {
		if perReq := d.secretLookup(rec.ID); perReq != "" {
			secret = perReq
		}
	}
	if secret != "" {
		req.Header.Set(HeaderWebhookSignature, SignCloudEventPayload(secret, body))
	}

	resp, err := d.client.Do(req) //nolint:gosec // Target URL and redirect hops are validated via ValidateWebhookTargetURL.
	if err != nil {
		safeErr := gotenberg.RedactURLError(err)
		if errors.Is(err, ErrSSRFBlocked) {
			return 0, false, safeErr
		}
		return 0, true, fmt.Errorf("deliver webhook to %s: %w", redactedTarget, safeErr)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp.StatusCode, false, nil
	}

	retryable := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError
	return resp.StatusCode, retryable, fmt.Errorf("%w: target %s returned HTTP %d", ErrProviderUnavailable, redactedTarget, resp.StatusCode)
}

// ProbeHealthz performs an SSRF-validated GET health probe for the circuit breaker registry.
func (d *WebhookDeliverer) ProbeHealthz(ctx context.Context, healthzURL string) error {
	redactedURL := gotenberg.RedactURL(healthzURL)
	if _, err := ValidateWebhookTargetURL(healthzURL, d.allowPrivate); err != nil {
		return fmt.Errorf("validate healthz URL %s: %w", redactedURL, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthzURL, http.NoBody)
	if err != nil {
		return fmt.Errorf("build healthz probe for %s: %w", redactedURL, gotenberg.RedactURLError(err))
	}

	resp, err := d.client.Do(req) //nolint:gosec // Healthz URL and redirects are validated via ValidateWebhookTargetURL.
	if err != nil {
		return fmt.Errorf("probe healthz %s: %w", redactedURL, gotenberg.RedactURLError(err))
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("%w: healthz probe %s returned HTTP %d", ErrProviderUnavailable, redactedURL, resp.StatusCode)
	}

	return nil
}

// RegisterGRPCStreamingServer registers srv on a native google.golang.org/grpc server.
func RegisterGRPCStreamingServer(s *gogrpc.Server, srv GRPCStreamingServer) {
	if s == nil || srv == nil {
		return
	}
	s.RegisterService(&GRPCStreamingServiceDesc, srv)
}

func (n *nativeGRPCServer) StreamJobs(req *SubmitStreamRequest, stream gogrpc.ServerStream) error {
	if n == nil || n.service == nil {
		return status.Error(codes.Unavailable, "gRPC streaming service is unavailable")
	}

	tenant, ok := stream.Context().Value(streamTenantKey{}).(string)
	if !ok || tenant == "" {
		return status.Error(codes.Unauthenticated, "missing authenticated stream tenant")
	}
	if req.TenantID != "" && req.TenantID != tenant {
		return status.Error(codes.PermissionDenied, "tenant mismatch")
	}
	if _, err := req.NormalizeAndValidate(tenant, n.service.allowPrivateTargets); err != nil {
		return status.Errorf(codes.InvalidArgument, "invalid stream request: %v", err)
	}

	digest, _, err := CanonicalRequestDigest(req)
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "digest stream request: %v", err)
	}

	streamID, err := generateJobID()
	if err != nil {
		return status.Errorf(codes.Internal, "generate stream ID: %v", err)
	}

	frames, _ := n.service.streamFrames(streamID, req, digest, n.service.now().UTC())
	for _, frame := range frames {
		if err := stream.SendMsg(&frame); err != nil {
			return fmt.Errorf("send gRPC stream frame: %w", err)
		}
	}

	return nil
}

func streamJobsHandler(srv any, stream gogrpc.ServerStream) error {
	req := new(SubmitStreamRequest)
	if err := stream.RecvMsg(req); err != nil {
		return fmt.Errorf("receive gRPC stream request: %w", err)
	}
	return srv.(GRPCStreamingServer).StreamJobs(req, stream)
}

func (jsonGRPCCodec) Marshal(v any) ([]byte, error) {
	return json.Marshal(v)
}

func (jsonGRPCCodec) Unmarshal(data []byte, v any) error {
	return json.Unmarshal(data, v)
}

func (jsonGRPCCodec) Name() string {
	return jsonGRPCCodecName
}

type (
	streamTenantKey struct{}
	verifiedStream  struct {
		gogrpc.ServerStream
		ctx context.Context
	}
)

func (v *verifiedStream) Context() context.Context { return v.ctx }

func (s *Service) authorizeStream(srv any, stream gogrpc.ServerStream, _ *gogrpc.StreamServerInfo, handle gogrpc.StreamHandler) error {
	ctx := stream.Context()
	req := (&http.Request{Header: make(http.Header)}).WithContext(ctx)
	for _, name := range []string{"authorization", "x-tenant-id"} {
		vals := metadata.ValueFromIncomingContext(ctx, name)
		if len(vals) > 1 {
			return status.Error(codes.Unauthenticated, "ambiguous stream metadata")
		}
		if len(vals) == 1 {
			req.Header.Set(name, vals[0])
		}
	}
	tenant, err := s.auth.Authenticate(req)
	if errors.Is(err, ErrForbidden) {
		return status.Error(codes.PermissionDenied, "tenant mismatch")
	}
	if err != nil || s.auth.Mode == AuthModePermissiveDev {
		return status.Error(codes.Unauthenticated, "missing or invalid credentials")
	}
	return handle(srv, &verifiedStream{ServerStream: stream, ctx: context.WithValue(ctx, streamTenantKey{}, tenant)})
}
