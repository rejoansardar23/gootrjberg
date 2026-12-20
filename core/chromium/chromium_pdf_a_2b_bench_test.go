package chromium

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
)

func setupSLABenchmarkEcho(tb testing.TB) (*echo.Echo, []byte) {
	tb.Helper()

	backend := &fakeRenderBackend{}
	cfg := DefaultResilientAdapterConfig()
	adapter := NewResilientAdapter(backend, slog.New(slog.DiscardHandler), cfg)
	adapter.sleepFunc = func(ctx context.Context, _ time.Duration) error {
		return ctx.Err()
	}

	store, err := NewStateStore("")
	if err != nil {
		tb.Fatalf("NewStateStore failed: %v", err)
	}

	svc := NewService(adapter, store, NewEventBroker(), NewAuthPolicy(AuthModeLocalRBAC, map[string]RBACTokenEntry{"bench": {TenantID: "tenant-sla", Role: "writer"}}), slog.New(slog.DiscardHandler), 64)
	tb.Cleanup(func() {
		_ = svc.Shutdown(context.Background())
	})

	e := echo.New()
	e.POST(RouteBasePath, svc.HandleCreate)
	e.GET(RouteBasePath+"/:id", svc.HandleGet)

	payload := []byte(`{"schema_version":"2026-01-v2","pdf_profile":"PDF/A-2b","source_type":"html","html":"<h1>SLA Control Operation</h1>"}`)

	// Prime the idempotency cache with one initial request so subsequent control-op
	// calls measure deterministic idempotent control-plane replay throughput and latency.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, RouteBasePath, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(headerTenantID, "tenant-sla")
	req.Header.Set("Authorization", "Bearer bench")
	req.Header.Set(headerIdempotencyKey, "idem-sla-control")
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		tb.Fatalf("prime request failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	return e, payload
}

func TestSLA_ControlOperationLatencyAndThroughput(t *testing.T) {
	t.Parallel()

	e, payload := setupSLABenchmarkEcho(t)

	const totalOps = 1000
	latencies := make([]time.Duration, totalOps)

	suiteStart := time.Now()
	for i := range totalOps {
		opStart := time.Now()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, RouteBasePath, bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(headerTenantID, "tenant-sla")
		req.Header.Set("Authorization", "Bearer bench")
		req.Header.Set(headerIdempotencyKey, "idem-sla-control")
		e.ServeHTTP(rec, req)
		latencies[i] = time.Since(opStart)

		if rec.Code != http.StatusOK {
			t.Fatalf("op %d failed with status %d", i, rec.Code)
		}
		if rec.Header().Get(headerIdempotencyReplayed) != "true" {
			t.Fatalf("op %d expected X-Idempotency-Replayed=true", i)
		}
	}
	totalElapsed := time.Since(suiteStart)

	slices.Sort(latencies)
	p50 := latencies[int(float64(totalOps)*0.50)]
	p95 := latencies[int(float64(totalOps)*0.95)]
	p99 := latencies[int(float64(totalOps)*0.99)]
	opsPerSec := float64(totalOps) / totalElapsed.Seconds()

	t.Logf("SLA control-op results (%d ops in %v): P50=%v P95=%v P99=%v Throughput=%.1f ops/sec",
		totalOps, totalElapsed, p50, p95, p99, opsPerSec)

	if p95 >= 180*time.Millisecond {
		t.Fatalf("control-op P95 latency %v exceeds SLA target <180ms", p95)
	}
	if opsPerSec < 500.0 {
		t.Fatalf("control-op throughput %.1f ops/sec below SLA target >=500 ops/sec", opsPerSec)
	}
}

func BenchmarkHandleCreate_IdempotentControlOp(b *testing.B) {
	e, payload := setupSLABenchmarkEcho(b)

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, RouteBasePath, bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(headerTenantID, "tenant-sla")
		req.Header.Set("Authorization", "Bearer bench")
		req.Header.Set(headerIdempotencyKey, "idem-sla-control")
		e.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("unexpected status %d", rec.Code)
		}
	}
}

func BenchmarkFallbackPDFA2b(b *testing.B) {
	req := &RenderRequest{
		SchemaVersion: SchemaVersionV2,
		SourceType:    "html",
		HTML:          "<html><body><h1>Deterministic PDF/A-2b Fallback Benchmark</h1></body></html>",
		PDFProfile:    PDFProfilePDFA2b,
	}
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		out, err := GenerateDeterministicFallbackPDFA2b(ctx, req, "bench-job-1")
		if err != nil {
			b.Fatalf("GenerateDeterministicFallbackPDFA2b failed: %v", err)
		}
		if len(out) == 0 {
			b.Fatal("empty fallback PDF output")
		}
	}
}
