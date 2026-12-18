package signed

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexliesenfeld/health"
	"github.com/labstack/echo/v5"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/gotenberg"
)

func TestMain(m *testing.M) {
	shutdown, err := gotenberg.StartTelemetry(gotenberg.TelemetryConfig{
		ServiceName:     "gootrjberg-signed-test",
		ServiceVersion:  "test",
		LogLevel:        gotenberg.ErrorLoggingLevel,
		LogStdFormat:    gotenberg.JsonLoggingFormat,
		LogStdLevelCase: gotenberg.LowerLevelCase,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "StartTelemetry: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	_ = shutdown(context.Background())
	os.Exit(code)
}

type stubTransport struct {
	mu           sync.Mutex
	deliverFn    func(ctx context.Context, req *PipelineRequest, keyID, sig string, ts int64, corrID string) (int, error)
	healthFn     func(ctx context.Context) error
	deliverCalls int
	healthCalls  int
}

func (s *stubTransport) Deliver(
	ctx context.Context,
	_ *slog.Logger,
	req *PipelineRequest,
	keyID, signature string,
	timestamp int64,
	correlationID string,
) (int, error) {
	s.mu.Lock()
	s.deliverCalls++
	fn := s.deliverFn
	s.mu.Unlock()
	if fn == nil {
		return http.StatusOK, nil
	}
	return fn(ctx, req, keyID, signature, timestamp, correlationID)
}

func (s *stubTransport) HealthCheck(ctx context.Context) error {
	s.mu.Lock()
	s.healthCalls++
	fn := s.healthFn
	s.mu.Unlock()
	if fn == nil {
		return nil
	}
	return fn(ctx)
}

func (s *stubTransport) calls() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.deliverCalls, s.healthCalls
}

type testHarness struct {
	srv    *httptest.Server
	svc    *Service
	store  *StateStore
	signer *HMACSigner
	hub    *WSHub
}

func newTestServer(
	t *testing.T,
	auth *AuthPolicy,
	transport WebhookTransport,
	enableFallback bool,
	maxWSSessions int,
	stateFile string,
) testHarness {
	t.Helper()

	signer, err := NewHMACSigner("k-primary", "super-secret-primary", map[string]string{
		"k-rotated": "super-secret-rotated",
	}, DefaultReplayWindow)
	if err != nil {
		t.Fatalf("NewHMACSigner: %v", err)
	}

	store, err := NewStateStore(stateFile, 100)
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}

	if transport == nil {
		transport = NewOutboundWebhookTransport(nil, nil, true, false, DefaultConnectTimeout, DefaultSyncTimeout)
	}
	adapter := NewResilientAdapter(transport, signer, enableFallback)
	hub := NewWSHub(maxWSSessions)
	svc := NewService(store, adapter, signer, hub, auth, slog.New(slog.DiscardHandler))

	e := echo.New()
	e.POST(signedWebhookPipelinesBasePath, svc.HandleCreate)
	e.GET(signedWebhookPipelinesBasePath+"/:id", svc.HandleGet)
	e.GET(signedWebhookPipelinesBasePath+"/:id/snapshot", svc.HandleSnapshot)
	e.GET(signedWebhookPipelinesBasePath+"/:id/deltas", svc.HandleDeltas)
	e.GET(signedWebhookPipelinesBasePath+"/:id/ws", svc.HandleWebSocket)

	srv := httptest.NewServer(e)
	t.Cleanup(func() {
		svc.Close(context.Background())
		adapter.Close()
		srv.Close()
	})

	return testHarness{srv: srv, svc: svc, store: store, signer: signer, hub: hub}
}

func TestPipelineRequestNormalizeAndValidate(t *testing.T) {
	t.Parallel()

	t.Run("nil request", func(t *testing.T) {
		t.Parallel()
		var req *PipelineRequest
		if err := req.NormalizeAndValidate(); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("expected ErrInvalidSchema, got %v", err)
		}
	})

	t.Run("defaults and valid request", func(t *testing.T) {
		t.Parallel()
		req := &PipelineRequest{
			WebhookURL:   "  https://hooks.example.com/events  ",
			EventPayload: json.RawMessage(`  {"event":"pdf.ready","pages":3}  `),
			ExtraHeaders: map[string]string{"X-Custom-Header": "val-1"},
			Metadata:     map[string]string{"env": "prod"},
		}
		if err := req.NormalizeAndValidate(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if req.SchemaVersion != SchemaVersionV2 {
			t.Fatalf("expected default schema %q, got %q", SchemaVersionV2, req.SchemaVersion)
		}
		if req.Method != http.MethodPost {
			t.Fatalf("expected default method POST, got %q", req.Method)
		}
		if req.NodeID != defaultNodeID {
			t.Fatalf("expected default node_id %q, got %q", defaultNodeID, req.NodeID)
		}
		if req.WebhookURL != "https://hooks.example.com/events" {
			t.Fatalf("unexpected trimmed webhook URL: %q", req.WebhookURL)
		}
	})

	t.Run("valid PUT and PATCH methods with explicit fields", func(t *testing.T) {
		t.Parallel()
		for _, m := range []string{"put", "PATCH"} {
			req := &PipelineRequest{
				SchemaVersion: SchemaVersionV2,
				WebhookURL:    "https://hooks.example.com/v2",
				Method:        m,
				KeyID:         "k1",
				NodeID:        "node-a",
				EventPayload:  json.RawMessage(`{"ok":true}`),
			}
			if err := req.NormalizeAndValidate(); err != nil {
				t.Fatalf("method %q failed: %v", m, err)
			}
			if req.Method != strings.ToUpper(m) {
				t.Fatalf("expected upper method, got %q", req.Method)
			}
		}
	})

	oversizedPayload := make([]byte, MaxPayloadBytes/2+20)
	oversizedPayload[0] = '"'
	for i := 1; i < len(oversizedPayload)-1; i++ {
		oversizedPayload[i] = 'a'
	}
	oversizedPayload[len(oversizedPayload)-1] = '"'

	tooManyHeaders := make(map[string]string, MaxExtraHeaders+1)
	for i := range MaxExtraHeaders + 1 {
		tooManyHeaders[fmt.Sprintf("X-Hdr-%d", i)] = "v"
	}

	tooManyMetadata := make(map[string]string, maxMetadataEntries+1)
	for i := range maxMetadataEntries + 1 {
		tooManyMetadata[fmt.Sprintf("k%d", i)] = "v"
	}

	cases := []struct {
		name    string
		req     PipelineRequest
		wantErr error
	}{
		{
			name: "unsupported schema",
			req: PipelineRequest{
				SchemaVersion: "2025-01-v1",
				WebhookURL:    "https://hooks.example.com/hook",
				EventPayload:  json.RawMessage(`{}`),
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "unsupported method",
			req: PipelineRequest{
				WebhookURL:   "https://hooks.example.com/hook",
				Method:       "DELETE",
				EventPayload: json.RawMessage(`{}`),
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "invalid node_id traversal",
			req: PipelineRequest{
				WebhookURL:   "https://hooks.example.com/hook",
				NodeID:       "node..evil",
				EventPayload: json.RawMessage(`{}`),
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "invalid key_id",
			req: PipelineRequest{
				WebhookURL:   "https://hooks.example.com/hook",
				KeyID:        "bad key!",
				EventPayload: json.RawMessage(`{}`),
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "empty webhook url",
			req: PipelineRequest{
				WebhookURL:   "",
				EventPayload: json.RawMessage(`{}`),
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "too long webhook url",
			req: PipelineRequest{
				WebhookURL:   "https://hooks.example.com/" + strings.Repeat("a", maxWebhookURLLen),
				EventPayload: json.RawMessage(`{}`),
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "crlf in webhook url",
			req: PipelineRequest{
				WebhookURL:   "https://hooks.example.com/hook\r\nX-Injected: 1",
				EventPayload: json.RawMessage(`{}`),
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "non-http scheme",
			req: PipelineRequest{
				WebhookURL:   "ftp://hooks.example.com/hook",
				EventPayload: json.RawMessage(`{}`),
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "embedded URL userinfo blocked as SSRF",
			req: PipelineRequest{
				WebhookURL:   "https://user:pass@example.com/hook", // #nosec G101 -- Synthetic SSRF test fixture.
				EventPayload: json.RawMessage(`{}`),
			},
			wantErr: ErrSSRFBlocked,
		},
		{
			name: "missing host in URL",
			req: PipelineRequest{
				WebhookURL:   "https:///path-only",
				EventPayload: json.RawMessage(`{}`),
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "empty payload",
			req: PipelineRequest{
				WebhookURL:   "https://hooks.example.com/hook",
				EventPayload: json.RawMessage(`   `),
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "invalid JSON payload",
			req: PipelineRequest{
				WebhookURL:   "https://hooks.example.com/hook",
				EventPayload: json.RawMessage(`{"broken":`),
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "oversized payload",
			req: PipelineRequest{
				WebhookURL:   "https://hooks.example.com/hook",
				EventPayload: json.RawMessage(oversizedPayload),
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "reserved header X-Gootrjberg-Signature",
			req: PipelineRequest{
				WebhookURL:   "https://hooks.example.com/hook",
				EventPayload: json.RawMessage(`{}`),
				ExtraHeaders: map[string]string{"X-Gootrjberg-Signature": "v1=fake"},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "reserved header Gotenberg-Version",
			req: PipelineRequest{
				WebhookURL:   "https://hooks.example.com/hook",
				EventPayload: json.RawMessage(`{}`),
				ExtraHeaders: map[string]string{"Gotenberg-Version": "9.0.0"},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "reserved header Authorization",
			req: PipelineRequest{
				WebhookURL:   "https://hooks.example.com/hook",
				EventPayload: json.RawMessage(`{}`),
				ExtraHeaders: map[string]string{"Authorization": "Bearer evil"},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "reserved header Host",
			req: PipelineRequest{
				WebhookURL:   "https://hooks.example.com/hook",
				EventPayload: json.RawMessage(`{}`),
				ExtraHeaders: map[string]string{"Host": "evil.com"},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "CRLF injection in header value",
			req: PipelineRequest{
				WebhookURL:   "https://hooks.example.com/hook",
				EventPayload: json.RawMessage(`{}`),
				ExtraHeaders: map[string]string{"X-Custom": "ok\r\nEvil: true"},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "CRLF injection in header key",
			req: PipelineRequest{
				WebhookURL:   "https://hooks.example.com/hook",
				EventPayload: json.RawMessage(`{}`),
				ExtraHeaders: map[string]string{"X-Bad\nKey": "ok"},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "invalid header key chars",
			req: PipelineRequest{
				WebhookURL:   "https://hooks.example.com/hook",
				EventPayload: json.RawMessage(`{}`),
				ExtraHeaders: map[string]string{"X-Bad Key": "ok"},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "empty header key",
			req: PipelineRequest{
				WebhookURL:   "https://hooks.example.com/hook",
				EventPayload: json.RawMessage(`{}`),
				ExtraHeaders: map[string]string{"   ": "ok"},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "oversized header value",
			req: PipelineRequest{
				WebhookURL:   "https://hooks.example.com/hook",
				EventPayload: json.RawMessage(`{}`),
				ExtraHeaders: map[string]string{"X-Big": strings.Repeat("x", maxHeaderValLen+1)},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "too many extra headers",
			req: PipelineRequest{
				WebhookURL:   "https://hooks.example.com/hook",
				EventPayload: json.RawMessage(`{}`),
				ExtraHeaders: tooManyHeaders,
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "too many metadata entries",
			req: PipelineRequest{
				WebhookURL:   "https://hooks.example.com/hook",
				EventPayload: json.RawMessage(`{}`),
				Metadata:     tooManyMetadata,
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "oversized metadata key",
			req: PipelineRequest{
				WebhookURL:   "https://hooks.example.com/hook",
				EventPayload: json.RawMessage(`{}`),
				Metadata:     map[string]string{strings.Repeat("k", maxMetadataKeyLen+1): "v"},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "oversized metadata value",
			req: PipelineRequest{
				WebhookURL:   "https://hooks.example.com/hook",
				EventPayload: json.RawMessage(`{}`),
				Metadata:     map[string]string{"k": strings.Repeat("v", maxMetadataValLen+1)},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "control char in metadata",
			req: PipelineRequest{
				WebhookURL:   "https://hooks.example.com/hook",
				EventPayload: json.RawMessage(`{}`),
				Metadata:     map[string]string{"k": "bad\x00val"},
			},
			wantErr: ErrInvalidSchema,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := tc.req
			err := req.NormalizeAndValidate()
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected error %v, got %v", tc.wantErr, err)
			}
		})
	}

	t.Run("safe identifier helpers", func(t *testing.T) {
		t.Parallel()
		if err := ValidateTenantID("org:region:tenant_1-a.b"); err != nil {
			t.Fatalf("unexpected tenant error: %v", err)
		}
		if err := ValidateIdempotencyKey("idem-001"); err != nil {
			t.Fatalf("unexpected idem error: %v", err)
		}
		if err := ValidateSafeIdentifier("f", "abc", 0); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("expected ErrInvalidSchema for maxLen=0, got %v", err)
		}
		if err := ValidateSafeIdentifier("f", "", 10); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("expected ErrInvalidSchema for empty value, got %v", err)
		}
	})
}

func TestOutboundWebhookTransportSSRFAndSignedDelivery(t *testing.T) {
	t.Parallel()

	signer, err := NewHMACSigner("k1", "test-hmac-secret", nil, DefaultReplayWindow)
	if err != nil {
		t.Fatalf("NewHMACSigner: %v", err)
	}

	t.Run("blocks private, loopback, link-local without leaking internals", func(t *testing.T) {
		t.Parallel()
		tr := NewOutboundWebhookTransport(nil, nil, false, false, 0, 0)
		if err := tr.HealthCheck(t.Context()); err != nil {
			t.Fatalf("HealthCheck: %v", err)
		}

		if _, err := tr.Deliver(t.Context(), nil, nil, "k1", "v1=00", time.Now().Unix(), "corr"); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("expected ErrInvalidSchema for nil req, got %v", err)
		}

		blockedURLs := []string{
			"http://127.0.0.1:8080/hook",
			"http://169.254.169.254/latest/meta-data/",
			"http://10.0.0.1/internal",
			"file:///etc/passwd",
		}
		for _, target := range blockedURLs {
			req := &PipelineRequest{
				WebhookURL:   target,
				Method:       http.MethodPost,
				EventPayload: json.RawMessage(`{"ping":true}`),
			}
			_, err := tr.Deliver(t.Context(), slog.New(slog.DiscardHandler), req, "k1", "v1=abcd", time.Now().Unix(), "corr-ssrf")
			if !errors.Is(err, ErrSSRFBlocked) {
				t.Fatalf("target %q: expected ErrSSRFBlocked, got %v", target, err)
			}
			msg := err.Error()
			for _, forbiddenLeak := range []string{"127.0.0.1", "169.254.169.254", "10.0.0.1", "allow", "deny"} {
				if strings.Contains(strings.ToLower(msg), forbiddenLeak) {
					t.Fatalf("target %q: error leaked %q in %q", target, forbiddenLeak, msg)
				}
			}
		}
	})

	t.Run("signed delivery succeeds with allowPrivateIPs=true and passes VerifyWebhookRequest", func(t *testing.T) {
		t.Parallel()

		var (
			gotHeaders http.Header
			gotBody    []byte
			gotMethod  string
		)
		receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotHeaders = r.Header.Clone()
			gotMethod = r.Method
			body, _ := io.ReadAll(r.Body)
			gotBody = body
			w.WriteHeader(http.StatusAccepted)
		}))
		defer receiver.Close()

		payload := []byte(`{"document":"invoice.pdf","status":"rendered"}`)
		now := time.Now().UTC()
		ts := now.Unix()
		keyID, sig, err := signer.Sign("", ts, payload)
		if err != nil {
			t.Fatalf("Sign: %v", err)
		}

		tr := NewOutboundWebhookTransport(nil, nil, true, false, DefaultConnectTimeout, DefaultSyncTimeout)
		req := &PipelineRequest{
			WebhookURL:   receiver.URL + "/webhook",
			Method:       http.MethodPost,
			EventPayload: payload,
			ExtraHeaders: map[string]string{"X-Tenant-Custom": "abc"},
		}

		status, err := tr.Deliver(t.Context(), slog.New(slog.DiscardHandler), req, keyID, sig, ts, "trace-123")
		if err != nil {
			t.Fatalf("Deliver: %v", err)
		}
		if status != http.StatusAccepted {
			t.Fatalf("expected 202, got %d", status)
		}
		if gotMethod != http.MethodPost {
			t.Fatalf("expected POST, got %q", gotMethod)
		}
		if gotHeaders.Get(SignatureHeader) != sig {
			t.Fatalf("signature header mismatch: %q", gotHeaders.Get(SignatureHeader))
		}
		if gotHeaders.Get(TimestampHeader) == "" || gotHeaders.Get(KeyIDHeader) != keyID {
			t.Fatalf("missing timestamp/key headers: ts=%q key=%q", gotHeaders.Get(TimestampHeader), gotHeaders.Get(KeyIDHeader))
		}
		if gotHeaders.Get("Gotenberg-Version") == "" {
			t.Fatalf("missing Gotenberg-Version header")
		}
		if gotHeaders.Get("Gotenberg-Trace") != "trace-123" {
			t.Fatalf("expected Gotenberg-Trace=trace-123, got %q", gotHeaders.Get("Gotenberg-Trace"))
		}
		if gotHeaders.Get("X-Tenant-Custom") != "abc" {
			t.Fatalf("expected custom header, got %q", gotHeaders.Get("X-Tenant-Custom"))
		}
		if err := VerifyWebhookRequest(signer, gotHeaders, gotBody, now); err != nil {
			t.Fatalf("VerifyWebhookRequest failed: %v", err)
		}
	})

	t.Run("classifies 429, 500, and 400 responses", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			code          int
			wantRetryable bool
		}{
			{http.StatusTooManyRequests, true},
			{http.StatusInternalServerError, true},
			{http.StatusBadRequest, false},
		} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.code)
			}))
			tr := NewOutboundWebhookTransport(nil, nil, true, false, DefaultConnectTimeout, DefaultSyncTimeout)
			req := &PipelineRequest{
				WebhookURL:   srv.URL,
				EventPayload: json.RawMessage(`{}`),
			}
			status, err := tr.Deliver(t.Context(), nil, req, "k1", "v1=00", time.Now().Unix(), "")
			srv.Close()
			if status != tc.code {
				t.Fatalf("status=%d: got %d", tc.code, status)
			}
			var retryErr *RetryableError
			isRetry := errors.As(err, &retryErr)
			if isRetry != tc.wantRetryable {
				t.Fatalf("status=%d: retryable=%v want %v (err=%v)", tc.code, isRetry, tc.wantRetryable, err)
			}
		}
	})
}

func TestAuthPolicy(t *testing.T) {
	t.Parallel()

	t.Run("constructor validation", func(t *testing.T) {
		t.Parallel()
		if _, err := NewAuthPolicy("invalid-mode", ""); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("expected ErrInvalidSchema, got %v", err)
		}
		if _, err := NewAuthPolicy(AuthModeLocalRBAC, "badentry"); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("expected ErrInvalidSchema for malformed token entry, got %v", err)
		}
		if _, err := NewAuthPolicy(AuthModeLocalRBAC, "tok:onlyonepart"); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("expected ErrInvalidSchema for missing role, got %v", err)
		}
		p, err := NewAuthPolicy("", "")
		if err != nil || p.mode != AuthModeLocalRBAC {
			t.Fatalf("expected default local-rbac policy, got %v, %v", p, err)
		}
	})

	newEchoCtx := func(headers map[string]string, ctx context.Context) *echo.Context {
		e := echo.New()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/test", nil)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		return e.NewContext(req, rec)
	}

	t.Run("local-rbac fail-closed and colon-containing tenant IDs", func(t *testing.T) {
		t.Parallel()
		tokens := strings.Join([]string{
			"tok-write:org:us-east:tenant-1:render:write",
			"tok-read:org:us-east:tenant-1:render:read",
			"tok-admin:tenant-admin:admin",
		}, ",")
		p, err := NewAuthPolicy(AuthModeLocalRBAC, tokens)
		if err != nil {
			t.Fatalf("NewAuthPolicy: %v", err)
		}

		// Missing token -> 401
		if _, err := p.Authorize(newEchoCtx(nil, t.Context()), RoleRenderRead); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("missing token: expected ErrUnauthorized, got %v", err)
		}
		// Wrong token -> 401
		if _, err := p.Authorize(newEchoCtx(map[string]string{"Authorization": "Bearer wrong"}, t.Context()), RoleRenderRead); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("wrong token: expected ErrUnauthorized, got %v", err)
		}
		// Wrong tenant -> 403
		if _, err := p.Authorize(newEchoCtx(map[string]string{
			"Authorization": "Bearer tok-write",
			"X-Tenant-ID":   "other-tenant",
		}, t.Context()), RoleRenderWrite); !errors.Is(err, ErrForbidden) {
			t.Fatalf("wrong tenant: expected ErrForbidden, got %v", err)
		}
		// Insufficient role -> 403
		if _, err := p.Authorize(newEchoCtx(map[string]string{
			"Authorization": "Bearer tok-read",
			"X-Tenant-ID":   "org:us-east:tenant-1",
		}, t.Context()), RoleRenderWrite); !errors.Is(err, ErrForbidden) {
			t.Fatalf("insufficient role: expected ErrForbidden, got %v", err)
		}
		// Valid read on colon tenant
		authCtx, err := p.Authorize(newEchoCtx(map[string]string{
			"Authorization": "Bearer tok-read",
			"X-Tenant-ID":   "org:us-east:tenant-1",
		}, t.Context()), RoleRenderRead)
		if err != nil || authCtx.TenantID != "org:us-east:tenant-1" || authCtx.Role != RoleRenderRead {
			t.Fatalf("valid read failed: ctx=%+v err=%v", authCtx, err)
		}
		// Valid write on colon tenant also satisfies read
		authCtx, err = p.Authorize(newEchoCtx(map[string]string{
			"Authorization": "Bearer tok-write",
		}, t.Context()), RoleRenderRead)
		if err != nil || authCtx.TenantID != "org:us-east:tenant-1" {
			t.Fatalf("write satisfying read failed: ctx=%+v err=%v", authCtx, err)
		}
		// Admin satisfies write
		authCtx, err = p.Authorize(newEchoCtx(map[string]string{
			"Authorization": "Bearer tok-admin",
		}, t.Context()), RoleRenderWrite)
		if err != nil || authCtx.TenantID != "tenant-admin" {
			t.Fatalf("admin satisfying write failed: ctx=%+v err=%v", authCtx, err)
		}
	})

	t.Run("oidc fail-closed rejects empty role even with X-Tenant-Role admin", func(t *testing.T) {
		t.Parallel()
		p, err := NewAuthPolicy(AuthModeOIDC, "")
		if err != nil {
			t.Fatalf("NewAuthPolicy: %v", err)
		}

		// No principal -> 401
		if _, err := p.Authorize(newEchoCtx(map[string]string{"X-Tenant-Role": "admin"}, t.Context()), RoleRenderRead); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("expected ErrUnauthorized, got %v", err)
		}

		// Empty OIDCPrincipal.Role even with X-Tenant-Role: admin -> 401
		ctxEmptyRole := WithOIDCPrincipal(t.Context(), OIDCPrincipal{
			Subject:  "sub-1",
			TenantID: "tenant-a",
			Role:     "",
		})
		if _, err := p.Authorize(newEchoCtx(map[string]string{
			"X-Tenant-ID":   "tenant-a",
			"X-Tenant-Role": "admin",
		}, ctxEmptyRole), RoleRenderRead); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("empty OIDC role must fail closed with ErrUnauthorized, got %v", err)
		}

		// Tenant header mismatch -> 403
		ctxValid := WithOIDCPrincipal(t.Context(), OIDCPrincipal{
			Subject:  "sub-1",
			TenantID: "tenant-a",
			Role:     RoleRenderWrite,
		})
		if _, err := p.Authorize(newEchoCtx(map[string]string{"X-Tenant-ID": "tenant-b"}, ctxValid), RoleRenderRead); !errors.Is(err, ErrForbidden) {
			t.Fatalf("expected ErrForbidden on tenant mismatch, got %v", err)
		}

		// Valid OIDC principal succeeds
		authCtx, err := p.Authorize(newEchoCtx(map[string]string{"X-Tenant-ID": "tenant-a"}, ctxValid), RoleRenderWrite)
		if err != nil || authCtx.TenantID != "tenant-a" || authCtx.Subject != "sub-1" {
			t.Fatalf("valid OIDC failed: ctx=%+v err=%v", authCtx, err)
		}

		// Echo context pointer principal also extracted
		ec := newEchoCtx(nil, t.Context())
		ec.Set("oidc_principal", &OIDCPrincipal{Subject: "sub-2", TenantID: "tenant-b", Role: RoleRenderRead})
		authCtx, err = p.Authorize(ec, RoleRenderRead)
		if err != nil || authCtx.TenantID != "tenant-b" {
			t.Fatalf("pointer OIDC principal failed: ctx=%+v err=%v", authCtx, err)
		}
	})

	t.Run("permissive-dev and nil policy", func(t *testing.T) {
		t.Parallel()
		var nilPolicy *AuthPolicy
		if _, err := nilPolicy.Authorize(newEchoCtx(nil, t.Context()), RoleRenderRead); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("expected ErrUnauthorized for nil policy, got %v", err)
		}

		p, err := NewAuthPolicy(AuthModePermissiveDev, "tok-dev:tenant-dev:render:write")
		if err != nil {
			t.Fatalf("NewAuthPolicy: %v", err)
		}

		authCtx, err := p.Authorize(newEchoCtx(nil, t.Context()), RoleRenderWrite)
		if err != nil || authCtx.TenantID != defaultDevTenantID || authCtx.Role != "admin" {
			t.Fatalf("permissive default failed: ctx=%+v err=%v", authCtx, err)
		}
		if _, err := p.Authorize(newEchoCtx(map[string]string{
			"X-Tenant-ID":   "tenant-x",
			"X-Tenant-Role": RoleRenderRead,
		}, t.Context()), RoleRenderWrite); !errors.Is(err, ErrForbidden) {
			t.Fatalf("permissive insufficient role: expected ErrForbidden, got %v", err)
		}
		if _, err := p.Authorize(newEchoCtx(map[string]string{
			"Authorization": "Bearer wrong-dev-token",
		}, t.Context()), RoleRenderRead); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("permissive invalid bearer token: expected ErrUnauthorized, got %v", err)
		}
		authCtx, err = p.Authorize(newEchoCtx(map[string]string{
			"Authorization": "Bearer tok-dev",
		}, t.Context()), RoleRenderWrite)
		if err != nil || authCtx.TenantID != "tenant-dev" {
			t.Fatalf("permissive valid bearer failed: ctx=%+v err=%v", authCtx, err)
		}
	})
}

func TestCrossTenantIDORAllEndpoints(t *testing.T) {
	t.Parallel()

	webhookSink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer webhookSink.Close()

	auth, err := NewAuthPolicy(AuthModeLocalRBAC, "tok-a:tenant-a:render:write,tok-b:tenant-b:render:write")
	if err != nil {
		t.Fatalf("NewAuthPolicy: %v", err)
	}

	h := newTestServer(t, auth, nil, true, 32, "")
	srv := h.srv

	clientA := NewClient(srv.URL, "tenant-a", WithBearerToken("tok-a"))
	clientB := NewClient(srv.URL, "tenant-b", WithBearerToken("tok-b"))

	secretMarker := "tenant-a-confidential-secret-9988"
	rec, err := clientA.Submit(t.Context(), "idem-idor-1", &PipelineRequest{
		WebhookURL:   webhookSink.URL + "/secret-hook",
		EventPayload: json.RawMessage(`{"secret":"` + secretMarker + `"}`),
	})
	if err != nil {
		t.Fatalf("Tenant A Submit failed: %v", err)
	}

	// 1. GET /:id
	_, err = clientB.GetPipeline(t.Context(), rec.ID)
	assertCrossTenantForbidden(t, "GET /:id", err, secretMarker)

	// 2. GET /:id/snapshot
	_, err = clientB.GetSnapshot(t.Context(), rec.ID, 0)
	assertCrossTenantForbidden(t, "GET /:id/snapshot", err, secretMarker)

	// 3. GET /:id/deltas
	_, err = clientB.GetDeltas(t.Context(), rec.ID, 0)
	assertCrossTenantForbidden(t, "GET /:id/deltas", err, secretMarker)

	// 4. GET /:id/ws
	_, err = clientB.ConnectWS(t.Context(), rec.ID, 0)
	assertCrossTenantForbidden(t, "GET /:id/ws", err, secretMarker)
}

func assertCrossTenantForbidden(t *testing.T, endpoint string, err error, secretMarker string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected 403 forbidden error, got nil", endpoint)
	}
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("%s: expected ErrForbidden, got %v", endpoint, err)
	}
	var ce *ClientError
	if !errors.As(err, &ce) {
		t.Fatalf("%s: expected *ClientError, got %T", endpoint, err)
	}
	if ce.StatusCode != http.StatusForbidden {
		t.Fatalf("%s: expected status 403, got %d", endpoint, ce.StatusCode)
	}
	if ce.Envelope.Code != ErrorCodeForbidden {
		t.Fatalf("%s: expected code %q, got %q", endpoint, ErrorCodeForbidden, ce.Envelope.Code)
	}
	if strings.Contains(ce.Error(), secretMarker) || strings.Contains(ce.Envelope.Message, "tenant-a") {
		t.Fatalf("%s: leaked tenant A data in error response: %q", endpoint, ce.Error())
	}
}

func TestVectorClockOperations(t *testing.T) {
	t.Parallel()

	vcA := VectorClock{"node-a": 2, "node-b": 1}
	cloned := CloneVectorClock(vcA)
	cloned["node-a"] = 99
	if vcA["node-a"] != 2 {
		t.Fatalf("CloneVectorClock mutated original")
	}

	vcB := VectorClock{"node-a": 1, "node-b": 3, "node-c": 1}
	merged := MergeVectorClocks(vcA, vcB)
	if merged["node-a"] != 2 || merged["node-b"] != 3 || merged["node-c"] != 1 {
		t.Fatalf("unexpected merged vector clock: %+v", merged)
	}
	if vcA["node-c"] != 0 || vcB["node-a"] != 1 {
		t.Fatalf("MergeVectorClocks mutated inputs")
	}

	if got := CompareVectorClocks(VectorClock{"a": 1}, VectorClock{"a": 2}); got != -1 {
		t.Fatalf("expected -1, got %d", got)
	}
	if got := CompareVectorClocks(VectorClock{"a": 2, "b": 1}, VectorClock{"a": 2}); got != 1 {
		t.Fatalf("expected 1, got %d", got)
	}
	if got := CompareVectorClocks(VectorClock{"a": 2}, VectorClock{"a": 2}); got != 0 {
		t.Fatalf("expected 0 for equal, got %d", got)
	}
	if got := CompareVectorClocks(vcA, vcB); got != 0 {
		t.Fatalf("expected 0 for concurrent, got %d", got)
	}
	if !AreConcurrent(vcA, vcB) {
		t.Fatalf("expected vcA and vcB to be concurrent")
	}
	if AreConcurrent(VectorClock{"a": 1}, VectorClock{"a": 2}) {
		t.Fatalf("expected ordered clocks not to be concurrent")
	}
}

func TestReconcileDeltasConflictFreeCommutativity(t *testing.T) {
	t.Parallel()

	baseTime := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	dA := StateDelta{
		Sequence:    2,
		Lamport:     5,
		NodeID:      "node-a",
		VectorClock: VectorClock{"node-a": 2, "node-b": 1},
		From:        StatusValidated,
		To:          StatusDelivering,
		Detail:      "node-a attempt",
		Timestamp:   baseTime.Add(1 * time.Second),
		Checksum:    "chk-a",
		Attributes:  map[string]string{"region": "us-east", "shared": "from-a", "only-a": "1"},
	}
	dB := StateDelta{
		Sequence:    2,
		Lamport:     5,
		NodeID:      "node-b",
		VectorClock: VectorClock{"node-a": 1, "node-b": 2},
		From:        StatusValidated,
		To:          StatusReconciling,
		Detail:      "node-b retry",
		Timestamp:   baseTime.Add(2 * time.Second),
		Checksum:    "chk-b",
		Attributes:  map[string]string{"region": "eu-west", "shared": "from-b", "only-b": "2"},
	}
	dC := StateDelta{
		Sequence:    2,
		Lamport:     5,
		NodeID:      "node-c",
		VectorClock: VectorClock{"node-c": 3},
		From:        StatusReconciling,
		To:          StatusDelivered,
		Detail:      "node-c complete",
		Timestamp:   baseTime.Add(3 * time.Second),
		Checksum:    "chk-c",
		Attributes:  map[string]string{"shared": "from-c", "only-c": "3"},
	}

	if !AreConcurrent(dA.VectorClock, dB.VectorClock) || !AreConcurrent(dB.VectorClock, dC.VectorClock) {
		t.Fatalf("test setup error: deltas must be concurrent")
	}

	permutations := [][]StateDelta{
		{dA, dB, dC},
		{dA, dC, dB},
		{dB, dA, dC},
		{dB, dC, dA},
		{dC, dA, dB},
		{dC, dB, dA},
		// With duplicate deltas to verify idempotency.
		{dC, dA, dB, dA, dC, dB},
	}

	base := &CompactedSnapshot{
		PipelineID:  "swp_commute",
		TenantID:    "tenant-a",
		VectorClock: VectorClock{"coordinator": 1},
	}

	var refSnap *CompactedSnapshot
	for idx, perm := range permutations {
		snap, deduped, err := ReconcileDeltas(base, perm)
		if err != nil {
			t.Fatalf("perm %d ReconcileDeltas: %v", idx, err)
		}
		if len(deduped) != 3 {
			t.Fatalf("perm %d: expected 3 deduped deltas, got %d", idx, len(deduped))
		}
		if refSnap == nil {
			refSnap = snap
			continue
		}
		if snap.SnapshotSHA256 != refSnap.SnapshotSHA256 {
			t.Fatalf("perm %d SnapshotSHA256 mismatch: %q vs %q", idx, snap.SnapshotSHA256, refSnap.SnapshotSHA256)
		}
		if !maps.Equal(snap.VectorClock, refSnap.VectorClock) {
			t.Fatalf("perm %d VectorClock mismatch: %+v vs %+v", idx, snap.VectorClock, refSnap.VectorClock)
		}
		if snap.Lamport != refSnap.Lamport || snap.Status != refSnap.Status {
			t.Fatalf("perm %d lamport/status mismatch: %d/%s vs %d/%s", idx, snap.Lamport, snap.Status, refSnap.Lamport, refSnap.Status)
		}
		if !maps.Equal(snap.Attributes, refSnap.Attributes) {
			t.Fatalf("perm %d Attributes mismatch: %+v vs %+v", idx, snap.Attributes, refSnap.Attributes)
		}
	}
	// Deterministic LWW tie-break on equal Lamport chooses highest NodeID ("node-c").
	if refSnap.Attributes["shared"] != "from-c" || refSnap.Status != StatusDelivered {
		t.Fatalf("unexpected LWW winner: status=%q attrs=%+v", refSnap.Status, refSnap.Attributes)
	}
}

func TestCompactSnapshotAndDeltasSince(t *testing.T) {
	t.Parallel()

	if _, err := CompactSnapshot(nil, 5); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("expected ErrInvalidSchema for nil record, got %v", err)
	}
	if got := DeltasSince(nil, 0); len(got) != 0 {
		t.Fatalf("expected empty deltas for nil record, got %d", len(got))
	}

	now := time.Date(2026, 12, 14, 11, 0, 0, 0, time.UTC)
	rec := &StateRecord{
		ID:                 "swp_compact_1",
		TenantID:           "tenant-a",
		IdempotencyKey:     "idem-compact",
		WebhookURLRedacted: "https://hooks.example.com/ok",
		Method:             http.MethodPost,
		KeyID:              "k1",
		PayloadSHA256:      "abc123",
		VectorClock:        make(VectorClock),
	}

	steps := []PipelineStatus{
		StatusPending,
		StatusValidated,
		StatusDelivering,
		StatusReconciling,
		StatusDelivering,
		StatusReconciling,
		StatusDelivering,
		StatusDelivered,
	}
	for i, st := range steps {
		if _, err := TransitionState(rec, st, "node-a", fmt.Sprintf("step-%d", i), map[string]string{
			"step": fmt.Sprintf("%d", i),
		}, now.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatalf("TransitionState(%s): %v", st, err)
		}
	}

	if err := VerifyAuditChain(rec); err != nil {
		t.Fatalf("VerifyAuditChain before compaction: %v", err)
	}

	snap, err := CompactSnapshot(rec, 3)
	if err != nil {
		t.Fatalf("CompactSnapshot: %v", err)
	}
	if len(rec.Deltas) != 3 {
		t.Fatalf("expected 3 retained deltas, got %d", len(rec.Deltas))
	}
	if snap.SnapshotSHA256 == "" {
		t.Fatalf("expected non-empty snapshot digest")
	}
	if err := VerifyAuditChain(rec); err != nil {
		t.Fatalf("VerifyAuditChain after compaction: %v", err)
	}

	since := DeltasSince(rec, 6)
	if len(since) != 2 || since[0].Lamport != 7 || since[1].Lamport != 8 {
		t.Fatalf("unexpected DeltasSince(6): %+v", since)
	}

	// Negative keepRecent clamps to 0.
	if _, err := CompactSnapshot(rec, -5); err != nil {
		t.Fatalf("CompactSnapshot(-5): %v", err)
	}
	if len(rec.Deltas) != 0 {
		t.Fatalf("expected 0 retained deltas, got %d", len(rec.Deltas))
	}
	if err := VerifyAuditChain(rec); err != nil {
		t.Fatalf("VerifyAuditChain after full compaction: %v", err)
	}
}

func TestStateMachineAndVerifyAuditChain(t *testing.T) {
	t.Parallel()

	if CanTransition(StatusDelivered, StatusFailed) {
		t.Fatalf("terminal StatusDelivered must not transition")
	}
	if CanTransition(StatusFailed, StatusPending) {
		t.Fatalf("terminal StatusFailed must not transition")
	}
	if !CanTransition(StatusDegradedFallback, StatusReconciling) {
		t.Fatalf("StatusDegradedFallback -> StatusReconciling must be allowed")
	}

	if _, err := TransitionState(nil, StatusPending, "node-a", "", nil, time.Now()); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("expected ErrInvalidSchema for nil rec, got %v", err)
	}

	rec := &StateRecord{
		ID:             "swp_audit_1",
		TenantID:       "tenant-a",
		IdempotencyKey: "idem-audit",
		Method:         http.MethodPost,
		KeyID:          "k1",
		PayloadSHA256:  "deadbeef",
		VectorClock:    make(VectorClock),
	}
	now := time.Now().UTC()
	if _, err := TransitionState(rec, StatusPending, "node-a", "init", nil, now); err != nil {
		t.Fatalf("TransitionState pending: %v", err)
	}
	if _, err := TransitionState(rec, StatusValidated, "node-a", "val", nil, now.Add(time.Second)); err != nil {
		t.Fatalf("TransitionState validated: %v", err)
	}
	if _, err := TransitionState(rec, StatusPending, "node-a", "bad", nil, now); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("expected ErrInvalidTransition, got %v", err)
	}
	if _, err := TransitionState(rec, StatusDelivering, "bad..node", "bad", nil, now); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("expected ErrInvalidSchema for bad node_id, got %v", err)
	}

	if err := VerifyAuditChain(rec); err != nil {
		t.Fatalf("valid audit chain failed: %v", err)
	}
	if err := VerifyAuditChain(nil); !errors.Is(err, ErrAuditChecksumMismatch) {
		t.Fatalf("expected ErrAuditChecksumMismatch for nil, got %v", err)
	}

	tamperCases := []struct {
		name   string
		mutate func(cp *StateRecord)
	}{
		{
			name:   "tampered AuditChecksum",
			mutate: func(cp *StateRecord) { cp.AuditChecksum = "0000" },
		},
		{
			name:   "empty AuditChecksum",
			mutate: func(cp *StateRecord) { cp.AuditChecksum = "" },
		},
		{
			name:   "tampered Status",
			mutate: func(cp *StateRecord) { cp.Status = StatusDelivered },
		},
		{
			name:   "tampered delta checksum",
			mutate: func(cp *StateRecord) { cp.Deltas[len(cp.Deltas)-1].Checksum = "tampered" },
		},
		{
			name:   "delta sequence regression",
			mutate: func(cp *StateRecord) { cp.Deltas[1].Sequence = cp.Deltas[0].Sequence },
		},
		{
			name:   "delta chain discontinuity",
			mutate: func(cp *StateRecord) { cp.Deltas[1].From = StatusDelivering },
		},
		{
			name:   "tampered snapshot sha256",
			mutate: func(cp *StateRecord) { cp.Snapshot.SnapshotSHA256 = "bad-digest" },
		},
	}

	for _, tc := range tamperCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cp := cloneStateRecord(rec)
			tc.mutate(cp)
			if err := VerifyAuditChain(cp); !errors.Is(err, ErrAuditChecksumMismatch) {
				t.Fatalf("%s: expected ErrAuditChecksumMismatch, got %v", tc.name, err)
			}
		})
	}
}

func TestHMACSignerAndVerifyWebhookRequest(t *testing.T) {
	t.Parallel()

	t.Run("constructor validation", func(t *testing.T) {
		t.Parallel()
		if _, err := NewHMACSigner("", "sec", nil, 0); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("expected ErrInvalidSchema for empty primaryID, got %v", err)
		}
		if _, err := NewHMACSigner("k1", "", nil, 0); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("expected ErrInvalidSchema for empty secret, got %v", err)
		}
		if _, err := NewHMACSigner("k1", "sec1", map[string]string{"k2": ""}, 0); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("expected ErrInvalidSchema for empty rotated secret, got %v", err)
		}
		if _, err := NewHMACSigner("k1", "sec1", map[string]string{"k1": "sec2"}, 0); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("expected ErrInvalidSchema for conflicting primary secret, got %v", err)
		}
	})

	signer, err := NewHMACSigner("k-primary", "secret-1", map[string]string{
		"k-old": "secret-old",
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("NewHMACSigner: %v", err)
	}
	if signer.PrimaryKeyID() != "k-primary" {
		t.Fatalf("unexpected PrimaryKeyID: %q", signer.PrimaryKeyID())
	}
	if !slices.Equal(signer.ActiveKeyIDs(), []string{"k-old", "k-primary"}) {
		t.Fatalf("unexpected ActiveKeyIDs: %v", signer.ActiveKeyIDs())
	}

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	ts := now.Unix()
	payload := []byte(`{"id":"evt-1"}`)

	// Sign and verify with primary key.
	usedID, sigPrimary, err := signer.Sign("", ts, payload)
	if err != nil || usedID != "k-primary" {
		t.Fatalf("Sign primary failed: id=%q err=%v", usedID, err)
	}
	if err := signer.Verify("k-primary", ts, payload, sigPrimary, now); err != nil {
		t.Fatalf("Verify primary failed: %v", err)
	}

	// Sign and verify with rotated key.
	usedID, sigOld, err := signer.Sign("k-old", ts, payload)
	if err != nil || usedID != "k-old" {
		t.Fatalf("Sign rotated failed: id=%q err=%v", usedID, err)
	}
	if err := signer.Verify("k-old", ts, payload, sigOld, now); err != nil {
		t.Fatalf("Verify rotated failed: %v", err)
	}

	// Empty keyID performs constant-time scan across all active keys.
	if err := signer.Verify("", ts, payload, sigPrimary, now); err != nil {
		t.Fatalf("Verify empty keyID (primary) failed: %v", err)
	}
	if err := signer.Verify("", ts, payload, sigOld, now); err != nil {
		t.Fatalf("Verify empty keyID (rotated) failed: %v", err)
	}
	if err := signer.Verify("", ts, []byte(`{"id":"tampered"}`), sigPrimary, now); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature on empty keyID tampered payload, got %v", err)
	}

	// Tampered payload, bad signature format, replay window, unknown key.
	if err := signer.Verify("k-primary", ts, []byte(`{"id":"tampered"}`), sigPrimary, now); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature, got %v", err)
	}
	if err := signer.Verify("k-primary", ts, payload, "bad-prefix", now); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for bad prefix, got %v", err)
	}
	if err := signer.Verify("k-primary", ts, payload, "v1=nothex", now); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for bad hex, got %v", err)
	}
	if err := signer.Verify("k-primary", ts, payload, sigPrimary, now.Add(6*time.Minute)); !errors.Is(err, ErrReplayWindowExceeded) {
		t.Fatalf("expected ErrReplayWindowExceeded for expired timestamp, got %v", err)
	}
	if err := signer.Verify("k-primary", ts, payload, sigPrimary, now.Add(-6*time.Minute)); !errors.Is(err, ErrReplayWindowExceeded) {
		t.Fatalf("expected ErrReplayWindowExceeded for future timestamp, got %v", err)
	}
	if _, _, err := signer.Sign("k-missing", ts, payload); !errors.Is(err, ErrUnknownSigningKey) {
		t.Fatalf("expected ErrUnknownSigningKey on Sign, got %v", err)
	}
	if err := signer.Verify("k-missing", ts, payload, sigPrimary, now); !errors.Is(err, ErrUnknownSigningKey) {
		t.Fatalf("expected ErrUnknownSigningKey on Verify, got %v", err)
	}

	// VerifyWebhookRequest checks headers + body.
	hdr := make(http.Header)
	hdr.Set(SignatureHeader, sigPrimary)
	hdr.Set(TimestampHeader, fmt.Sprintf("%d", ts))
	hdr.Set(KeyIDHeader, "k-primary")
	if err := VerifyWebhookRequest(signer, hdr, payload, now); err != nil {
		t.Fatalf("VerifyWebhookRequest valid failed: %v", err)
	}
	if err := VerifyWebhookRequest(nil, hdr, payload, now); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for nil signer, got %v", err)
	}
	if err := VerifyWebhookRequest(signer, nil, payload, now); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for nil headers, got %v", err)
	}

	badTS := hdr.Clone()
	badTS.Set(TimestampHeader, "not-a-number")
	if err := VerifyWebhookRequest(signer, badTS, payload, now); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for malformed timestamp, got %v", err)
	}
	missingKey := hdr.Clone()
	missingKey.Del(KeyIDHeader)
	if err := VerifyWebhookRequest(signer, missingKey, payload, now); !errors.Is(err, ErrUnknownSigningKey) {
		t.Fatalf("expected ErrUnknownSigningKey for missing key header, got %v", err)
	}
}

func TestIdempotencyHTTP(t *testing.T) {
	t.Parallel()

	var deliveryCount atomic.Int32
	webhookSink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		deliveryCount.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer webhookSink.Close()

	auth, err := NewAuthPolicy(AuthModeLocalRBAC, "tok-a:tenant-a:render:write")
	if err != nil {
		t.Fatalf("NewAuthPolicy: %v", err)
	}

	h := newTestServer(t, auth, nil, false, 16, "")
	srv := h.srv

	post := func(idemKey, body string) *http.Response {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+signedWebhookPipelinesBasePath, strings.NewReader(body))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer tok-a")
		req.Header.Set("X-Tenant-ID", "tenant-a")
		if idemKey != "" {
			req.Header.Set("Idempotency-Key", idemKey)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		return resp
	}

	body1 := fmt.Sprintf(`{"webhook_url":%q,"event_payload":{"b":2,"a":1}}`, webhookSink.URL+"/ok")
	resp1 := post("idem-canon-1", body1)
	defer func() { _ = resp1.Body.Close() }()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("first submit expected 200, got %d", resp1.StatusCode)
	}
	var create1 pipelineCreateResponse
	if err := json.NewDecoder(resp1.Body).Decode(&create1); err != nil {
		t.Fatalf("decode create1: %v", err)
	}

	// Canonical equivalent JSON payload (different key order and whitespace) replays with 200 + X-Idempotency-Replayed: true.
	body2 := fmt.Sprintf(`{"webhook_url":%q,"event_payload":{ "a" : 1 , "b" : 2 }}`, webhookSink.URL+"/ok")
	resp2 := post("idem-canon-1", body2)
	defer func() { _ = resp2.Body.Close() }()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("replay expected 200, got %d", resp2.StatusCode)
	}
	if resp2.Header.Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected X-Idempotency-Replayed: true, got %q", resp2.Header.Get("X-Idempotency-Replayed"))
	}
	var create2 pipelineCreateResponse
	if err := json.NewDecoder(resp2.Body).Decode(&create2); err != nil {
		t.Fatalf("decode create2: %v", err)
	}
	if create2.Record.ID != create1.Record.ID {
		t.Fatalf("replay returned different ID: %q vs %q", create2.Record.ID, create1.Record.ID)
	}
	if deliveryCount.Load() != 1 {
		t.Fatalf("expected 1 webhook delivery on replay, got %d", deliveryCount.Load())
	}

	// Payload mismatch -> 409 OWN01_IDEMPOTENCY_CONFLICT.
	bodyConflict := fmt.Sprintf(`{"webhook_url":%q,"event_payload":{"a":99}}`, webhookSink.URL+"/ok")
	respConflict := post("idem-canon-1", bodyConflict)
	defer func() { _ = respConflict.Body.Close() }()
	if respConflict.StatusCode != http.StatusConflict {
		t.Fatalf("conflict expected 409, got %d", respConflict.StatusCode)
	}
	var envConflict ErrorEnvelope
	if err := json.NewDecoder(respConflict.Body).Decode(&envConflict); err != nil {
		t.Fatalf("decode conflict: %v", err)
	}
	if envConflict.Code != ErrorCodeConflict {
		t.Fatalf("expected code %q, got %q", ErrorCodeConflict, envConflict.Code)
	}

	// Failed pipeline replay -> 503 + Retry-After: 5.
	failSink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failSink.Close()

	bodyFail := fmt.Sprintf(`{"webhook_url":%q,"event_payload":{"fail":true}}`, failSink.URL+"/err")
	respFail1 := post("idem-fail-1", bodyFail)
	_ = respFail1.Body.Close()
	if respFail1.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("failed submit expected 503, got %d", respFail1.StatusCode)
	}

	respFail2 := post("idem-fail-1", bodyFail)
	defer func() { _ = respFail2.Body.Close() }()
	if respFail2.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("failed replay expected 503, got %d", respFail2.StatusCode)
	}
	if respFail2.Header.Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected X-Idempotency-Replayed: true on failed replay")
	}
	if respFail2.Header.Get("Retry-After") != "5" {
		t.Fatalf("expected Retry-After: 5 on failed replay, got %q", respFail2.Header.Get("Retry-After"))
	}
}

func TestStateStorePersistenceRecoveryAndEviction(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	stateFile := filepath.Join(dir, "state.json")

	store, err := NewStateStore(stateFile, 2)
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}

	now := time.Now().UTC()
	rec1, replayed, err := store.CreateOrGetIdempotent("tenant-a", "k1", "https://example.com/1", "POST", "key1", "sha1", 10, "node-a", "c1", now)
	if err != nil || replayed {
		t.Fatalf("create rec1: err=%v replayed=%v", err, replayed)
	}

	// Verify 0o600 permissions.
	info, err := os.Stat(stateFile)
	if err != nil {
		t.Fatalf("os.Stat stateFile: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected state file perm 0600, got %o", perm)
	}

	// Transition rec1 to terminal delivered.
	if _, err := TransitionState(rec1, StatusValidated, "node-a", "val", nil, now.Add(time.Second)); err != nil {
		t.Fatalf("val: %v", err)
	}
	if _, err := TransitionState(rec1, StatusDelivering, "node-a", "deliv", nil, now.Add(2*time.Second)); err != nil {
		t.Fatalf("deliv: %v", err)
	}
	if _, err := TransitionState(rec1, StatusDelivered, "node-a", "done", nil, now.Add(3*time.Second)); err != nil {
		t.Fatalf("done: %v", err)
	}
	if err := store.Update(rec1); err != nil {
		t.Fatalf("Update rec1: %v", err)
	}

	// Create rec2 left in non-terminal state (orphan).
	rec2, _, err := store.CreateOrGetIdempotent("tenant-a", "k2", "https://example.com/2", "POST", "key1", "sha2", 10, "node-a", "c2", now)
	if err != nil {
		t.Fatalf("create rec2: %v", err)
	}

	// Append offline receipt.
	if err := store.AppendOfflineReceipt(&OfflineReceipt{
		ReceiptID:  "rcpt_1",
		PipelineID: rec1.ID,
		TenantID:   "tenant-a",
		TargetHost: "example.com",
	}); err != nil {
		t.Fatalf("AppendOfflineReceipt: %v", err)
	}

	// Reload into fresh StateStore: rec1 intact, rec2 recovered as StatusFailed.
	reloaded, err := NewStateStore(stateFile, 2)
	if err != nil {
		t.Fatalf("reload NewStateStore: %v", err)
	}
	got1, err := reloaded.GetForTenant("tenant-a", rec1.ID)
	if err != nil || got1.Status != StatusDelivered {
		t.Fatalf("reloaded rec1: got=%+v err=%v", got1, err)
	}
	got2, err := reloaded.GetForTenant("tenant-a", rec2.ID)
	if err != nil || got2.Status != StatusFailed {
		t.Fatalf("reloaded orphan rec2 expected StatusFailed, got=%+v err=%v", got2, err)
	}
	if err := VerifyAuditChain(got2); err != nil {
		t.Fatalf("recovered orphan audit chain invalid: %v", err)
	}
	if receipts := reloaded.ListOfflineReceipts("tenant-a"); len(receipts) != 1 || receipts[0].ReceiptID != "rcpt_1" {
		t.Fatalf("unexpected reloaded offline receipts: %+v", receipts)
	}
	if receipts := reloaded.ListOfflineReceipts("tenant-b"); len(receipts) != 0 {
		t.Fatalf("expected 0 offline receipts for tenant-b, got %d", len(receipts))
	}

	// FIFO eviction: maxRecords=2, both rec1 and rec2 are terminal -> creating rec3 evicts rec1 (oldest).
	rec3, _, err := reloaded.CreateOrGetIdempotent("tenant-a", "k3", "https://example.com/3", "POST", "key1", "sha3", 10, "node-a", "c3", now)
	if err != nil {
		t.Fatalf("create rec3: %v", err)
	}
	if _, err := reloaded.GetForTenant("tenant-a", rec1.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected rec1 evicted (ErrNotFound), got %v", err)
	}
	if _, err := reloaded.GetForTenant("tenant-a", rec3.ID); err != nil {
		t.Fatalf("expected rec3 present, got %v", err)
	}

	// Fill capacity with non-terminal records -> ErrBackpressureSaturated.
	rec4, _, err := reloaded.CreateOrGetIdempotent("tenant-a", "k4", "https://example.com/4", "POST", "key1", "sha4", 10, "node-a", "c4", now)
	if err != nil {
		t.Fatalf("create rec4 (evicts terminal rec2): %v", err)
	}
	_ = rec4
	if _, _, err := reloaded.CreateOrGetIdempotent("tenant-a", "k5", "https://example.com/5", "POST", "key1", "sha5", 10, "node-a", "c5", now); !errors.Is(err, ErrBackpressureSaturated) {
		t.Fatalf("expected ErrBackpressureSaturated when all records non-terminal, got %v", err)
	}

	// Tamper detection on reload.
	raw, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var ps persistedState
	if err := json.Unmarshal(raw, &ps); err != nil {
		t.Fatalf("Unmarshal persistedState: %v", err)
	}
	ps.Records[0].AuditChecksum = "tampered-checksum"
	tampered, err := json.Marshal(ps)
	if err != nil {
		t.Fatalf("Marshal tampered: %v", err)
	}
	if err := os.WriteFile(stateFile, tampered, 0o600); err != nil {
		t.Fatalf("WriteFile tampered: %v", err)
	}
	if _, err := NewStateStore(stateFile, 2); !errors.Is(err, ErrAuditChecksumMismatch) {
		t.Fatalf("expected ErrAuditChecksumMismatch on tampered disk state, got %v", err)
	}
}

func TestCircuitBreakerAndResilientAdapter(t *testing.T) {
	t.Parallel()

	t.Run("CircuitBreaker transitions and ReleaseHalfOpen", func(t *testing.T) {
		t.Parallel()
		cb := NewCircuitBreaker(5, 30*time.Second, 15*time.Second)
		cur := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
		cb.now = func() time.Time { return cur }

		for range 4 {
			if !cb.Allow() {
				t.Fatalf("expected Allow() true before threshold")
			}
			cb.RecordFailure()
			if cb.State() != CircuitClosed {
				t.Fatalf("expected closed before 5th failure")
			}
		}
		cb.RecordFailure()
		if cb.State() != CircuitOpen || cb.Allow() {
			t.Fatalf("expected open after 5 failures")
		}

		// Advance 15s -> half-open allows 1 probe.
		cur = cur.Add(15 * time.Second)
		if cb.State() != CircuitHalfOpen {
			t.Fatalf("expected half_open after 15s, got %s", cb.State())
		}
		if !cb.Allow() {
			t.Fatalf("expected first half-open probe allowed")
		}
		if cb.Allow() {
			t.Fatalf("expected second concurrent half-open probe rejected")
		}
		snap := cb.Snapshot()
		if !snap.HalfOpenInFlight || snap.State != CircuitHalfOpen {
			t.Fatalf("unexpected snapshot: %+v", snap)
		}

		// ReleaseHalfOpen frees slot without counting failure.
		cb.ReleaseHalfOpen()
		if !cb.Allow() {
			t.Fatalf("expected Allow() true after ReleaseHalfOpen")
		}

		// Failure in half-open re-opens.
		cb.RecordFailure()
		if cb.State() != CircuitOpen {
			t.Fatalf("expected re-opened circuit, got %s", cb.State())
		}

		// Advance 15s again and succeed -> closes.
		cur = cur.Add(15 * time.Second)
		if !cb.Allow() {
			t.Fatalf("expected half-open probe allowed")
		}
		cb.RecordSuccess()
		if cb.State() != CircuitClosed {
			t.Fatalf("expected closed after RecordSuccess, got %s", cb.State())
		}
	})

	t.Run("ResilientAdapter retries, fallback, disabled fallback, SSRF release, and probe loop", func(t *testing.T) {
		t.Parallel()
		signer, err := NewHMACSigner("k1", "secret-adapter", nil, DefaultReplayWindow)
		if err != nil {
			t.Fatalf("NewHMACSigner: %v", err)
		}
		rec := &StateRecord{
			ID:                 "swp_adapt_1",
			TenantID:           "tenant-a",
			WebhookURLRedacted: "https://hooks.example.com/v2",
			KeyID:              "k1",
			Lamport:            3,
		}
		req := &PipelineRequest{
			WebhookURL:   "https://hooks.example.com/v2",
			Method:       http.MethodPost,
			EventPayload: json.RawMessage(`{"ok":true}`),
		}

		// Succeeds on 3rd attempt after 500 and 429.
		var attemptNum atomic.Int32
		trRetry := &stubTransport{
			deliverFn: func(_ context.Context, _ *PipelineRequest, _, _ string, _ int64, _ string) (int, error) {
				n := attemptNum.Add(1)
				if n == 1 {
					return http.StatusInternalServerError, &RetryableError{HTTPStatus: 500, Message: "boom"}
				}
				if n == 2 {
					return http.StatusTooManyRequests, &RetryableError{HTTPStatus: 429}
				}
				return http.StatusOK, nil
			},
		}
		adRetry := NewResilientAdapter(trRetry, signer, true)
		res, err := adRetry.Deliver(t.Context(), nil, rec, req, req.EventPayload, "corr-1")
		if err != nil {
			t.Fatalf("Deliver retry success failed: %v", err)
		}
		if res.Attempts != 3 || res.DegradedFallback {
			t.Fatalf("expected 3 attempts without fallback, got %+v", res)
		}

		// Exhausted retries with enableFallback=false -> ProviderUnavailableError.
		trFail := &stubTransport{
			deliverFn: func(_ context.Context, _ *PipelineRequest, _, _ string, _ int64, _ string) (int, error) {
				return http.StatusServiceUnavailable, &RetryableError{HTTPStatus: 503, Message: "down"}
			},
		}
		adNoFB := NewResilientAdapter(trFail, signer, false)
		_, err = adNoFB.Deliver(t.Context(), nil, rec, req, req.EventPayload, "corr-2")
		var provErr *ProviderUnavailableError
		if !errors.As(err, &provErr) || provErr.Code != ErrorCodeProviderUnavailable {
			t.Fatalf("expected ProviderUnavailableError, got %v", err)
		}
		if provErr.Error() == "" || provErr.Unwrap() == nil {
			t.Fatalf("expected non-empty error string and wrapped cause")
		}

		// SSRF error does NOT trip breaker and releases half-open.
		trSSRF := &stubTransport{
			deliverFn: func(_ context.Context, _ *PipelineRequest, _, _ string, _ int64, _ string) (int, error) {
				return 0, fmt.Errorf("blocked: %w", ErrSSRFBlocked)
			},
		}
		adSSRF := NewResilientAdapter(trSSRF, signer, true)
		for range 6 {
			if _, err := adSSRF.Deliver(t.Context(), nil, rec, req, req.EventPayload, "corr-ssrf"); !errors.Is(err, ErrSSRFBlocked) {
				t.Fatalf("expected ErrSSRFBlocked, got %v", err)
			}
		}
		if adSSRF.Breaker().State() != CircuitClosed {
			t.Fatalf("SSRF errors must not open circuit breaker")
		}

		// StartProbeLoop recovers an open circuit breaker and Close is race-free.
		var healthy atomic.Bool
		trProbe := &stubTransport{
			healthFn: func(_ context.Context) error {
				if healthy.Load() {
					return nil
				}
				return errors.New("still down")
			},
		}
		adProbe := NewResilientAdapter(trProbe, signer, true)
		adProbe.probeInterval = 10 * time.Millisecond
		for range 5 {
			adProbe.Breaker().RecordFailure()
		}
		if adProbe.Breaker().State() != CircuitOpen {
			t.Fatalf("expected open breaker before probe loop")
		}
		adProbe.StartProbeLoop(t.Context())
		adProbe.StartProbeLoop(t.Context()) // idempotent
		healthy.Store(true)

		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) {
			if adProbe.Breaker().State() == CircuitClosed {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if adProbe.Breaker().State() != CircuitClosed {
			t.Fatalf("expected probe loop to close circuit breaker")
		}
		adProbe.Close()
		adProbe.Close() // idempotent
	})
}

func TestClientSDKAndRFC6455Framing(t *testing.T) {
	t.Parallel()

	t.Run("RFC 6455 frame roundtrip across payload sizes", func(t *testing.T) {
		t.Parallel()
		for _, size := range []int{0, 42, 300, 70000} {
			payload := bytes.Repeat([]byte{0xAB}, size)
			var buf bytes.Buffer
			if err := WriteWSBinaryFrame(&buf, payload, true); err != nil {
				t.Fatalf("WriteWSBinaryFrame(%d): %v", size, err)
			}
			op, got, err := ReadWSFrame(bufio.NewReader(&buf), MaxWSFrameBytes, true)
			if err != nil {
				t.Fatalf("ReadWSFrame(%d): %v", size, err)
			}
			if op != WSOpcodeBinary || !bytes.Equal(got, payload) {
				t.Fatalf("frame mismatch for size %d", size)
			}
		}

		// Reject unmasked client frame when expectMasked=true.
		var unmasked bytes.Buffer
		_ = WriteWSBinaryFrame(&unmasked, []byte("hi"), false)
		if _, _, err := ReadWSFrame(bufio.NewReader(&unmasked), MaxWSFrameBytes, true); !errors.Is(err, errWSUnmaskedFrame) {
			t.Fatalf("expected errWSUnmaskedFrame, got %v", err)
		}

		// Reject oversized frame before allocation.
		var big bytes.Buffer
		_ = WriteWSBinaryFrame(&big, make([]byte, 200), true)
		if _, _, err := ReadWSFrame(bufio.NewReader(&big), 100, true); !errors.Is(err, errWSFrameTooLarge) {
			t.Fatalf("expected errWSFrameTooLarge, got %v", err)
		}
	})

	t.Run("Client SDK full flow, async delivery, and ClientError.Unwrap", func(t *testing.T) {
		t.Parallel()
		deliveredCh := make(chan struct{}, 2)
		webhookSink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			select {
			case deliveredCh <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer webhookSink.Close()

		auth, err := NewAuthPolicy(AuthModeLocalRBAC, "tok-a:tenant-a:render:write")
		if err != nil {
			t.Fatalf("NewAuthPolicy: %v", err)
		}
		h := newTestServer(t, auth, nil, true, 4, "")
		srv := h.srv

		client := NewClient(srv.URL, "tenant-a", WithBearerToken("tok-a"), WithRole(RoleRenderWrite), WithHTTPClient(srv.Client()))

		// Async submit returns 202.
		rec, err := client.Submit(t.Context(), "idem-async-1", &PipelineRequest{
			WebhookURL:   webhookSink.URL + "/async",
			Async:        true,
			EventPayload: json.RawMessage(`{"async":true}`),
		})
		if err != nil {
			t.Fatalf("Submit async: %v", err)
		}

		select {
		case <-deliveredCh:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for async webhook delivery")
		}

		// Poll until status is delivered.
		var latest *StateRecord
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			latest, err = client.GetPipeline(t.Context(), rec.ID)
			if err == nil && latest.Status == StatusDelivered {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if latest == nil || latest.Status != StatusDelivered {
			t.Fatalf("expected delivered async record, got %+v", latest)
		}

		snapResp, err := client.GetSnapshot(t.Context(), rec.ID, 0)
		if err != nil || snapResp.Snapshot == nil || snapResp.Status != StatusDelivered {
			t.Fatalf("GetSnapshot failed: resp=%+v err=%v", snapResp, err)
		}

		deltas, err := client.GetDeltas(t.Context(), rec.ID, 1)
		if err != nil || len(deltas) == 0 {
			t.Fatalf("GetDeltas failed: len=%d err=%v", len(deltas), err)
		}

		// ConnectWS, Recv initial sync, RequestSync, Close.
		ws, err := client.ConnectWS(t.Context(), rec.ID, 0)
		if err != nil {
			t.Fatalf("ConnectWS: %v", err)
		}
		msg, err := ws.Recv(t.Context())
		if err != nil || msg.Kind != "sync" || msg.Snapshot == nil {
			t.Fatalf("initial sync recv failed: msg=%+v err=%v", msg, err)
		}
		if err := ws.RequestSync(1); err != nil {
			t.Fatalf("RequestSync: %v", err)
		}
		syncMsg, err := ws.Recv(t.Context())
		if err != nil || syncMsg.Kind != "sync" || len(syncMsg.Deltas) == 0 {
			t.Fatalf("RequestSync recv failed: msg=%+v err=%v", syncMsg, err)
		}
		if err := ws.Close(); err != nil {
			t.Fatalf("ws.Close: %v", err)
		}

		// ClientError.Unwrap with ErrNotFound.
		_, err = client.GetPipeline(t.Context(), "swp_does_not_exist")
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound, got %v", err)
		}
		var ce *ClientError
		if !errors.As(err, &ce) || ce.Error() == "" || ce.Unwrap() != ErrNotFound {
			t.Fatalf("unexpected ClientError: %+v", ce)
		}
	})
}

func TestSLA_50ConcurrentWebSocketSessions(t *testing.T) {
	t.Parallel()

	const sessionCount = 50
	auth, err := NewAuthPolicy(AuthModeLocalRBAC, "tok-a:tenant-a:render:write")
	if err != nil {
		t.Fatalf("NewAuthPolicy: %v", err)
	}

	webhookSink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer webhookSink.Close()

	h := newTestServer(t, auth, nil, true, 64, "")
	srv, hub := h.srv, h.hub
	client := NewClient(srv.URL, "tenant-a", WithBearerToken("tok-a"))

	rec, err := client.Submit(t.Context(), "idem-sla-ws-50", &PipelineRequest{
		WebhookURL:   webhookSink.URL + "/sla",
		EventPayload: json.RawMessage(`{"sla":"ws50"}`),
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	sessions := make([]*WSSession, sessionCount)
	for i := range sessionCount {
		sess, err := client.ConnectWS(t.Context(), rec.ID, rec.Lamport)
		if err != nil {
			t.Fatalf("ConnectWS[%d]: %v", i, err)
		}
		sessions[i] = sess
		defer func(s *WSSession) { _ = s.Close() }(sess)

		// Drain initial sync message.
		ctxInit, cancelInit := context.WithTimeout(t.Context(), 2*time.Second)
		initMsg, err := sess.Recv(ctxInit)
		cancelInit()
		if err != nil || initMsg.Kind != "sync" {
			t.Fatalf("session[%d] initial sync failed: msg=%+v err=%v", i, initMsg, err)
		}
	}

	if active := hub.ActiveSessions(); active != sessionCount {
		t.Fatalf("expected %d active sessions, got %d", sessionCount, active)
	}

	latencies := make([]time.Duration, sessionCount)
	errCh := make(chan error, sessionCount)
	ready := make(chan struct{}, sessionCount)
	var wg sync.WaitGroup

	var broadcastStart atomic.Int64

	for i := range sessionCount {
		wg.Add(1)
		go func(idx int, s *WSSession) {
			defer wg.Done()
			ready <- struct{}{}
			ctxRecv, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			msg, err := s.Recv(ctxRecv)
			if err != nil {
				errCh <- fmt.Errorf("session %d recv: %w", idx, err)
				return
			}
			if msg.Kind != "delta" {
				errCh <- fmt.Errorf("session %d expected delta, got %q", idx, msg.Kind)
				return
			}
			elapsed := time.Since(time.Unix(0, broadcastStart.Load()))
			latencies[idx] = elapsed
		}(i, sessions[i])
	}

	for range sessionCount {
		<-ready
	}
	time.Sleep(10 * time.Millisecond)

	broadcastStart.Store(time.Now().UnixNano())
	hub.Broadcast("tenant-a", rec.ID, WSMessage{
		Kind:       "delta",
		PipelineID: rec.ID,
		TenantID:   "tenant-a",
		Deltas: []StateDelta{
			{
				Sequence: 99,
				Lamport:  rec.Lamport + 1,
				NodeID:   "coordinator",
				From:     StatusDelivering,
				To:       StatusDelivered,
				Detail:   "sla-broadcast",
			},
		},
	})

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent WS session error: %v", err)
	}

	slices.Sort(latencies)
	p95Idx := (sessionCount*95 + 99) / 100
	if p95Idx >= sessionCount {
		p95Idx = sessionCount - 1
	}
	p95 := latencies[p95Idx]
	t.Logf("SLA 50-WS-sessions P95 latency = %s (max = %s)", p95, latencies[sessionCount-1])
	if p95 >= 45*time.Millisecond {
		t.Fatalf("SLA violation: 50-session WS P95 latency %s >= 45ms", p95)
	}
}

func TestSLA_ReconnectDeltaCatchUp(t *testing.T) {
	t.Parallel()

	auth, err := NewAuthPolicy(AuthModeLocalRBAC, "tok-a:tenant-a:render:write")
	if err != nil {
		t.Fatalf("NewAuthPolicy: %v", err)
	}

	tr := &stubTransport{
		deliverFn: func(_ context.Context, _ *PipelineRequest, _, _ string, _ int64, _ string) (int, error) {
			return http.StatusServiceUnavailable, &RetryableError{HTTPStatus: 503, Message: "offline"}
		},
	}
	h := newTestServer(t, auth, tr, true, 16, "")
	srv, svc, store := h.srv, h.svc, h.store
	client := NewClient(srv.URL, "tenant-a", WithBearerToken("tok-a"))

	// Create record that enters StatusDegradedFallback (non-terminal, allows further transitions).
	rec, err := client.Submit(t.Context(), "idem-sla-reconnect", &PipelineRequest{
		WebhookURL:   "https://hooks.example.com/reconnect",
		EventPayload: json.RawMessage(`{"reconnect":true}`),
	})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	// Connect WS, read initial sync at Lamport L, then disconnect.
	ws1, err := client.ConnectWS(t.Context(), rec.ID, 0)
	if err != nil {
		t.Fatalf("ConnectWS initial: %v", err)
	}
	initMsg, err := ws1.Recv(t.Context())
	if err != nil || initMsg.Kind != "sync" {
		t.Fatalf("initial sync failed: msg=%+v err=%v", initMsg, err)
	}
	lastLamport := initMsg.Snapshot.Lamport
	_ = ws1.Close()

	// Apply additional state transitions while client is disconnected.
	liveRec, err := store.GetForTenant("tenant-a", rec.ID)
	if err != nil {
		t.Fatalf("GetForTenant: %v", err)
	}
	for _, st := range []PipelineStatus{StatusReconciling, StatusDelivering, StatusDelivered} {
		if err := svc.transitionAndBroadcast(liveRec, st, "node-b", "catchup-"+string(st), nil); err != nil {
			t.Fatalf("transitionAndBroadcast(%s): %v", st, err)
		}
	}

	// Measure reconnect delta catch-up via ConnectWS(..., L).
	startWS := time.Now()
	ws2, err := client.ConnectWS(t.Context(), rec.ID, lastLamport)
	if err != nil {
		t.Fatalf("ConnectWS reconnect: %v", err)
	}
	defer func() { _ = ws2.Close() }()
	catchupMsg, err := ws2.Recv(t.Context())
	wsElapsed := time.Since(startWS)
	if err != nil || catchupMsg.Kind != "sync" {
		t.Fatalf("reconnect sync failed: msg=%+v err=%v", catchupMsg, err)
	}
	if len(catchupMsg.Deltas) != 3 {
		t.Fatalf("expected 3 missed deltas via ConnectWS, got %d", len(catchupMsg.Deltas))
	}
	if wsElapsed >= 250*time.Millisecond {
		t.Fatalf("SLA violation: WS reconnect catch-up %s >= 250ms", wsElapsed)
	}

	// Measure catch-up via RequestSync(L).
	startReqSync := time.Now()
	if err := ws2.RequestSync(lastLamport); err != nil {
		t.Fatalf("RequestSync: %v", err)
	}
	reqSyncMsg, err := ws2.Recv(t.Context())
	reqSyncElapsed := time.Since(startReqSync)
	if err != nil || len(reqSyncMsg.Deltas) != 3 {
		t.Fatalf("RequestSync catch-up failed: len=%d err=%v", len(reqSyncMsg.Deltas), err)
	}
	if reqSyncElapsed >= 250*time.Millisecond {
		t.Fatalf("SLA violation: RequestSync catch-up %s >= 250ms", reqSyncElapsed)
	}

	// Measure catch-up via REST GetDeltas(..., L).
	startREST := time.Now()
	restDeltas, err := client.GetDeltas(t.Context(), rec.ID, lastLamport)
	restElapsed := time.Since(startREST)
	if err != nil || len(restDeltas) != 3 {
		t.Fatalf("GetDeltas failed: len=%d err=%v", len(restDeltas), err)
	}
	if restElapsed >= 250*time.Millisecond {
		t.Fatalf("SLA violation: REST GetDeltas catch-up %s >= 250ms", restElapsed)
	}
	t.Logf("SLA reconnect catch-up: ws=%s requestSync=%s rest=%s", wsElapsed, reqSyncElapsed, restElapsed)
}

func TestSLA_OfflineFallbackUnder500ms(t *testing.T) {
	t.Parallel()

	failingSink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer failingSink.Close()

	auth, err := NewAuthPolicy(AuthModeLocalRBAC, "tok-a:tenant-a:render:write")
	if err != nil {
		t.Fatalf("NewAuthPolicy: %v", err)
	}

	h := newTestServer(t, auth, nil, true, 16, "")
	srv, store, signer := h.srv, h.store, h.signer
	client := NewClient(srv.URL, "tenant-a", WithBearerToken("tok-a"))

	rawPayload := json.RawMessage(`{"event":"render.complete","doc_id":"doc-77"}`)
	canonicalPayload, err := canonicalJSONBytes(rawPayload)
	if err != nil {
		t.Fatalf("canonicalJSONBytes: %v", err)
	}
	sum := sha256.Sum256(canonicalPayload)
	wantSHA := hex.EncodeToString(sum[:])

	start := time.Now()
	rec, err := client.Submit(t.Context(), "idem-sla-fallback", &PipelineRequest{
		WebhookURL:   failingSink.URL + "/down",
		EventPayload: rawPayload,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Submit fallback failed: %v", err)
	}
	t.Logf("SLA offline fallback wall-clock = %s", elapsed)
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("SLA violation: offline fallback took %s >= 500ms", elapsed)
	}
	if rec.Status != StatusDegradedFallback || !rec.DegradedFallbackUsed || rec.OfflineReceipt == nil {
		t.Fatalf("expected degraded_fallback with OfflineReceipt, got %+v", rec)
	}
	rcpt := rec.OfflineReceipt
	if rcpt.PayloadSHA256 != wantSHA {
		t.Fatalf("receipt PayloadSHA256 mismatch: %q vs %q", rcpt.PayloadSHA256, wantSHA)
	}
	if err := signer.Verify(rcpt.KeyID, rcpt.Timestamp, canonicalPayload, rcpt.Signature, time.Now().UTC()); err != nil {
		t.Fatalf("OfflineReceipt HMAC signature verification failed: %v", err)
	}
	if queued := store.ListOfflineReceipts("tenant-a"); len(queued) != 1 || queued[0].ReceiptID != rcpt.ReceiptID {
		t.Fatalf("expected offline receipt queued in store, got %+v", queued)
	}
}

func TestModuleLifecycle(t *testing.T) {
	t.Parallel()

	mod := new(Module)
	desc := mod.Descriptor()
	if desc.ID != "signed_webhook_pipelines" || desc.New == nil || desc.FlagSet == nil {
		t.Fatalf("unexpected ModuleDescriptor: %+v", desc)
	}

	// Unprovisioned Ready and Checks fail.
	unprov := new(Module)
	if err := unprov.Ready(t.Context()); err == nil {
		t.Fatalf("expected unprovisioned Ready to fail")
	}
	unprovChecks, err := unprov.Checks()
	if err != nil || len(unprovChecks) != 1 {
		t.Fatalf("Checks() failed: len=%d err=%v", len(unprovChecks), err)
	}
	unprovChecker := health.NewChecker(unprovChecks...)
	if res := unprovChecker.Check(t.Context()); res.Status != health.StatusDown {
		t.Fatalf("expected unprovisioned health status down, got %s", res.Status)
	}
	if unprov.AsyncCount() != 0 {
		t.Fatalf("expected 0 AsyncCount before provision")
	}

	// Provision with valid flags.
	fs := desc.FlagSet
	stateFile := filepath.Join(t.TempDir(), "mod-state.json")
	if err := fs.Parse([]string{
		"--signed-webhook-pipelines-state-file=" + stateFile,
		"--signed-webhook-pipelines-auth-mode=local-rbac",
		"--signed-webhook-pipelines-rbac-tokens=tok1:tenant-1:render:write",
		"--signed-webhook-pipelines-signing-key-id=k-main",
		"--signed-webhook-pipelines-signing-secret=mod-secret",
		"--signed-webhook-pipelines-rotated-keys=k-prev:prev-secret",
		"--signed-webhook-pipelines-max-ws-sessions=64",
	}); err != nil {
		t.Fatalf("fs.Parse: %v", err)
	}

	gctx := gotenberg.NewContext(gotenberg.ParsedFlags{FlagSet: fs}, []gotenberg.ModuleDescriptor{desc})
	if err := mod.Provision(gctx); err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if err := mod.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if err := mod.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := mod.Ready(t.Context()); err != nil {
		t.Fatalf("Ready after provision: %v", err)
	}
	checks, err := mod.Checks()
	if err != nil || len(checks) != 1 {
		t.Fatalf("provisioned Checks() failed: len=%d err=%v", len(checks), err)
	}
	checker := health.NewChecker(checks...)
	if res := checker.Check(t.Context()); res.Status != health.StatusUp {
		t.Fatalf("expected provisioned health status up, got %s", res.Status)
	}
	routes, err := mod.Routes()
	if err != nil || len(routes) != 5 {
		t.Fatalf("expected 5 routes, got %d (err=%v)", len(routes), err)
	}
	report := mod.Report()
	if report.Name == "" || len(report.Fields) == 0 {
		t.Fatalf("unexpected empty Report: %+v", report)
	}
	if mod.Service() == nil {
		t.Fatalf("expected non-nil Service()")
	}
	if err := mod.Stop(t.Context()); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	// Disabled routes returns nil.
	mod.disableRoutes = true
	if r, err := mod.Routes(); err != nil || len(r) != 0 {
		t.Fatalf("expected 0 routes when disabled, got %d, %v", len(r), err)
	}
	if rep := mod.Report(); rep.Fields[0].Text != "disabled" {
		t.Fatalf("expected disabled report field, got %+v", rep.Fields[0])
	}

	// Validate rejects invalid config.
	badMod := &Module{
		authMode:      "bogus",
		signingKeyID:  "",
		signingSecret: "",
		maxWSSessions: 0,
	}
	if err := badMod.Validate(); err == nil {
		t.Fatalf("expected Validate to fail on invalid config")
	}
}

func TestWSHubCapacityAndCloseAll(t *testing.T) {
	t.Parallel()

	hub := NewWSHub(1)
	if !hub.HasCapacity() {
		t.Fatalf("expected capacity available")
	}
	c1, c2 := net.Pipe()
	defer func() {
		_ = c1.Close()
		_ = c2.Close()
	}()

	ws1, err := hub.Register("tenant-a", "pipe-1", c1)
	if err != nil {
		t.Fatalf("Register 1: %v", err)
	}
	if hub.HasCapacity() {
		t.Fatalf("expected capacity full")
	}
	c3, c4 := net.Pipe()
	defer func() {
		_ = c3.Close()
		_ = c4.Close()
	}()
	if _, err := hub.Register("tenant-a", "pipe-1", c3); !errors.Is(err, ErrBackpressureSaturated) {
		t.Fatalf("expected ErrBackpressureSaturated, got %v", err)
	}

	hub.Unregister(ws1)
	if hub.ActiveSessions() != 0 {
		t.Fatalf("expected 0 sessions after Unregister")
	}

	hub.CloseAll()
	if hub.HasCapacity() {
		t.Fatalf("expected no capacity after CloseAll")
	}
}

func FuzzPipelineValidation(f *testing.F) {
	f.Add("2026-01-v2", "https://hooks.example.com/v2", "POST", "node-a", `{"ok":true}`, "X-Custom", "val")
	f.Add("2026-01-v2", "https://user:pass@example.com/hook", "POST", "node..1", `{invalid`, "Host", "evil\r\n")
	f.Add("", "http://127.0.0.1/hook", "GET", "", "", "Authorization", "Bearer x")

	f.Fuzz(func(t *testing.T, schema, webhookURL, method, nodeID, payload, hdrKey, hdrVal string) {
		req := &PipelineRequest{
			SchemaVersion: schema,
			WebhookURL:    webhookURL,
			Method:        method,
			NodeID:        nodeID,
			EventPayload:  json.RawMessage(payload),
			ExtraHeaders:  map[string]string{hdrKey: hdrVal},
		}
		err := req.NormalizeAndValidate()
		if err == nil {
			if req.SchemaVersion != SchemaVersionV2 {
				t.Fatalf("accepted unsupported schema %q", req.SchemaVersion)
			}
			if strings.Contains(req.WebhookURL, "\r") || strings.Contains(req.WebhookURL, "\n") {
				t.Fatalf("accepted CRLF in webhook_url %q", req.WebhookURL)
			}
			if !json.Valid(req.EventPayload) {
				t.Fatalf("accepted invalid JSON payload")
			}
		}
	})
}

func FuzzHMACVerifyAndReplay(f *testing.F) {
	signer, err := NewHMACSigner("k1", "fuzz-secret-key", map[string]string{"k0": "fuzz-old-secret"}, 5*time.Minute)
	if err != nil {
		f.Fatalf("NewHMACSigner: %v", err)
	}
	baseNow := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	_, validSig, _ := signer.Sign("k1", baseNow.Unix(), []byte(`{"fuzz":1}`))

	f.Add("k1", int64(0), []byte(`{"fuzz":1}`), validSig)
	f.Add("", int64(600), []byte(`{"fuzz":2}`), "v1=deadbeef")
	f.Add("unknown", int64(-600), []byte(nil), "")

	f.Fuzz(func(t *testing.T, keyID string, skewSec int64, payload []byte, sig string) {
		// Clamp extreme skew to avoid time.Duration int64 overflow in tests.
		if skewSec > 86400 {
			skewSec = 86400
		}
		if skewSec < -86400 {
			skewSec = -86400
		}
		ts := baseNow.Unix() + skewSec
		err := signer.Verify(keyID, ts, payload, sig, baseNow)
		if err == nil {
			if skewSec > 300 || skewSec < -300 {
				t.Fatalf("accepted signature outside replay window: skew=%ds", skewSec)
			}
		}
	})
}

func TestServiceHTTPErrorPathsAndVerifySignature(t *testing.T) {
	t.Parallel()

	auth, err := NewAuthPolicy(AuthModeLocalRBAC, "tok-write:tenant-a:render:write,tok-read:tenant-a:render:read")
	if err != nil {
		t.Fatalf("NewAuthPolicy: %v", err)
	}
	h := newTestServer(t, auth, nil, false, 1, "")
	srv, svc, store, signer := h.srv, h.svc, h.store, h.signer

	// Service.VerifySignature and AsyncCount
	now := time.Now().UTC()
	ts := now.Unix()
	payload := []byte(`{"verify":true}`)
	keyID, sig, err := signer.Sign("", ts, payload)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if err := svc.VerifySignature(keyID, ts, payload, sig); err != nil {
		t.Fatalf("Service.VerifySignature: %v", err)
	}
	var nilSvc *Service
	if err := nilSvc.VerifySignature(keyID, ts, payload, sig); !errors.Is(err, ErrUnknownSigningKey) {
		t.Fatalf("expected ErrUnknownSigningKey for nil service, got %v", err)
	}
	if nilSvc.AsyncCount() != 0 {
		t.Fatalf("expected 0 AsyncCount for nil service")
	}
	_ = svc.AsyncCount()

	doReq := func(method, path, body string, headers map[string]string) *http.Response {
		t.Helper()
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+path, r)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		return resp
	}

	// 401 unauthorized on POST and GET
	resp := doReq(http.MethodPost, signedWebhookPipelinesBasePath, `{}`, map[string]string{"Gotenberg-Trace": "trace-401"})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on POST without auth, got %d", resp.StatusCode)
	}

	// 403 forbidden (read role trying to POST)
	resp = doReq(http.MethodPost, signedWebhookPipelinesBasePath, `{}`, map[string]string{
		"Authorization": "Bearer tok-read",
		"X-Tenant-ID":   "tenant-a",
	})
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for read role on POST, got %d", resp.StatusCode)
	}

	writeHdrs := map[string]string{
		"Authorization":   "Bearer tok-write",
		"X-Tenant-ID":     "tenant-a",
		"Gotenberg-Trace": "trace-hdr-1",
	}

	// Missing Idempotency-Key -> 400
	resp = doReq(http.MethodPost, signedWebhookPipelinesBasePath, `{}`, writeHdrs)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing Idempotency-Key, got %d", resp.StatusCode)
	}

	// Invalid JSON -> 400
	badJSONHdrs := maps.Clone(writeHdrs)
	badJSONHdrs["Idempotency-Key"] = "idem-bad-json"
	resp = doReq(http.MethodPost, signedWebhookPipelinesBasePath, `{not-json`, badJSONHdrs)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid JSON, got %d", resp.StatusCode)
	}

	// SSRF embedded userinfo -> 403
	ssrfHdrs := maps.Clone(writeHdrs)
	ssrfHdrs["Idempotency-Key"] = "idem-ssrf-userinfo"
	resp = doReq(http.MethodPost, signedWebhookPipelinesBasePath, `{"webhook_url":"https://u:p@example.com/hook","event_payload":{"a":1}}`, ssrfHdrs)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for userinfo SSRF, got %d", resp.StatusCode)
	}

	// Schema validation failure -> 400
	schemaHdrs := maps.Clone(writeHdrs)
	schemaHdrs["Idempotency-Key"] = "idem-bad-schema"
	resp = doReq(http.MethodPost, signedWebhookPipelinesBasePath, `{"schema_version":"v0","webhook_url":"https://example.com/hook","event_payload":{"a":1}}`, schemaHdrs)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad schema, got %d", resp.StatusCode)
	}

	// Create a record directly in store so we can test GET / snapshot / deltas / ws error paths.
	rec, _, err := store.CreateOrGetIdempotent("tenant-a", "idem-direct", "https://example.com/h", "POST", "k-primary", "sha", 2, "node-a", "corr-1", now)
	if err != nil {
		t.Fatalf("CreateOrGetIdempotent: %v", err)
	}

	// Invalid ID on GET, snapshot, deltas, ws -> 400
	for _, suffix := range []string{"/bad..id", "/bad..id/snapshot", "/bad..id/deltas", "/bad..id/ws"} {
		r := doReq(http.MethodGet, signedWebhookPipelinesBasePath+suffix, "", writeHdrs)
		_ = r.Body.Close()
		if r.StatusCode != http.StatusBadRequest {
			t.Fatalf("GET %s expected 400, got %d", suffix, r.StatusCode)
		}
	}

	// Invalid since_lamport on snapshot, deltas, ws -> 400
	for _, suffix := range []string{"/snapshot?since_lamport=abc", "/deltas?since_lamport=-1", "/ws?since_lamport=xyz"} {
		r := doReq(http.MethodGet, signedWebhookPipelinesBasePath+"/"+rec.ID+suffix, "", writeHdrs)
		_ = r.Body.Close()
		if r.StatusCode != http.StatusBadRequest {
			t.Fatalf("GET %s expected 400, got %d", suffix, r.StatusCode)
		}
	}

	// Missing WS upgrade headers -> 400
	r := doReq(http.MethodGet, signedWebhookPipelinesBasePath+"/"+rec.ID+"/ws", "", writeHdrs)
	_ = r.Body.Close()
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("GET /ws without upgrade headers expected 400, got %d", r.StatusCode)
	}

	// WS backpressure (maxWSSessions=1): first succeeds, second returns 429 OWN01_BACKPRESSURE_LIMIT.
	client := NewClient(srv.URL, "tenant-a", WithBearerToken("tok-write"))
	ws1, err := client.ConnectWS(t.Context(), rec.ID, 0)
	if err != nil {
		t.Fatalf("first ConnectWS: %v", err)
	}
	defer func() { _ = ws1.Close() }()
	if _, err := ws1.Recv(t.Context()); err != nil {
		t.Fatalf("ws1 initial Recv: %v", err)
	}

	_, err = client.ConnectWS(t.Context(), rec.ID, 0)
	if !errors.Is(err, ErrBackpressureSaturated) {
		t.Fatalf("second ConnectWS expected ErrBackpressureSaturated, got %v", err)
	}
}

func TestClientEdgeCasesAndTLSWebSocket(t *testing.T) {
	t.Parallel()

	// ClientError.Error() and Unwrap() branches + mapStatusToSentinel.
	var nilCE *ClientError
	if nilCE.Error() != "" || nilCE.Unwrap() != nil {
		t.Fatalf("nil ClientError mismatch")
	}
	ceMsg := &ClientError{StatusCode: 400, Envelope: ErrorEnvelope{Message: "bad input"}}
	if !strings.Contains(ceMsg.Error(), "bad input") {
		t.Fatalf("unexpected ClientError.Error(): %q", ceMsg.Error())
	}
	ceErr := &ClientError{StatusCode: 500, Err: errors.New("boom")}
	if !strings.Contains(ceErr.Error(), "boom") {
		t.Fatalf("unexpected ClientError.Error(): %q", ceErr.Error())
	}
	ceBare := &ClientError{StatusCode: 502}
	if !strings.Contains(ceBare.Error(), "502") {
		t.Fatalf("unexpected ClientError.Error(): %q", ceBare.Error())
	}

	sentinelCases := []struct {
		status int
		code   string
		want   error
	}{
		{403, ErrorCodeSSRFBlocked, ErrSSRFBlocked},
		{409, ErrorCodeConflict, ErrIdempotencyConflict},
		{429, ErrorCodeBackpressure, ErrBackpressureSaturated},
		{401, ErrorCodeUnauthorized, ErrUnauthorized},
		{403, ErrorCodeForbidden, ErrForbidden},
		{404, ErrorCodeNotFound, ErrNotFound},
		{400, ErrorCodeValidationFailed, ErrInvalidSchema},
		{413, "", ErrInvalidSchema},
		{401, "", ErrUnauthorized},
		{403, "", ErrForbidden},
		{404, "", ErrNotFound},
		{409, "", ErrIdempotencyConflict},
		{429, "", ErrBackpressureSaturated},
		{503, "", ErrCircuitOpen},
		{500, "", nil},
	}
	for _, tc := range sentinelCases {
		if got := mapStatusToSentinel(tc.status, tc.code); got != tc.want {
			t.Fatalf("mapStatusToSentinel(%d, %q) = %v, want %v", tc.status, tc.code, got, tc.want)
		}
	}

	// Nil client validation errors.
	var nilClient *Client
	if _, err := nilClient.Submit(t.Context(), "k", &PipelineRequest{}); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("nilClient.Submit expected ErrInvalidSchema, got %v", err)
	}
	if _, err := nilClient.GetPipeline(t.Context(), "id"); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("nilClient.GetPipeline expected ErrInvalidSchema, got %v", err)
	}
	if _, err := nilClient.GetSnapshot(t.Context(), "id", 0); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("nilClient.GetSnapshot expected ErrInvalidSchema, got %v", err)
	}
	if _, err := nilClient.GetDeltas(t.Context(), "id", 0); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("nilClient.GetDeltas expected ErrInvalidSchema, got %v", err)
	}
	if _, err := nilClient.ConnectWS(t.Context(), "id", 0); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("nilClient.ConnectWS expected ErrInvalidSchema, got %v", err)
	}

	// Nil WSSession checks.
	var nilWS *WSSession
	if _, err := nilWS.Recv(t.Context()); !errors.Is(err, ErrWSProtocolViolation) {
		t.Fatalf("nilWS.Recv expected ErrWSProtocolViolation, got %v", err)
	}
	if err := nilWS.RequestSync(0); !errors.Is(err, ErrWSProtocolViolation) {
		t.Fatalf("nilWS.RequestSync expected ErrWSProtocolViolation, got %v", err)
	}
	if err := nilWS.Close(); err != nil {
		t.Fatalf("nilWS.Close expected nil, got %v", err)
	}

	// WSSession.Recv handles server Ping -> Pong, Pong skip, Binary, and Close -> EOF.
	serverConn, clientConn := net.Pipe()
	defer func() {
		_ = serverConn.Close()
		_ = clientConn.Close()
	}()
	sess := &WSSession{
		conn:       clientConn,
		reader:     bufio.NewReader(clientConn),
		pipelineID: "p1",
		tenantID:   "t1",
	}
	go func() {
		sr := bufio.NewReader(serverConn)
		_ = writeWSFrame(serverConn, WSOpcodePing, []byte("hb"), false)
		// Drain client pong.
		_, _, _ = ReadWSFrame(sr, MaxWSFrameBytes, true)
		_ = writeWSFrame(serverConn, WSOpcodePong, nil, false)
		payload, _ := json.Marshal(WSMessage{Kind: "delta", PipelineID: "p1"})
		_ = WriteWSBinaryFrame(serverConn, payload, false)
		_ = writeWSFrame(serverConn, WSOpcodeClose, nil, false)
		// Drain client close frame so net.Pipe write does not block.
		_, _, _ = ReadWSFrame(sr, MaxWSFrameBytes, true)
	}()

	msg, err := sess.Recv(t.Context())
	if err != nil || msg.Kind != "delta" {
		t.Fatalf("Recv after Ping/Pong failed: msg=%+v err=%v", msg, err)
	}
	if _, err := sess.Recv(t.Context()); !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF on Close frame, got %v", err)
	}

	// TLS WebSocket handshake via httptest.NewTLSServer.
	auth, err := NewAuthPolicy(AuthModePermissiveDev, "")
	if err != nil {
		t.Fatalf("NewAuthPolicy: %v", err)
	}
	signer, err := NewHMACSigner("k1", "tls-secret", nil, DefaultReplayWindow)
	if err != nil {
		t.Fatalf("NewHMACSigner: %v", err)
	}
	store, err := NewStateStore("", 10)
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}
	rec, _, err := store.CreateOrGetIdempotent("tenant-tls", "idem-tls", "https://example.com/h", "POST", "k1", "sha", 2, "node-a", "c1", time.Now().UTC())
	if err != nil {
		t.Fatalf("CreateOrGetIdempotent: %v", err)
	}
	adapter := NewResilientAdapter(&stubTransport{}, signer, true)
	hub := NewWSHub(8)
	svc := NewService(store, adapter, signer, hub, auth, nil)
	e := echo.New()
	e.GET(signedWebhookPipelinesBasePath+"/:id/ws", svc.HandleWebSocket)
	tlsSrv := httptest.NewTLSServer(e)
	defer func() {
		svc.Close(context.Background())
		adapter.Close()
		tlsSrv.Close()
	}()

	tlsClient := NewClient(tlsSrv.URL, "tenant-tls", WithHTTPClient(tlsSrv.Client()))
	tlsWS, err := tlsClient.ConnectWS(t.Context(), rec.ID, 0)
	if err != nil {
		t.Fatalf("TLS ConnectWS: %v", err)
	}
	defer func() { _ = tlsWS.Close() }()
	tlsMsg, err := tlsWS.Recv(t.Context())
	if err != nil || tlsMsg.Kind != "sync" {
		t.Fatalf("TLS Recv failed: msg=%+v err=%v", tlsMsg, err)
	}
}

func TestAdapterAndReconcilerEdgeCases(t *testing.T) {
	t.Parallel()

	// NewCircuitBreaker defaults on non-positive inputs.
	cb := NewCircuitBreaker(0, 0, 0)
	if cb.failureThreshold != defaultBreakerFailureThreshold || cb.failureWindow != defaultBreakerFailureWindow {
		t.Fatalf("expected default breaker bounds, got %+v", cb)
	}

	// RetryableError & ProviderUnavailableError edge methods.
	var nilRetry *RetryableError
	if nilRetry.Error() != "" || nilRetry.Unwrap() != nil {
		t.Fatalf("nil RetryableError mismatch")
	}
	r1 := &RetryableError{HTTPStatus: 503, Message: "down", Err: errors.New("eof")}
	if !strings.Contains(r1.Error(), "down") || r1.Unwrap() == nil {
		t.Fatalf("RetryableError r1 mismatch")
	}
	r2 := &RetryableError{Err: errors.New("reset")}
	if r2.Error() != "reset" {
		t.Fatalf("RetryableError r2 mismatch: %q", r2.Error())
	}
	r3 := &RetryableError{HTTPStatus: 429}
	if !strings.Contains(r3.Error(), "429") {
		t.Fatalf("RetryableError r3 mismatch: %q", r3.Error())
	}

	var nilProv *ProviderUnavailableError
	if nilProv.Error() != "" || nilProv.Unwrap() != nil || nilProv.Is(ErrCircuitOpen) {
		t.Fatalf("nil ProviderUnavailableError mismatch")
	}
	p1 := &ProviderUnavailableError{Code: ErrorCodeProviderUnavailable, Message: "open", Err: ErrCircuitOpen}
	if !errors.Is(p1, ErrCircuitOpen) || !strings.Contains(p1.Error(), "open") {
		t.Fatalf("ProviderUnavailableError p1 mismatch")
	}
	p2 := &ProviderUnavailableError{Code: ErrorCodeProviderUnavailable, Message: "no cause"}
	if !strings.Contains(p2.Error(), "no cause") {
		t.Fatalf("ProviderUnavailableError p2 mismatch")
	}

	// Nil ResilientAdapter edge cases.
	var nilAdapter *ResilientAdapter
	if nilAdapter.SyncTimeout() != DefaultSyncTimeout || nilAdapter.Breaker() != nil {
		t.Fatalf("nil ResilientAdapter getters mismatch")
	}
	if _, err := nilAdapter.Deliver(t.Context(), nil, nil, nil, nil, ""); err == nil {
		t.Fatalf("nil ResilientAdapter Deliver should fail")
	}
	nilAdapter.StartProbeLoop(t.Context())
	nilAdapter.Close()

	// Non-retryable 400 does not retry and releases half-open.
	signer, err := NewHMACSigner("k1", "sec", nil, DefaultReplayWindow)
	if err != nil {
		t.Fatalf("NewHMACSigner: %v", err)
	}
	tr400 := &stubTransport{
		deliverFn: func(_ context.Context, _ *PipelineRequest, _, _ string, _ int64, _ string) (int, error) {
			return http.StatusBadRequest, errors.New("rejected 400")
		},
	}
	ad400 := NewResilientAdapter(tr400, signer, true)
	req := &PipelineRequest{WebhookURL: "https://example.com/h", Method: "POST", EventPayload: json.RawMessage(`{}`)}
	rec := &StateRecord{ID: "swp_400", TenantID: "t1", WebhookURLRedacted: "https://example.com/h", KeyID: "k1"}
	if _, err := ad400.Deliver(t.Context(), nil, rec, req, req.EventPayload, "c"); err == nil {
		t.Fatalf("expected 400 error")
	}
	deliverCalls, _ := tr400.calls()
	if deliverCalls != 1 {
		t.Fatalf("expected 1 attempt on non-retryable 400, got %d", deliverCalls)
	}

	// Circuit open short-circuit triggers fallback immediately.
	for range 5 {
		ad400.Breaker().RecordFailure()
	}
	resOpen, err := ad400.Deliver(t.Context(), nil, rec, req, req.EventPayload, "c")
	if err != nil || !resOpen.DegradedFallback || resOpen.OfflineReceipt == nil || resOpen.Attempts != 0 {
		t.Fatalf("expected immediate offline fallback when circuit open, got res=%+v err=%v", resOpen, err)
	}

	// BuildDeterministicOfflineReceipt edge cases & extractRedactedHost.
	if _, err := BuildDeterministicOfflineReceipt(nil, rec, nil, "", time.Time{}); !errors.Is(err, ErrUnknownSigningKey) {
		t.Fatalf("expected ErrUnknownSigningKey for nil signer, got %v", err)
	}
	if _, err := BuildDeterministicOfflineReceipt(signer, nil, nil, "", time.Time{}); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("expected ErrInvalidSchema for nil rec, got %v", err)
	}
	rcpt, err := BuildDeterministicOfflineReceipt(signer, rec, []byte(`{}`), "", time.Time{})
	if err != nil || rcpt.Reason != "provider_unavailable" || rcpt.TargetHost != "example.com" {
		t.Fatalf("unexpected offline receipt: %+v err=%v", rcpt, err)
	}
	if h := extractRedactedHost("user@host.example.com/path?q=1"); h != "host.example.com" {
		t.Fatalf("extractRedactedHost fallback mismatch: %q", h)
	}
	if h := extractRedactedHost(""); h != "" {
		t.Fatalf("extractRedactedHost empty mismatch: %q", h)
	}
	if got := ComputeAuditChecksum(nil); got != "" {
		t.Fatalf("ComputeAuditChecksum(nil) expected empty, got %q", got)
	}
	if got := parseRotatedKeysMustErr(t, "badformat"); got == nil {
		t.Fatalf("expected error for malformed rotated keys")
	}
}

func parseRotatedKeysMustErr(t *testing.T, raw string) error {
	t.Helper()
	_, err := parseRotatedKeys(raw)
	return err
}

func TestRemediationCycle1Regressions(t *testing.T) {
	t.Parallel()

	t.Run("pretty-printed unsorted JSON EventPayload passes VerifyWebhookRequest", func(t *testing.T) {
		t.Parallel()

		var (
			gotHeaders http.Header
			gotBody    []byte
		)
		receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotHeaders = r.Header.Clone()
			body, _ := io.ReadAll(r.Body)
			gotBody = body
			w.WriteHeader(http.StatusOK)
		}))
		defer receiver.Close()

		auth, err := NewAuthPolicy(AuthModeLocalRBAC, "tok-a:tenant-a:render:write")
		if err != nil {
			t.Fatalf("NewAuthPolicy: %v", err)
		}
		h := newTestServer(t, auth, nil, false, 16, "")

		prettyBody := fmt.Sprintf("{\n  \"webhook_url\": %q,\n  \"event_payload\": {\n    \"z\": 1,\n    \"a\": 2\n  }\n}", receiver.URL+"/pretty")
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, h.srv.URL+signedWebhookPipelinesBasePath, strings.NewReader(prettyBody))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer tok-a")
		req.Header.Set("X-Tenant-ID", "tenant-a")
		req.Header.Set("Idempotency-Key", "idem-pretty-json-1")

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("expected 200, got %d: %s", resp.StatusCode, string(raw))
		}

		if err := VerifyWebhookRequest(h.signer, gotHeaders, gotBody, time.Now().UTC()); err != nil {
			t.Fatalf("VerifyWebhookRequest failed on exact received body bytes (%q): %v", string(gotBody), err)
		}
	})

	t.Run("pre-flight SSRF rejection on async true returns immediate 403", func(t *testing.T) {
		t.Parallel()

		auth, err := NewAuthPolicy(AuthModeLocalRBAC, "tok-a:tenant-a:render:write")
		if err != nil {
			t.Fatalf("NewAuthPolicy: %v", err)
		}
		strictTransport := NewOutboundWebhookTransport(nil, nil, false, false, DefaultConnectTimeout, DefaultSyncTimeout)
		h := newTestServer(t, auth, strictTransport, true, 16, "")

		client := NewClient(h.srv.URL, "tenant-a", WithBearerToken("tok-a"))
		_, err = client.Submit(t.Context(), "idem-async-ssrf", &PipelineRequest{
			WebhookURL:   "http://169.254.169.254/latest/meta-data/",
			Async:        true,
			EventPayload: json.RawMessage(`{"probe":"metadata"}`),
		})
		if !errors.Is(err, ErrSSRFBlocked) {
			t.Fatalf("expected ErrSSRFBlocked on async pre-flight SSRF, got %v", err)
		}
		var ce *ClientError
		if !errors.As(err, &ce) || ce.StatusCode != http.StatusForbidden || ce.Envelope.Code != ErrorCodeSSRFBlocked {
			t.Fatalf("expected 403 OWN01_SSRF_BLOCKED, got %+v", ce)
		}
		if err := strictTransport.ValidateTargetURL(t.Context(), "file:///etc/passwd"); !errors.Is(err, ErrSSRFBlocked) {
			t.Fatalf("expected ErrSSRFBlocked for file scheme in ValidateTargetURL, got %v", err)
		}
		var nilAd *ResilientAdapter
		if err := nilAd.ValidateTargetURL(t.Context(), "https://example.com"); err != nil {
			t.Fatalf("nil adapter ValidateTargetURL expected nil, got %v", err)
		}
		if h.svc.AsyncCount() != 0 {
			t.Fatalf("expected 0 async deliveries enqueued on pre-flight SSRF rejection, got %d", h.svc.AsyncCount())
		}
	})

	t.Run("failed idempotent replay status mapping for 503 vs non-retryable 502", func(t *testing.T) {
		t.Parallel()

		fail500 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer fail500.Close()

		fail400 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
		}))
		defer fail400.Close()

		auth, err := NewAuthPolicy(AuthModeLocalRBAC, "tok-a:tenant-a:render:write")
		if err != nil {
			t.Fatalf("NewAuthPolicy: %v", err)
		}
		h := newTestServer(t, auth, nil, false, 16, "")

		post := func(idemKey, webhookURL string) *http.Response {
			t.Helper()
			body := fmt.Sprintf(`{"webhook_url":%q,"event_payload":{"k":"v"}}`, webhookURL)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, h.srv.URL+signedWebhookPipelinesBasePath, strings.NewReader(body))
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer tok-a")
			req.Header.Set("X-Tenant-ID", "tenant-a")
			req.Header.Set("Idempotency-Key", idemKey)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			return resp
		}

		// Retryable provider unavailable -> 503 + Retry-After: 5 on both initial and replay.
		r1 := post("idem-replay-503", fail500.URL+"/500")
		_ = r1.Body.Close()
		if r1.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("initial 500 target expected 503, got %d", r1.StatusCode)
		}
		r1Replay := post("idem-replay-503", fail500.URL+"/500")
		defer func() { _ = r1Replay.Body.Close() }()
		if r1Replay.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("replay 503 expected 503, got %d", r1Replay.StatusCode)
		}
		if r1Replay.Header.Get("X-Idempotency-Replayed") != "true" || r1Replay.Header.Get("Retry-After") != "5" {
			t.Fatalf("expected replayed + Retry-After: 5, got replayed=%q retry-after=%q",
				r1Replay.Header.Get("X-Idempotency-Replayed"), r1Replay.Header.Get("Retry-After"))
		}

		// Non-retryable delivery failure (400 from target) -> 502 without Retry-After on replay.
		r2 := post("idem-replay-502", fail400.URL+"/400")
		_ = r2.Body.Close()
		if r2.StatusCode != http.StatusBadGateway {
			t.Fatalf("initial 400 target expected 502, got %d", r2.StatusCode)
		}
		r2Replay := post("idem-replay-502", fail400.URL+"/400")
		defer func() { _ = r2Replay.Body.Close() }()
		if r2Replay.StatusCode != http.StatusBadGateway {
			t.Fatalf("replay non-retryable failure expected 502, got %d", r2Replay.StatusCode)
		}
		if r2Replay.Header.Get("X-Idempotency-Replayed") != "true" {
			t.Fatalf("expected X-Idempotency-Replayed: true on 502 replay")
		}
		if ra := r2Replay.Header.Get("Retry-After"); ra != "" {
			t.Fatalf("expected empty Retry-After on non-retryable 502 replay, got %q", ra)
		}
	})

	t.Run("RFC 6455 handshake hardening and concurrent Ping Pong under broadcast", func(t *testing.T) {
		t.Parallel()

		auth, err := NewAuthPolicy(AuthModeLocalRBAC, "tok-a:tenant-a:render:write")
		if err != nil {
			t.Fatalf("NewAuthPolicy: %v", err)
		}
		h := newTestServer(t, auth, nil, true, 16, "")
		rec, _, err := h.store.CreateOrGetIdempotent("tenant-a", "idem-ws-hardening", "https://example.com/h", "POST", "k-primary", "sha", 2, "node-a", "c1", time.Now().UTC())
		if err != nil {
			t.Fatalf("CreateOrGetIdempotent: %v", err)
		}

		// 1. Missing Connection: Upgrade -> 400.
		reqNoConn, err := http.NewRequestWithContext(t.Context(), http.MethodGet, h.srv.URL+signedWebhookPipelinesBasePath+"/"+rec.ID+"/ws", nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		reqNoConn.Header.Set("Authorization", "Bearer tok-a")
		reqNoConn.Header.Set("X-Tenant-ID", "tenant-a")
		reqNoConn.Header.Set("Upgrade", "websocket")
		reqNoConn.Header.Set("Sec-WebSocket-Version", "13")
		reqNoConn.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
		respNoConn, err := http.DefaultClient.Do(reqNoConn)
		if err != nil {
			t.Fatalf("Do reqNoConn: %v", err)
		}
		_ = respNoConn.Body.Close()
		if respNoConn.StatusCode != http.StatusBadRequest {
			t.Fatalf("missing Connection: Upgrade expected 400, got %d", respNoConn.StatusCode)
		}

		// 2. Invalid (non-16-byte) Sec-WebSocket-Key -> 400.
		reqBadKey, err := http.NewRequestWithContext(t.Context(), http.MethodGet, h.srv.URL+signedWebhookPipelinesBasePath+"/"+rec.ID+"/ws", nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		reqBadKey.Header.Set("Authorization", "Bearer tok-a")
		reqBadKey.Header.Set("X-Tenant-ID", "tenant-a")
		reqBadKey.Header.Set("Upgrade", "websocket")
		reqBadKey.Header.Set("Connection", "Upgrade")
		reqBadKey.Header.Set("Sec-WebSocket-Version", "13")
		reqBadKey.Header.Set("Sec-WebSocket-Key", "c2hvcnQ=") // "short" (5 bytes, not 16)
		respBadKey, err := http.DefaultClient.Do(reqBadKey)
		if err != nil {
			t.Fatalf("Do reqBadKey: %v", err)
		}
		_ = respBadKey.Body.Close()
		if !hasConnectionUpgrade([]string{"keep-alive, Upgrade"}) {
			t.Fatalf("expected hasConnectionUpgrade to accept comma-separated tokens")
		}
		if hasConnectionUpgrade([]string{"keep-alive"}) {
			t.Fatalf("expected hasConnectionUpgrade to reject keep-alive only")
		}
		if !headerContainsToken([]string{"keep-alive, Upgrade"}, "upgrade") {
			t.Fatalf("expected headerContainsToken to match upgrade")
		}
		if headerContainsToken([]string{"close"}, "upgrade") {
			t.Fatalf("expected headerContainsToken to reject close")
		}
		if respBadKey.StatusCode != http.StatusBadRequest {
			t.Fatalf("invalid Sec-WebSocket-Key expected 400, got %d", respBadKey.StatusCode)
		}

		// 3. Concurrent client WSOpcodePing + live hub.Broadcast under -race.
		client := NewClient(h.srv.URL, "tenant-a", WithBearerToken("tok-a"))
		ws, err := client.ConnectWS(t.Context(), rec.ID, 0)
		if err != nil {
			t.Fatalf("ConnectWS: %v", err)
		}
		defer func() { _ = ws.Close() }()

		// Drain initial sync message.
		if _, err := ws.Recv(t.Context()); err != nil {
			t.Fatalf("initial Recv: %v", err)
		}

		const (
			pingCount      = 12
			broadcastCount = 12
		)

		var sendWG sync.WaitGroup
		sendWG.Add(2)
		go func() {
			defer sendWG.Done()
			for i := range pingCount {
				ws.writeMu.Lock()
				_ = ws.conn.SetWriteDeadline(time.Now().Add(defaultWSWriteTimeout))
				_ = writeWSFrame(ws.conn, WSOpcodePing, []byte(fmt.Sprintf("p-%d", i)), true)
				ws.writeMu.Unlock()
			}
		}()
		go func() {
			defer sendWG.Done()
			for i := range broadcastCount {
				h.hub.Broadcast("tenant-a", rec.ID, WSMessage{
					Kind:       "delta",
					PipelineID: rec.ID,
					TenantID:   "tenant-a",
					Deltas: []StateDelta{
						{
							Sequence: uint64(i + 2),
							Lamport:  uint64(i + 2),
							NodeID:   "coordinator",
							From:     StatusDelivering,
							To:       StatusDelivered,
							Detail:   fmt.Sprintf("b-%d", i),
						},
					},
				})
			}
		}()

		gotPongs := 0
		gotBinaries := 0
		_ = ws.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		for gotPongs < pingCount || gotBinaries < broadcastCount {
			op, payload, err := ReadWSFrame(ws.reader, MaxWSFrameBytes, false)
			if err != nil {
				t.Fatalf("ReadWSFrame (pongs=%d binaries=%d): %v", gotPongs, gotBinaries, err)
			}
			switch op {
			case WSOpcodePong:
				gotPongs++
			case WSOpcodeBinary:
				var msg WSMessage
				if err := json.Unmarshal(payload, &msg); err != nil {
					t.Fatalf("corrupted binary WS frame JSON: %v", err)
				}
				if msg.Kind == "delta" {
					gotBinaries++
				}
			default:
				t.Fatalf("unexpected opcode 0x%x", op)
			}
		}
		sendWG.Wait()
	})

	t.Run("HandleSnapshot returns matching audit_checksum", func(t *testing.T) {
		t.Parallel()

		sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer sink.Close()

		auth, err := NewAuthPolicy(AuthModeLocalRBAC, "tok-a:tenant-a:render:write")
		if err != nil {
			t.Fatalf("NewAuthPolicy: %v", err)
		}
		h := newTestServer(t, auth, nil, true, 16, "")
		client := NewClient(h.srv.URL, "tenant-a", WithBearerToken("tok-a"))

		rec, err := client.Submit(t.Context(), "idem-snap-audit", &PipelineRequest{
			WebhookURL:   sink.URL + "/ok",
			EventPayload: json.RawMessage(`{"audit":true}`),
		})
		if err != nil {
			t.Fatalf("Submit: %v", err)
		}

		snapResp, err := client.GetSnapshot(t.Context(), rec.ID, 0)
		if err != nil {
			t.Fatalf("GetSnapshot: %v", err)
		}
		if snapResp.AuditChecksum == "" || snapResp.AuditChecksum != rec.AuditChecksum {
			t.Fatalf("SnapshotResponse.AuditChecksum mismatch: got %q, want %q", snapResp.AuditChecksum, rec.AuditChecksum)
		}
	})

	t.Run("ResilientAdapter falls back to OfflineReceipt on context deadline during retry sleep", func(t *testing.T) {
		t.Parallel()

		signer, err := NewHMACSigner("k1", "secret-deadline", nil, DefaultReplayWindow)
		if err != nil {
			t.Fatalf("NewHMACSigner: %v", err)
		}
		tr := &stubTransport{
			deliverFn: func(_ context.Context, _ *PipelineRequest, _, _ string, _ int64, _ string) (int, error) {
				return http.StatusServiceUnavailable, &RetryableError{HTTPStatus: 503, Message: "transient"}
			},
		}
		adapter := NewResilientAdapter(tr, signer, true)

		rec := &StateRecord{
			ID:                 "swp_deadline_sleep",
			TenantID:           "tenant-a",
			WebhookURLRedacted: "https://hooks.example.com/slow",
			KeyID:              "k1",
			Lamport:            2,
		}
		req := &PipelineRequest{
			WebhookURL:   "https://hooks.example.com/slow",
			Method:       http.MethodPost,
			EventPayload: json.RawMessage(`{"deadline":true}`),
		}

		// 15ms timeout expires during the first 40ms+ retry backoff sleep.
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Millisecond)
		defer cancel()

		res, err := adapter.Deliver(ctx, nil, rec, req, req.EventPayload, "corr-deadline")
		if err != nil {
			t.Fatalf("expected offline fallback on retry sleep deadline, got error: %v", err)
		}
		if !res.DegradedFallback || res.OfflineReceipt == nil {
			t.Fatalf("expected DegradedFallback with OfflineReceipt, got %+v", res)
		}
		if err := signer.Verify(res.OfflineReceipt.KeyID, res.OfflineReceipt.Timestamp, req.EventPayload, res.OfflineReceipt.Signature, time.Now().UTC()); err != nil {
			t.Fatalf("OfflineReceipt signature invalid: %v", err)
		}
	})
}

func TestSigningKeyRequiredForEnabledPipeline(t *testing.T) {
	t.Parallel()
	for _, configured := range []bool{false, true} {
		m := new(Module)
		d := m.Descriptor()
		fs := d.FlagSet
		if configured {
			if err := fs.Set("signed-webhook-pipelines-rbac-tokens", "test:alpha:render:write"); err != nil {
				t.Fatal(err)
			}
		}
		ctx := gotenberg.NewContext(gotenberg.ParsedFlags{FlagSet: fs}, []gotenberg.ModuleDescriptor{d})
		err := m.Provision(ctx)
		if configured {
			if err == nil {
				t.Fatal("configured pipeline accepted a missing key")
			}
			continue
		}
		if err != nil || !m.disableRoutes || m.Validate() != nil || m.Ready(t.Context()) != nil {
			t.Fatalf("default pipeline must stay disabled: %v", err)
		}
		if checks, err := m.Checks(); err != nil || len(checks) != 0 {
			t.Fatal("disabled pipeline registered health checks")
		}
	}
	if _, err := NewAuthPolicy(AuthModeLocalRBAC, "same:alpha:render:read,same:beta:render:write"); err == nil {
		t.Fatal("accepted duplicate bearer token")
	}
}
