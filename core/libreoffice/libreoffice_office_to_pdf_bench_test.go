package libreoffice

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v5"
)

type benchBackend struct {
	pdfBytes []byte
}

func (b *benchBackend) ConvertToPDF(_ context.Context, _ *slog.Logger, _ *ConvertRequest) ([]byte, error) {
	out := make([]byte, len(b.pdfBytes))
	copy(out, b.pdfBytes)
	return out, nil
}

func (b *benchBackend) HealthCheck(_ context.Context) error {
	return nil
}

// BenchmarkComputeContentDigest measures canonical request content digest throughput.
func BenchmarkComputeContentDigest(b *testing.B) {
	payload := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("Quarterly financial report content.\n"), 256))
	req := &ConvertRequest{
		SchemaVersion: SchemaVersionV2,
		Merge:         true,
		Options: ConvertOptions{
			PDFProfile:      DefaultPDFProfile,
			Landscape:       true,
			ExportBookmarks: true,
			Quality:         90,
		},
		Documents: []DocumentInput{
			{
				Filename:      "summary.docx",
				ContentType:   "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
				ContentBase64: payload,
			},
			{
				Filename:      "appendix.xlsx",
				ContentType:   "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
				ContentBase64: payload,
			},
		},
	}

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		digest, err := ComputeContentDigest(req)
		if err != nil {
			b.Fatalf("ComputeContentDigest failed: %v", err)
		}
		if len(digest) != 64 {
			b.Fatalf("unexpected digest length %d", len(digest))
		}
	}
}

// BenchmarkDeterministicCacheHit measures tenant-scoped LRU cache hit latency.
func BenchmarkDeterministicCacheHit(b *testing.B) {
	cache := NewDeterministicCache(256, 32<<20)
	pdfBytes, err := GenerateDeterministicFallbackPDF(b.Context(), &ConvertRequest{
		Documents: []DocumentInput{{Filename: "bench.docx"}},
	}, "bench-cache-job")
	if err != nil {
		b.Fatalf("GenerateDeterministicFallbackPDF failed: %v", err)
	}
	sum := sha256.Sum256(pdfBytes)
	pdfSHA := hex.EncodeToString(sum[:])
	const (
		tenantID      = "tenant-bench"
		contentDigest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	)
	cache.Put(tenantID, contentDigest, pdfBytes, pdfSHA)

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		got, gotSHA, ok := cache.Get(tenantID, contentDigest)
		if !ok || gotSHA != pdfSHA || len(got) != len(pdfBytes) {
			b.Fatalf("unexpected cache lookup result: ok=%v len=%d", ok, len(got))
		}
	}
}

// BenchmarkGenerateDeterministicFallbackPDF measures offline deterministic fallback PDF generation.
func BenchmarkGenerateDeterministicFallbackPDF(b *testing.B) {
	req := &ConvertRequest{
		SchemaVersion: SchemaVersionV2,
		Options: ConvertOptions{
			PDFProfile: DefaultPDFProfile,
		},
		Documents: []DocumentInput{
			{Filename: "contract.docx"},
			{Filename: "schedule.xlsx"},
		},
	}
	ctx := b.Context()

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		pdfBytes, err := GenerateDeterministicFallbackPDF(ctx, req, "bench-fallback-job")
		if err != nil {
			b.Fatalf("GenerateDeterministicFallbackPDF failed: %v", err)
		}
		if !bytes.HasPrefix(pdfBytes, []byte("%PDF-")) {
			b.Fatalf("fallback output missing PDF header")
		}
	}
}

// BenchmarkEndToEndCachedConvert measures end-to-end HTTP conversion latency on cache hits.
func BenchmarkEndToEndCachedConvert(b *testing.B) {
	logger := slog.New(slog.DiscardHandler)
	pdfBytes, err := GenerateDeterministicFallbackPDF(b.Context(), &ConvertRequest{
		Documents: []DocumentInput{{Filename: "cached.docx"}},
	}, "bench-e2e-seed")
	if err != nil {
		b.Fatalf("GenerateDeterministicFallbackPDF failed: %v", err)
	}

	store, err := NewStateStore("", 200000)
	if err != nil {
		b.Fatalf("NewStateStore failed: %v", err)
	}
	auth, err := NewAuthPolicy(string(AuthModeLocalRBAC), "bench-token:tenant-bench:operator")
	if err != nil {
		b.Fatalf("NewAuthPolicy failed: %v", err)
	}
	adapter := NewResilientAdapter(&benchBackend{pdfBytes: pdfBytes}, logger, AdapterConfig{
		EnableFallback: true,
	})
	defer adapter.Close()

	svc, err := NewService(ServiceConfig{
		Store:        store,
		Adapter:      adapter,
		Backpressure: NewBackpressureController(1, 16, 64, defaultTargetLatency),
		Cache:        NewDeterministicCache(256, 32<<20),
		Broker:       NewEventBroker(200000),
		Auth:         auth,
		Logger:       logger,
	})
	if err != nil {
		b.Fatalf("NewService failed: %v", err)
	}
	defer svc.Close()

	e := echo.New()
	e.POST(routeBasePath, svc.HandleCreate)

	reqPayload, err := json.Marshal(&ConvertRequest{
		SchemaVersion: SchemaVersionV2,
		Options:       ConvertOptions{PDFProfile: DefaultPDFProfile},
		Documents: []DocumentInput{
			{
				Filename:      "cached.docx",
				ContentBase64: base64.StdEncoding.EncodeToString([]byte("deterministic cached document")),
			},
		},
	})
	if err != nil {
		b.Fatalf("marshal request failed: %v", err)
	}

	// Prime the tenant-scoped deterministic cache with one initial conversion.
	warmReq := httptest.NewRequestWithContext(b.Context(), http.MethodPost, routeBasePath, bytes.NewReader(reqPayload))
	warmReq.Header.Set("Content-Type", "application/json")
	warmReq.Header.Set("Authorization", "Bearer bench-token")
	warmReq.Header.Set("X-Tenant-ID", "tenant-bench")
	warmReq.Header.Set("Idempotency-Key", "bench-warm-0")
	warmRec := httptest.NewRecorder()
	e.ServeHTTP(warmRec, warmReq)
	if warmRec.Code != http.StatusOK {
		b.Fatalf("warmup failed: status=%d body=%s", warmRec.Code, warmRec.Body.String())
	}

	b.ReportAllocs()
	b.ResetTimer()

	i := 0
	for b.Loop() {
		i++
		httpReq := httptest.NewRequestWithContext(b.Context(), http.MethodPost, routeBasePath, bytes.NewReader(reqPayload))
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Authorization", "Bearer bench-token")
		httpReq.Header.Set("X-Tenant-ID", "tenant-bench")
		httpReq.Header.Set("Idempotency-Key", fmt.Sprintf("bench-cached-%d", i))

		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httpReq)
		if rec.Code != http.StatusOK {
			b.Fatalf("cached convert failed: status=%d body=%s", rec.Code, rec.Body.String())
		}
		_, _ = io.Copy(io.Discard, rec.Body)
	}
}
