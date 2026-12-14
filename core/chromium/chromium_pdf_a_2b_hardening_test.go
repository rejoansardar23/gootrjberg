package chromium

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	"go.opentelemetry.io/otel/trace"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/gotenberg"
)

const renderFixture = `{"schema_version":"2026-01-v2","pdf_profile":"PDF/A-2b","source_type":"html","html":"receipt"}`

func TestStrictHTTPContract(t *testing.T) {
	t.Parallel()
	for _, input := range []string{
		`{}`, renderFixture + `{}`, `{"source_type":"html","html":"abc"}`,
		strings.Replace(renderFixture, `,"html":"receipt"`, "", 1),
		strings.Replace(renderFixture, `,"pdf_profile":"PDF/A-2b"`, "", 1),
		"{", `{"missing":`, `{"async":null}`, `{"oops":[[[[[[[[[[]]]]]]]]]]}`,
		"{" + strings.Repeat(" ", 2) + string([]byte{0xff}) + "}",
	} {
		if err := decodeRequest([]byte(input), new(RenderRequest)); err == nil {
			t.Errorf("accepted invalid request %q", input)
		}
	}
	for _, field := range []string{`"unknown":true`, `"async":null`, `"async":false,"async":true`, `"ASYNC":true`, `"url":""`, `"options":{"margin":3}`, `"pipeline":[{"op":"checksum","other":false}]`} {
		raw := strings.TrimSuffix(renderFixture, "}") + "," + field + "}"
		if err := decodeRequest([]byte(raw), new(RenderRequest)); err == nil {
			t.Errorf("accepted %s", field)
		}
	}
	if err := decodeRequest([]byte(renderFixture), new(RenderRequest)); err != nil {
		t.Fatal(err)
	}
	for _, nodes := range [][]PipelineNode{
		{{Op: "metadata_stamp"}},
		{{Op: "checksum"}, {Op: "validate"}},
		{{Op: "validate"}, {Op: "validate"}},
		{{Op: "remediate_pdfa2b", Params: map[string]any{"profile": "wrong"}}},
	} {
		if err := validateExecutablePlan(&CompiledPlan{OrderedNodes: nodes}); err == nil {
			t.Errorf("accepted plan %v", nodes)
		}
	}
	if err := validateExecutablePlan(&CompiledPlan{OrderedNodes: []PipelineNode{{Op: "render_chromium"}, {Op: "remediate_pdfa2b", Params: map[string]any{"profile": PDFProfilePDFA2b}}}}); err != nil {
		t.Fatal(err)
	}
	for accept, want := range map[string]bool{"text/event-stream;q=0": false, "application/json, text/event-stream; q=0.5": true, "application/x-text/event-stream": false} {
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		r.Header.Set("Accept", accept)
		if wantsSSE(r) != want {
			t.Errorf("wrong negotiation for %s", accept)
		}
	}
}

func TestIdentityIsBoundToCredentials(t *testing.T) {
	t.Parallel()
	for _, tokens := range []string{"same:a:writer,same:b:reader", "bad token:a:writer", "token:a:unknown"} {
		if _, err := ParseRBACTokens(tokens); err == nil {
			t.Errorf("accepted ambiguous credentials")
		}
	}
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r.Header.Set(headerTenantID, "a")
	r.Header.Set(headerTenantRole, "admin")
	r.Header.Set("Authorization", "Bearer unverified")
	for _, mode := range []string{AuthModeLocalRBAC, AuthModeOIDC} {
		if _, err := NewAuthPolicy(mode, nil).Authorize(r, AuthActionWrite); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("%s: %v", mode, err)
		}
	}
	for _, principal := range []OIDCPrincipal{{TenantID: "a", Role: "writer"}, {TenantID: "a", Subject: "user"}, {TenantID: "a", Subject: "user", Role: "reader"}} {
		ctx := WithOIDCPrincipal(t.Context(), principal)
		if _, err := NewAuthPolicy(AuthModeOIDC, nil).Authorize(r.WithContext(ctx), AuthActionWrite); err == nil {
			t.Error("accepted incomplete or read-only identity")
		}
	}
}

func savedFixture(t *testing.T, id string) *StateRecord {
	t.Helper()
	now := time.Now().UTC()
	rec := &StateRecord{ID: id, TenantID: "tenant", IdempotencyKey: id, Status: StatusPending, PayloadJSON: json.RawMessage(renderFixture), PayloadSHA256: digestHex([]byte(renderFixture)), CreatedAt: now, UpdatedAt: now, PDFProfile: PDFProfilePDFA2b}
	rec.AuditChecksum = ComputeAuditChecksum(rec)
	if err := TransitionState(rec, StatusValidated, "validated", now); err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestAuditContentAndRecovery(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "state.json")
	store, err := NewStateStore(path)
	if err != nil {
		t.Fatal(err)
	}
	rec := savedFixture(t, "first")
	if _, _, err := store.Reserve(rec); err != nil {
		t.Fatal(err)
	}
	other := cloneStateRecord(rec)
	other.TenantID = "other"
	if err := store.Update(other); !errors.Is(err, ErrInvalidTransition) {
		t.Fatal(err)
	}
	if _, _, err := store.Reserve(other); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatal(err)
	}
	if err := store.Update(rec); !errors.Is(err, ErrInvalidTransition) {
		t.Fatal(err)
	}
	store.maxRecords = 1
	if _, _, err := store.Reserve(savedFixture(t, "full")); !errors.Is(err, errConcurrencyLimitReached) {
		t.Fatal(err)
	}
	reloaded, err := NewStateStore(path)
	if err != nil {
		t.Fatal(err)
	}
	failed, err := reloaded.Get("tenant", "first")
	if err != nil || failed.Status != StatusFailed || failed.Error == nil || !failed.Error.Retryable || VerifyAuditChain(failed) != nil {
		t.Fatalf("failed recovery: %+v %v", failed, err)
	}
	reloaded.maxRecords = 1
	if _, _, err := reloaded.Reserve(savedFixture(t, "next")); err != nil {
		t.Fatal(err)
	}
	if _, err := reloaded.Get("tenant", "first"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old terminal record retained: %v", err)
	}
	if err := TransitionState(rec, StatusRendering, "render", time.Now()); err != nil {
		t.Fatal(err)
	}
	data := []byte("sample")
	rec.PDFBase64 = base64.StdEncoding.EncodeToString(data)
	rec.PDFBytes = len(data)
	rec.PDFSHA256 = digestHex(data)
	if err := TransitionState(rec, StatusDegradedFallback, "fallback", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := VerifyAuditChain(rec); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*StateRecord){
		"payload":  func(r *StateRecord) { r.PayloadJSON = json.RawMessage(`{"changed":true}`) },
		"artifact": func(r *StateRecord) { r.PDFBase64 = base64.StdEncoding.EncodeToString([]byte("edited")) },
		"size":     func(r *StateRecord) { r.PDFBytes++ },
		"step":     func(r *StateRecord) { r.Checkpoints[0].Checksum = strings.Repeat("a", 64) },
		"detail":   func(r *StateRecord) { r.Checkpoints[0].Detail = "altered" },
		"time":     func(r *StateRecord) { r.Checkpoints[0].Timestamp = r.CreatedAt.Add(-time.Millisecond) },
		"flag":     func(r *StateRecord) { r.DegradedFallbackUsed = false },
	} {
		changed := cloneStateRecord(rec)
		change(changed)
		if err := VerifyAuditChain(changed); !errors.Is(err, ErrAuditChecksumMismatch) {
			t.Errorf("missed change in %s", name)
		}
	}
	for _, snapshot := range []persistedState{{Table: "wrong"}, {Table: TableNameState, Records: []*StateRecord{nil}}, {Table: TableNameState, Records: []*StateRecord{rec, rec}}} {
		raw, err := json.Marshal(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewStateStore(path); err == nil {
			t.Error("invalid snapshot loaded")
		}
	}
}

func TestAdmissionReplayAndTracing(t *testing.T) {
	t.Parallel()
	received := make(chan trace.SpanContext, 1)
	release := make(chan struct{})
	backend := &fakeRenderBackend{renderFn: func(ctx context.Context, _ *slog.Logger, _ *RenderRequest) ([]byte, error) {
		received <- trace.SpanContextFromContext(ctx)
		select {
		case <-release:
			return []byte("PDF"), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}
	s := NewService(newFastTestAdapter(backend, false), nil, nil, NewAuthPolicy(AuthModePermissiveDev, nil), nil, 1)
	defer func() { close(release); _ = s.Shutdown(context.Background()) }()
	sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2}})
	submit := func(key, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(trace.ContextWithSpanContext(t.Context(), sc), http.MethodPost, RouteBasePath, strings.NewReader(body))
		r.Header.Set(headerIdempotencyKey, key)
		w := httptest.NewRecorder()
		c := echo.New().NewContext(r, w)
		c.Set("rootPath", "/qa/")
		if err := s.HandleCreate(c); err != nil {
			t.Fatal(err)
		}
		return w
	}
	async := strings.TrimSuffix(renderFixture, "}") + `,"async":true}`
	first := submit("a", async)
	if first.Code != 202 {
		t.Fatal(first.Code, first.Body.String())
	}
	select {
	case got := <-received:
		if !got.Equal(sc) {
			t.Error("async trace lost")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("backend did not start")
	}
	again := submit("a", async)
	if again.Code != 202 || again.Header().Get("Location") != first.Header().Get("Location") || !strings.HasPrefix(again.Header().Get("Location"), "/qa/"+strings.TrimPrefix(RouteBasePath, "/")) {
		t.Fatal(again.Code, again.Header())
	}
	if busy := submit("b", renderFixture); busy.Code != 429 || s.store.Count() != 1 {
		t.Fatal("busy job reserved")
	}
}

func TestRetryBudgetAndPolicyDenial(t *testing.T) {
	t.Parallel()
	backend := &fakeRenderBackend{renderFn: func(context.Context, *slog.Logger, *RenderRequest) ([]byte, error) {
		return nil, transientTestError{retryable: true}
	}}
	a := newFastTestAdapter(backend, false)
	if _, _, err := a.Render(t.Context(), &RenderRequest{}, "retry"); err == nil || backend.renderCalls.Load() != 4 {
		t.Fatalf("expected initial call plus three retries, calls=%d, err=%v", backend.renderCalls.Load(), err)
	}
	backend.renderFn = func(context.Context, *slog.Logger, *RenderRequest) ([]byte, error) { return nil, gotenberg.ErrFiltered }
	a = newFastTestAdapter(backend, true)
	if _, fallback, err := a.Render(t.Context(), &RenderRequest{}, "denied"); !errors.Is(err, gotenberg.ErrFiltered) || fallback || a.breaker.Snapshot().ConsecutiveFailures != 0 {
		t.Fatal("policy denial retried or degraded")
	}
}
