package pdfua

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
)

// BenchmarkDeterministicFallback benchmarks offline deterministic PDF/UA heuristic analysis.
func BenchmarkDeterministicFallback(b *testing.B) {
	pdf := compliantTaggedPDF()
	opts := AnalysisOptions{Profile: "PDF/UA-1"}
	ctx := context.Background()
	now := time.Now().UTC()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		rep, err := AnalyzeDeterministicHeuristic(ctx, pdf, opts, now)
		if err != nil || rep == nil {
			b.Fatalf("AnalyzeDeterministicHeuristic failed: %v", err)
		}
	}
}

// BenchmarkHybridR38Analysis benchmarks hybrid R38 structured enrichment analysis.
func BenchmarkHybridR38Analysis(b *testing.B) {
	r38Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"model_id":"r38-bench","summary":"ok","calibrated_boost":0.5}`))
	}))
	defer r38Srv.Close()

	r38Client := NewHTTPR38Client(r38Srv.URL, "bench-key", true, time.Second, 2*time.Second)
	adapter := NewResilientAdapter(r38Client, nil, true, 2*time.Second, slog.New(slog.DiscardHandler))
	pdf := compliantTaggedPDF()
	opts := AnalysisOptions{Profile: "PDF/UA-1", UseR38Router: true}
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		rep, _, degraded, err := adapter.Analyze(ctx, nil, pdf, opts)
		if err != nil || degraded || rep == nil {
			b.Fatalf("adapter.Analyze failed: degraded=%v err=%v", degraded, err)
		}
	}
}

// BenchmarkAuditChainVerify benchmarks SHA-256 audit chain verification.
func BenchmarkAuditChainVerify(b *testing.B) {
	now := time.Now().UTC()
	rec := &StateRecord{
		ID:             "bench-job-1",
		TenantID:       "tenant-bench",
		IdempotencyKey: "idem-bench",
		PayloadSHA256:  strings.Repeat("a", 64),
		PDFSHA256:      strings.Repeat("b", 64),
	}
	for _, st := range []AnalysisStatus{
		StatusPending,
		StatusValidated,
		StatusAnalyzing,
		StatusScoring,
		StatusCompleted,
	} {
		if err := TransitionState(rec, st, "step", now); err != nil {
			b.Fatalf("TransitionState: %v", err)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if err := VerifyAuditChain(rec); err != nil {
			b.Fatalf("VerifyAuditChain: %v", err)
		}
	}
}

// BenchmarkEndToEndHTTPAnalyze benchmarks end-to-end HTTP POST PDF/UA analysis.
func BenchmarkEndToEndHTTPAnalyze(b *testing.B) {
	authPolicy, err := NewAuthPolicy(AuthModeLocalRBAC, "bench-tok:tenant-bench:render:write")
	if err != nil {
		b.Fatalf("NewAuthPolicy: %v", err)
	}
	store, err := NewStateStore("", slog.New(slog.DiscardHandler))
	if err != nil {
		b.Fatalf("NewStateStore: %v", err)
	}
	adapter := NewResilientAdapter(nil, nil, true, 3*time.Second, slog.New(slog.DiscardHandler))
	svc := NewService(adapter, store, NewEventBroker(EventBufferSize), authPolicy, slog.New(slog.DiscardHandler))

	e := echo.New()
	m := &Module{authMode: AuthModeLocalRBAC, service: svc}
	routes, err := m.Routes()
	if err != nil {
		b.Fatalf("Routes: %v", err)
	}
	for _, r := range routes {
		e.Add(r.Method, r.Path, r.Handler)
	}
	srv := httptest.NewServer(e)
	defer srv.Close()

	payloadBytes, err := json.Marshal(AnalysisRequest{
		SchemaVersion: SchemaVersionV2,
		Filename:      "bench.pdf",
		PDFBase64:     base64.StdEncoding.EncodeToString(compliantTaggedPDF()),
		Options:       AnalysisOptions{Profile: "PDF/UA-1"},
	})
	if err != nil {
		b.Fatalf("marshal payload: %v", err)
	}

	httpClient := srv.Client()
	endpoint := srv.URL + apiBasePath
	i := 0

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		i++
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, endpoint, bytes.NewReader(payloadBytes))
		if err != nil {
			b.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Authorization", "Bearer bench-tok")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", fmt.Sprintf("bench-key-%d", i))

		resp, err := httpClient.Do(req)
		if err != nil {
			b.Fatalf("Do: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			b.Fatalf("unexpected status %d", resp.StatusCode)
		}
		_ = resp.Body.Close()
	}
}
