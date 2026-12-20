package template

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/gotenberg"
)

func TestMain(m *testing.M) {
	shutdown, err := gotenberg.StartTelemetry(gotenberg.TelemetryConfig{
		ServiceName:     "gootrjberg-test",
		ServiceVersion:  "test",
		LogLevel:        gotenberg.ErrorLoggingLevel,
		LogStdFormat:    gotenberg.TextLoggingFormat,
		LogStdLevelCase: gotenberg.LowerLevelCase,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "start telemetry: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	_ = shutdown(context.Background())
	os.Exit(code)
}

const (
	testTenantA     = "tenant-alpha"
	testTenantB     = "tenant-beta"
	testTokenAWrite = "tok-alpha-write-secret-01"
	testTokenARead  = "tok-alpha-read-secret-02"
	testTokenBAdmin = "tok-beta-admin-secret-03"
)

type stubPrimaryMerger struct {
	mu           sync.Mutex
	failCount    int
	err          error
	healthErr    error
	delay        time.Duration
	mergeCalls   atomic.Int64
	healthCalls  atomic.Int64
	delegate     *LithoFallbackMerger
	blockCh      chan struct{}
	enteredMerge chan struct{}
}

func newStubPrimaryMerger() *stubPrimaryMerger {
	return &stubPrimaryMerger{
		delegate: NewLithoFallbackMerger(),
	}
}

func (s *stubPrimaryMerger) Merge(
	ctx context.Context,
	pdfs [][]byte,
	vars map[string]string,
	metadata map[string]string,
) ([]byte, int, error) {
	callNum := s.mergeCalls.Add(1)

	s.mu.Lock()
	delay := s.delay
	failCount := s.failCount
	retErr := s.err
	blockCh := s.blockCh
	enteredCh := s.enteredMerge
	s.mu.Unlock()

	if enteredCh != nil {
		select {
		case enteredCh <- struct{}{}:
		default:
		}
	}
	if blockCh != nil {
		select {
		case <-blockCh:
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		}
	}
	if delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, 0, ctx.Err()
		}
	}

	if retErr != nil && (failCount < 0 || int(callNum) <= failCount) {
		return nil, 0, retErr
	}
	return s.delegate.MergePDFs(ctx, pdfs, vars, metadata)
}

func (s *stubPrimaryMerger) HealthCheck(ctx context.Context) error {
	s.healthCalls.Add(1)
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.healthErr
}

func (s *stubPrimaryMerger) SetHealthErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.healthErr = err
}

type testHarness struct {
	t           *testing.T
	service     *Service
	server      *httptest.Server
	primary     *stubPrimaryMerger
	clientA     *Client
	clientARead *Client
	clientB     *Client
	pubA        ed25519.PublicKey
	privA       ed25519.PrivateKey
	keyIDA      string
	pubB        ed25519.PublicKey
	privB       ed25519.PrivateKey
	keyIDB      string
	stateFile   string
}

func newTestHarness(t *testing.T, opts ...func(*ServiceConfig, *ResilientMergerConfig)) *testHarness {
	t.Helper()

	pubA, privA, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate Ed25519 key A: %v", err)
	}
	pubB, privB, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate Ed25519 key B: %v", err)
	}

	auth, err := NewAuthPolicy(AuthModeLocalRBAC, []RBACTokenConfig{
		{Token: "alpha-admin-fixture", TenantID: testTenantA, Roles: []string{RoleAdmin}},
		{Token: testTokenAWrite, TenantID: testTenantA, Roles: []string{RoleRenderRead, RoleRenderWrite}},
		{Token: testTokenARead, TenantID: testTenantA, Roles: []string{RoleRenderRead}},
		{Token: testTokenBAdmin, TenantID: testTenantB, Roles: []string{RoleAdmin}},
	}, nil)
	if err != nil {
		t.Fatalf("create auth policy: %v", err)
	}

	keys := NewKeyRegistry()
	keyIDA := "key-alpha-1"
	keyIDB := "key-beta-1"
	if err := keys.RegisterKey(TrustedKey{
		KeyID:           keyIDA,
		TenantID:        testTenantA,
		PublicKeyBase64: base64.StdEncoding.EncodeToString(pubA),
		Status:          KeyStatusActive,
	}); err != nil {
		t.Fatalf("register key A: %v", err)
	}
	if err := keys.RegisterKey(TrustedKey{
		KeyID:           keyIDB,
		TenantID:        testTenantB,
		PublicKeyBase64: base64.StdEncoding.EncodeToString(pubB),
		Status:          KeyStatusActive,
	}); err != nil {
		t.Fatalf("register key B: %v", err)
	}

	stateFile := filepath.Join(t.TempDir(), "f05-state.json")
	store, err := NewStateStore(stateFile, MaxStateRecords)
	if err != nil {
		t.Fatalf("create state store: %v", err)
	}

	primary := newStubPrimaryMerger()
	mergerCfg := DefaultResilientMergerConfig()
	svcCfg := ServiceConfig{
		Auth:           auth,
		Governance:     NewGovernanceEngine(keys, NewPolicyRegistry(), NewVerificationCache(MaxVerifyCacheEntries, DefaultVerifyCacheTTL)),
		Store:          store,
		MaxConcurrency: 8,
		Logger:         slog.New(slog.DiscardHandler),
	}
	for _, fn := range opts {
		fn(&svcCfg, &mergerCfg)
	}
	if svcCfg.Merger == nil {
		svcCfg.Merger = NewResilientMerger(primary, NewLithoFallbackMerger(), mergerCfg, slog.New(slog.DiscardHandler))
	}

	svc, err := NewService(svcCfg)
	if err != nil {
		t.Fatalf("create service: %v", err)
	}

	e := echo.New()
	for _, r := range svc.Routes() {
		e.Add(r.Method, r.Path, r.Handler)
	}
	srv := httptest.NewServer(e)
	t.Cleanup(func() {
		// Stop admission and drain every async writer before t.TempDir cleanup.
		srv.Close()
		svc.Shutdown(context.Background())
	})

	clientA, err := NewClient(srv.URL, testTokenAWrite, testTenantA)
	if err != nil {
		t.Fatalf("create client A: %v", err)
	}
	clientARead, err := NewClient(srv.URL, testTokenARead, testTenantA)
	if err != nil {
		t.Fatalf("create client A read: %v", err)
	}
	clientB, err := NewClient(srv.URL, testTokenBAdmin, testTenantB)
	if err != nil {
		t.Fatalf("create client B: %v", err)
	}

	return &testHarness{
		t:           t,
		service:     svc,
		server:      srv,
		primary:     primary,
		clientA:     clientA,
		clientARead: clientARead,
		clientB:     clientB,
		pubA:        pubA,
		privA:       privA,
		keyIDA:      keyIDA,
		pubB:        pubB,
		privB:       privB,
		keyIDB:      keyIDB,
		stateFile:   stateFile,
	}
}

func makeTestManifest(tenantID, templateID string, pageCount int) *MergeManifest {
	sources := make([]TemplateSource, 0, pageCount)
	for i := 0; i < pageCount; i++ {
		pdfBytes := BuildMinimalValidPDF(
			fmt.Sprintf("Doc %d", i+1),
			[]string{fmt.Sprintf("Line 1 of page %d", i+1), "Template Merge Engine R01-F05"},
		)
		sum := sha256.Sum256(pdfBytes)
		sources = append(sources, TemplateSource{
			Name:           fmt.Sprintf("source-%d.pdf", i+1),
			PDFBase64:      base64.StdEncoding.EncodeToString(pdfBytes),
			ExpectedSHA256: hex.EncodeToString(sum[:]),
		})
	}
	return &MergeManifest{
		SchemaVersion: SchemaVersionV2,
		TemplateID:    templateID,
		TenantID:      tenantID,
		Sources:       sources,
		Variables:     map[string]string{"customer": "Acme Corp", "invoice_no": "INV-2026-001"},
		Metadata:      map[string]string{"title": "Merged Statement", "author": "Signet"},
	}
}

func signManifestForTest(t *testing.T, priv ed25519.PrivateKey, keyID string, m *MergeManifest) (string, *MergeManifest) {
	t.Helper()
	cloned := *m
	cloned.SignatureKeyID = keyID
	cloned.SignatureBase64 = ""
	digest, sig, err := SignManifestEd25519(priv, &cloned)
	if err != nil {
		t.Fatalf("sign manifest: %v", err)
	}
	cloned.SignatureBase64 = sig
	return digest, &cloned
}

func rawHTTPRequest(t *testing.T, method, rawURL, token, tenantID string, extraHeaders map[string]string, body []byte) *http.Response {
	t.Helper()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, rawURL, r)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if tenantID != "" {
		req.Header.Set(HeaderTenantID, tenantID)
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request %s %s: %v", method, rawURL, err)
	}
	return resp
}

// ============================================================================
// FR01: Fail-Closed RBAC/OIDC, Constant-Time Compare, Idempotency, Zero IDOR
// ============================================================================

func TestAuthPolicyModesAndValidation(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	t.Run("nil policy fails closed", func(t *testing.T) {
		t.Parallel()
		var p *AuthPolicy
		if _, err := p.Authenticate(ctx, "Bearer tok", testTenantA, RoleRenderRead); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("expected ErrUnauthorized, got %v", err)
		}
		var nilPrincipal *Principal
		if nilPrincipal.HasRole(RoleRenderRead) {
			t.Fatal("nil principal must not hold any role")
		}
	})

	t.Run("invalid configs rejected", func(t *testing.T) {
		t.Parallel()
		if _, err := NewAuthPolicy(AuthMode("unknown"), nil, nil); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for unknown mode, got %v", err)
		}
		if _, err := NewAuthPolicy(AuthModeLocalRBAC, []RBACTokenConfig{{Token: "  ", TenantID: testTenantA, Roles: []string{RoleRenderRead}}}, nil); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for empty token, got %v", err)
		}
		if _, err := NewAuthPolicy(AuthModeLocalRBAC, []RBACTokenConfig{{Token: "t1", TenantID: "../bad", Roles: []string{RoleRenderRead}}}, nil); !errors.Is(err, ErrPathTraversal) {
			t.Fatalf("expected ErrPathTraversal for bad tenant, got %v", err)
		}
		if _, err := NewAuthPolicy(AuthModeLocalRBAC, []RBACTokenConfig{{Token: "t1", TenantID: testTenantA, Roles: []string{"  "}}}, nil); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for empty roles, got %v", err)
		}
	})

	t.Run("spec parsers", func(t *testing.T) {
		t.Parallel()
		specs, err := ParseRBACTokenSpecs([]string{"", "tok1:tenant-a:render:read|render:write"})
		if err != nil || len(specs) != 1 || specs[0].TenantID != "tenant-a" || len(specs[0].Roles) != 2 {
			t.Fatalf("unexpected parsed RBAC specs: %+v, err=%v", specs, err)
		}
		if _, err := ParseRBACTokenSpecs([]string{"malformed-only-two:parts"}); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for malformed RBAC spec, got %v", err)
		}

		pub, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		kSpecs, err := ParseTrustedKeySpecs([]string{" ", "tenant-a:k1:" + base64.StdEncoding.EncodeToString(pub)})
		if err != nil || len(kSpecs) != 1 || kSpecs[0].KeyID != "k1" {
			t.Fatalf("unexpected parsed key specs: %+v, err=%v", kSpecs, err)
		}
		if _, err := ParseTrustedKeySpecs([]string{"bad-key-spec"}); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for malformed key spec, got %v", err)
		}
	})

	t.Run("local-rbac fail closed and constant time", func(t *testing.T) {
		t.Parallel()
		emptyPolicy, err := NewAuthPolicy("", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := emptyPolicy.Authenticate(ctx, "Bearer any", testTenantA, RoleRenderRead); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("expected ErrUnauthorized with zero configured tokens, got %v", err)
		}

		policy, err := NewAuthPolicy(AuthModeLocalRBAC, []RBACTokenConfig{
			{Token: testTokenARead, TenantID: testTenantA, Roles: []string{RoleRenderRead}},
			{Token: testTokenBAdmin, TenantID: testTenantB, Roles: []string{RoleAdmin}},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}

		// Missing or malformed Authorization headers.
		for _, hdr := range []string{"", "Basic abc", "Bearer", "Bearer   "} {
			if _, err := policy.Authenticate(ctx, hdr, testTenantA, RoleRenderRead); !errors.Is(err, ErrUnauthorized) {
				t.Fatalf("header %q: expected ErrUnauthorized, got %v", hdr, err)
			}
		}
		// Wrong token.
		if _, err := policy.Authenticate(ctx, "Bearer wrong-token", testTenantA, RoleRenderRead); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("expected ErrUnauthorized for wrong token, got %v", err)
		}
		// Valid token, wrong tenant header -> ErrForbidden.
		if _, err := policy.Authenticate(ctx, "Bearer "+testTokenARead, testTenantB, RoleRenderRead); !errors.Is(err, ErrForbidden) {
			t.Fatalf("expected ErrForbidden for tenant header mismatch, got %v", err)
		}
		// Valid token, insufficient role -> ErrForbidden.
		if _, err := policy.Authenticate(ctx, "Bearer "+testTokenARead, testTenantA, RoleRenderWrite); !errors.Is(err, ErrForbidden) {
			t.Fatalf("expected ErrForbidden for insufficient role, got %v", err)
		}
		// Valid token & role.
		pr, err := policy.Authenticate(ctx, "Bearer "+testTokenARead, testTenantA, RoleRenderRead)
		if err != nil || pr.TenantID != testTenantA {
			t.Fatalf("expected success for tenant A read, got %+v, err=%v", pr, err)
		}
		// Admin role satisfies write and read.
		prAdmin, err := policy.Authenticate(ctx, "Bearer "+testTokenBAdmin, testTenantB, RoleRenderWrite)
		if err != nil || !prAdmin.HasRole(RoleRenderWrite) {
			t.Fatalf("expected admin role to satisfy write, got %+v, err=%v", prAdmin, err)
		}
	})

	t.Run("oidc mode", func(t *testing.T) {
		t.Parallel()
		// Nil verifier fails closed.
		nilOIDC, err := NewAuthPolicy(AuthModeOIDC, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := nilOIDC.Authenticate(ctx, "Bearer jwt-123", testTenantA, RoleRenderRead); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("expected ErrUnauthorized for nil OIDC verifier, got %v", err)
		}

		oidcPolicy, err := NewAuthPolicy(AuthModeOIDC, nil, func(_ context.Context, tok string) (*Principal, error) {
			switch tok {
			case "valid-jwt":
				return &Principal{Subject: "oidc:user1", TenantID: testTenantA, Roles: []string{RoleRenderRead, RoleRenderWrite}}, nil
			case "bad-tenant-jwt":
				return &Principal{Subject: "oidc:user2", TenantID: "../evil", Roles: []string{RoleAdmin}}, nil
			default:
				return nil, errors.New("invalid jwt")
			}
		})
		if err != nil {
			t.Fatal(err)
		}

		if _, err := oidcPolicy.Authenticate(ctx, "", testTenantA, RoleRenderRead); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("expected ErrUnauthorized for missing bearer, got %v", err)
		}
		if _, err := oidcPolicy.Authenticate(ctx, "Bearer bad-jwt", testTenantA, RoleRenderRead); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("expected ErrUnauthorized for invalid jwt, got %v", err)
		}
		if _, err := oidcPolicy.Authenticate(ctx, "Bearer bad-tenant-jwt", "", RoleRenderRead); !errors.Is(err, ErrForbidden) {
			t.Fatalf("expected ErrForbidden for bad principal tenant, got %v", err)
		}
		if _, err := oidcPolicy.Authenticate(ctx, "Bearer valid-jwt", testTenantB, RoleRenderRead); !errors.Is(err, ErrForbidden) {
			t.Fatalf("expected ErrForbidden for cross-tenant header, got %v", err)
		}
		pr, err := oidcPolicy.Authenticate(ctx, "Bearer valid-jwt", testTenantA, RoleRenderWrite)
		if err != nil || pr.Subject != "oidc:user1" {
			t.Fatalf("expected valid OIDC principal, got %+v, err=%v", pr, err)
		}
	})

	t.Run("permissive-dev mode", func(t *testing.T) {
		t.Parallel()
		devPolicy, err := NewAuthPolicy(AuthModePermissiveDev, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		pr, err := devPolicy.Authenticate(ctx, "", "", RoleRenderWrite)
		if err != nil || pr.TenantID != "default" {
			t.Fatalf("expected default tenant in permissive-dev, got %+v, err=%v", pr, err)
		}
		pr2, err := devPolicy.Authenticate(ctx, "", "dev-tenant-1", RoleAdmin)
		if err != nil || pr2.TenantID != "dev-tenant-1" {
			t.Fatalf("expected dev-tenant-1, got %+v, err=%v", pr2, err)
		}
		if _, err := devPolicy.Authenticate(ctx, "", "../escape", RoleRenderRead); !errors.Is(err, ErrForbidden) {
			t.Fatalf("expected ErrForbidden for unsafe tenant in permissive-dev, got %v", err)
		}
	})
}

func TestIdempotencyReplayAndConflict(t *testing.T) {
	t.Parallel()

	h := newTestHarness(t)
	ctx := t.Context()

	manifest := makeTestManifest(testTenantA, "tmpl-invoice-01", 2)
	_, signed := signManifestForTest(t, h.privA, h.keyIDA, manifest)
	rawBody, err := json.Marshal(signed)
	if err != nil {
		t.Fatal(err)
	}

	// First submission -> 200 OK, not replayed.
	resp1 := rawHTTPRequest(t, http.MethodPost, h.server.URL+BaseRoute, testTokenAWrite, testTenantA, map[string]string{
		HeaderIdempotencyKey: "idem-key-001",
		HeaderCorrelationID:  "corr-001",
	}, rawBody)
	defer func() { _ = resp1.Body.Close() }()
	if resp1.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp1.Body)
		t.Fatalf("expected 200 OK, got %d: %s", resp1.StatusCode, string(body))
	}
	if resp1.Header.Get(HeaderIdempotencyReplayed) != "" {
		t.Fatalf("expected empty X-Idempotency-Replayed on first call, got %q", resp1.Header.Get(HeaderIdempotencyReplayed))
	}
	var create1 CreateMergeResponse
	if err := json.NewDecoder(resp1.Body).Decode(&create1); err != nil {
		t.Fatal(err)
	}
	if create1.IdempotencyReplayed || create1.Record == nil || create1.Record.Status != JobStatusCompleted {
		t.Fatalf("unexpected first response: %+v", create1)
	}

	// Replay with identical payload -> 200 OK + X-Idempotency-Replayed: true.
	resp2 := rawHTTPRequest(t, http.MethodPost, h.server.URL+BaseRoute, testTokenAWrite, testTenantA, map[string]string{
		HeaderIdempotencyKey: "idem-key-001",
	}, rawBody)
	defer func() { _ = resp2.Body.Close() }()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK on replay, got %d", resp2.StatusCode)
	}
	if resp2.Header.Get(HeaderIdempotencyReplayed) != "true" {
		t.Fatalf("expected X-Idempotency-Replayed: true, got %q", resp2.Header.Get(HeaderIdempotencyReplayed))
	}
	var create2 CreateMergeResponse
	if err := json.NewDecoder(resp2.Body).Decode(&create2); err != nil {
		t.Fatal(err)
	}
	if !create2.IdempotencyReplayed || create2.Record.ID != create1.Record.ID {
		t.Fatalf("expected replayed record %s, got %+v", create1.Record.ID, create2)
	}

	// Reuse same Idempotency-Key with different payload -> 409 Conflict.
	diffManifest := makeTestManifest(testTenantA, "tmpl-invoice-02", 1)
	_, err = h.clientA.SubmitSignedMerge(ctx, diffManifest, h.keyIDA, h.privA, "idem-key-001")
	if !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("expected ErrIdempotencyConflict (409), got %v", err)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict {
		t.Fatalf("expected HTTP 409 APIError, got %+v", apiErr)
	}

	// Invalid Idempotency-Key header -> 400 Bad Request.
	respBad := rawHTTPRequest(t, http.MethodPost, h.server.URL+BaseRoute, testTokenAWrite, testTenantA, map[string]string{
		HeaderIdempotencyKey: "../bad-key",
	}, rawBody)
	defer func() { _ = respBad.Body.Close() }()
	if respBad.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid Idempotency-Key, got %d", respBad.StatusCode)
	}

	// Different tenant using same Idempotency-Key succeeds independently.
	manifestB := makeTestManifest(testTenantB, "tmpl-beta-01", 1)
	createB, err := h.clientB.SubmitSignedMerge(ctx, manifestB, h.keyIDB, h.privB, "idem-key-001")
	if err != nil {
		t.Fatalf("expected tenant B with same idempotency key to succeed, got %v", err)
	}
	if createB.Record.ID == create1.Record.ID || createB.IdempotencyReplayed {
		t.Fatalf("expected distinct non-replayed record for tenant B, got %+v", createB)
	}
}

func TestCrossTenantIDORIsolation(t *testing.T) {
	t.Parallel()

	h := newTestHarness(t)
	ctx := t.Context()

	// Tenant A creates a policy, a key, and a completed merge job.
	polA := &PolicyDAG{
		PolicyID: "pol-alpha-only",
		Version:  "1.0.0",
		TenantID: testTenantA,
		Nodes: []PolicyNode{
			{ID: "n1", Kind: PolicyRuleRequireTenantMatch, FailClosed: true},
			{ID: "n2", DependsOn: []string{"n1"}, Kind: PolicyRuleRequireSignature, FailClosed: true},
		},
	}
	if _, err := h.clientA.RegisterPolicy(ctx, polA); !errors.Is(err, ErrForbidden) {
		t.Fatalf("merge writer must not change trust policy: %v", err)
	}
	admin, err := NewClient(h.server.URL, "alpha-admin-fixture", testTenantA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.RegisterPolicy(ctx, polA); err != nil {
		t.Fatalf("register policy A: %v", err)
	}

	manifestA := makeTestManifest(testTenantA, "tmpl-secret-a", 1)
	manifestA.PolicyID = "pol-alpha-only"
	resA, err := h.clientA.SubmitSignedMerge(ctx, manifestA, h.keyIDA, h.privA, "idor-job-a")
	if err != nil {
		t.Fatalf("submit job A: %v", err)
	}
	jobIDA := resA.Record.ID

	// Tenant B tries GET job -> 403.
	if _, err := h.clientB.GetJob(ctx, jobIDA); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden on cross-tenant GetJob, got %v", err)
	}

	// Tenant B tries GET events -> 403.
	if err := h.clientB.StreamEvents(ctx, jobIDA, "", func(CloudEvent) error { return nil }); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden on cross-tenant StreamEvents, got %v", err)
	}

	// Tenant B tries GET artifact -> 403.
	if _, _, err := h.clientB.DownloadArtifact(ctx, jobIDA); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden on cross-tenant DownloadArtifact, got %v", err)
	}

	// Tenant B tries POST /verify targeting tenant A -> 403.
	if _, err := h.clientB.VerifyREST(ctx, &VerifyCheckRequest{
		SchemaVersion:  SchemaVersionV2,
		TenantID:       testTenantA,
		TemplateID:     "tmpl-secret-a",
		ManifestSHA256: resA.Record.ManifestSHA256,
		SourcesCount:   1,
		TotalBytes:     100,
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden on cross-tenant VerifyREST, got %v", err)
	}

	// Tenant B tries POST /policies for tenant A -> 403.
	if _, err := h.clientB.RegisterPolicy(ctx, polA); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden on cross-tenant RegisterPolicy, got %v", err)
	}

	// Tenant B tries POST /keys for tenant A -> 403.
	if _, err := h.clientB.RegisterKey(ctx, &TrustedKey{
		KeyID:           "rogue-key",
		TenantID:        testTenantA,
		PublicKeyBase64: base64.StdEncoding.EncodeToString(h.pubB),
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden on cross-tenant RegisterKey, got %v", err)
	}

	// Tenant B cannot see Tenant A's policies or keys.
	polsB, err := h.clientB.ListPolicies(ctx)
	if err != nil {
		t.Fatalf("list policies B: %v", err)
	}
	for _, p := range polsB {
		if p.PolicyID == "pol-alpha-only" {
			t.Fatal("tenant B leaked tenant A's private policy")
		}
	}
	keysB, err := h.clientB.ListKeys(ctx)
	if err != nil {
		t.Fatalf("list keys B: %v", err)
	}
	for _, k := range keysB {
		if k.KeyID == h.keyIDA || k.TenantID == testTenantA {
			t.Fatalf("tenant B leaked tenant A's key: %+v", k)
		}
	}

	// Tenant B cannot revoke Tenant A's key (scoped to tenant B -> 404).
	if err := h.clientB.RevokeKey(ctx, h.keyIDA); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound when tenant B revokes tenant A key, got %v", err)
	}

	// Tenant B tries POST / with manifest claiming tenant A -> 403.
	if _, err := h.clientB.SubmitMerge(ctx, manifestA, ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden on cross-tenant manifest submit, got %v", err)
	}

	// Read-only Tenant A token cannot create merge, register policy, or register/revoke key -> 403.
	if _, err := h.clientARead.SubmitSignedMerge(ctx, manifestA, h.keyIDA, h.privA, ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for read-only token on SubmitMerge, got %v", err)
	}
	if _, err := h.clientARead.RegisterPolicy(ctx, polA); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for read-only token on RegisterPolicy, got %v", err)
	}
	if err := h.clientARead.RevokeKey(ctx, h.keyIDA); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for read-only token on RevokeKey, got %v", err)
	}

	// gRPC cross-tenant IDOR -> codes.PermissionDenied.
	addr, err := h.service.StartGRPCServer("127.0.0.1:0")
	if err != nil {
		t.Fatalf("start gRPC: %v", err)
	}
	grpcClientB, err := NewGRPCCheckClient(addr.String(), testTokenBAdmin, testTenantB)
	if err != nil {
		t.Fatalf("new gRPC client B: %v", err)
	}
	defer func() { _ = grpcClientB.Close() }()

	_, err = grpcClientB.CheckPolicyAndSignature(ctx, &VerifyCheckRequest{
		SchemaVersion:  SchemaVersionV2,
		TenantID:       testTenantA,
		TemplateID:     "tmpl-secret-a",
		ManifestSHA256: resA.Record.ManifestSHA256,
		SourcesCount:   1,
		TotalBytes:     100,
	})
	if st, ok := status.FromError(err); !ok || st.Code() != codes.PermissionDenied {
		t.Fatalf("expected gRPC codes.PermissionDenied on cross-tenant check, got %v", err)
	}
}

// ============================================================================
// FR02: Schema 2026-01-v2, Strict PDF Validation, SSE Streaming, Real gRPC
// ============================================================================

func TestSchemaValidationAndStrictPDF(t *testing.T) {
	t.Parallel()

	t.Run("FSM statuses and transitions", func(t *testing.T) {
		t.Parallel()
		for _, s := range []JobStatus{JobStatusCompleted, JobStatusDenied, JobStatusFailed, JobStatusDegradedCompleted} {
			if !IsTerminalStatus(s) {
				t.Fatalf("expected %s to be terminal", s)
			}
			if IsValidTransition(s, JobStatusQueued) {
				t.Fatalf("terminal status %s must not transition", s)
			}
		}
		for _, s := range []JobStatus{JobStatusQueued, JobStatusVerifying, JobStatusMerging, JobStatus("unknown")} {
			if IsTerminalStatus(s) {
				t.Fatalf("expected %s to be non-terminal", s)
			}
		}
		if !IsValidTransition("", JobStatusQueued) ||
			!IsValidTransition(JobStatusQueued, JobStatusVerifying) ||
			!IsValidTransition(JobStatusVerifying, JobStatusMerging) ||
			!IsValidTransition(JobStatusMerging, JobStatusCompleted) ||
			!IsValidTransition(JobStatusMerging, JobStatusDegradedCompleted) ||
			IsValidTransition("", JobStatusCompleted) ||
			IsValidTransition(JobStatus("bad"), JobStatusFailed) {
			t.Fatal("unexpected FSM transition matrix result")
		}
	})

	t.Run("path traversal and identifiers", func(t *testing.T) {
		t.Parallel()
		if HasPathTraversal("") {
			t.Fatal("empty string should not report path traversal")
		}
		for _, bad := range []string{"../etc", "a/b", `a\b`, "a\x00b", "%2e%2e", "%2f", "%5c"} {
			if !HasPathTraversal(bad) {
				t.Fatalf("expected HasPathTraversal(%q) == true", bad)
			}
			if err := ValidateSafeIdentifier(bad); !errors.Is(err, ErrPathTraversal) {
				t.Fatalf("expected ErrPathTraversal for %q, got %v", bad, err)
			}
		}
		if err := ValidateSafeIdentifier(""); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for empty id, got %v", err)
		}
		if err := ValidateSafeIdentifier(strings.Repeat("a", MaxIdentifierLength+1)); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for overly long id, got %v", err)
		}
		if err := ValidateSafeIdentifier("bad id!"); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for invalid chars, got %v", err)
		}
		if err := ValidateSafeIdentifier("valid_id-01:v2.pdf"); err != nil {
			t.Fatalf("expected valid identifier, got %v", err)
		}
	})

	t.Run("strict PDF validation", func(t *testing.T) {
		t.Parallel()
		validPDF := BuildMinimalValidPDF("Valid", []string{"Hello (world) \\ test\x01"})
		if err := ValidatePDFBytes(validPDF); err != nil {
			t.Fatalf("expected valid PDF to pass, got %v", err)
		}
		if err := ValidatePDFBytes(nil); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for empty PDF, got %v", err)
		}
		if err := ValidatePDFBytes(make([]byte, MaxPDFBytes+1)); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for oversized PDF, got %v", err)
		}
		if err := ValidatePDFBytes([]byte("NOTPDF %%EOF")); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for missing %%PDF- header, got %v", err)
		}
		noEOF := append([]byte("%PDF-1.4\n%%EOF\n"), bytes.Repeat([]byte("A"), pdfEOFTailWindow+10)...)
		if err := ValidatePDFBytes(noEOF); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for %%EOF outside tail window, got %v", err)
		}
		tooManyObjStm := []byte("%PDF-1.4\n" + strings.Repeat("/ObjStm ", MaxPDFObjStmCount+1) + "\n%%EOF\n")
		if err := ValidatePDFBytes(tooManyObjStm); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for /ObjStm count > 64, got %v", err)
		}
		deepDict := []byte("%PDF-1.4\n" + strings.Repeat("<<", MaxPDFDictDepth+1) + strings.Repeat(">>", MaxPDFDictDepth+1) + "\n%%EOF\n")
		if err := ValidatePDFBytes(deepDict); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for dict depth > 64, got %v", err)
		}
		// Stream contents with << must be ignored.
		streamWithBrackets := []byte("%PDF-1.4\nstream\n" + strings.Repeat("<<", MaxPDFDictDepth+5) + "\nendstream\n%%EOF\n")
		if err := ValidatePDFBytes(streamWithBrackets); err != nil {
			t.Fatalf("expected stream contents to be skipped in dict depth check, got %v", err)
		}
	})

	t.Run("manifest normalization and validation", func(t *testing.T) {
		t.Parallel()
		var nilManifest *MergeManifest
		if _, err := nilManifest.NormalizeAndValidate(testTenantA); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for nil manifest, got %v", err)
		}
		if _, _, err := CanonicalManifestDigest(nil); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for nil canonical manifest, got %v", err)
		}
		if _, _, err := CanonicalPayloadDigest(nil); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for nil canonical payload, got %v", err)
		}
		if _, _, err := SignManifestEd25519(ed25519.PrivateKey("short"), &MergeManifest{}); !errors.Is(err, ErrSignatureInvalid) {
			t.Fatalf("expected ErrSignatureInvalid for short privkey, got %v", err)
		}

		// Default schema version & tenant ID populated.
		m := makeTestManifest("", "tmpl-1", 1)
		m.SchemaVersion = ""
		m.Sources[0].Name = ""
		decoded, err := m.NormalizeAndValidate(testTenantA)
		if err != nil || len(decoded) != 1 || m.SchemaVersion != SchemaVersionV2 || m.TenantID != testTenantA || m.Sources[0].Name != "source-1.pdf" {
			t.Fatalf("unexpected normalization: err=%v, m=%+v", err, m)
		}

		// Wrong schema version.
		badSchema := makeTestManifest(testTenantA, "tmpl-1", 1)
		badSchema.SchemaVersion = "2025-01-v1"
		if _, err := badSchema.NormalizeAndValidate(testTenantA); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for unsupported schema_version, got %v", err)
		}

		// ExpectedSHA256 mismatch.
		badDigest := makeTestManifest(testTenantA, "tmpl-1", 1)
		badDigest.Sources[0].ExpectedSHA256 = strings.Repeat("a", 64)
		if _, err := badDigest.NormalizeAndValidate(testTenantA); !errors.Is(err, ErrDigestMismatch) {
			t.Fatalf("expected ErrDigestMismatch, got %v", err)
		}

		// Invalid hex ExpectedSHA256.
		badHex := makeTestManifest(testTenantA, "tmpl-1", 1)
		badHex.Sources[0].ExpectedSHA256 = "not-a-hex-sha"
		if _, err := badHex.NormalizeAndValidate(testTenantA); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for non-hex expected_sha256, got %v", err)
		}

		// Template-injection & control characters in variables and metadata.
		for _, payload := range []string{"hello {{.Secret}}", "foo }} bar", "${env.KEY}", "<% exec %>", "%>", "bad\x00null", "bad\nnewline", "bad\x7fdel"} {
			inj := makeTestManifest(testTenantA, "tmpl-1", 1)
			inj.Variables["v1"] = payload
			if _, err := inj.NormalizeAndValidate(testTenantA); !errors.Is(err, ErrValidation) {
				t.Fatalf("expected ErrValidation for injection payload %q, got %v", payload, err)
			}
		}

		// Empty sources, >MaxSources, invalid base64.
		emptySrc := makeTestManifest(testTenantA, "tmpl-1", 0)
		if _, err := emptySrc.NormalizeAndValidate(testTenantA); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for 0 sources, got %v", err)
		}
		badB64 := makeTestManifest(testTenantA, "tmpl-1", 1)
		badB64.Sources[0].PDFBase64 = "!!!not-base64!!!"
		if _, err := badB64.NormalizeAndValidate(testTenantA); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for bad base64, got %v", err)
		}
	})
}

func TestSSEStreamingAndPostRestartReplay(t *testing.T) {
	t.Parallel()

	t.Run("async SSE CloudEvents 1.0 stream", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t)
		h.primary.delay = 30 * time.Millisecond
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		manifest := makeTestManifest(testTenantA, "tmpl-sse-01", 2)
		manifest.Async = true
		resp, err := h.clientA.SubmitSignedMerge(ctx, manifest, h.keyIDA, h.privA, "sse-async-1")
		if err != nil {
			t.Fatalf("submit async merge: %v", err)
		}

		var received []CloudEvent
		err = h.clientA.StreamEvents(ctx, resp.Record.ID, "", func(ev CloudEvent) error {
			received = append(received, ev)
			return nil
		})
		if err != nil {
			t.Fatalf("StreamEvents failed: %v", err)
		}
		if len(received) == 0 {
			t.Fatal("expected at least 1 CloudEvent from SSE stream")
		}
		for _, ev := range received {
			if ev.SpecVersion != CloudEventsSpecVersion || ev.Type != EventTypeV1 || ev.Subject != resp.Record.ID || ev.DataContentType != "application/json" {
				t.Fatalf("invalid CloudEvents 1.0 envelope: %+v", ev)
			}
		}
		lastData, _ := received[len(received)-1].Data.(map[string]any)
		if lastData["status"] != string(JobStatusCompleted) {
			t.Fatalf("expected terminal completed event, got %+v", lastData)
		}
	})

	t.Run("1000-event buffer bound and Last-Event-ID", func(t *testing.T) {
		t.Parallel()
		broker := NewEventBroker()
		rec := &StateRecord{ID: "job-buf", TenantID: testTenantA, Status: JobStatusMerging}
		for i := 0; i < EventBufferSize+50; i++ {
			broker.Publish(rec.ID, rec, fmt.Sprintf("step-%d", i+1))
		}
		replayAll, _, unsubAll := broker.Subscribe(rec.ID, "", rec)
		unsubAll()
		if len(replayAll) != EventBufferSize {
			t.Fatalf("expected buffer capped at %d, got %d", EventBufferSize, len(replayAll))
		}
		if replayAll[0].Seq != 51 || replayAll[len(replayAll)-1].Seq != EventBufferSize+50 {
			t.Fatalf("unexpected ring buffer sequence range: %d..%d", replayAll[0].Seq, replayAll[len(replayAll)-1].Seq)
		}

		replayPartial, ch, unsub := broker.Subscribe(rec.ID, strconv.Itoa(EventBufferSize+40), rec)
		defer unsub()
		if len(replayPartial) != 10 {
			t.Fatalf("expected 10 events after Last-Event-ID, got %d", len(replayPartial))
		}

		// Fill subscriber channel to capacity (64) and verify terminal event is still delivered.
		for i := 0; i < 64; i++ {
			broker.Publish(rec.ID, rec, "flood")
		}
		termRec := &StateRecord{ID: "job-buf", TenantID: testTenantA, Status: JobStatusCompleted}
		broker.Publish(rec.ID, termRec, "done")
		sawTerminal := false
		for i := 0; i < 64; i++ {
			ev := <-ch
			if ev.Terminal {
				sawTerminal = true
				break
			}
		}
		if !sawTerminal {
			t.Fatal("expected terminal event delivery even on saturated subscriber channel")
		}
	})

	t.Run("post-restart terminal replay", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t)
		ctx := t.Context()

		manifest := makeTestManifest(testTenantA, "tmpl-restart", 1)
		res, err := h.clientA.SubmitSignedMerge(ctx, manifest, h.keyIDA, h.privA, "restart-1")
		if err != nil {
			t.Fatalf("submit merge: %v", err)
		}

		// Simulate service restart: new StateStore loaded from same stateFile, fresh empty EventBroker.
		reloadedStore, err := NewStateStore(h.stateFile, MaxStateRecords)
		if err != nil {
			t.Fatalf("reload store: %v", err)
		}
		restartedSvc, err := NewService(ServiceConfig{
			Auth:       h.service.auth,
			Governance: h.service.governance,
			Store:      reloadedStore,
		})
		if err != nil {
			t.Fatalf("create restarted service: %v", err)
		}
		e2 := echo.New()
		for _, r := range restartedSvc.Routes() {
			e2.Add(r.Method, r.Path, r.Handler)
		}
		srv2 := httptest.NewServer(e2)
		defer srv2.Close()

		c2, err := NewClient(srv2.URL, testTokenAWrite, testTenantA)
		if err != nil {
			t.Fatal(err)
		}
		var events []CloudEvent
		if err := c2.StreamEvents(ctx, res.Record.ID, "", func(ev CloudEvent) error {
			events = append(events, ev)
			return nil
		}); err != nil {
			t.Fatalf("post-restart StreamEvents failed: %v", err)
		}
		if len(events) != 1 {
			t.Fatalf("expected exactly 1 post-restart terminal replay event, got %d", len(events))
		}
		dataMap, _ := events[0].Data.(map[string]any)
		if dataMap["status"] != string(JobStatusCompleted) {
			t.Fatalf("expected completed status in replay, got %+v", dataMap)
		}
	})
}

func TestGRPCServerAndClientEndToEnd(t *testing.T) {
	t.Parallel()

	h := newTestHarness(t)
	ctx := t.Context()

	addr1, err := h.service.StartGRPCServer("127.0.0.1:0")
	if err != nil {
		t.Fatalf("StartGRPCServer: %v", err)
	}
	// Idempotent second call returns same address.
	addr2, err := h.service.StartGRPCServer("127.0.0.1:0")
	if err != nil || addr2.String() != addr1.String() {
		t.Fatalf("expected idempotent StartGRPCServer addr %s, got %v (err=%v)", addr1, addr2, err)
	}

	if _, err := NewGRPCCheckClient("", testTokenAWrite, testTenantA); !errors.Is(err, ErrValidation) {
		t.Fatalf("expected ErrValidation for empty gRPC target, got %v", err)
	}
	if _, err := NewGRPCCheckClient(addr1.String(), testTokenAWrite, "../bad"); !errors.Is(err, ErrPathTraversal) {
		t.Fatalf("expected ErrPathTraversal for bad tenantID, got %v", err)
	}

	gc, err := NewGRPCCheckClient(addr1.String(), testTokenARead, testTenantA)
	if err != nil {
		t.Fatalf("NewGRPCCheckClient: %v", err)
	}
	defer func() { _ = gc.Close() }()

	// CheckHealth when circuit closed.
	health, err := gc.CheckHealth(ctx, nil)
	if err != nil {
		t.Fatalf("CheckHealth: %v", err)
	}
	if health.Status != "SERVING" || health.Backend != BackendGotenbergPrimary || health.CircuitState != string(CircuitClosed) {
		t.Fatalf("unexpected CheckHealth: %+v", health)
	}

	// Build signed manifest digest.
	manifest := makeTestManifest(testTenantA, "tmpl-grpc-01", 1)
	digest, signed := signManifestForTest(t, h.privA, h.keyIDA, manifest)

	verifyReq := &VerifyCheckRequest{
		SchemaVersion:   SchemaVersionV2,
		TenantID:        testTenantA,
		TemplateID:      signed.TemplateID,
		ManifestSHA256:  digest,
		SourcesCount:    1,
		TotalBytes:      512,
		Metadata:        signed.Metadata,
		Variables:       signed.Variables,
		SignatureKeyID:  h.keyIDA,
		SignatureBase64: signed.SignatureBase64,
	}

	// Cold call -> CacheHit == false.
	respCold, err := gc.CheckPolicyAndSignature(ctx, verifyReq)
	if err != nil {
		t.Fatalf("cold CheckPolicyAndSignature: %v", err)
	}
	if !respCold.Allowed || !respCold.SignatureVerified || !respCold.DigestVerified || respCold.CacheHit || respCold.AuditDigest == "" {
		t.Fatalf("unexpected cold verify response: %+v", respCold)
	}

	// Cached call -> CacheHit == true.
	respCached, err := gc.CheckPolicyAndSignature(ctx, verifyReq)
	if err != nil {
		t.Fatalf("cached CheckPolicyAndSignature: %v", err)
	}
	if !respCached.Allowed || !respCached.CacheHit {
		t.Fatalf("expected CacheHit == true on second call, got %+v", respCached)
	}

	// BypassCache -> CacheHit == false.
	bypassReq := *verifyReq
	bypassReq.BypassCache = true
	respBypass, err := gc.CheckPolicyAndSignature(ctx, &bypassReq)
	if err != nil || respBypass.CacheHit || !respBypass.Allowed {
		t.Fatalf("expected BypassCache to miss cache and allow, got %+v, err=%v", respBypass, err)
	}

	// Nil request on client -> ErrValidation.
	if _, err := gc.CheckPolicyAndSignature(ctx, nil); !errors.Is(err, ErrValidation) {
		t.Fatalf("expected ErrValidation for nil req, got %v", err)
	}

	// Invalid digest -> codes.InvalidArgument.
	badReq := *verifyReq
	badReq.ManifestSHA256 = "not-a-sha256"
	if _, err := gc.CheckPolicyAndSignature(ctx, &badReq); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected codes.InvalidArgument, got %v", err)
	}

	// Unauthenticated client -> codes.Unauthenticated.
	unauthClient, err := NewGRPCCheckClient(addr1.String(), "", testTenantA)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unauthClient.Close() }()
	if _, err := unauthClient.CheckPolicyAndSignature(ctx, verifyReq); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("expected codes.Unauthenticated, got %v", err)
	}

	// Open circuit -> CheckHealth reports DEGRADED.
	for i := 0; i < DefaultBreakerFailures; i++ {
		h.service.Merger().Breaker().RecordFailure()
	}
	healthDeg, err := gc.CheckHealth(ctx, &HealthCheckRequest{Service: GRPCServiceName})
	if err != nil || healthDeg.Status != "DEGRADED" || healthDeg.Backend != BackendLithoFallback {
		t.Fatalf("expected DEGRADED health when circuit open, got %+v, err=%v", healthDeg, err)
	}

	// Graceful stop.
	stopCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	h.service.StopGRPCServer(stopCtx)
}

// ============================================================================
// FR03 & Algorithm: Policy DAG, Ed25519 Rotation/Revocation, Audit Chain,
// Atomic Persistence, [SES-2] Resilience, and < 500ms Offline Fallback
// ============================================================================

func TestPolicyDAGEvaluator(t *testing.T) {
	t.Parallel()

	t.Run("deterministic Kahn topological sort order", func(t *testing.T) {
		t.Parallel()
		// Diamond DAG with multiple ready roots -> lexicographical determinism.
		dag := PolicyDAG{
			PolicyID: "pol-diamond",
			Version:  "1.0.0",
			TenantID: testTenantA,
			Nodes: []PolicyNode{
				{ID: "z-final", DependsOn: []string{"m-left", "m-right"}, Kind: PolicyRuleMaxTotalBytes, Params: map[string]string{"max_bytes": "10000"}, FailClosed: true},
				{ID: "m-right", DependsOn: []string{"a-root"}, Kind: PolicyRuleMaxSources, Params: map[string]string{"max": "4"}, FailClosed: true},
				{ID: "m-left", DependsOn: []string{"a-root"}, Kind: PolicyRuleRequireSignature, FailClosed: true},
				{ID: "a-root", Kind: PolicyRuleRequireTenantMatch, FailClosed: true},
			},
		}
		evalCtx := PolicyEvalContext{
			TenantID:          testTenantA,
			TemplateID:        "tmpl-1",
			SourcesCount:      2,
			TotalBytes:        1024,
			SignatureVerified: true,
			SignatureKeyID:    "k1",
		}
		dec, err := EvaluatePolicyDAG(dag, evalCtx)
		if err != nil || !dec.Allowed {
			t.Fatalf("expected allowed decision, got %+v, err=%v", dec, err)
		}
		wantOrder := []string{"a-root", "m-left", "m-right", "z-final"}
		if !slices.Equal(dec.EvaluationOrder, wantOrder) {
			t.Fatalf("expected deterministic order %v, got %v", wantOrder, dec.EvaluationOrder)
		}
	})

	t.Run("cycle and limit detection", func(t *testing.T) {
		t.Parallel()
		// Self-loop.
		selfLoop := PolicyDAG{
			PolicyID: "pol-self",
			TenantID: testTenantA,
			Nodes:    []PolicyNode{{ID: "a", DependsOn: []string{"a"}, Kind: PolicyRuleRequireSignature}},
		}
		if _, err := EvaluatePolicyDAG(selfLoop, PolicyEvalContext{}); !errors.Is(err, ErrDAGCycle) {
			t.Fatalf("expected ErrDAGCycle for self-loop, got %v", err)
		}

		// 3-node cycle.
		cycleDAG := PolicyDAG{
			PolicyID: "pol-cycle",
			TenantID: testTenantA,
			Nodes: []PolicyNode{
				{ID: "a", DependsOn: []string{"c"}, Kind: PolicyRuleRequireSignature},
				{ID: "b", DependsOn: []string{"a"}, Kind: PolicyRuleRequireSignature},
				{ID: "c", DependsOn: []string{"b"}, Kind: PolicyRuleRequireSignature},
			},
		}
		if _, err := EvaluatePolicyDAG(cycleDAG, PolicyEvalContext{}); !errors.Is(err, ErrDAGCycle) {
			t.Fatalf("expected ErrDAGCycle for 3-node cycle, got %v", err)
		}

		// Exceed MaxDAGNodes (129).
		tooMany := PolicyDAG{PolicyID: "pol-many", TenantID: testTenantA, Nodes: make([]PolicyNode, MaxDAGNodes+1)}
		for i := range tooMany.Nodes {
			tooMany.Nodes[i] = PolicyNode{ID: fmt.Sprintf("n-%03d", i), Kind: PolicyRuleRequireTenantMatch}
		}
		if _, err := EvaluatePolicyDAG(tooMany, PolicyEvalContext{}); !errors.Is(err, ErrDAGLimitExceeded) {
			t.Fatalf("expected ErrDAGLimitExceeded for >%d nodes, got %v", MaxDAGNodes, err)
		}

		// Exceed MaxDAGDepth (17-node chain).
		tooDeep := PolicyDAG{PolicyID: "pol-deep", TenantID: testTenantA, Nodes: make([]PolicyNode, MaxDAGDepth+1)}
		for i := range tooDeep.Nodes {
			var deps []string
			if i > 0 {
				deps = []string{fmt.Sprintf("d-%02d", i-1)}
			}
			tooDeep.Nodes[i] = PolicyNode{ID: fmt.Sprintf("d-%02d", i), DependsOn: deps, Kind: PolicyRuleRequireTenantMatch}
		}
		if _, err := EvaluatePolicyDAG(tooDeep, PolicyEvalContext{}); !errors.Is(err, ErrDAGLimitExceeded) {
			t.Fatalf("expected ErrDAGLimitExceeded for depth >%d, got %v", MaxDAGDepth, err)
		}

		// Empty nodes, duplicate node ID, unknown dependency.
		if _, err := EvaluatePolicyDAG(PolicyDAG{PolicyID: "empty", TenantID: testTenantA}, PolicyEvalContext{}); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for empty DAG, got %v", err)
		}
		dupDAG := PolicyDAG{PolicyID: "dup", TenantID: testTenantA, Nodes: []PolicyNode{
			{ID: "n1", Kind: PolicyRuleRequireTenantMatch},
			{ID: "n1", Kind: PolicyRuleRequireTenantMatch},
		}}
		if _, err := EvaluatePolicyDAG(dupDAG, PolicyEvalContext{}); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for duplicate node ID, got %v", err)
		}
		unkDep := PolicyDAG{PolicyID: "unk", TenantID: testTenantA, Nodes: []PolicyNode{
			{ID: "n1", DependsOn: []string{"missing"}, Kind: PolicyRuleRequireTenantMatch},
		}}
		if _, err := EvaluatePolicyDAG(unkDep, PolicyEvalContext{}); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for unknown dep, got %v", err)
		}
	})

	t.Run("all 7 rule kinds and fail-closed unknown rule", func(t *testing.T) {
		t.Parallel()
		allRulesDAG := PolicyDAG{
			PolicyID: "pol-all-7",
			Version:  "2.0.0",
			TenantID: testTenantA,
			Nodes: []PolicyNode{
				{ID: "r1", Kind: PolicyRuleRequireTenantMatch, Params: map[string]string{"tenant_id": testTenantA}, FailClosed: true},
				{ID: "r2", DependsOn: []string{"r1"}, Kind: PolicyRuleRequireSignature, FailClosed: true},
				{ID: "r3", DependsOn: []string{"r2"}, Kind: PolicyRuleMaxSources, Params: map[string]string{"max": "3"}, FailClosed: true},
				{ID: "r4", DependsOn: []string{"r3"}, Kind: PolicyRuleMaxTotalBytes, Params: map[string]string{"max_bytes": "4096"}, FailClosed: true},
				{ID: "r5", DependsOn: []string{"r4"}, Kind: PolicyRuleAllowedTemplatePrefix, Params: map[string]string{"prefixes": "inv-,stmt-"}, FailClosed: true},
				{ID: "r6", DependsOn: []string{"r5"}, Kind: PolicyRuleRequireMetadataKeys, Params: map[string]string{"keys": "author,dept"}, FailClosed: true},
				{ID: "r7", DependsOn: []string{"r6"}, Kind: PolicyRuleDenyUntrustedVariables, Params: map[string]string{"allowed_keys": "customer,region"}, FailClosed: true},
			},
		}

		baseCtx := PolicyEvalContext{
			TenantID:          testTenantA,
			PolicyTenantID:    testTenantA,
			TemplateID:        "inv-2026-01",
			SourcesCount:      2,
			TotalBytes:        2048,
			Metadata:          map[string]string{"author": "Alice", "dept": "Finance"},
			Variables:         map[string]string{"customer": "Acme", "region": "APAC"},
			SignatureVerified: true,
			SignatureKeyID:    "k1",
		}
		dec, err := EvaluatePolicyDAG(allRulesDAG, baseCtx)
		if err != nil || !dec.Allowed || len(dec.Results) != 7 {
			t.Fatalf("expected all 7 rules to allow, got %+v, err=%v", dec, err)
		}

		// Test denial for each of the 7 rules.
		denials := []struct {
			name   string
			mutate func(*PolicyEvalContext)
		}{
			{"tenant mismatch", func(c *PolicyEvalContext) { c.TenantID = testTenantB }},
			{"missing signature", func(c *PolicyEvalContext) { c.SignatureVerified = false }},
			{"max_sources exceeded", func(c *PolicyEvalContext) { c.SourcesCount = 5 }},
			{"max_total_bytes exceeded", func(c *PolicyEvalContext) { c.TotalBytes = 9999 }},
			{"prefix mismatch", func(c *PolicyEvalContext) { c.TemplateID = "other-01" }},
			{"missing metadata key", func(c *PolicyEvalContext) { c.Metadata = map[string]string{"author": "Alice"} }},
			{"disallowed variable key", func(c *PolicyEvalContext) { c.Variables = map[string]string{"evil": "ok"} }},
			{"untrusted variable value", func(c *PolicyEvalContext) { c.Variables = map[string]string{"customer": "../etc/passwd"} }},
		}
		for _, tc := range denials {
			c := baseCtx
			tc.mutate(&c)
			d, err := EvaluatePolicyDAG(allRulesDAG, c)
			if err != nil {
				t.Fatalf("%s: unexpected error: %v", tc.name, err)
			}
			if d.Allowed || d.DenyReason == "" {
				t.Fatalf("%s: expected denial, got %+v", tc.name, d)
			}
		}

		// Unknown rule kind fails closed.
		unkRuleDAG := PolicyDAG{
			PolicyID: "pol-unknown-kind",
			TenantID: testTenantA,
			Nodes:    []PolicyNode{{ID: "u1", Kind: PolicyRuleKind("future_rule_xyz"), FailClosed: true}},
		}
		dUnk, err := EvaluatePolicyDAG(unkRuleDAG, baseCtx)
		if err != nil || dUnk.Allowed || !strings.Contains(dUnk.DenyReason, "unknown policy rule kind") {
			t.Fatalf("expected fail-closed denial for unknown rule kind, got %+v, err=%v", dUnk, err)
		}
	})
}

func TestEd25519KeyLifecycleRotationRevocationAndCacheInvalidation(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	pub1, priv1, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub2, priv2, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	keys := NewKeyRegistry()
	if err := keys.RegisterKey(TrustedKey{
		KeyID:           "k1",
		TenantID:        testTenantA,
		PublicKeyBase64: base64.StdEncoding.EncodeToString(pub1),
	}); err != nil {
		t.Fatalf("RegisterKey k1: %v", err)
	}

	// Expired key fails lookup with ErrKeyRevoked.
	past := time.Now().UTC().Add(-time.Minute)
	if err := keys.RegisterKey(TrustedKey{
		KeyID:           "k-expired",
		TenantID:        testTenantA,
		PublicKeyBase64: base64.StdEncoding.EncodeToString(pub1),
		ExpiresAt:       &past,
	}); err != nil {
		t.Fatalf("RegisterKey k-expired: %v", err)
	}
	if _, _, err := keys.LookupKey(testTenantA, "k-expired"); !errors.Is(err, ErrKeyRevoked) {
		t.Fatalf("expected ErrKeyRevoked for expired key, got %v", err)
	}

	gov := NewGovernanceEngine(keys, NewPolicyRegistry(), NewVerificationCache(8, time.Minute))
	manifest := makeTestManifest(testTenantA, "tmpl-rot-1", 1)
	digest, signed1 := signManifestForTest(t, priv1, "k1", manifest)

	req1 := &VerifyCheckRequest{
		SchemaVersion:   SchemaVersionV2,
		TenantID:        testTenantA,
		TemplateID:      signed1.TemplateID,
		ManifestSHA256:  digest,
		SourcesCount:    1,
		TotalBytes:      500,
		SignatureKeyID:  "k1",
		SignatureBase64: signed1.SignatureBase64,
	}

	// Cold -> allowed, then cached -> CacheHit == true.
	r1, err := gov.VerifyCheck(ctx, req1)
	if err != nil || !r1.Allowed || r1.CacheHit {
		t.Fatalf("expected cold allowed, got %+v, err=%v", r1, err)
	}
	r2, err := gov.VerifyCheck(ctx, req1)
	if err != nil || !r2.Allowed || !r2.CacheHit {
		t.Fatalf("expected cached hit, got %+v, err=%v", r2, err)
	}

	// Rotate k1 (active -> verify_only) and add k2 (active).
	if err := keys.RotateKey(testTenantA, "k1", TrustedKey{
		KeyID:           "k2",
		TenantID:        testTenantA,
		PublicKeyBase64: base64.StdEncoding.EncodeToString(pub2),
	}); err != nil {
		t.Fatalf("RotateKey: %v", err)
	}
	meta1, _, err := keys.LookupKey(testTenantA, "k1")
	if err != nil || meta1.Status != KeyStatusVerifyOnly || meta1.RotatedAt.IsZero() {
		t.Fatalf("expected k1 to be verify_only with RotatedAt set, got %+v, err=%v", meta1, err)
	}

	// k1 (verify_only) still verifies, and cache automatically missed due to KeyStatusDigest change!
	rRot1, err := gov.VerifyCheck(ctx, req1)
	if err != nil || !rRot1.Allowed || rRot1.CacheHit {
		t.Fatalf("expected rotated k1 to verify on cache miss, got %+v, err=%v", rRot1, err)
	}
	// k2 (active) verifies.
	digest2, signed2 := signManifestForTest(t, priv2, "k2", manifest)
	req2 := *req1
	req2.ManifestSHA256 = digest2
	req2.SignatureKeyID = "k2"
	req2.SignatureBase64 = signed2.SignatureBase64
	rRot2, err := gov.VerifyCheck(ctx, &req2)
	if err != nil || !rRot2.Allowed {
		t.Fatalf("expected new active key k2 to verify, got %+v, err=%v", rRot2, err)
	}

	// Warm cache for k1, then revoke k1 -> immediate cache invalidation & denial!
	_, _ = gov.VerifyCheck(ctx, req1)
	if err := keys.RevokeKey(testTenantA, "k1"); err != nil {
		t.Fatalf("RevokeKey k1: %v", err)
	}
	if _, _, err := keys.LookupKey(testTenantA, "k1"); !errors.Is(err, ErrKeyRevoked) {
		t.Fatalf("expected ErrKeyRevoked after revocation, got %v", err)
	}
	if err := keys.RotateKey(testTenantA, "k1", TrustedKey{KeyID: "k3", PublicKeyBase64: base64.StdEncoding.EncodeToString(pub2)}); !errors.Is(err, ErrKeyRevoked) {
		t.Fatalf("expected ErrKeyRevoked when rotating revoked key, got %v", err)
	}
	rRevoked, err := gov.VerifyCheck(ctx, req1)
	if err != nil {
		t.Fatalf("VerifyCheck after revoke returned error: %v", err)
	}
	if rRevoked.Allowed || rRevoked.CacheHit || rRevoked.ErrorCode != ErrCodeSignatureInvalid {
		t.Fatalf("expected immediate denial and cache miss after revoke, got %+v", rRevoked)
	}

	// Cache LRU eviction and TTL expiry.
	smallCache := NewVerificationCache(2, 25*time.Millisecond)
	smallCache.Set("t|k1", &VerifyCheckResponse{Allowed: true})
	smallCache.Set("t|k2", &VerifyCheckResponse{Allowed: true})
	smallCache.Set("t|k3", &VerifyCheckResponse{Allowed: true})
	if _, ok := smallCache.Get("t|k1"); ok {
		t.Fatal("expected LRU eviction of t|k1")
	}
	if _, ok := smallCache.Get("t|k3"); !ok {
		t.Fatal("expected t|k3 to remain in cache")
	}
	hits, misses, size := smallCache.Stats()
	if hits == 0 || misses == 0 || size != 2 {
		t.Fatalf("unexpected cache stats: hits=%d misses=%d size=%d", hits, misses, size)
	}
	time.Sleep(35 * time.Millisecond)
	if _, ok := smallCache.Get("t|k3"); ok {
		t.Fatal("expected TTL expiry of t|k3")
	}
}

func TestAuditChainTamperDetectionExhaustive(t *testing.T) {
	t.Parallel()

	baseTime := time.Now().UTC().Add(-time.Second)
	buildValidRecord := func() *StateRecord {
		rec := &StateRecord{
			ID:            "rec-audit-001",
			Entity:        EntityName,
			TenantID:      testTenantA,
			PayloadSHA256: strings.Repeat("1", 64),
			CreatedAt:     baseTime,
		}
		steps := []struct {
			to     JobStatus
			detail string
			offset time.Duration
		}{
			{JobStatusQueued, "accepted", 0},
			{JobStatusVerifying, "verifying", 10 * time.Millisecond},
			{JobStatusMerging, "merging", 20 * time.Millisecond},
			{JobStatusCompleted, "completed", 30 * time.Millisecond},
		}
		for _, st := range steps {
			if err := TransitionState(rec, st.to, st.detail, baseTime.Add(st.offset)); err != nil {
				t.Fatalf("TransitionState %s: %v", st.to, err)
			}
		}
		return rec
	}

	valid := buildValidRecord()
	if err := VerifyAuditChain(valid); err != nil {
		t.Fatalf("expected valid audit chain to pass, got %v", err)
	}

	flipHexChar := func(s string) string {
		b := []byte(s)
		if b[0] == 'a' {
			b[0] = 'b'
		} else {
			b[0] = 'a'
		}
		return string(b)
	}

	mutations := []struct {
		name   string
		mutate func(*StateRecord)
	}{
		{"PayloadSHA256 mutated", func(r *StateRecord) { r.PayloadSHA256 = flipHexChar(r.PayloadSHA256) }},
		{"TenantID mutated", func(r *StateRecord) { r.TenantID = testTenantB }},
		{"ID mutated", func(r *StateRecord) { r.ID = "rec-audit-002" }},
		{"Status mutated", func(r *StateRecord) { r.Status = JobStatusFailed }},
		{"Intermediate checkpoint Checksum mutated", func(r *StateRecord) { r.Checkpoints[1].Checksum = flipHexChar(r.Checkpoints[1].Checksum) }},
		{"Intermediate checkpoint Detail mutated", func(r *StateRecord) { r.Checkpoints[1].Detail = "tampered-detail" }},
		{"Intermediate checkpoint PrevChecksum mutated", func(r *StateRecord) { r.Checkpoints[2].PrevChecksum = flipHexChar(r.Checkpoints[2].PrevChecksum) }},
		{"Intermediate checkpoint Seq mutated", func(r *StateRecord) { r.Checkpoints[1].Seq = 99 }},
		{"Intermediate checkpoint Timestamp regressed", func(r *StateRecord) { r.Checkpoints[2].Timestamp = r.Checkpoints[1].Timestamp.Add(-time.Millisecond) }},
		{"Terminal checkpoint Checksum mutated", func(r *StateRecord) { r.Checkpoints[3].Checksum = flipHexChar(r.Checkpoints[3].Checksum) }},
		{"Stripped checkpoints nil", func(r *StateRecord) { r.Checkpoints = nil }},
		{"Truncated checkpoints", func(r *StateRecord) { r.Checkpoints = r.Checkpoints[:2] }},
		{"AuditChecksum mutated", func(r *StateRecord) { r.AuditChecksum = flipHexChar(r.AuditChecksum) }},
		{"AuditChecksum non-hex", func(r *StateRecord) { r.AuditChecksum = "not-a-hex-digest" }},
		{"Negative StepCount", func(r *StateRecord) { r.StepCount = -1 }},
		{"Zero StepCount with checksum", func(r *StateRecord) { r.StepCount = 0; r.Checkpoints = nil }},
		{"Genesis non-empty PrevChecksum", func(r *StateRecord) { r.Checkpoints[0].PrevChecksum = strings.Repeat("0", 64) }},
		{"Invalid transition in checkpoint", func(r *StateRecord) { r.Checkpoints[1].To = JobStatusCompleted }},
	}

	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rec := buildValidRecord()
			tc.mutate(rec)
			if err := VerifyAuditChain(rec); !errors.Is(err, ErrAuditTampered) {
				t.Fatalf("%s: expected ErrAuditTampered, got %v", tc.name, err)
			}
		})
	}

	if err := VerifyAuditChain(nil); !errors.Is(err, ErrAuditTampered) {
		t.Fatalf("expected ErrAuditTampered for nil record, got %v", err)
	}

	// Artifact byte tamper -> HTTP 500 OWN01_TAMPER_DETECTED.
	t.Run("artifact byte tamper returns 500 OWN01_TAMPER_DETECTED", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t)
		ctx := t.Context()

		manifest := makeTestManifest(testTenantA, "tmpl-tamper", 1)
		res, err := h.clientA.SubmitSignedMerge(ctx, manifest, h.keyIDA, h.privA, "tamper-art-1")
		if err != nil {
			t.Fatalf("submit merge: %v", err)
		}

		h.service.Store().MutateArtifactForTesting(res.Record.ID, []byte("%PDF-1.4\ncorrupted-bytes\n%%EOF\n"))

		_, _, err = h.clientA.DownloadArtifact(ctx, res.Record.ID)
		if !errors.Is(err, ErrAuditTampered) {
			t.Fatalf("expected ErrAuditTampered from DownloadArtifact, got %v", err)
		}
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusInternalServerError || apiErr.Envelope == nil || apiErr.Envelope.Code != ErrCodeTamperDetected {
			t.Fatalf("expected HTTP 500 OWN01_TAMPER_DETECTED, got %+v", apiErr)
		}
	})
}

func TestStateStoreAtomicPersistenceReloadAndOrphanRecovery(t *testing.T) {
	t.Parallel()

	// Reject path traversal.
	for _, badPath := range []string{"../state.json", "/tmp/a/../b.json", "/tmp/%2e%2e/state.json", "/tmp/bad\x00.json"} {
		if _, err := NewStateStore(badPath, 10); !errors.Is(err, ErrPathTraversal) {
			t.Fatalf("path %q: expected ErrPathTraversal, got %v", badPath, err)
		}
	}

	statePath := filepath.Join(t.TempDir(), "nested", "state.json")
	store, err := NewStateStore(statePath, 2)
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}

	now := time.Now().UTC()
	pdfBytes := BuildMinimalValidPDF("Persist", []string{"Page 1"})
	sum := sha256.Sum256(pdfBytes)
	artSHA := hex.EncodeToString(sum[:])

	// Completed record.
	recDone := &StateRecord{
		ID:             "job-done",
		Entity:         EntityName,
		TenantID:       testTenantA,
		IdempotencyKey: "k-done",
		PayloadSHA256:  strings.Repeat("2", 64),
		ArtifactSHA256: artSHA,
		CreatedAt:      now,
	}
	_ = TransitionState(recDone, JobStatusQueued, "q", now)
	_ = TransitionState(recDone, JobStatusVerifying, "v", now.Add(time.Millisecond))
	_ = TransitionState(recDone, JobStatusMerging, "m", now.Add(2*time.Millisecond))
	_ = TransitionState(recDone, JobStatusCompleted, "c", now.Add(3*time.Millisecond))
	if err := store.Create(recDone); err != nil {
		t.Fatalf("Create recDone: %v", err)
	}
	if err := store.SaveArtifact(recDone.ID, pdfBytes); err != nil {
		t.Fatalf("SaveArtifact: %v", err)
	}

	// Orphaned non-terminal record.
	recOrphan := &StateRecord{
		ID:            "job-orphan",
		Entity:        EntityName,
		TenantID:      testTenantA,
		PayloadSHA256: strings.Repeat("3", 64),
		CreatedAt:     now,
	}
	_ = TransitionState(recOrphan, JobStatusQueued, "q", now)
	_ = TransitionState(recOrphan, JobStatusVerifying, "v", now.Add(time.Millisecond))
	if err := store.Create(recOrphan); err != nil {
		t.Fatalf("Create recOrphan: %v", err)
	}

	// Check 0o600 permissions on state file.
	info, err := os.Stat(statePath)
	if err != nil {
		t.Fatalf("stat state file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected 0o600 permissions, got %o", perm)
	}

	// Reload from disk -> completed intact, orphan recovered to JobStatusFailed.
	reloaded, err := NewStateStore(statePath, 2)
	if err != nil {
		t.Fatalf("reload NewStateStore: %v", err)
	}
	gotDone, err := reloaded.Get("job-done")
	if err != nil || gotDone.Status != JobStatusCompleted {
		t.Fatalf("expected job-done completed, got %+v, err=%v", gotDone, err)
	}
	gotArt, gotSHA, err := reloaded.LoadArtifact("job-done")
	if err != nil || gotSHA != artSHA || !bytes.Equal(gotArt, pdfBytes) {
		t.Fatalf("expected intact artifact after reload, sha=%s err=%v", gotSHA, err)
	}
	if _, ok := reloaded.LookupIdempotency(testTenantA, "k-done"); !ok {
		t.Fatal("expected idempotency index restored on reload")
	}

	gotOrphan, err := reloaded.Get("job-orphan")
	if err != nil {
		t.Fatalf("get job-orphan: %v", err)
	}
	if gotOrphan.Status != JobStatusFailed || gotOrphan.Error == nil || gotOrphan.Error.Code != ErrCodeProviderUnavailable {
		t.Fatalf("expected orphan recovered to failed/OWN01_PROVIDER_UNAVAILABLE, got %+v", gotOrphan)
	}
	if err := VerifyAuditChain(gotOrphan); err != nil {
		t.Fatalf("recovered orphan audit chain invalid: %v", err)
	}

	// Eviction of oldest terminal record when adding 3rd record to maxRecords=2 store.
	rec3 := &StateRecord{ID: "job-3", Entity: EntityName, TenantID: testTenantA, PayloadSHA256: strings.Repeat("4", 64), CreatedAt: now}
	_ = TransitionState(rec3, JobStatusQueued, "q", now)
	if err := reloaded.Create(rec3); err != nil {
		t.Fatalf("Create rec3: %v", err)
	}
	if _, err := reloaded.Get("job-done"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected oldest terminal record job-done to be evicted, got err=%v", err)
	}

	// Tampered state file on disk must be rejected on reload with ErrAuditTampered.
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	tampered := bytes.Replace(raw, []byte(testTenantA), []byte(testTenantB), 1)
	if err := os.WriteFile(statePath, tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStateStore(statePath, 2); !errors.Is(err, ErrAuditTampered) {
		t.Fatalf("expected ErrAuditTampered on tampered state file reload, got %v", err)
	}
}

func TestSES2ResilienceCircuitBreakerRetriesFallbackAndBackpressure(t *testing.T) {
	t.Parallel()

	t.Run("circuit breaker sliding window and single half-open probe", func(t *testing.T) {
		t.Parallel()
		cb := NewCircuitBreaker(5, 30*time.Second, 15*time.Second)
		now := time.Now().UTC()
		cb.nowFn = func() time.Time { return now }

		// 4 failures stay closed.
		for i := 0; i < 4; i++ {
			cb.RecordFailure()
			if cb.State() != CircuitClosed {
				t.Fatalf("expected closed after %d failures, got %s", i+1, cb.State())
			}
		}
		// Advance past 30s window so earlier 4 expire.
		now = now.Add(31 * time.Second)
		cb.RecordFailure()
		if cb.State() != CircuitClosed {
			t.Fatalf("expected closed after window expiry, got %s", cb.State())
		}
		// 4 more within window -> 5th trips to open.
		for i := 0; i < 4; i++ {
			cb.RecordFailure()
		}
		if cb.State() != CircuitOpen {
			t.Fatalf("expected open after 5 failures in window, got %s", cb.State())
		}
		if allowed, _ := cb.Allow(); allowed {
			t.Fatal("expected Allow() == false while open")
		}

		// Advance past probe interval -> single half-open probe permitted.
		now = now.Add(16 * time.Second)
		allowed1, probe1 := cb.Allow()
		if !allowed1 || !probe1 || cb.State() != CircuitHalfOpen {
			t.Fatalf("expected single half-open probe, got allowed=%v probe=%v state=%s", allowed1, probe1, cb.State())
		}
		// Concurrent second caller blocked while probe is in flight.
		if allowed2, _ := cb.Allow(); allowed2 {
			t.Fatal("expected second half-open caller to be blocked")
		}
		// Failed probe returns to open.
		cb.RecordFailure()
		if cb.State() != CircuitOpen {
			t.Fatalf("expected open after failed half-open probe, got %s", cb.State())
		}
		// Next probe succeeds -> closed.
		now = now.Add(16 * time.Second)
		if allowed, probe := cb.Allow(); !allowed || !probe {
			t.Fatalf("expected half-open probe, got allowed=%v probe=%v", allowed, probe)
		}
		cb.RecordSuccess()
		if cb.State() != CircuitClosed {
			t.Fatalf("expected closed after probe success, got %s", cb.State())
		}
	})

	t.Run("background health probe recovers open circuit", func(t *testing.T) {
		t.Parallel()
		cb := NewCircuitBreaker(1, 30*time.Second, 15*time.Second)
		cb.RecordFailure()
		if cb.State() != CircuitOpen {
			t.Fatalf("expected open, got %s", cb.State())
		}

		var healthy atomic.Bool
		cb.StartProbe(15*time.Millisecond, 100*time.Millisecond, func(_ context.Context) error {
			if healthy.Load() {
				return nil
			}
			return errors.New("still down")
		})
		defer cb.Stop()

		healthy.Store(true)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if cb.State() == CircuitClosed {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if cb.State() != CircuitClosed {
			t.Fatalf("expected background health probe to recover circuit to closed, got %s", cb.State())
		}
	})

	t.Run("retries, fallback, and 5-fail circuit trip", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		pdfs := [][]byte{
			BuildMinimalValidPDF("P1", []string{"Page 1"}),
			BuildMinimalValidPDF("P2", []string{"Page 2"}),
			BuildMinimalValidPDF("P3", []string{"Page 3"}),
		}

		// Primary fails twice, succeeds on 3rd attempt.
		stub := newStubPrimaryMerger()
		stub.failCount = 2
		stub.err = errors.New("transient backend timeout")
		cfg := DefaultResilientMergerConfig()
		cfg.MaxRetries = 3
		rm := NewResilientMerger(stub, NewLithoFallbackMerger(), cfg, slog.New(slog.DiscardHandler))

		res, err := rm.Merge(ctx, pdfs, nil, map[string]string{
			"title": "T", "author": "A", "subject": "S", "keywords": "K", "creator": "C", "producer": "P",
		}, false)
		if err != nil {
			t.Fatalf("expected retry success, got %v", err)
		}
		if res.BackendUsed != BackendGotenbergPrimary || res.DegradedFallbackUsed || res.PageCount != 3 {
			t.Fatalf("unexpected primary retry result: backend=%s degraded=%v pages=%d", res.BackendUsed, res.DegradedFallbackUsed, res.PageCount)
		}
		if stub.mergeCalls.Load() != 3 {
			t.Fatalf("expected 3 attempts, got %d", stub.mergeCalls.Load())
		}

		// Primary fails permanently -> 5 logical calls trip breaker, 6th skips primary and uses <500ms fallback.
		stubFail := newStubPrimaryMerger()
		stubFail.failCount = -1
		stubFail.err = errors.New("primary pool down")
		cfgFail := DefaultResilientMergerConfig()
		cfgFail.MaxRetries = 1
		cfgFail.BreakerFailures = 5
		rmFail := NewResilientMerger(stubFail, NewLithoFallbackMerger(), cfgFail, slog.New(slog.DiscardHandler))

		for i := 0; i < 5; i++ {
			fbRes, fbErr := rmFail.Merge(ctx, pdfs, nil, nil, false)
			if fbErr != nil || !fbRes.DegradedFallbackUsed || fbRes.BackendUsed != BackendLithoFallback || fbRes.PageCount != 3 {
				t.Fatalf("call %d: expected fallback success, got res=%+v err=%v", i+1, fbRes, fbErr)
			}
		}
		if rmFail.CircuitState() != CircuitOpen {
			t.Fatalf("expected CircuitOpen after 5 logical failures, got %s", rmFail.CircuitState())
		}
		callsBefore := stubFail.mergeCalls.Load()
		fbStart := time.Now()
		fbRes6, fbErr6 := rmFail.Merge(ctx, pdfs, nil, nil, false)
		fbDur := time.Since(fbStart)
		if fbErr6 != nil || !fbRes6.DegradedFallbackUsed || fbRes6.PageCount != 3 {
			t.Fatalf("expected open-circuit fallback success, got %+v, err=%v", fbRes6, fbErr6)
		}
		if stubFail.mergeCalls.Load() != callsBefore {
			t.Fatal("expected open circuit to skip primary completely")
		}
		if fbDur >= 500*time.Millisecond {
			t.Fatalf("expected deterministic offline fallback < 500ms, took %v", fbDur)
		}

		// Validation error from primary must NOT retry or fall back.
		stubVal := newStubPrimaryMerger()
		stubVal.failCount = -1
		stubVal.err = fmt.Errorf("bad input: %w", ErrValidation)
		rmVal := NewResilientMerger(stubVal, NewLithoFallbackMerger(), cfgFail, slog.New(slog.DiscardHandler))
		if _, err := rmVal.Merge(ctx, pdfs, nil, nil, false); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation without fallback, got %v", err)
		}
	})

	t.Run("503 Retry-After when fallback disabled and 429 Retry-After on backpressure", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		// 503 OWN01_PROVIDER_UNAVAILABLE with Retry-After when fallback disabled.
		h503 := newTestHarness(t, func(_ *ServiceConfig, mc *ResilientMergerConfig) {
			mc.EnableFallback = false
			mc.MaxRetries = 1
		})
		h503.primary.failCount = -1
		h503.primary.err = errors.New("backend unreachable")

		manifest := makeTestManifest(testTenantA, "tmpl-503", 1)
		_, err := h503.clientA.SubmitSignedMerge(ctx, manifest, h503.keyIDA, h503.privA, "")
		var apiErr503 *APIError
		if !errors.As(err, &apiErr503) || apiErr503.StatusCode != http.StatusServiceUnavailable || apiErr503.RetryAfter == "" || !errors.Is(err, ErrProviderUnavailable) {
			t.Fatalf("expected 503 OWN01_PROVIDER_UNAVAILABLE with Retry-After, got %+v (err=%v)", apiErr503, err)
		}

		// 429 OWN01_BACKPRESSURE_LIMIT with Retry-After when worker pool saturated.
		h429 := newTestHarness(t, func(sc *ServiceConfig, _ *ResilientMergerConfig) {
			sc.MaxConcurrency = 1
		})
		h429.primary.blockCh = make(chan struct{})
		h429.primary.enteredMerge = make(chan struct{}, 1)

		mAsync := makeTestManifest(testTenantA, "tmpl-429-a", 1)
		mAsync.Async = true
		accepted, err := h429.clientA.SubmitSignedMerge(ctx, mAsync, h429.keyIDA, h429.privA, "")
		if err != nil {
			t.Fatalf("first async submit failed: %v", err)
		}
		select {
		case <-h429.primary.enteredMerge:
		case <-time.After(5 * time.Second):
			t.Fatal("first async merge never occupied the worker")
		}

		mSecond := makeTestManifest(testTenantA, "tmpl-429-b", 1)
		_, err = h429.clientA.SubmitSignedMerge(ctx, mSecond, h429.keyIDA, h429.privA, "")
		close(h429.primary.blockCh)

		var apiErr429 *APIError
		if !errors.As(err, &apiErr429) || apiErr429.StatusCode != http.StatusTooManyRequests || apiErr429.RetryAfter == "" || !errors.Is(err, ErrBackpressure) {
			t.Fatalf("expected 429 OWN01_BACKPRESSURE_LIMIT with Retry-After, got %+v (err=%v)", apiErr429, err)
		}

		// The rejected submission must not cancel or corrupt the accepted job.
		h429.service.workerWG.Wait()
		job, err := h429.clientA.GetJob(ctx, accepted.Record.ID)
		if err != nil || job.Status != JobStatusCompleted || job.PageCount != 1 || job.ArtifactSHA256 == "" {
			t.Fatalf("accepted job failed after backpressure: %+v, err=%v", job, err)
		}
		data, digest, err := h429.clientA.DownloadArtifact(ctx, job.ID)
		if err != nil || digest != job.ArtifactSHA256 || ValidatePDFBytes(data) != nil {
			t.Fatalf("invalid accepted artifact after backpressure: digest=%s err=%v", digest, err)
		}
	})

	t.Run("GotenbergPDFMerger primary merge and healthcheck", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		gm := NewGotenbergPDFMerger(nil, nil)
		if err := gm.HealthCheck(ctx); err != nil {
			t.Fatalf("GotenbergPDFMerger.HealthCheck: %v", err)
		}
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		if err := gm.HealthCheck(cancelled); err == nil {
			t.Fatal("expected error on cancelled context HealthCheck")
		}
		pdfs := [][]byte{
			BuildMinimalValidPDF("Primary 1", []string{"One"}),
			BuildMinimalValidPDF("Primary 2", []string{"Two"}),
		}
		merged, pages, err := gm.Merge(ctx, pdfs, nil, map[string]string{"title": "Merged Primary"})
		if err != nil || pages != 2 || ValidatePDFBytes(merged) != nil {
			t.Fatalf("GotenbergPDFMerger.Merge failed: pages=%d err=%v", pages, err)
		}
	})
}

// ============================================================================
// Go SDK Client Full Lifecycle
// ============================================================================

func TestSDKClientFullLifecycle(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	// NewClient validation & options.
	if _, err := NewClient("", "tok", testTenantA); !errors.Is(err, ErrValidation) {
		t.Fatalf("expected ErrValidation for empty baseURL, got %v", err)
	}
	if _, err := NewClient("ftp://invalid", "tok", testTenantA); !errors.Is(err, ErrValidation) {
		t.Fatalf("expected ErrValidation for bad scheme, got %v", err)
	}
	if _, err := NewClient("http://localhost:3000", "tok", "../bad"); !errors.Is(err, ErrPathTraversal) {
		t.Fatalf("expected ErrPathTraversal for bad tenantID, got %v", err)
	}

	h := newTestHarness(t)
	sdkClient, err := NewClient(
		h.server.URL,
		"alpha-admin-fixture",
		testTenantA,
		WithHTTPClient(&http.Client{Timeout: 10 * time.Second}),
		WithTimeout(15*time.Second),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// RegisterKey + ListKeys.
	pubNew, privNew, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	regKey, err := sdkClient.RegisterKey(ctx, &TrustedKey{
		KeyID:           "sdk-key-01",
		PublicKeyBase64: base64.StdEncoding.EncodeToString(pubNew),
	})
	if err != nil || regKey.KeyID != "sdk-key-01" {
		t.Fatalf("RegisterKey: %+v, err=%v", regKey, err)
	}
	keys, err := sdkClient.ListKeys(ctx)
	if err != nil || len(keys) < 2 {
		t.Fatalf("ListKeys: len=%d err=%v", len(keys), err)
	}

	// RegisterPolicy + ListPolicies.
	pol, err := sdkClient.RegisterPolicy(ctx, &PolicyDAG{
		PolicyID: "sdk-pol-01",
		Version:  "1.0.0",
		Nodes: []PolicyNode{
			{ID: "sig", Kind: PolicyRuleRequireSignature, FailClosed: true},
			{ID: "pref", DependsOn: []string{"sig"}, Kind: PolicyRuleAllowedTemplatePrefix, Params: map[string]string{"prefix": "sdk-"}, FailClosed: true},
		},
	})
	if err != nil || pol.PolicyID != "sdk-pol-01" {
		t.Fatalf("RegisterPolicy: %+v, err=%v", pol, err)
	}
	pols, err := sdkClient.ListPolicies(ctx)
	if err != nil || len(pols) < 2 {
		t.Fatalf("ListPolicies: len=%d err=%v", len(pols), err)
	}

	// SubmitSignedMerge with ForceFallback -> DegradedCompleted.
	manifest := makeTestManifest(testTenantA, "sdk-tmpl-01", 2)
	manifest.PolicyID = "sdk-pol-01"
	manifest.ForceFallback = true
	submitResp, err := sdkClient.SubmitSignedMerge(ctx, manifest, "sdk-key-01", privNew, "sdk-idem-1")
	if err != nil {
		t.Fatalf("SubmitSignedMerge: %v", err)
	}
	if submitResp.Record.Status != JobStatusDegradedCompleted || !submitResp.Record.DegradedFallbackUsed || submitResp.Record.PageCount != 2 {
		t.Fatalf("unexpected degraded submit response: %+v", submitResp.Record)
	}

	// GetJob.
	gotJob, err := sdkClient.GetJob(ctx, submitResp.Record.ID)
	if err != nil || gotJob.ID != submitResp.Record.ID || gotJob.ArtifactSHA256 == "" {
		t.Fatalf("GetJob: %+v, err=%v", gotJob, err)
	}

	// DownloadArtifact + verify SHA-256 matches record.
	artBytes, artSHA, err := sdkClient.DownloadArtifact(ctx, submitResp.Record.ID)
	if err != nil || artSHA != gotJob.ArtifactSHA256 || ValidatePDFBytes(artBytes) != nil {
		t.Fatalf("DownloadArtifact failed: sha=%s want=%s err=%v", artSHA, gotJob.ArtifactSHA256, err)
	}

	// StreamEvents on completed job replays events.
	var evtCount int
	if err := sdkClient.StreamEvents(ctx, submitResp.Record.ID, "", func(CloudEvent) error {
		evtCount++
		return nil
	}); err != nil || evtCount == 0 {
		t.Fatalf("StreamEvents: count=%d err=%v", evtCount, err)
	}

	// VerifyREST (allowed).
	digest, signed := signManifestForTest(t, privNew, "sdk-key-01", manifest)
	vResp, err := sdkClient.VerifyREST(ctx, &VerifyCheckRequest{
		SchemaVersion:   SchemaVersionV2,
		TemplateID:      signed.TemplateID,
		ManifestSHA256:  digest,
		SourcesCount:    2,
		TotalBytes:      1024,
		PolicyID:        "sdk-pol-01",
		SignatureKeyID:  "sdk-key-01",
		SignatureBase64: signed.SignatureBase64,
	})
	if err != nil || !vResp.Allowed || !vResp.SignatureVerified {
		t.Fatalf("VerifyREST allowed failed: %+v, err=%v", vResp, err)
	}

	// RevokeKey -> subsequent VerifyREST returns 403.
	if err := sdkClient.RevokeKey(ctx, "sdk-key-01"); err != nil {
		t.Fatalf("RevokeKey: %v", err)
	}
	if _, err := sdkClient.VerifyREST(ctx, &VerifyCheckRequest{
		SchemaVersion:   SchemaVersionV2,
		TemplateID:      signed.TemplateID,
		ManifestSHA256:  digest,
		SourcesCount:    2,
		TotalBytes:      1024,
		PolicyID:        "sdk-pol-01",
		SignatureKeyID:  "sdk-key-01",
		SignatureBase64: signed.SignatureBase64,
	}); err == nil {
		t.Fatal("expected VerifyREST to fail after key revocation")
	}

	// Client-side DownloadArtifact SHA-256 tamper mismatch detection (MITM server).
	mitmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		w.Header().Set(HeaderArtifactSHA256, strings.Repeat("f", 64))
		_, _ = w.Write(BuildMinimalValidPDF("Tampered", []string{"MITM"}))
	}))
	defer mitmSrv.Close()
	mitmClient, err := NewClient(mitmSrv.URL, testTokenAWrite, testTenantA)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := mitmClient.DownloadArtifact(ctx, "job-mitm"); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("expected ErrDigestMismatch on MITM header mismatch, got %v", err)
	}

	// Missing X-Artifact-SHA256 header -> ErrDigestMismatch.
	noHdrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		_, _ = w.Write(BuildMinimalValidPDF("NoHdr", []string{"Missing"}))
	}))
	defer noHdrSrv.Close()
	noHdrClient, err := NewClient(noHdrSrv.URL, testTokenAWrite, testTenantA)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := noHdrClient.DownloadArtifact(ctx, "job-nohdr"); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("expected ErrDigestMismatch on missing header, got %v", err)
	}

	// APIError.Error() and Unwrap() coverage for all error codes.
	var nilAPIErr *APIError
	if nilAPIErr.Error() != "<nil>" || nilAPIErr.Unwrap() != nil {
		t.Fatal("unexpected nil APIError behavior")
	}
	codeMap := map[string]error{
		ErrCodeValidation:          ErrValidation,
		ErrCodeUnauthorized:        ErrUnauthorized,
		ErrCodeForbidden:           ErrForbidden,
		ErrCodeNotFound:            ErrNotFound,
		ErrCodeIdempotencyConflict: ErrIdempotencyConflict,
		ErrCodePolicyDenied:        ErrPolicyDenied,
		ErrCodeSignatureInvalid:    ErrSignatureInvalid,
		ErrCodeTamperDetected:      ErrAuditTampered,
		ErrCodeProviderUnavailable: ErrProviderUnavailable,
		ErrCodeBackpressure:        ErrBackpressure,
		"UNKNOWN_CODE":             nil,
	}
	for code, wantSentinel := range codeMap {
		ae := &APIError{Op: "TestOp", StatusCode: 400, Envelope: &ErrorEnvelope{Code: code, Message: "msg"}}
		if !strings.Contains(ae.Error(), code) {
			t.Fatalf("expected Error() to include %s, got %s", code, ae.Error())
		}
		if wantSentinel != nil && !errors.Is(ae, wantSentinel) {
			t.Fatalf("code %s: expected unwrap to %v", code, wantSentinel)
		}
		if wantSentinel == nil && ae.Unwrap() != nil {
			t.Fatalf("code %s: expected nil unwrap", code)
		}
	}
}

// ============================================================================
// Gotenberg Module Lifecycle
// ============================================================================

func TestModuleLifecycle(t *testing.T) {
	t.Parallel()

	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	mod := new(Module)
	desc := mod.Descriptor()
	if desc.ID != ModuleID || desc.FlagSet == nil || desc.New == nil {
		t.Fatalf("unexpected module descriptor: %+v", desc)
	}
	if _, ok := desc.New().(*Module); !ok {
		t.Fatal("Descriptor().New() did not return *Module")
	}

	fs := desc.FlagSet
	statePath := filepath.Join(t.TempDir(), "mod-state.json")
	args := []string{
		"--template-merge-engine-auth-mode=local-rbac",
		"--template-merge-engine-rbac-tokens=" + testTokenAWrite + ":" + testTenantA + ":render:read|render:write",
		"--template-merge-engine-trusted-keys=" + testTenantA + ":mod-key-1:" + base64.StdEncoding.EncodeToString(pub),
		"--template-merge-engine-state-file=" + statePath,
		"--template-merge-engine-grpc-enabled=true",
		"--template-merge-engine-grpc-addr=127.0.0.1:0",
		"--template-merge-engine-enable-fallback=true",
		"--template-merge-engine-max-concurrency=4",
	}
	if err := fs.Parse(args); err != nil {
		t.Fatalf("parse module flags: %v", err)
	}

	gCtx := gotenberg.NewContext(gotenberg.ParsedFlags{FlagSet: fs}, nil)
	if err := mod.Provision(gCtx); err != nil {
		t.Fatalf("Module.Provision: %v", err)
	}
	if err := mod.Validate(); err != nil {
		t.Fatalf("Module.Validate: %v", err)
	}
	if mod.Service() == nil {
		t.Fatal("expected non-nil Service after Provision")
	}

	routes, err := mod.Routes()
	if err != nil || len(routes) != 10 {
		t.Fatalf("expected 10 HTTP routes, got %d (err=%v)", len(routes), err)
	}

	repBefore := mod.Report()
	if repBefore.Name != "Template Merge Engine" || len(repBefore.Fields) != 3 {
		t.Fatalf("unexpected Module.Report: %+v", repBefore)
	}

	if err := mod.Start(); err != nil {
		t.Fatalf("Module.Start: %v", err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = mod.Stop(stopCtx)
	}()

	if mod.GRPCAddr() == nil {
		t.Fatal("expected non-nil GRPCAddr after Start with grpc-enabled=true")
	}
	repAfter := mod.Report()
	if !strings.Contains(repAfter.Fields[2].Text, mod.GRPCAddr().String()) {
		t.Fatalf("expected Report to contain bound gRPC addr %s, got %+v", mod.GRPCAddr(), repAfter.Fields[2])
	}

	// Verify live gRPC health check on module-started server.
	gc, err := NewGRPCCheckClient(mod.GRPCAddr().String(), testTokenAWrite, testTenantA)
	if err != nil {
		t.Fatalf("NewGRPCCheckClient on module addr: %v", err)
	}
	defer func() { _ = gc.Close() }()
	hResp, err := gc.CheckHealth(t.Context(), nil)
	if err != nil || hResp.Status != "SERVING" {
		t.Fatalf("module gRPC CheckHealth failed: %+v, err=%v", hResp, err)
	}

	// Disable routes flag returns nil routes.
	mod.disableRoutes = true
	if disabledRoutes, err := mod.Routes(); err != nil || disabledRoutes != nil {
		t.Fatalf("expected nil routes when disabled, got %v, err=%v", disabledRoutes, err)
	}

	// Validate error branches.
	badMods := []*Module{
		{authMode: "bad", maxConcurrency: 1, connectTimeout: time.Second, syncTimeout: time.Second, mediaTimeout: time.Second, fallbackTimeout: time.Second},
		{authMode: AuthModeLocalRBAC, maxConcurrency: 0, connectTimeout: time.Second, syncTimeout: time.Second, mediaTimeout: time.Second, fallbackTimeout: time.Second},
		{authMode: AuthModeLocalRBAC, maxConcurrency: 1, connectTimeout: 0, syncTimeout: time.Second, mediaTimeout: time.Second, fallbackTimeout: time.Second},
		{authMode: AuthModeLocalRBAC, maxConcurrency: 1, connectTimeout: time.Second, syncTimeout: time.Second, mediaTimeout: time.Second, fallbackTimeout: time.Second, stateFile: "../bad.json"},
		{authMode: AuthModeLocalRBAC, maxConcurrency: 1, connectTimeout: time.Second, syncTimeout: time.Second, mediaTimeout: time.Second, fallbackTimeout: time.Second, grpcEnabled: true, grpcAddr: ""},
	}
	for i, bm := range badMods {
		if err := bm.Validate(); err == nil {
			t.Fatalf("badMod[%d]: expected Validate error", i)
		}
	}
}

// ============================================================================
// SLA Verification Test: P99 Cached < 12ms, P99 Cold < 45ms, Fallback < 500ms
// ============================================================================

func TestSLALatencyBudgets(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keys := NewKeyRegistry()
	if err := keys.RegisterKey(TrustedKey{
		KeyID:           "sla-k1",
		TenantID:        testTenantA,
		PublicKeyBase64: base64.StdEncoding.EncodeToString(pub),
	}); err != nil {
		t.Fatal(err)
	}
	gov := NewGovernanceEngine(keys, NewPolicyRegistry(), NewVerificationCache(MaxVerifyCacheEntries, DefaultVerifyCacheTTL))

	manifest := makeTestManifest(testTenantA, "tmpl-sla-01", 3)
	digest, signed := signManifestForTest(t, priv, "sla-k1", manifest)

	req := &VerifyCheckRequest{
		SchemaVersion:   SchemaVersionV2,
		TenantID:        testTenantA,
		TemplateID:      signed.TemplateID,
		ManifestSHA256:  digest,
		SourcesCount:    3,
		TotalBytes:      2048,
		Metadata:        signed.Metadata,
		Variables:       signed.Variables,
		SignatureKeyID:  "sla-k1",
		SignatureBase64: signed.SignatureBase64,
	}

	// Warm cache once.
	if resp, err := gov.VerifyCheck(ctx, req); err != nil || !resp.Allowed {
		t.Fatalf("warm verify failed: %+v, err=%v", resp, err)
	}

	// Measure P99 cached verification latency (< 12ms).
	const cachedN = 200
	cachedDurs := make([]time.Duration, cachedN)
	for i := 0; i < cachedN; i++ {
		start := time.Now()
		resp, err := gov.VerifyCheck(ctx, req)
		cachedDurs[i] = time.Since(start)
		if err != nil || !resp.Allowed || !resp.CacheHit {
			t.Fatalf("cached iter %d failed: %+v, err=%v", i, resp, err)
		}
	}
	p99Cached := percentileDuration(cachedDurs, 0.99)
	t.Logf("SLA VerifyCheck Cached: P50=%v P95=%v P99=%v (budget < 12ms)",
		percentileDuration(cachedDurs, 0.50), percentileDuration(cachedDurs, 0.95), p99Cached)
	if p99Cached >= 12*time.Millisecond {
		t.Fatalf("P99 cached verification latency %v exceeded 12ms SLA", p99Cached)
	}

	// Measure P99 cold verification latency (< 45ms).
	const coldN = 100
	coldReq := *req
	coldReq.BypassCache = true
	coldDurs := make([]time.Duration, coldN)
	for i := 0; i < coldN; i++ {
		start := time.Now()
		resp, err := gov.VerifyCheck(ctx, &coldReq)
		coldDurs[i] = time.Since(start)
		if err != nil || !resp.Allowed || resp.CacheHit {
			t.Fatalf("cold iter %d failed: %+v, err=%v", i, resp, err)
		}
	}
	p99Cold := percentileDuration(coldDurs, 0.99)
	t.Logf("SLA VerifyCheck Cold:   P50=%v P95=%v P99=%v (budget < 45ms)",
		percentileDuration(coldDurs, 0.50), percentileDuration(coldDurs, 0.95), p99Cold)
	if p99Cold >= 45*time.Millisecond {
		t.Fatalf("P99 cold verification latency %v exceeded 45ms SLA", p99Cold)
	}

	// Measure deterministic offline fallback latency (< 500ms).
	pdfs := [][]byte{
		BuildMinimalValidPDF("SLA Page 1", []string{"Content 1"}),
		BuildMinimalValidPDF("SLA Page 2", []string{"Content 2"}),
		BuildMinimalValidPDF("SLA Page 3", []string{"Content 3"}),
	}
	fallback := NewLithoFallbackMerger()
	const fbN = 10
	fbDurs := make([]time.Duration, fbN)
	for i := 0; i < fbN; i++ {
		start := time.Now()
		merged, pages, err := fallback.MergePDFs(ctx, pdfs, nil, map[string]string{"title": "SLA Fallback"})
		fbDurs[i] = time.Since(start)
		if err != nil || pages != 3 || len(merged) == 0 {
			t.Fatalf("fallback iter %d failed: pages=%d err=%v", i, pages, err)
		}
	}
	p99Fallback := percentileDuration(fbDurs, 0.99)
	t.Logf("SLA Offline Fallback:   P50=%v P95=%v P99=%v (budget < 500ms)",
		percentileDuration(fbDurs, 0.50), percentileDuration(fbDurs, 0.95), p99Fallback)
	if p99Fallback >= 500*time.Millisecond {
		t.Fatalf("P99 deterministic offline fallback latency %v exceeded 500ms SLA", p99Fallback)
	}
}

func percentileDuration(samples []time.Duration, p float64) time.Duration {
	if len(samples) == 0 {
		return 0
	}
	cp := slices.Clone(samples)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	idx := int(float64(len(cp)-1) * p)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return cp[idx]
}

// ============================================================================
// Additional Edge Cases & Defensive Branch Coverage
// ============================================================================

func TestAdditionalEdgeCasesAndCoverage(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	t.Run("zero-config defaults and accessors", func(t *testing.T) {
		t.Parallel()
		svc, err := NewService(ServiceConfig{})
		if err != nil {
			t.Fatalf("NewService zero config: %v", err)
		}
		if svc.Governance() == nil || svc.Merger() == nil || svc.Store() == nil {
			t.Fatal("expected non-nil default Service dependencies")
		}
		cb := NewCircuitBreaker(0, 0, 0)
		if cb.State() != CircuitClosed {
			t.Fatalf("expected closed default breaker, got %s", cb.State())
		}
		vc := NewVerificationCache(0, 0)
		vc.Set("", &VerifyCheckResponse{Allowed: true})
		vc.InvalidateTenant("")
		rm := NewResilientMerger(nil, nil, ResilientMergerConfig{}, nil)
		if rm.ActiveBackend() != BackendLithoFallback {
			t.Fatalf("expected fallback backend when primary is nil, got %s", rm.ActiveBackend())
		}
		rm.StartHealthProbe()
		rm.Stop()
	})

	t.Run("VerifyCheck inline policy, signature failures, and input validation", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t)
		gov := h.service.Governance()

		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := gov.VerifyCheck(cancelled, &VerifyCheckRequest{}); err == nil {
			t.Fatal("expected error on cancelled context")
		}
		if _, err := gov.VerifyCheck(ctx, nil); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for nil VerifyCheckRequest, got %v", err)
		}
		if _, err := gov.VerifyCheck(ctx, &VerifyCheckRequest{TenantID: "../bad"}); !errors.Is(err, ErrPathTraversal) {
			t.Fatalf("expected ErrPathTraversal for bad tenant, got %v", err)
		}
		if _, err := gov.VerifyCheck(ctx, &VerifyCheckRequest{TenantID: testTenantA, TemplateID: "../bad"}); !errors.Is(err, ErrPathTraversal) {
			t.Fatalf("expected ErrPathTraversal for bad template, got %v", err)
		}

		validSHA := strings.Repeat("a", 64)
		// Unknown policyID -> Allowed: false, ErrCodePolicyDenied.
		respMissingPol, err := gov.VerifyCheck(ctx, &VerifyCheckRequest{
			TenantID:       testTenantA,
			TemplateID:     "tmpl-1",
			ManifestSHA256: validSHA,
			PolicyID:       "does-not-exist",
		})
		if err != nil || respMissingPol.Allowed || respMissingPol.ErrorCode != ErrCodePolicyDenied {
			t.Fatalf("expected denied for unknown policy, got %+v, err=%v", respMissingPol, err)
		}

		// Unsigned request with InlinePolicy MUST be denied (AND-composed with default-strict-v1).
		respInlineUnsigned, err := gov.VerifyCheck(ctx, &VerifyCheckRequest{
			TenantID:       testTenantA,
			TemplateID:     "tmpl-inline",
			ManifestSHA256: validSHA,
			SourcesCount:   1,
			TotalBytes:     100,
			InlinePolicy: &PolicyDAG{
				Nodes: []PolicyNode{{ID: "t1", Kind: PolicyRuleRequireTenantMatch, FailClosed: true}},
			},
		})
		if err != nil || respInlineUnsigned.Allowed || respInlineUnsigned.ErrorCode != ErrCodePolicyDenied {
			t.Fatalf("expected unsigned inline policy denial (OWN01_POLICY_DENIED), got %+v, err=%v", respInlineUnsigned, err)
		}

		// Signed request with tightening InlinePolicy succeeds when satisfied and fails when violated.
		inlineSig := base64.StdEncoding.EncodeToString(ed25519.Sign(h.privA, []byte(validSHA)))
		tightInline := &PolicyDAG{
			Nodes: []PolicyNode{
				{ID: "pref", Kind: PolicyRuleAllowedTemplatePrefix, Params: map[string]string{"prefix": "tight-"}, FailClosed: true},
			},
		}
		respInlineOK, err := gov.VerifyCheck(ctx, &VerifyCheckRequest{
			TenantID:        testTenantA,
			TemplateID:      "tight-inline-01",
			ManifestSHA256:  validSHA,
			SourcesCount:    1,
			TotalBytes:      100,
			SignatureKeyID:  h.keyIDA,
			SignatureBase64: inlineSig,
			InlinePolicy:    tightInline,
		})
		if err != nil || !respInlineOK.Allowed || !respInlineOK.SignatureVerified {
			t.Fatalf("expected signed request satisfying tightening inline policy to pass, got %+v, err=%v", respInlineOK, err)
		}
		respInlineViolated, err := gov.VerifyCheck(ctx, &VerifyCheckRequest{
			TenantID:        testTenantA,
			TemplateID:      "other-inline-01",
			ManifestSHA256:  validSHA,
			SourcesCount:    1,
			TotalBytes:      100,
			SignatureKeyID:  h.keyIDA,
			SignatureBase64: inlineSig,
			InlinePolicy:    tightInline,
		})
		if err != nil || respInlineViolated.Allowed || respInlineViolated.ErrorCode != ErrCodePolicyDenied {
			t.Fatalf("expected signed request violating tightening inline policy to be denied, got %+v, err=%v", respInlineViolated, err)
		}

		// Inline policy with cycle -> Allowed: false, ErrCodePolicyDenied.
		respCycle, err := gov.VerifyCheck(ctx, &VerifyCheckRequest{
			TenantID:       testTenantA,
			TemplateID:     "tmpl-cycle",
			ManifestSHA256: validSHA,
			InlinePolicy: &PolicyDAG{
				Nodes: []PolicyNode{{ID: "c1", DependsOn: []string{"c1"}, Kind: PolicyRuleRequireTenantMatch}},
			},
		})
		if err != nil || respCycle.Allowed || respCycle.ErrorCode != ErrCodePolicyDenied {
			t.Fatalf("expected cycle inline policy denial, got %+v, err=%v", respCycle, err)
		}

		// Signature edge cases: partial sig, unknown key, malformed base64, wrong sig bytes.
		sigCases := []struct {
			name  string
			keyID string
			sig   string
		}{
			{"missing sig with keyID", h.keyIDA, ""},
			{"unknown keyID", "no-such-key", base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize))},
			{"malformed base64", h.keyIDA, "!!!bad!!!"},
			{"invalid signature bytes", h.keyIDA, base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize))},
		}
		for _, sc := range sigCases {
			r, err := gov.VerifyCheck(ctx, &VerifyCheckRequest{
				TenantID:        testTenantA,
				TemplateID:      "tmpl-sig",
				ManifestSHA256:  validSHA,
				SourcesCount:    1,
				TotalBytes:      100,
				SignatureKeyID:  sc.keyID,
				SignatureBase64: sc.sig,
			})
			if err != nil || r.Allowed || r.ErrorCode != ErrCodeSignatureInvalid {
				t.Fatalf("%s: expected ErrCodeSignatureInvalid, got %+v, err=%v", sc.name, r, err)
			}
		}
	})

	t.Run("HTTP merge policy denial, invalid JSON, and domain error mapping", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t)

		// Unsigned merge denied by default-strict-v1 -> HTTP 403 OWN01_POLICY_DENIED.
		unsigned := makeTestManifest(testTenantA, "tmpl-unsigned", 1)
		if _, err := h.clientA.SubmitMerge(ctx, unsigned, ""); !errors.Is(err, ErrPolicyDenied) {
			t.Fatalf("expected ErrPolicyDenied for unsigned merge, got %v", err)
		}

		// Invalid JSON body -> HTTP 400.
		badJSONResp := rawHTTPRequest(t, http.MethodPost, h.server.URL+BaseRoute, testTokenAWrite, testTenantA, nil, []byte("{bad json"))
		defer func() { _ = badJSONResp.Body.Close() }()
		if badJSONResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid JSON, got %d", badJSONResp.StatusCode)
		}

		// Direct writeMappedDomainError coverage across all branches.
		e := echo.New()
		domainErrs := []struct {
			err        error
			wantStatus int
		}{
			{ErrForbidden, http.StatusForbidden},
			{ErrUnauthorized, http.StatusUnauthorized},
			{ErrNotFound, http.StatusNotFound},
			{ErrIdempotencyConflict, http.StatusConflict},
			{ErrSignatureInvalid, http.StatusForbidden},
			{ErrPolicyDenied, http.StatusForbidden},
			{ErrAuditTampered, http.StatusInternalServerError},
			{ErrProviderUnavailable, http.StatusServiceUnavailable},
			{ErrBackpressure, http.StatusTooManyRequests},
			{ErrValidation, http.StatusBadRequest},
		}
		for _, de := range domainErrs {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			c := e.NewContext(req, rec)
			if err := writeMappedDomainError(c, de.err, "corr-x"); err != nil {
				t.Fatalf("writeMappedDomainError(%v): %v", de.err, err)
			}
			if rec.Code != de.wantStatus {
				t.Fatalf("writeMappedDomainError(%v): got status %d, want %d", de.err, rec.Code, de.wantStatus)
			}
		}

		// correlationIDFromRequest nil safety and readBoundedBody nil/overflow.
		if correlationIDFromRequest(nil) != "" {
			t.Fatal("expected empty correlation ID for nil request")
		}
		if _, err := readBoundedBody(nil, 10); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for nil body, got %v", err)
		}
		if _, err := readBoundedBody(strings.NewReader("123456"), 4); !errors.Is(err, errPayloadTooLarge) {
			t.Fatalf("expected errPayloadTooLarge, got %v", err)
		}
	})

	t.Run("client codec, decodeList, SSE comments, and gRPC interceptors", func(t *testing.T) {
		t.Parallel()
		codec := clientGRPCJSONCodec{}
		if codec.Name() != GRPCCodecName {
			t.Fatalf("unexpected codec name %q", codec.Name())
		}
		raw, err := codec.Marshal(map[string]string{"k": "v"})
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]string
		if err := codec.Unmarshal(raw, &out); err != nil || out["k"] != "v" {
			t.Fatalf("unexpected codec unmarshal: %+v, err=%v", out, err)
		}

		// decodeList array, items wrapper, null, and invalid JSON.
		if arr, err := decodeList[string]("op", "keys", json.RawMessage(`["a","b"]`)); err != nil || len(arr) != 2 {
			t.Fatalf("decodeList array: %v, %v", arr, err)
		}
		if items, err := decodeList[string]("op", "keys", json.RawMessage(`{"items":["x"]}`)); err != nil || len(items) != 1 {
			t.Fatalf("decodeList items: %v, %v", items, err)
		}
		if empty, err := decodeList[string]("op", "keys", json.RawMessage(`null`)); err != nil || empty != nil {
			t.Fatalf("decodeList null: %v, %v", empty, err)
		}
		if _, err := decodeList[string]("op", "keys", json.RawMessage(`{invalid`)); err == nil {
			t.Fatal("expected error for invalid JSON in decodeList")
		}

		// readSSEStream with keepalive comment and valid event.
		sseData := ": keepalive\ndata: {\"specversion\":\"1.0\",\"id\":\"1\",\"type\":\"com.signet.r01.template_merge_engine.v1\"}\n\n"
		var gotEvts int
		if err := readSSEStream(ctx, strings.NewReader(sseData), func(CloudEvent) error {
			gotEvts++
			return nil
		}); err != nil || gotEvts != 1 {
			t.Fatalf("readSSEStream: gotEvts=%d err=%v", gotEvts, err)
		}

		// gRPC handlers with interceptor and invalid server type.
		h := newTestHarness(t)
		interceptor := func(ictx context.Context, ireq any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			return handler(ictx, ireq)
		}
		decHealth := func(v any) error {
			_, _ = v.(*HealthCheckRequest)
			return nil
		}
		if _, err := grpcCheckHealthHandler(h.service, ctx, decHealth, interceptor); err != nil {
			t.Fatalf("grpcCheckHealthHandler with interceptor: %v", err)
		}
		if _, err := grpcCheckHealthHandler("not-a-server", ctx, decHealth, nil); status.Code(err) != codes.Internal {
			t.Fatalf("expected codes.Internal for invalid server, got %v", err)
		}
		decVerify := func(v any) error {
			_, _ = v.(*VerifyCheckRequest)
			return nil
		}
		if _, err := grpcCheckPolicyAndSignatureHandler("not-a-server", ctx, decVerify, nil); status.Code(err) != codes.Internal {
			t.Fatalf("expected codes.Internal for invalid verify server, got %v", err)
		}
		if _, err := grpcCheckPolicyAndSignatureHandler(h.service, ctx, decVerify, interceptor); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("expected codes.Unauthenticated via interceptor without auth, got %v", err)
		}
		if st, ok := status.FromError(mapAuthErrorToGRPC(ErrForbidden)); !ok || st.Code() != codes.PermissionDenied {
			t.Fatalf("expected PermissionDenied from mapAuthErrorToGRPC(ErrForbidden), got %v", st)
		}
	})

	t.Run("validateStringMap bounds and StateStore edge cases", func(t *testing.T) {
		t.Parallel()
		tooManyVars := make(map[string]string, MaxVariables+1)
		for i := 0; i <= MaxVariables; i++ {
			tooManyVars[fmt.Sprintf("k%d", i)] = "v"
		}
		if err := validateStringMap("variables", tooManyVars, MaxVariables); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for >MaxVariables, got %v", err)
		}
		if err := validateStringMap("variables", map[string]string{"../bad": "v"}, MaxVariables); !errors.Is(err, ErrPathTraversal) {
			t.Fatalf("expected ErrPathTraversal for bad var key, got %v", err)
		}
		if err := validateStringMap("variables", map[string]string{"k1": strings.Repeat("x", MaxValueLength+1)}, MaxVariables); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for >MaxValueLength, got %v", err)
		}

		store, err := NewStateStore("", 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Create(nil); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for nil Create, got %v", err)
		}
		if err := store.Update(nil); !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for nil Update, got %v", err)
		}
		if err := store.SaveArtifact("missing", []byte("x")); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound for SaveArtifact missing, got %v", err)
		}
		if _, _, err := store.LoadArtifact("missing"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound for LoadArtifact missing, got %v", err)
		}
		if _, ok := store.LookupIdempotency(testTenantA, ""); ok {
			t.Fatal("expected false for empty idempotency key lookup")
		}
	})
}

// ============================================================================
// Remediation Cycle 1 Regressions
// ============================================================================

func TestRemediationCycle1_Regressions(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	t.Run("cross-tenant InlinePolicy.TenantID rejected with ErrForbidden", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t)
		validSHA := strings.Repeat("b", 64)
		sig := base64.StdEncoding.EncodeToString(ed25519.Sign(h.privA, []byte(validSHA)))

		_, err := h.service.Governance().VerifyCheck(ctx, &VerifyCheckRequest{
			TenantID:        testTenantA,
			TemplateID:      "tmpl-xtenant-inline",
			ManifestSHA256:  validSHA,
			SourcesCount:    1,
			TotalBytes:      100,
			SignatureKeyID:  h.keyIDA,
			SignatureBase64: sig,
			InlinePolicy: &PolicyDAG{
				PolicyID: "inline-other-tenant",
				TenantID: testTenantB,
				Nodes:    []PolicyNode{{ID: "n1", Kind: PolicyRuleRequireTenantMatch, FailClosed: true}},
			},
		})
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("expected ErrForbidden for cross-tenant InlinePolicy.TenantID, got %v", err)
		}
	})

	t.Run("expired signing key rejected immediately even after cache hit", func(t *testing.T) {
		t.Parallel()
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		keys := NewKeyRegistry()
		exp := time.Now().UTC().Add(80 * time.Millisecond)
		if err := keys.RegisterKey(TrustedKey{
			KeyID:           "k-short-lived",
			TenantID:        testTenantA,
			PublicKeyBase64: base64.StdEncoding.EncodeToString(pub),
			Status:          KeyStatusActive,
			ExpiresAt:       &exp,
		}); err != nil {
			t.Fatalf("RegisterKey: %v", err)
		}

		gov := NewGovernanceEngine(keys, NewPolicyRegistry(), NewVerificationCache(64, 5*time.Minute))
		digest := strings.Repeat("c", 64)
		sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(digest)))
		req := &VerifyCheckRequest{
			SchemaVersion:   SchemaVersionV2,
			TenantID:        testTenantA,
			TemplateID:      "tmpl-exp-1",
			ManifestSHA256:  digest,
			SourcesCount:    1,
			TotalBytes:      100,
			SignatureKeyID:  "k-short-lived",
			SignatureBase64: sig,
		}

		// Cold allow + cached hit prior to expiry.
		r1, err := gov.VerifyCheck(ctx, req)
		if err != nil || !r1.Allowed || r1.CacheHit {
			t.Fatalf("expected initial cold allow, got %+v, err=%v", r1, err)
		}
		r2, err := gov.VerifyCheck(ctx, req)
		if err != nil || !r2.Allowed || !r2.CacheHit {
			t.Fatalf("expected cached hit before expiry, got %+v, err=%v", r2, err)
		}

		// Wait past key expiry -> must miss cache and be denied immediately.
		time.Sleep(110 * time.Millisecond)
		r3, err := gov.VerifyCheck(ctx, req)
		if err != nil {
			t.Fatalf("VerifyCheck after expiry returned error: %v", err)
		}
		if r3.Allowed || r3.CacheHit || r3.ErrorCode != ErrCodeSignatureInvalid {
			t.Fatalf("expected immediate denial on expired key, got %+v", r3)
		}

		// Direct SetWithTTL short TTL expiration check.
		cache := NewVerificationCache(16, time.Minute)
		cache.SetWithTTL("t|exp-key", &VerifyCheckResponse{Allowed: true}, 25*time.Millisecond)
		if _, ok := cache.Get("t|exp-key"); !ok {
			t.Fatal("expected cache hit immediately after SetWithTTL")
		}
		time.Sleep(40 * time.Millisecond)
		if _, ok := cache.Get("t|exp-key"); ok {
			t.Fatal("expected cache miss after SetWithTTL expiry")
		}
	})

	t.Run("direct VerifyCheck rejects bad schema, negative counts, and injection variables", func(t *testing.T) {
		t.Parallel()
		gov := NewGovernanceEngine(nil, nil, nil)
		validSHA := strings.Repeat("d", 64)

		cases := []struct {
			name string
			req  *VerifyCheckRequest
		}{
			{
				name: "unsupported SchemaVersion",
				req: &VerifyCheckRequest{
					SchemaVersion:  "2024-01-v1",
					TenantID:       testTenantA,
					TemplateID:     "tmpl-1",
					ManifestSHA256: validSHA,
				},
			},
			{
				name: "negative SourcesCount",
				req: &VerifyCheckRequest{
					SchemaVersion:  SchemaVersionV2,
					TenantID:       testTenantA,
					TemplateID:     "tmpl-1",
					ManifestSHA256: validSHA,
					SourcesCount:   -1,
				},
			},
			{
				name: "negative TotalBytes",
				req: &VerifyCheckRequest{
					SchemaVersion:  SchemaVersionV2,
					TenantID:       testTenantA,
					TemplateID:     "tmpl-1",
					ManifestSHA256: validSHA,
					SourcesCount:   1,
					TotalBytes:     -42,
				},
			},
			{
				name: "template injection variable",
				req: &VerifyCheckRequest{
					SchemaVersion:  SchemaVersionV2,
					TenantID:       testTenantA,
					TemplateID:     "tmpl-1",
					ManifestSHA256: validSHA,
					SourcesCount:   1,
					TotalBytes:     100,
					Variables:      map[string]string{"v1": "{{.Secret}}"},
				},
			},
			{
				name: "control char variable",
				req: &VerifyCheckRequest{
					SchemaVersion:  SchemaVersionV2,
					TenantID:       testTenantA,
					TemplateID:     "tmpl-1",
					ManifestSHA256: validSHA,
					SourcesCount:   1,
					TotalBytes:     100,
					Variables:      map[string]string{"v1": "line1\nline2"},
				},
			},
		}
		for _, tc := range cases {
			if _, err := gov.VerifyCheck(ctx, tc.req); !errors.Is(err, ErrValidation) {
				t.Fatalf("%s: expected ErrValidation, got %v", tc.name, err)
			}
		}
	})

	t.Run("PolicyRegistry.RegisterPolicy rejects unknown PolicyRuleKind", func(t *testing.T) {
		t.Parallel()
		reg := NewPolicyRegistry()
		err := reg.RegisterPolicy(PolicyDAG{
			PolicyID: "pol-unknown-rule",
			Version:  "1.0.0",
			TenantID: testTenantA,
			Nodes: []PolicyNode{
				{ID: "n1", Kind: PolicyRuleKind("nonexistent_rule_kind"), FailClosed: true},
			},
		})
		if !errors.Is(err, ErrValidation) {
			t.Fatalf("expected ErrValidation for unknown PolicyRuleKind, got %v", err)
		}
	})

	t.Run("StateStore redacts pdf_base64 in PayloadJSON and ReserveIdempotent deduplicates concurrently", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t)
		manifest := makeTestManifest(testTenantA, "tmpl-redact-01", 1)
		rawB64 := manifest.Sources[0].PDFBase64

		res, err := h.clientA.SubmitSignedMerge(ctx, manifest, h.keyIDA, h.privA, "redact-idem-1")
		if err != nil {
			t.Fatalf("SubmitSignedMerge: %v", err)
		}
		if strings.Contains(res.Record.PayloadJSON, rawB64) || strings.Contains(res.Record.PayloadJSON, "pdf_base64") {
			t.Fatalf("PayloadJSON leaked raw pdf_base64: %s", res.Record.PayloadJSON)
		}

		// Atomic concurrent ReserveIdempotent across 16 goroutines.
		store, err := NewStateStore("", 100)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		payloadSHA := strings.Repeat("e", 64)
		const workers = 16
		var wg sync.WaitGroup
		var createdCount atomic.Int64
		var replayedCount atomic.Int64
		ids := make(chan string, workers)

		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				rec := &StateRecord{
					ID:             fmt.Sprintf("conc-job-%02d", idx),
					Entity:         EntityName,
					TenantID:       testTenantA,
					IdempotencyKey: "conc-idem-key",
					PayloadSHA256:  payloadSHA,
					CreatedAt:      now,
				}
				_ = TransitionState(rec, JobStatusQueued, "queued", now)
				got, replayed, rErr := store.ReserveIdempotent(rec)
				if rErr != nil {
					t.Errorf("worker %d ReserveIdempotent error: %v", idx, rErr)
					return
				}
				if replayed {
					replayedCount.Add(1)
				} else {
					createdCount.Add(1)
				}
				ids <- got.ID
			}(i)
		}
		wg.Wait()
		close(ids)

		if createdCount.Load() != 1 || replayedCount.Load() != workers-1 {
			t.Fatalf("expected 1 created and %d replayed, got created=%d replayed=%d",
				workers-1, createdCount.Load(), replayedCount.Load())
		}
		var winnerID string
		for id := range ids {
			if winnerID == "" {
				winnerID = id
			} else if id != winnerID {
				t.Fatalf("inconsistent reserved ID: got %s, want %s", id, winnerID)
			}
		}

		// Different payload with same key returns ErrIdempotencyConflict.
		conflictRec := &StateRecord{
			ID:             "conc-job-conflict",
			Entity:         EntityName,
			TenantID:       testTenantA,
			IdempotencyKey: "conc-idem-key",
			PayloadSHA256:  strings.Repeat("f", 64),
			CreatedAt:      now,
		}
		_ = TransitionState(conflictRec, JobStatusQueued, "queued", now)
		if _, _, err := store.ReserveIdempotent(conflictRec); !errors.Is(err, ErrIdempotencyConflict) {
			t.Fatalf("expected ErrIdempotencyConflict on payload mismatch, got %v", err)
		}
	})

	t.Run("CircuitBreaker.ReleaseHalfOpen resets aborted half-open probe on validation error", func(t *testing.T) {
		t.Parallel()
		cb := NewCircuitBreaker(1, 30*time.Second, 15*time.Second)
		now := time.Now().UTC()
		cb.nowFn = func() time.Time { return now }

		cb.RecordFailure()
		if cb.State() != CircuitOpen {
			t.Fatalf("expected CircuitOpen, got %s", cb.State())
		}
		now = now.Add(16 * time.Second)
		allowed, isProbe := cb.Allow()
		if !allowed || !isProbe || cb.State() != CircuitHalfOpen {
			t.Fatalf("expected half-open probe, got allowed=%v probe=%v state=%s", allowed, isProbe, cb.State())
		}

		// Aborting the probe (e.g. non-backend validation error) releases half-open cleanly back to open.
		cb.ReleaseHalfOpen()
		if cb.State() != CircuitOpen {
			t.Fatalf("expected CircuitOpen after ReleaseHalfOpen, got %s", cb.State())
		}
		// Another probe can immediately be acquired since probeInterval already elapsed.
		allowed2, isProbe2 := cb.Allow()
		if !allowed2 || !isProbe2 || cb.State() != CircuitHalfOpen {
			t.Fatalf("expected next probe allowed after ReleaseHalfOpen, got allowed=%v probe=%v state=%s", allowed2, isProbe2, cb.State())
		}
		cb.RecordSuccess()
		if cb.State() != CircuitClosed {
			t.Fatalf("expected CircuitClosed after RecordSuccess, got %s", cb.State())
		}
	})

	t.Run("Client.SubmitSignedMerge normalizes empty source name and uppercase SHA256; VerifyREST returns decision and ErrPolicyDenied on 403", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t)

		pdfBytes := BuildMinimalValidPDF("Normalize", []string{"Regression check"})
		sum := sha256.Sum256(pdfBytes)
		upperSHA := strings.ToUpper(hex.EncodeToString(sum[:]))

		manifest := &MergeManifest{
			TemplateID: "tmpl-norm-sdk-01",
			Sources: []TemplateSource{
				{
					Name:           "", // omitted on purpose
					PDFBase64:      base64.StdEncoding.EncodeToString(pdfBytes),
					ExpectedSHA256: "  " + upperSHA + "  ", // uppercase + whitespace on purpose
				},
			},
		}
		resp, err := h.clientA.SubmitSignedMerge(ctx, manifest, h.keyIDA, h.privA, "norm-sdk-1")
		if err != nil {
			t.Fatalf("SubmitSignedMerge with omitted source name and uppercase SHA256 failed: %v", err)
		}
		if resp.Record == nil || resp.Record.Status != JobStatusCompleted || resp.Record.PageCount != 1 {
			t.Fatalf("unexpected completed record: %+v", resp.Record)
		}

		// VerifyREST on HTTP 403 returns BOTH parsed *VerifyCheckResponse and errors.Is(err, ErrPolicyDenied).
		vResp, vErr := h.clientA.VerifyREST(ctx, &VerifyCheckRequest{
			SchemaVersion:  SchemaVersionV2,
			TenantID:       testTenantA,
			TemplateID:     "tmpl-unsigned-verify",
			ManifestSHA256: strings.Repeat("a", 64),
			SourcesCount:   1,
			TotalBytes:     128,
		})
		if vResp == nil {
			t.Fatalf("expected non-nil VerifyCheckResponse on HTTP 403, got nil (err=%v)", vErr)
		}
		if vResp.Allowed || vResp.ErrorCode != ErrCodePolicyDenied {
			t.Fatalf("expected denied VerifyCheckResponse with OWN01_POLICY_DENIED, got %+v", vResp)
		}
		if !errors.Is(vErr, ErrPolicyDenied) {
			t.Fatalf("expected errors.Is(err, ErrPolicyDenied) on HTTP 403, got %v", vErr)
		}
	})

	t.Run("bounded artifact memory and closed event stream eviction", func(t *testing.T) {
		t.Parallel()
		store, err := NewStateStore("", 10)
		if err != nil {
			t.Fatal(err)
		}
		store.maxArtifactBytes = 2048
		now := time.Now().UTC()
		for i := 0; i < 3; i++ {
			id := fmt.Sprintf("art-evict-%d", i)
			rec := &StateRecord{
				ID:            id,
				Entity:        EntityName,
				TenantID:      testTenantA,
				PayloadSHA256: strings.Repeat(strconv.Itoa(i+1), 64),
				CreatedAt:     now,
			}
			_ = TransitionState(rec, JobStatusQueued, "q", now)
			_ = TransitionState(rec, JobStatusVerifying, "v", now.Add(time.Millisecond))
			_ = TransitionState(rec, JobStatusMerging, "m", now.Add(2*time.Millisecond))
			_ = TransitionState(rec, JobStatusCompleted, "c", now.Add(3*time.Millisecond))
			if err := store.Create(rec); err != nil {
				t.Fatalf("Create %s: %v", id, err)
			}
			if err := store.SaveArtifact(id, bytes.Repeat([]byte("A"), 1200)); err != nil {
				t.Fatalf("SaveArtifact %s: %v", id, err)
			}
		}
		if _, _, err := store.LoadArtifact("art-evict-0"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected oldest terminal artifact evicted under maxArtifactBytes cap, got %v", err)
		}

		// Evict closed terminal streams when exceeding maxTrackedStreams.
		broker := NewEventBroker()
		for i := 0; i < maxTrackedStreams+5; i++ {
			id := fmt.Sprintf("stream-%04d", i)
			broker.Publish(id, &StateRecord{ID: id, TenantID: testTenantA, Status: JobStatusCompleted}, "done")
		}
		broker.mu.Lock()
		tracked := len(broker.streams)
		broker.mu.Unlock()
		if tracked > maxTrackedStreams {
			t.Fatalf("expected tracked streams <= %d, got %d", maxTrackedStreams, tracked)
		}
	})

	t.Run("all Service.Routes and Module.Routes paths are unique for Gotenberg api.Validate", func(t *testing.T) {
		t.Parallel()
		h := newTestHarness(t)
		routes := h.service.Routes()
		if len(routes) != 10 {
			t.Fatalf("expected 10 routes, got %d", len(routes))
		}
		seen := make(map[string]string, len(routes))
		for _, r := range routes {
			if prevMethod, dup := seen[r.Path]; dup {
				t.Fatalf("duplicate route.Path %q (methods %s and %s) violates Gotenberg api.Validate()", r.Path, prevMethod, r.Method)
			}
			seen[r.Path] = r.Method
		}
		if seen[BaseRoute+"/policies/register"] != http.MethodPost {
			t.Fatalf("expected POST %s/policies/register route", BaseRoute)
		}
		if seen[BaseRoute+"/keys/register"] != http.MethodPost {
			t.Fatalf("expected POST %s/keys/register route", BaseRoute)
		}
	})
}
