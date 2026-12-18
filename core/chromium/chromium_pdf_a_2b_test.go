package chromium

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexliesenfeld/health"
	"github.com/labstack/echo/v5"
	flag "github.com/spf13/pflag"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/gotenberg"
	modchromium "github.com/rejoansardar23/gootrjberg/v9/pkg/modules/chromium"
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

type fakeRenderBackend struct {
	renderFn    func(ctx context.Context, logger *slog.Logger, req *RenderRequest) ([]byte, error)
	healthFn    func(ctx context.Context) error
	renderCalls atomic.Int64
	healthCalls atomic.Int64
}

func (f *fakeRenderBackend) RenderPDFA2b(ctx context.Context, logger *slog.Logger, req *RenderRequest) ([]byte, error) {
	f.renderCalls.Add(1)
	if f.renderFn != nil {
		return f.renderFn(ctx, logger, req)
	}
	return buildDeterministicBaselinePDFA2b(req, "mock-job"), nil
}

func (f *fakeRenderBackend) HealthCheck(ctx context.Context) error {
	f.healthCalls.Add(1)
	if f.healthFn != nil {
		return f.healthFn(ctx)
	}
	return nil
}

type transientTestError struct {
	msg       string
	retryable bool
}

func (e transientTestError) Error() string   { return e.msg }
func (e transientTestError) Retryable() bool { return e.retryable }

type fakeChromiumAPI struct {
	pdfFn func(ctx context.Context, logger *slog.Logger, url, outputPath string, options modchromium.PdfOptions) error
}

func (f *fakeChromiumAPI) Pdf(ctx context.Context, logger *slog.Logger, url, outputPath string, options modchromium.PdfOptions) error {
	if f.pdfFn != nil {
		return f.pdfFn(ctx, logger, url, outputPath, options)
	}
	return os.WriteFile(outputPath, buildDeterministicBaselinePDFA2b(&RenderRequest{SourceType: "html", HTML: "<p>ok</p>"}, "chrom-api"), 0o600)
}

func (f *fakeChromiumAPI) Screenshot(_ context.Context, _ *slog.Logger, _, _ string, _ modchromium.ScreenshotOptions) error {
	return nil
}

type fakeChromiumProvider struct {
	api modchromium.Api
	err error
}

func (p *fakeChromiumProvider) Descriptor() gotenberg.ModuleDescriptor {
	return gotenberg.ModuleDescriptor{
		ID:  "fake_chromium_provider",
		New: func() gotenberg.Module { return p },
	}
}

func (p *fakeChromiumProvider) Chromium() (modchromium.Api, error) {
	return p.api, p.err
}

var (
	_ gotenberg.Module     = (*fakeChromiumProvider)(nil)
	_ modchromium.Provider = (*fakeChromiumProvider)(nil)
)

func newTestEchoServer(t *testing.T, svc *Service) *httptest.Server {
	t.Helper()

	e := echo.New()
	e.POST(RouteBasePath, svc.HandleCreate)
	e.GET(RouteBasePath+"/:id", svc.HandleGet)
	e.GET(RouteBasePath+"/:id/events", svc.HandleEvents)
	e.GET(RouteBasePath+"/:id/artifact", svc.HandleArtifact)

	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	return srv
}

func newFastTestAdapter(backend RenderBackend, enableFallback bool) *ResilientAdapter {
	cfg := DefaultResilientAdapterConfig()
	cfg.EnableFallback = enableFallback
	adapter := NewResilientAdapter(backend, slog.New(slog.DiscardHandler), cfg)
	adapter.sleepFunc = func(ctx context.Context, _ time.Duration) error {
		return ctx.Err()
	}
	return adapter
}

func assertValidPDFA2b(t *testing.T, pdfBytes []byte) {
	t.Helper()

	if !bytes.HasPrefix(pdfBytes, []byte("%PDF-")) {
		t.Fatalf("expected PDF header %%PDF-, got prefix %q", string(pdfBytes[:min(16, len(pdfBytes))]))
	}
	if !bytes.Contains(pdfBytes, []byte("%%EOF")) {
		t.Fatalf("expected PDF trailer %%%%EOF marker")
	}
	hasXMP := bytes.Contains(pdfBytes, []byte("pdfaid")) || bytes.Contains(pdfBytes, []byte("GTS_PDFA1"))
	if !hasXMP {
		t.Fatalf("expected PDF/A-2b XMP or OutputIntent marker in output")
	}
}

func TestRenderRequest_NormalizeAndValidate(t *testing.T) {
	t.Parallel()

	tooManyMeta := make(map[string]string, maxMetadataKeys+1)
	for i := range maxMetadataKeys + 1 {
		tooManyMeta[fmt.Sprintf("k%d", i)] = "v"
	}

	tests := []struct {
		name      string
		req       *RenderRequest
		wantErr   bool
		wantVer   string
		wantProf  string
		wantSrcTy string
	}{
		{
			name:    "nil request",
			req:     nil,
			wantErr: true,
		},
		{
			name: "valid HTML with defaults",
			req: &RenderRequest{
				SourceType: "HTML",
				HTML:       "<html><body><h1>Hello</h1></body></html>",
			},
			wantVer:   SchemaVersionV2,
			wantProf:  PDFProfilePDFA2b,
			wantSrcTy: "html",
		},
		{
			name: "valid URL with options and metadata",
			req: &RenderRequest{
				SchemaVersion: SchemaVersionV2,
				SourceType:    "url",
				URL:           "https://example.com/invoice/42?lang=en",
				PDFProfile:    PDFProfilePDFA2b,
				Options: RenderOptions{
					PaperWidth:      8.5,
					PaperHeight:     11.0,
					MarginTop:       0.5,
					MarginBottom:    0.5,
					MarginLeft:      0.4,
					MarginRight:     0.4,
					PrintBackground: true,
					WaitDelay:       "250ms",
				},
				Metadata: map[string]string{"doc_type": "invoice", "region": "us"},
			},
			wantVer:   SchemaVersionV2,
			wantProf:  PDFProfilePDFA2b,
			wantSrcTy: "url",
		},
		{
			name: "invalid schema version",
			req: &RenderRequest{
				SchemaVersion: "2025-01-v1",
				SourceType:    "html",
				HTML:          "<p>hi</p>",
			},
			wantErr: true,
		},
		{
			name: "unsupported PDF/A-1b profile",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       "<p>hi</p>",
				PDFProfile: "PDF/A-1b",
			},
			wantErr: true,
		},
		{
			name: "unsupported PDF/X-6 profile",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       "<p>hi</p>",
				PDFProfile: "PDF/X-6",
			},
			wantErr: true,
		},
		{
			name: "unsupported source type",
			req: &RenderRequest{
				SourceType: "markdown",
				HTML:       "# title",
			},
			wantErr: true,
		},
		{
			name: "empty HTML",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       "   \t\n ",
			},
			wantErr: true,
		},
		{
			name: "HTML exceeds MaxHTMLBytes",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       strings.Repeat("a", MaxHTMLBytes+1),
			},
			wantErr: true,
		},
		{
			name: "empty URL",
			req: &RenderRequest{
				SourceType: "url",
				URL:        "   ",
			},
			wantErr: true,
		},
		{
			name: "dangerous file URL",
			req: &RenderRequest{
				SourceType: "url",
				URL:        "file:///etc/passwd",
			},
			wantErr: true,
		},
		{
			name: "dangerous javascript URL",
			req: &RenderRequest{
				SourceType: "url",
				URL:        "javascript:alert(1)",
			},
			wantErr: true,
		},
		{
			name: "dangerous data URL",
			req: &RenderRequest{
				SourceType: "url",
				URL:        "data:text/html,<h1>xss</h1>",
			},
			wantErr: true,
		},
		{
			name: "URL missing host",
			req: &RenderRequest{
				SourceType: "url",
				URL:        "https:///relative-only",
			},
			wantErr: true,
		},
		{
			name: "URL with control character",
			req: &RenderRequest{
				SourceType: "url",
				URL:        "https://example.com/\nheader",
			},
			wantErr: true,
		},
		{
			name: "SSRF loopback IPv4",
			req: &RenderRequest{
				SourceType: "url",
				URL:        "http://127.0.0.1/",
			},
			wantErr: true,
		},
		{
			name: "SSRF cloud metadata endpoint",
			req: &RenderRequest{
				SourceType: "url",
				URL:        "http://169.254.169.254/latest/meta-data/",
			},
			wantErr: true,
		},
		{
			name: "SSRF localhost",
			req: &RenderRequest{
				SourceType: "url",
				URL:        "http://localhost:3000/",
			},
			wantErr: true,
		},
		{
			name: "URL with embedded userinfo credentials",
			req: &RenderRequest{
				SourceType: "url",
				URL:        "http://user:pass@example.com/",
			},
			wantErr: true,
		},
		{
			name: "SSRF IPv4-mapped IPv6 loopback",
			req: &RenderRequest{
				SourceType: "url",
				URL:        "http://[::ffff:127.0.0.1]/",
			},
			wantErr: true,
		},
		{
			name: "paper width negative",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       "<p>x</p>",
				Options:    RenderOptions{PaperWidth: -1},
			},
			wantErr: true,
		},
		{
			name: "paper height exceeds max",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       "<p>x</p>",
				Options:    RenderOptions{PaperHeight: maxPaperDimensionInches + 1},
			},
			wantErr: true,
		},
		{
			name: "paper width NaN",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       "<p>x</p>",
				Options:    RenderOptions{PaperWidth: math.NaN()},
			},
			wantErr: true,
		},
		{
			name: "paper height Inf",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       "<p>x</p>",
				Options:    RenderOptions{PaperHeight: math.Inf(1)},
			},
			wantErr: true,
		},
		{
			name: "margin top exceeds max",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       "<p>x</p>",
				Options:    RenderOptions{MarginTop: maxMarginInches + 0.1},
			},
			wantErr: true,
		},
		{
			name: "margin bottom negative",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       "<p>x</p>",
				Options:    RenderOptions{MarginBottom: -0.5},
			},
			wantErr: true,
		},
		{
			name: "margin left exceeds max",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       "<p>x</p>",
				Options:    RenderOptions{MarginLeft: maxMarginInches + 1},
			},
			wantErr: true,
		},
		{
			name: "margin right negative",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       "<p>x</p>",
				Options:    RenderOptions{MarginRight: -1},
			},
			wantErr: true,
		},
		{
			name: "invalid waitDelay format",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       "<p>x</p>",
				Options:    RenderOptions{WaitDelay: "five-seconds"},
			},
			wantErr: true,
		},
		{
			name: "waitDelay negative",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       "<p>x</p>",
				Options:    RenderOptions{WaitDelay: "-1s"},
			},
			wantErr: true,
		},
		{
			name: "waitDelay exceeds max",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       "<p>x</p>",
				Options:    RenderOptions{WaitDelay: "26s"},
			},
			wantErr: true,
		},
		{
			name: "metadata exceeds key limit",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       "<p>x</p>",
				Metadata:   tooManyMeta,
			},
			wantErr: true,
		},
		{
			name: "metadata empty key",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       "<p>x</p>",
				Metadata:   map[string]string{"": "val"},
			},
			wantErr: true,
		},
		{
			name: "metadata key too long",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       "<p>x</p>",
				Metadata:   map[string]string{strings.Repeat("k", maxMetadataKeyLen+1): "val"},
			},
			wantErr: true,
		},
		{
			name: "metadata value too long",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       "<p>x</p>",
				Metadata:   map[string]string{"k": strings.Repeat("v", maxMetadataValueLen+1)},
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := tc.req.NormalizeAndValidate()
			if tc.wantErr {
				if !errors.Is(err, ErrInvalidSchema) {
					t.Fatalf("expected ErrInvalidSchema, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected validation error: %v", err)
			}
			if tc.req.SchemaVersion != tc.wantVer {
				t.Fatalf("expected SchemaVersion %q, got %q", tc.wantVer, tc.req.SchemaVersion)
			}
			if tc.req.PDFProfile != tc.wantProf {
				t.Fatalf("expected PDFProfile %q, got %q", tc.wantProf, tc.req.PDFProfile)
			}
			if tc.req.SourceType != tc.wantSrcTy {
				t.Fatalf("expected SourceType %q, got %q", tc.wantSrcTy, tc.req.SourceType)
			}
		})
	}
}

func TestValidateTenantIDAndIdempotencyKey(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		value   string
		wantErr bool
	}{
		{name: "valid simple", value: "tenant-123_abc.v1:prod", wantErr: false},
		{name: "valid max len", value: strings.Repeat("a", MaxTenantIDLen), wantErr: false},
		{name: "empty", value: "", wantErr: true},
		{name: "too long", value: strings.Repeat("a", MaxTenantIDLen+1), wantErr: true},
		{name: "contains space", value: "tenant 1", wantErr: true},
		{name: "contains slash", value: "tenant/1", wantErr: true},
		{name: "contains null byte", value: "tenant\x001", wantErr: true},
		{name: "contains semicolon", value: "tenant;drop", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tenantErr := ValidateTenantID(tc.value)
			idemErr := ValidateIdempotencyKey(tc.value)
			if tc.wantErr {
				if !errors.Is(tenantErr, ErrInvalidSchema) {
					t.Fatalf("ValidateTenantID(%q): expected ErrInvalidSchema, got %v", tc.value, tenantErr)
				}
				if !errors.Is(idemErr, ErrInvalidSchema) {
					t.Fatalf("ValidateIdempotencyKey(%q): expected ErrInvalidSchema, got %v", tc.value, idemErr)
				}
				return
			}
			if tenantErr != nil {
				t.Fatalf("ValidateTenantID(%q) unexpected error: %v", tc.value, tenantErr)
			}
			if idemErr != nil {
				t.Fatalf("ValidateIdempotencyKey(%q) unexpected error: %v", tc.value, idemErr)
			}
		})
	}
}

func TestCompilePipeline_CanonicalAndDeterministic(t *testing.T) {
	t.Parallel()

	t.Run("default 4-node canonical DAG", func(t *testing.T) {
		t.Parallel()

		req1 := &RenderRequest{SourceType: "html", HTML: "<h1>report</h1>"}
		req2 := &RenderRequest{SourceType: "html", HTML: "<h1>report</h1>"}

		plan1, err := CompilePipeline(req1)
		if err != nil {
			t.Fatalf("CompilePipeline(req1) failed: %v", err)
		}
		plan2, err := CompilePipeline(req2)
		if err != nil {
			t.Fatalf("CompilePipeline(req2) failed: %v", err)
		}

		wantOrder := []string{"validate", "render_chromium", "remediate_pdfa2b", "checksum"}
		if len(plan1.OrderedNodes) != len(wantOrder) {
			t.Fatalf("expected %d nodes, got %d", len(wantOrder), len(plan1.OrderedNodes))
		}
		for i, wantID := range wantOrder {
			if plan1.OrderedNodes[i].ID != wantID {
				t.Fatalf("node %d: expected %q, got %q", i, wantID, plan1.OrderedNodes[i].ID)
			}
		}
		if plan1.Depth != 4 {
			t.Fatalf("expected depth 4, got %d", plan1.Depth)
		}
		if plan1.PlanChecksum == "" || plan1.PlanChecksum != plan2.PlanChecksum {
			t.Fatalf("expected deterministic non-empty PlanChecksum, got %q vs %q", plan1.PlanChecksum, plan2.PlanChecksum)
		}
	})

	t.Run("custom DAG lexicographical tie-breaking determinism", func(t *testing.T) {
		t.Parallel()

		nodesA := []PipelineNode{
			{ID: "z_stamp", Op: "metadata_stamp", DependsOn: []string{"validate"}},
			{ID: "validate", Op: "validate"},
			{ID: "a_render", Op: "render_chromium", DependsOn: []string{"validate", "validate"}},
			{ID: "m_remediate", Op: "remediate_pdfa2b", DependsOn: []string{"a_render", "z_stamp"}},
			{ID: "final", Op: "checksum", DependsOn: []string{"m_remediate"}},
		}
		nodesB := []PipelineNode{
			{ID: "final", Op: "checksum", DependsOn: []string{"m_remediate"}},
			{ID: "m_remediate", Op: "remediate_pdfa2b", DependsOn: []string{"z_stamp", "a_render"}},
			{ID: "a_render", Op: "render_chromium", DependsOn: []string{"validate"}},
			{ID: "z_stamp", Op: "metadata_stamp", DependsOn: []string{"validate"}},
			{ID: "validate", Op: "validate"},
		}

		planA, err := CompilePipeline(&RenderRequest{SourceType: "html", HTML: "<p>a</p>", Pipeline: nodesA})
		if err != nil {
			t.Fatalf("CompilePipeline(nodesA) failed: %v", err)
		}
		planB, err := CompilePipeline(&RenderRequest{SourceType: "html", HTML: "<p>a</p>", Pipeline: nodesB})
		if err != nil {
			t.Fatalf("CompilePipeline(nodesB) failed: %v", err)
		}

		wantOrder := []string{"validate", "a_render", "z_stamp", "m_remediate", "final"}
		for i, wantID := range wantOrder {
			if planA.OrderedNodes[i].ID != wantID {
				t.Fatalf("planA node %d: expected %q, got %q", i, wantID, planA.OrderedNodes[i].ID)
			}
			if planB.OrderedNodes[i].ID != wantID {
				t.Fatalf("planB node %d: expected %q, got %q", i, wantID, planB.OrderedNodes[i].ID)
			}
		}
		if planA.Depth != 4 {
			t.Fatalf("expected depth 4, got %d", planA.Depth)
		}
		if planA.PlanChecksum != planB.PlanChecksum {
			t.Fatalf("expected identical PlanChecksum for equivalent DAGs, got %q vs %q", planA.PlanChecksum, planB.PlanChecksum)
		}
	})
}

func TestCompilePipeline_Errors(t *testing.T) {
	t.Parallel()

	tooManyNodes := make([]PipelineNode, MaxPipelineNodes+1)
	for i := range tooManyNodes {
		tooManyNodes[i] = PipelineNode{ID: fmt.Sprintf("n%02d", i), Op: "validate"}
	}

	tooDeepNodes := make([]PipelineNode, MaxPipelineDepth+1)
	for i := range tooDeepNodes {
		n := PipelineNode{ID: fmt.Sprintf("d%02d", i), Op: "validate"}
		if i > 0 {
			n.DependsOn = []string{fmt.Sprintf("d%02d", i-1)}
		}
		tooDeepNodes[i] = n
	}

	tests := []struct {
		name    string
		req     *RenderRequest
		wantErr error
	}{
		{
			name:    "invalid request fails before DAG",
			req:     &RenderRequest{SourceType: "html", HTML: ""},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "self cycle",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       "<p>x</p>",
				Pipeline:   []PipelineNode{{ID: "a", Op: "validate", DependsOn: []string{"a"}}},
			},
			wantErr: ErrPipelineCycle,
		},
		{
			name: "multi-node cycle",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       "<p>x</p>",
				Pipeline: []PipelineNode{
					{ID: "a", Op: "validate", DependsOn: []string{"c"}},
					{ID: "b", Op: "render_chromium", DependsOn: []string{"a"}},
					{ID: "c", Op: "checksum", DependsOn: []string{"b"}},
				},
			},
			wantErr: ErrPipelineCycle,
		},
		{
			name: "unknown dependency",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       "<p>x</p>",
				Pipeline:   []PipelineNode{{ID: "a", Op: "validate", DependsOn: []string{"missing"}}},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "duplicate node ID",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       "<p>x</p>",
				Pipeline: []PipelineNode{
					{ID: "dup", Op: "validate"},
					{ID: "dup", Op: "checksum"},
				},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "empty node ID",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       "<p>x</p>",
				Pipeline:   []PipelineNode{{ID: "  ", Op: "validate"}},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "disallowed op",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       "<p>x</p>",
				Pipeline:   []PipelineNode{{ID: "evil", Op: "exec_shell"}},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "exceeds MaxPipelineNodes",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       "<p>x</p>",
				Pipeline:   tooManyNodes,
			},
			wantErr: ErrPipelineTooComplex,
		},
		{
			name: "exceeds MaxPipelineDepth",
			req: &RenderRequest{
				SourceType: "html",
				HTML:       "<p>x</p>",
				Pipeline:   tooDeepNodes,
			},
			wantErr: ErrPipelineTooComplex,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			plan, err := CompilePipeline(tc.req)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected error %v, got %v (plan=%+v)", tc.wantErr, err, plan)
			}
		})
	}
}

func TestFSM_CanTransitionAndTransitionState(t *testing.T) {
	t.Parallel()

	transitionCases := []struct {
		from JobStatus
		to   JobStatus
		want bool
	}{
		{StatusPending, StatusValidated, true},
		{StatusPending, StatusFailed, true},
		{StatusPending, StatusRendering, false},
		{StatusPending, StatusCompleted, false},
		{StatusValidated, StatusRendering, true},
		{StatusValidated, StatusDegradedFallback, true},
		{StatusValidated, StatusFailed, true},
		{StatusValidated, StatusCompleted, false},
		{StatusRendering, StatusRemediating, true},
		{StatusRendering, StatusDegradedFallback, true},
		{StatusRendering, StatusFailed, true},
		{StatusRendering, StatusCompleted, false},
		{StatusRemediating, StatusCompleted, true},
		{StatusRemediating, StatusDegradedFallback, true},
		{StatusRemediating, StatusFailed, true},
		{StatusRemediating, StatusPending, false},
		{StatusCompleted, StatusFailed, false},
		{StatusCompleted, StatusRendering, false},
		{StatusDegradedFallback, StatusCompleted, false},
		{StatusFailed, StatusValidated, false},
		{JobStatus("unknown"), StatusValidated, false},
	}

	for _, tc := range transitionCases {
		if got := CanTransition(tc.from, tc.to); got != tc.want {
			t.Errorf("CanTransition(%q, %q) = %v, want %v", tc.from, tc.to, got, tc.want)
		}
	}

	if got := ComputeAuditChecksum(nil); got != "" {
		t.Fatalf("expected empty checksum for nil record, got %q", got)
	}
	if err := TransitionState(nil, StatusValidated, "nil", time.Now()); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("expected ErrInvalidTransition for nil record, got %v", err)
	}

	now := time.Date(2026, 12, 14, 1, 0, 0, 0, time.UTC)
	rec := &StateRecord{
		ID:             "job-fsm-1",
		TenantID:       "tenant-a",
		IdempotencyKey: "key-1",
		Status:         StatusPending,
		PayloadSHA256:  strings.Repeat("a", 64),
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	rec.AuditChecksum = ComputeAuditChecksum(rec)

	for _, step := range []struct {
		status JobStatus
		detail string
	}{
		{StatusValidated, "validated"},
		{StatusRendering, "rendering"},
		{StatusRemediating, "remediating"},
		{StatusCompleted, "completed"},
	} {
		if err := TransitionState(rec, step.status, step.detail, now); err != nil {
			t.Fatalf("TransitionState(%q) failed: %v", step.status, err)
		}
	}
	if err := VerifyAuditChain(rec); err != nil {
		t.Fatalf("VerifyAuditChain failed on valid completed record: %v", err)
	}
	if err := TransitionState(rec, StatusFailed, "after terminal", now); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("expected ErrInvalidTransition from terminal state, got %v", err)
	}

	degradedRec := &StateRecord{
		ID:             "job-fsm-2",
		TenantID:       "tenant-a",
		IdempotencyKey: "key-2",
		Status:         StatusPending,
		PayloadSHA256:  strings.Repeat("b", 64),
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	degradedRec.AuditChecksum = ComputeAuditChecksum(degradedRec)
	if err := TransitionState(degradedRec, StatusValidated, "v", now); err != nil {
		t.Fatalf("validated transition failed: %v", err)
	}
	if err := TransitionState(degradedRec, StatusDegradedFallback, "fallback", now); err != nil {
		t.Fatalf("degraded transition failed: %v", err)
	}
	if !degradedRec.DegradedFallbackUsed {
		t.Fatalf("expected DegradedFallbackUsed=true after transitioning to degraded_fallback")
	}
	if err := VerifyAuditChain(degradedRec); err != nil {
		t.Fatalf("VerifyAuditChain failed on degraded record: %v", err)
	}
}

func TestVerifyAuditChain_TamperDetection(t *testing.T) {
	t.Parallel()

	buildValidRecord := func() *StateRecord {
		now := time.Date(2026, 12, 14, 1, 0, 0, 0, time.UTC)
		rec := &StateRecord{
			ID:             "job-audit-1",
			TenantID:       "tenant-a",
			IdempotencyKey: "idem-audit",
			Status:         StatusPending,
			PayloadSHA256:  strings.Repeat("c", 64),
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		rec.AuditChecksum = ComputeAuditChecksum(rec)
		_ = TransitionState(rec, StatusValidated, "step 1", now)
		_ = TransitionState(rec, StatusRendering, "step 2", now)
		_ = TransitionState(rec, StatusRemediating, "step 3", now)
		_ = TransitionState(rec, StatusCompleted, "step 4", now)
		return rec
	}

	tests := []struct {
		name   string
		mutate func(*StateRecord) *StateRecord
	}{
		{
			name:   "nil record",
			mutate: func(_ *StateRecord) *StateRecord { return nil },
		},
		{
			name: "step count mismatch",
			mutate: func(r *StateRecord) *StateRecord {
				r.StepCount = 99
				return r
			},
		},
		{
			name: "checkpoint sequence tampered",
			mutate: func(r *StateRecord) *StateRecord {
				r.Checkpoints[1].Sequence = 9
				return r
			},
		},
		{
			name: "invalid checkpoint transition",
			mutate: func(r *StateRecord) *StateRecord {
				r.Checkpoints[0].From = StatusCompleted
				r.Checkpoints[0].To = StatusValidated
				return r
			},
		},
		{
			name: "broken checkpoint chain link",
			mutate: func(r *StateRecord) *StateRecord {
				r.Checkpoints[2].From = StatusPending
				r.Checkpoints[2].To = StatusValidated
				return r
			},
		},
		{
			name: "malformed checkpoint checksum",
			mutate: func(r *StateRecord) *StateRecord {
				r.Checkpoints[0].Checksum = "NOT-HEX"
				return r
			},
		},
		{
			name: "final checkpoint status mismatch",
			mutate: func(r *StateRecord) *StateRecord {
				r.Status = StatusFailed
				return r
			},
		},
		{
			name: "final checkpoint checksum mismatch",
			mutate: func(r *StateRecord) *StateRecord {
				r.Checkpoints[len(r.Checkpoints)-1].Checksum = strings.Repeat("0", 64)
				return r
			},
		},
		{
			name: "prev checksum mismatch",
			mutate: func(r *StateRecord) *StateRecord {
				r.PrevChecksum = strings.Repeat("f", 64)
				return r
			},
		},
		{
			name: "payload digest tampered",
			mutate: func(r *StateRecord) *StateRecord {
				r.PayloadSHA256 = strings.Repeat("d", 64)
				return r
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rec := tc.mutate(buildValidRecord())
			if err := VerifyAuditChain(rec); !errors.Is(err, ErrAuditChecksumMismatch) {
				t.Fatalf("expected ErrAuditChecksumMismatch, got %v", err)
			}
		})
	}
}

func TestAuthPolicy_RBACAndModes(t *testing.T) {
	t.Parallel()

	t.Run("ParseRBACTokens", func(t *testing.T) {
		t.Parallel()

		if m, err := ParseRBACTokens("   "); err != nil || m != nil {
			t.Fatalf("expected nil map for empty input, got (%v, %v)", m, err)
		}
		m, err := ParseRBACTokens("tok1:tenant-a:admin, , tok2:tenant-b:read-only")
		if err != nil {
			t.Fatalf("ParseRBACTokens valid failed: %v", err)
		}
		if len(m) != 2 || m["tok1"].TenantID != "tenant-a" || m["tok2"].Role != "read-only" {
			t.Fatalf("unexpected parsed token map: %+v", m)
		}
		for _, bad := range []string{"malformed", ":tenant-a:admin", "tok:tenant-a:", "tok:bad tenant:admin"} {
			if _, err := ParseRBACTokens(bad); !errors.Is(err, ErrInvalidSchema) {
				t.Fatalf("ParseRBACTokens(%q): expected ErrInvalidSchema, got %v", bad, err)
			}
		}
	})

	tokens, err := ParseRBACTokens("tok-admin:tenant-a:admin,tok-ro:tenant-a:read-only")
	if err != nil {
		t.Fatalf("ParseRBACTokens failed: %v", err)
	}

	tests := []struct {
		name       string
		policy     *AuthPolicy
		headers    map[string]string
		action     string
		wantErr    error
		wantTenant string
	}{
		{
			name:    "local-rbac missing tenant header",
			policy:  NewAuthPolicy("", nil),
			headers: nil,
			action:  AuthActionWrite,
			wantErr: ErrUnauthorized,
		},
		{
			name:    "local-rbac without credentials rejects write",
			policy:  NewAuthPolicy(AuthModeLocalRBAC, nil),
			headers: map[string]string{headerTenantID: "tenant-a"},
			action:  AuthActionWrite,
			wantErr: ErrUnauthorized,
		},
		{
			name:    "local-rbac rejects unverified role on write",
			policy:  NewAuthPolicy(AuthModeLocalRBAC, nil),
			headers: map[string]string{headerTenantID: "tenant-a", headerTenantRole: "read-only"},
			action:  AuthActionWrite,
			wantErr: ErrUnauthorized,
		},
		{
			name:    "local-rbac without credentials rejects read",
			policy:  NewAuthPolicy(AuthModeLocalRBAC, nil),
			headers: map[string]string{headerTenantID: "tenant-a", headerTenantRole: "viewer"},
			action:  AuthActionRead,
			wantErr: ErrUnauthorized,
		},
		{
			name:    "token mode missing bearer",
			policy:  NewAuthPolicy(AuthModeLocalRBAC, tokens),
			headers: map[string]string{headerTenantID: "tenant-a"},
			action:  AuthActionRead,
			wantErr: ErrUnauthorized,
		},
		{
			name:    "token mode unrecognized bearer",
			policy:  NewAuthPolicy(AuthModeLocalRBAC, tokens),
			headers: map[string]string{headerTenantID: "tenant-a", "Authorization": "Bearer wrong"},
			action:  AuthActionRead,
			wantErr: ErrUnauthorized,
		},
		{
			name:    "token mode tenant mismatch",
			policy:  NewAuthPolicy(AuthModeLocalRBAC, tokens),
			headers: map[string]string{headerTenantID: "tenant-b", "Authorization": "Bearer tok-admin"},
			action:  AuthActionRead,
			wantErr: ErrForbidden,
		},
		{
			name:    "token mode read-only denies write",
			policy:  NewAuthPolicy(AuthModeLocalRBAC, tokens),
			headers: map[string]string{headerTenantID: "tenant-a", "Authorization": "Bearer tok-ro"},
			action:  AuthActionWrite,
			wantErr: ErrForbidden,
		},
		{
			name:       "token mode read-only allows read",
			policy:     NewAuthPolicy(AuthModeLocalRBAC, tokens),
			headers:    map[string]string{headerTenantID: "tenant-a", "Authorization": "Bearer tok-ro"},
			action:     AuthActionRead,
			wantTenant: "tenant-a",
		},
		{
			name:    "oidc missing bearer",
			policy:  NewAuthPolicy(AuthModeOIDC, nil),
			headers: map[string]string{headerTenantID: "tenant-a"},
			action:  AuthActionWrite,
			wantErr: ErrUnauthorized,
		},
		{
			name:    "oidc unverified bearer fails closed on write",
			policy:  NewAuthPolicy(AuthModeOIDC, nil),
			headers: map[string]string{headerTenantID: "tenant-a", "Authorization": "Bearer unverified-jwt"},
			action:  AuthActionWrite,
			wantErr: ErrUnauthorized,
		},
		{
			name:    "oidc unverified bearer fails closed on read",
			policy:  NewAuthPolicy(AuthModeOIDC, nil),
			headers: map[string]string{headerTenantID: "tenant-a", "Authorization": "Bearer unverified-jwt"},
			action:  AuthActionRead,
			wantErr: ErrUnauthorized,
		},
		{
			name:       "permissive-dev defaults tenant",
			policy:     NewAuthPolicy(AuthModePermissiveDev, nil),
			headers:    nil,
			action:     AuthActionWrite,
			wantTenant: "dev-tenant",
		},
		{
			name:    "permissive-dev rejects invalid tenant header",
			policy:  NewAuthPolicy(AuthModePermissiveDev, nil),
			headers: map[string]string{headerTenantID: "invalid tenant!"},
			action:  AuthActionWrite,
			wantErr: ErrUnauthorized,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			req := httptest.NewRequest(http.MethodPost, RouteBasePath, nil)
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			authCtx, authErr := tc.policy.Authorize(req, tc.action)
			if tc.wantErr != nil {
				if !errors.Is(authErr, tc.wantErr) {
					t.Fatalf("expected error %v, got %v", tc.wantErr, authErr)
				}
				return
			}
			if authErr != nil {
				t.Fatalf("unexpected authorize error: %v", authErr)
			}
			if authCtx.TenantID != tc.wantTenant {
				t.Fatalf("expected tenant %q, got %q", tc.wantTenant, authCtx.TenantID)
			}
		})
	}

	if _, err := NewAuthPolicy(AuthModeLocalRBAC, nil).Authorize(nil, AuthActionRead); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for nil request, got %v", err)
	}

	t.Run("oidc verified principal via Echo context and tenant mismatch", func(t *testing.T) {
		t.Parallel()

		backend := &fakeRenderBackend{}
		adapter := newFastTestAdapter(backend, true)
		store, storeErr := NewStateStore("")
		if storeErr != nil {
			t.Fatalf("NewStateStore failed: %v", storeErr)
		}
		svc := NewService(adapter, store, NewEventBroker(), NewAuthPolicy(AuthModeOIDC, nil), nil, 8)
		t.Cleanup(func() { _ = svc.Shutdown(context.Background()) })

		// 1. Verified principal with matching tenant and render:write succeeds.
		e := echo.New()
		recOK := httptest.NewRecorder()
		reqOK := httptest.NewRequest(http.MethodPost, RouteBasePath, strings.NewReader(`{"schema_version":"2026-01-v2","pdf_profile":"PDF/A-2b","source_type":"html","html":"<p>oidc ok</p>"}`))
		reqOK.Header.Set("Content-Type", "application/json")
		reqOK.Header.Set(headerTenantID, "tenant-oidc")
		reqOK.Header.Set(headerIdempotencyKey, "idem-oidc-ok")
		cOK := e.NewContext(reqOK, recOK)
		cOK.Set("oidcTenantID", "tenant-oidc")
		cOK.Set("oidcRole", "render:write")
		cOK.Set("oidcSubject", "sub-123")
		if err := svc.HandleCreate(cOK); err != nil {
			t.Fatalf("HandleCreate with verified OIDC principal failed: %v", err)
		}
		if recOK.Code != http.StatusOK {
			t.Fatalf("expected 200 for verified OIDC write, got %d (%s)", recOK.Code, recOK.Body.String())
		}

		// 2. Verified principal with omitted role fails closed on write (403).
		recRO := httptest.NewRecorder()
		reqRO := httptest.NewRequest(http.MethodPost, RouteBasePath, strings.NewReader(`{"schema_version":"2026-01-v2","pdf_profile":"PDF/A-2b","source_type":"html","html":"<p>oidc ro</p>"}`))
		reqRO.Header.Set("Content-Type", "application/json")
		reqRO.Header.Set(headerTenantID, "tenant-oidc")
		reqRO.Header.Set(headerIdempotencyKey, "idem-oidc-ro")
		cRO := e.NewContext(reqRO, recRO)
		cRO.Set("oidcTenantID", "tenant-oidc")
		if err := svc.HandleCreate(cRO); err != nil {
			t.Fatalf("HandleCreate returned unexpected error: %v", err)
		}
		if recRO.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for OIDC principal with omitted role on write, got %d (%s)", recRO.Code, recRO.Body.String())
		}

		// 3. Verified principal with mismatched tenant fails with 403.
		recMismatch := httptest.NewRecorder()
		reqMismatch := httptest.NewRequest(http.MethodPost, RouteBasePath, strings.NewReader(`{"schema_version":"2026-01-v2","pdf_profile":"PDF/A-2b","source_type":"html","html":"<p>oidc mismatch</p>"}`))
		reqMismatch.Header.Set("Content-Type", "application/json")
		reqMismatch.Header.Set(headerTenantID, "tenant-other")
		reqMismatch.Header.Set(headerIdempotencyKey, "idem-oidc-mismatch")
		cMismatch := e.NewContext(reqMismatch, recMismatch)
		cMismatch.Set("oidcTenantID", "tenant-oidc")
		cMismatch.Set("oidcRole", "render:write")
		if err := svc.HandleCreate(cMismatch); err != nil {
			t.Fatalf("HandleCreate returned unexpected error: %v", err)
		}
		if recMismatch.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for OIDC tenant mismatch, got %d (%s)", recMismatch.Code, recMismatch.Body.String())
		}
	})
}

func TestService_AuthRBACAndCrossTenantIDOR(t *testing.T) {
	t.Parallel()

	tokens, err := ParseRBACTokens("tok-a-admin:tenant-a:admin,tok-a-ro:tenant-a:read-only,tok-b-admin:tenant-b:admin")
	if err != nil {
		t.Fatalf("ParseRBACTokens failed: %v", err)
	}

	backend := &fakeRenderBackend{}
	adapter := newFastTestAdapter(backend, true)
	store, err := NewStateStore("")
	if err != nil {
		t.Fatalf("NewStateStore failed: %v", err)
	}
	svc := NewService(adapter, store, NewEventBroker(), NewAuthPolicy(AuthModeLocalRBAC, tokens), nil, 16)
	t.Cleanup(func() {
		_ = svc.Shutdown(context.Background())
	})

	srv := newTestEchoServer(t, svc)
	validPayload := `{"schema_version":"2026-01-v2","pdf_profile":"PDF/A-2b","source_type":"html","html":"<h1>Top Secret Tenant A</h1>"}`

	// 1. Missing X-Tenant-ID -> 401 OWN01_UNAUTHORIZED
	reqMissingTenant, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+RouteBasePath, strings.NewReader(validPayload))
	reqMissingTenant.Header.Set("Content-Type", "application/json")
	reqMissingTenant.Header.Set(headerIdempotencyKey, "idem-unauth-1")
	resp, err := srv.Client().Do(reqMissingTenant)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	var env ErrorEnvelope
	_ = json.NewDecoder(resp.Body).Decode(&env)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || env.Code != ErrorCodeUnauthorized {
		t.Fatalf("missing tenant: expected 401/%s, got %d/%s", ErrorCodeUnauthorized, resp.StatusCode, env.Code)
	}

	// 2. Invalid bearer token -> 401 OWN01_UNAUTHORIZED
	clientBadTok := NewClient(srv.URL, "tenant-a", WithHTTPClient(srv.Client()), WithBearerToken("invalid-token"))
	_, err = clientBadTok.Submit(context.Background(), "idem-bad-tok", &RenderRequest{SourceType: "html", HTML: "<p>a</p>"})
	var clientErr *ClientError
	if !errors.As(err, &clientErr) || clientErr.StatusCode != http.StatusUnauthorized || clientErr.Envelope.Code != ErrorCodeUnauthorized {
		t.Fatalf("invalid token: expected 401/%s, got %v", ErrorCodeUnauthorized, err)
	}

	// 3. Token/tenant mismatch -> 403 OWN01_FORBIDDEN
	clientMismatch := NewClient(srv.URL, "tenant-b", WithHTTPClient(srv.Client()), WithBearerToken("tok-a-admin"))
	_, err = clientMismatch.Submit(context.Background(), "idem-mismatch", &RenderRequest{SourceType: "html", HTML: "<p>a</p>"})
	if !errors.As(err, &clientErr) || clientErr.StatusCode != http.StatusForbidden || clientErr.Envelope.Code != ErrorCodeForbidden {
		t.Fatalf("tenant mismatch: expected 403/%s, got %v", ErrorCodeForbidden, err)
	}

	// 4. Read-only role on POST -> 403 OWN01_FORBIDDEN
	clientRO := NewClient(srv.URL, "tenant-a", WithHTTPClient(srv.Client()), WithBearerToken("tok-a-ro"))
	_, err = clientRO.Submit(context.Background(), "idem-ro", &RenderRequest{SourceType: "html", HTML: "<p>a</p>"})
	if !errors.As(err, &clientErr) || clientErr.StatusCode != http.StatusForbidden || clientErr.Envelope.Code != ErrorCodeForbidden {
		t.Fatalf("read-only POST: expected 403/%s, got %v", ErrorCodeForbidden, err)
	}

	// 5. Tenant A creates a job.
	clientA := NewClient(srv.URL, "tenant-a", WithHTTPClient(srv.Client()), WithBearerToken("tok-a-admin"))
	recA, err := clientA.Submit(context.Background(), "idem-tenant-a-1", &RenderRequest{
		SourceType: "html",
		HTML:       "<h1>Top Secret Tenant A</h1>",
	})
	if err != nil {
		t.Fatalf("Tenant A submit failed: %v", err)
	}
	if recA.Status != StatusCompleted {
		t.Fatalf("expected completed status, got %q", recA.Status)
	}

	// Read-only Tenant A CAN read Tenant A's job.
	gotRO, err := clientRO.GetJob(context.Background(), recA.ID)
	if err != nil || gotRO.ID != recA.ID {
		t.Fatalf("Tenant A read-only GetJob failed: rec=%+v err=%v", gotRO, err)
	}

	// 6. Cross-tenant IDOR: Tenant B tries GET /:id, GET /:id/events, GET /:id/artifact.
	idorPaths := []string{
		fmt.Sprintf("%s/%s", RouteBasePath, recA.ID),
		fmt.Sprintf("%s/%s/events", RouteBasePath, recA.ID),
		fmt.Sprintf("%s/%s/artifact", RouteBasePath, recA.ID),
	}
	for _, path := range idorPaths {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+path, nil)
		req.Header.Set(headerTenantID, "tenant-b")
		req.Header.Set("Authorization", "Bearer tok-b-admin")
		idorResp, doErr := srv.Client().Do(req)
		if doErr != nil {
			t.Fatalf("IDOR request %s failed: %v", path, doErr)
		}
		bodyBytes, _ := io.ReadAll(idorResp.Body)
		_ = idorResp.Body.Close()

		if idorResp.StatusCode != http.StatusForbidden {
			t.Fatalf("IDOR %s: expected 403, got %d (body=%s)", path, idorResp.StatusCode, string(bodyBytes))
		}
		bodyStr := string(bodyBytes)
		if strings.Contains(bodyStr, "Top Secret Tenant A") ||
			strings.Contains(bodyStr, recA.AuditChecksum) ||
			strings.Contains(bodyStr, "%PDF-") {
			t.Fatalf("IDOR %s leaked Tenant A data: %s", path, bodyStr)
		}
	}

	// 7. Nonexistent job returns 404 OWN01_NOT_FOUND.
	_, err = clientA.GetJob(context.Background(), "nonexistent-job-id")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing job, got %v", err)
	}
}

func TestService_IdempotencyAndTenantIsolation(t *testing.T) {
	t.Parallel()

	backend := &fakeRenderBackend{}
	adapter := newFastTestAdapter(backend, true)
	store, err := NewStateStore("")
	if err != nil {
		t.Fatalf("NewStateStore failed: %v", err)
	}
	svc := NewService(adapter, store, NewEventBroker(), NewAuthPolicy(AuthModePermissiveDev, nil), nil, 16)
	t.Cleanup(func() {
		_ = svc.Shutdown(context.Background())
	})
	srv := newTestEchoServer(t, svc)

	payload1 := `{"schema_version":"2026-01-v2","pdf_profile":"PDF/A-2b","source_type":"html","html":"<p>Invoice #100</p>"}`
	payload2 := `{"schema_version":"2026-01-v2","pdf_profile":"PDF/A-2b","source_type":"html","html":"<p>Invoice #200</p>"}`

	postRaw := func(tenantID, idemKey, body string) (*http.Response, []byte) {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+RouteBasePath, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(headerTenantID, tenantID)
		req.Header.Set(headerIdempotencyKey, idemKey)
		resp, doErr := srv.Client().Do(req)
		if doErr != nil {
			t.Fatalf("POST failed: %v", doErr)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, raw
	}

	// First submission for tenant-a.
	resp1, raw1 := postRaw("tenant-a", "idem-shared-key", payload1)
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("first submit expected 200, got %d (%s)", resp1.StatusCode, string(raw1))
	}
	if resp1.Header.Get(headerIdempotencyReplayed) != "false" {
		t.Fatalf("expected X-Idempotency-Replayed=false, got %q", resp1.Header.Get(headerIdempotencyReplayed))
	}
	var rec1 StateRecord
	if err := json.Unmarshal(raw1, &rec1); err != nil {
		t.Fatalf("unmarshal rec1: %v", err)
	}

	// Replay same (tenant-a, idem-shared-key) with identical payload.
	resp2, raw2 := postRaw("tenant-a", "idem-shared-key", payload1)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("replayed submit expected 200, got %d (%s)", resp2.StatusCode, string(raw2))
	}
	if resp2.Header.Get(headerIdempotencyReplayed) != "true" {
		t.Fatalf("expected X-Idempotency-Replayed=true, got %q", resp2.Header.Get(headerIdempotencyReplayed))
	}
	var rec2 StateRecord
	if err := json.Unmarshal(raw2, &rec2); err != nil {
		t.Fatalf("unmarshal rec2: %v", err)
	}
	if rec2.ID != rec1.ID || rec2.AuditChecksum != rec1.AuditChecksum {
		t.Fatalf("replayed record mismatch: got (%s, %s), want (%s, %s)", rec2.ID, rec2.AuditChecksum, rec1.ID, rec1.AuditChecksum)
	}
	if got := backend.renderCalls.Load(); got != 1 {
		t.Fatalf("expected backend invoked once on replay, got %d", got)
	}

	// Same (tenant-a, idem-shared-key) with different payload -> 409 Conflict.
	respConflict, rawConflict := postRaw("tenant-a", "idem-shared-key", payload2)
	if respConflict.StatusCode != http.StatusConflict {
		t.Fatalf("conflict expected 409, got %d (%s)", respConflict.StatusCode, string(rawConflict))
	}
	var env ErrorEnvelope
	if err := json.Unmarshal(rawConflict, &env); err != nil {
		t.Fatalf("unmarshal conflict envelope: %v", err)
	}
	if env.Code != ErrorCodeConflict {
		t.Fatalf("expected code %s, got %s", ErrorCodeConflict, env.Code)
	}

	// Different tenant using the same Idempotency-Key -> independent execution.
	respB, rawB := postRaw("tenant-b", "idem-shared-key", payload2)
	if respB.StatusCode != http.StatusOK {
		t.Fatalf("tenant-b submit expected 200, got %d (%s)", respB.StatusCode, string(rawB))
	}
	if respB.Header.Get(headerIdempotencyReplayed) != "false" {
		t.Fatalf("expected X-Idempotency-Replayed=false for tenant-b, got %q", respB.Header.Get(headerIdempotencyReplayed))
	}
	var recB StateRecord
	if err := json.Unmarshal(rawB, &recB); err != nil {
		t.Fatalf("unmarshal recB: %v", err)
	}
	if recB.ID == rec1.ID {
		t.Fatalf("expected distinct job ID for tenant-b, got same %q", recB.ID)
	}
	if got := backend.renderCalls.Load(); got != 2 {
		t.Fatalf("expected backend invoked twice across tenants, got %d", got)
	}
}

func TestService_ConcurrentSubmissionsRace(t *testing.T) {
	t.Parallel()

	backend := &fakeRenderBackend{}
	adapter := newFastTestAdapter(backend, true)
	store, err := NewStateStore("")
	if err != nil {
		t.Fatalf("NewStateStore failed: %v", err)
	}
	svc := NewService(adapter, store, NewEventBroker(), NewAuthPolicy(AuthModePermissiveDev, nil), nil, 32)
	t.Cleanup(func() {
		_ = svc.Shutdown(context.Background())
	})
	srv := newTestEchoServer(t, svc)

	// Part 1: 12 concurrent requests with the exact same (tenant, idempotency_key) and payload.
	const sameCount = 12
	ids := make([]string, sameCount)
	var wg sync.WaitGroup
	errs := make(chan error, sameCount)

	for i := range sameCount {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c := NewClient(srv.URL, "tenant-race-same", WithHTTPClient(srv.Client()))
			rec, subErr := c.Submit(context.Background(), "idem-concurrent-same", &RenderRequest{
				SourceType: "html",
				HTML:       "<p>concurrent identical</p>",
			})
			if subErr != nil {
				errs <- subErr
				return
			}
			ids[idx] = rec.ID
		}(i)
	}
	wg.Wait()
	close(errs)
	for subErr := range errs {
		t.Fatalf("concurrent identical submit failed: %v", subErr)
	}
	for i := 1; i < sameCount; i++ {
		if ids[i] != ids[0] {
			t.Fatalf("expected identical job ID across concurrent replays, got %q vs %q", ids[i], ids[0])
		}
	}
	if calls := backend.renderCalls.Load(); calls != 1 {
		t.Fatalf("expected exactly 1 backend render call for concurrent identical key, got %d", calls)
	}

	// Part 2: 20 concurrent requests with distinct keys across 4 tenants.
	const distinctCount = 20
	var distinctWG sync.WaitGroup
	distinctErrs := make(chan error, distinctCount)
	distinctIDs := make(chan string, distinctCount)

	for i := range distinctCount {
		distinctWG.Add(1)
		go func(idx int) {
			defer distinctWG.Done()
			tenant := fmt.Sprintf("tenant-race-%d", idx%4)
			c := NewClient(srv.URL, tenant, WithHTTPClient(srv.Client()))
			rec, subErr := c.Submit(context.Background(), fmt.Sprintf("idem-distinct-%d", idx), &RenderRequest{
				SourceType: "html",
				HTML:       fmt.Sprintf("<p>doc %d</p>", idx),
			})
			if subErr != nil {
				distinctErrs <- subErr
				return
			}
			if vErr := VerifyAuditChain(rec); vErr != nil {
				distinctErrs <- vErr
				return
			}
			distinctIDs <- rec.ID
		}(i)
	}
	distinctWG.Wait()
	close(distinctErrs)
	close(distinctIDs)

	for subErr := range distinctErrs {
		t.Fatalf("concurrent distinct submit failed: %v", subErr)
	}
	seen := make(map[string]struct{}, distinctCount)
	for id := range distinctIDs {
		seen[id] = struct{}{}
	}
	if len(seen) != distinctCount {
		t.Fatalf("expected %d unique job IDs, got %d", distinctCount, len(seen))
	}
}

func TestCircuitBreaker_StateTransitions(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 14, 2, 0, 0, 0, time.UTC)
	cb := NewCircuitBreaker(0, 0, 0) // verifies SES-2 defaults
	cb.now = func() time.Time { return now }

	if cb.State() != CircuitStateClosed {
		t.Fatalf("expected initial state closed, got %q", cb.State())
	}

	// 4 failures keep breaker closed.
	for range 4 {
		if !cb.Allow() {
			t.Fatalf("expected Allow()=true while closed")
		}
		cb.RecordFailure()
	}
	if cb.State() != CircuitStateClosed {
		t.Fatalf("expected closed after 4 failures, got %q", cb.State())
	}

	// Advance past openWindow so old failures expire; 1 new failure should NOT open.
	now = now.Add(DefaultCircuitOpenWindow + time.Second)
	cb.RecordFailure()
	if cb.State() != CircuitStateClosed {
		t.Fatalf("expected old failures to expire outside openWindow, got %q", cb.State())
	}

	// 4 more failures within window reach threshold 5 -> open.
	for range 4 {
		cb.RecordFailure()
	}
	if cb.State() != CircuitStateOpen {
		t.Fatalf("expected open after 5 failures in window, got %q", cb.State())
	}
	if cb.Allow() {
		t.Fatalf("expected Allow()=false while open before probeInterval")
	}

	// After probeInterval -> transitions to half_open and permits single probe.
	now = now.Add(DefaultCircuitProbeInterval)
	if !cb.Allow() {
		t.Fatalf("expected Allow()=true for half-open probe")
	}
	if cb.State() != CircuitStateHalfOpen {
		t.Fatalf("expected half_open state, got %q", cb.State())
	}
	if cb.Allow() {
		t.Fatalf("expected Allow()=false while half-open probe is in flight")
	}

	// Probe failure re-opens breaker.
	cb.RecordFailure()
	if cb.State() != CircuitStateOpen {
		t.Fatalf("expected open after failed half-open probe, got %q", cb.State())
	}

	// Next probe succeeds -> closes breaker and clears failures.
	now = now.Add(DefaultCircuitProbeInterval)
	if !cb.Allow() {
		t.Fatalf("expected Allow()=true for second half-open probe")
	}
	cb.RecordSuccess()
	snap := cb.Snapshot()
	if snap.State != CircuitStateClosed || snap.ConsecutiveFailures != 0 || snap.LastSuccessAt.IsZero() {
		t.Fatalf("unexpected snapshot after recovery: %+v", snap)
	}
}

func TestResilientAdapter_RetriesAndRecovery(t *testing.T) {
	t.Parallel()

	t.Run("IsTransientError classification", func(t *testing.T) {
		t.Parallel()

		if IsTransientError(nil) {
			t.Fatal("nil must not be transient")
		}
		if IsTransientError(context.Canceled) {
			t.Fatal("context.Canceled must not be transient")
		}
		for _, err := range []error{
			modchromium.ErrChromiumCrashed,
			modchromium.ErrChromiumMemoryLimitExceeded,
			gotenberg.ErrMaximumQueueSizeExceeded,
			context.DeadlineExceeded,
			transientTestError{msg: "temp", retryable: true},
		} {
			if !IsTransientError(err) {
				t.Fatalf("expected %v to be transient", err)
			}
		}
		for _, err := range []error{
			transientTestError{msg: "perm", retryable: false},
			errors.New("permanent failure"),
		} {
			if IsTransientError(err) {
				t.Fatalf("expected %v not to be transient", err)
			}
		}
	})

	t.Run("transient failures retried up to 3 times and recover", func(t *testing.T) {
		t.Parallel()

		var attempts atomic.Int32
		backend := &fakeRenderBackend{
			renderFn: func(_ context.Context, _ *slog.Logger, req *RenderRequest) ([]byte, error) {
				n := attempts.Add(1)
				if n < 3 {
					return nil, fmt.Errorf("attempt %d: %w", n, modchromium.ErrChromiumCrashed)
				}
				return buildDeterministicBaselinePDFA2b(req, "recovered"), nil
			},
		}
		adapter := newFastTestAdapter(backend, false)
		req := &RenderRequest{SourceType: "html", HTML: "<p>retry me</p>"}

		pdfBytes, degraded, err := adapter.Render(context.Background(), req, "corr-retry-1")
		if err != nil {
			t.Fatalf("expected recovery on 3rd attempt, got %v", err)
		}
		if degraded {
			t.Fatalf("expected degraded=false on recovered render")
		}
		assertValidPDFA2b(t, pdfBytes)
		if attempts.Load() != 3 {
			t.Fatalf("expected 3 attempts, got %d", attempts.Load())
		}
		if adapter.CircuitBreaker().State() != CircuitStateClosed {
			t.Fatalf("expected circuit closed after recovery, got %q", adapter.CircuitBreaker().State())
		}
	})

	t.Run("non-transient failure stops immediately without retrying", func(t *testing.T) {
		t.Parallel()

		backend := &fakeRenderBackend{
			renderFn: func(_ context.Context, _ *slog.Logger, _ *RenderRequest) ([]byte, error) {
				return nil, errors.New("permanent syntax error")
			},
		}
		adapter := newFastTestAdapter(backend, false)
		_, _, err := adapter.Render(context.Background(), &RenderRequest{SourceType: "html", HTML: "<p>x</p>"}, "corr-perm")
		if err == nil {
			t.Fatal("expected error for permanent failure with fallback disabled")
		}
		if backend.renderCalls.Load() != 1 {
			t.Fatalf("expected 1 backend call for non-transient error, got %d", backend.renderCalls.Load())
		}
	})

	t.Run("background probe loop recovers open circuit", func(t *testing.T) {
		t.Parallel()

		var healthy atomic.Bool
		backend := &fakeRenderBackend{
			healthFn: func(_ context.Context) error {
				if !healthy.Load() {
					return errors.New("still down")
				}
				return nil
			},
		}
		cfg := DefaultResilientAdapterConfig()
		cfg.FailureThreshold = 2
		cfg.ProbeInterval = 15 * time.Millisecond
		cfg.ConnectTimeout = 100 * time.Millisecond
		adapter := NewResilientAdapter(backend, slog.New(slog.DiscardHandler), cfg)
		adapter.Start()
		t.Cleanup(adapter.Close)

		adapter.CircuitBreaker().RecordFailure()
		adapter.CircuitBreaker().RecordFailure()
		if adapter.CircuitBreaker().State() != CircuitStateOpen {
			t.Fatalf("expected open circuit, got %q", adapter.CircuitBreaker().State())
		}

		healthy.Store(true)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if adapter.CircuitBreaker().State() == CircuitStateClosed {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("expected background probe to recover circuit to closed, stayed %q", adapter.CircuitBreaker().State())
	})
}

func TestResilientAdapter_DeterministicFallbackUnder500ms(t *testing.T) {
	t.Parallel()

	backend := &fakeRenderBackend{
		renderFn: func(_ context.Context, _ *slog.Logger, _ *RenderRequest) ([]byte, error) {
			return nil, fmt.Errorf("pool degraded: %w", modchromium.ErrChromiumCrashed)
		},
	}
	adapter := newFastTestAdapter(backend, true)

	// Open the circuit breaker with 5 consecutive failures.
	for range DefaultCircuitFailureThreshold {
		adapter.CircuitBreaker().RecordFailure()
	}
	if adapter.CircuitBreaker().State() != CircuitStateOpen {
		t.Fatalf("expected circuit open, got %q", adapter.CircuitBreaker().State())
	}

	store, err := NewStateStore("")
	if err != nil {
		t.Fatalf("NewStateStore failed: %v", err)
	}
	svc := NewService(adapter, store, NewEventBroker(), NewAuthPolicy(AuthModePermissiveDev, nil), nil, 8)
	t.Cleanup(func() {
		_ = svc.Shutdown(context.Background())
	})
	srv := newTestEchoServer(t, svc)

	client := NewClient(srv.URL, "tenant-fb", WithHTTPClient(srv.Client()))
	start := time.Now()
	rec, err := client.Submit(context.Background(), "idem-fallback-1", &RenderRequest{
		SourceType: "html",
		HTML:       "<h1>Fallback Document (Special) & <xml> \"quotes\" 'single' \\</h1>",
		Options: RenderOptions{
			PaperWidth:  8.27,
			PaperHeight: 11.69,
			Landscape:   true,
		},
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("fallback submit failed: %v", err)
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("deterministic fallback took %v, expected < 500ms", elapsed)
	}
	if rec.Status != StatusDegradedFallback {
		t.Fatalf("expected status %q, got %q", StatusDegradedFallback, rec.Status)
	}
	if !rec.DegradedFallbackUsed {
		t.Fatalf("expected degraded_fallback_used=true")
	}
	if backend.renderCalls.Load() != 0 {
		t.Fatalf("expected 0 backend calls while circuit is open, got %d", backend.renderCalls.Load())
	}
	if err := VerifyAuditChain(rec); err != nil {
		t.Fatalf("VerifyAuditChain failed on fallback record: %v", err)
	}

	pdfBytes, err := client.DownloadArtifact(context.Background(), rec.ID)
	if err != nil {
		t.Fatalf("DownloadArtifact for fallback failed: %v", err)
	}
	assertValidPDFA2b(t, pdfBytes)

	// Also verify direct fallback helper with URL (>96 chars), nil req, and canceled context.
	longURL := "https://example.com/" + strings.Repeat("segment/", 20)
	urlPDF, err := GenerateDeterministicFallbackPDFA2b(context.Background(), &RenderRequest{
		SourceType: "url",
		URL:        longURL,
	}, "job-url-fb")
	if err != nil {
		t.Fatalf("GenerateDeterministicFallbackPDFA2b(url) failed: %v", err)
	}
	assertValidPDFA2b(t, urlPDF)

	nilPDF, err := GenerateDeterministicFallbackPDFA2b(context.Background(), nil, "")
	if err != nil {
		t.Fatalf("GenerateDeterministicFallbackPDFA2b(nil) failed: %v", err)
	}
	assertValidPDFA2b(t, nilPDF)

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := GenerateDeterministicFallbackPDFA2b(canceledCtx, nil, "canceled"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestResilientAdapter_FallbackDisabledReturns503Envelope(t *testing.T) {
	t.Parallel()

	backend := &fakeRenderBackend{
		renderFn: func(_ context.Context, _ *slog.Logger, _ *RenderRequest) ([]byte, error) {
			return nil, fmt.Errorf("chromium offline: %w", modchromium.ErrChromiumCrashed)
		},
	}
	adapter := newFastTestAdapter(backend, false)
	store, err := NewStateStore("")
	if err != nil {
		t.Fatalf("NewStateStore failed: %v", err)
	}
	svc := NewService(adapter, store, NewEventBroker(), NewAuthPolicy(AuthModePermissiveDev, nil), nil, 8)
	t.Cleanup(func() {
		_ = svc.Shutdown(context.Background())
	})
	srv := newTestEchoServer(t, svc)

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+RouteBasePath, strings.NewReader(`{"schema_version":"2026-01-v2","pdf_profile":"PDF/A-2b","source_type":"html","html":"<p>fail</p>"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(headerTenantID, "tenant-503")
	req.Header.Set(headerIdempotencyKey, "idem-503")
	req.Header.Set(headerGotenbergTrace, "trace-corr-503")

	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("POST failed: %v", err)
	}
	var env ErrorEnvelope
	if decErr := json.NewDecoder(resp.Body).Decode(&env); decErr != nil {
		_ = resp.Body.Close()
		t.Fatalf("decode 503 envelope failed: %v", decErr)
	}
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", resp.StatusCode)
	}
	if env.Code != ErrorCodeProviderUnavailable {
		t.Fatalf("expected code %s, got %s", ErrorCodeProviderUnavailable, env.Code)
	}
	if !env.Retryable {
		t.Fatalf("expected retryable=true in 503 envelope")
	}
	if env.DegradedFallbackUsed {
		t.Fatalf("expected degraded_fallback_used=false in 503 envelope")
	}
	if env.CorrelationID != "trace-corr-503" {
		t.Fatalf("expected correlation_id %q, got %q", "trace-corr-503", env.CorrelationID)
	}

	// Verify bad idempotency key, empty body, invalid JSON, and invalid schema return 400 OWN01_VALIDATION_FAILED.
	badCases := []struct {
		name    string
		idemKey string
		body    string
	}{
		{name: "missing idempotency key", idemKey: "", body: `{"schema_version":"2026-01-v2","pdf_profile":"PDF/A-2b","source_type":"html","html":"<p>x</p>"}`},
		{name: "empty body", idemKey: "idem-empty", body: "   "},
		{name: "malformed json", idemKey: "idem-badjson", body: "{not-json"},
		{name: "invalid schema", idemKey: "idem-badschema", body: `{"schema_version":"2026-01-v2","pdf_profile":"PDF/A-2b","source_type":"html","html":""}`},
	}
	for _, bc := range badCases {
		badReq, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+RouteBasePath, strings.NewReader(bc.body))
		badReq.Header.Set("Content-Type", "application/json")
		badReq.Header.Set(headerTenantID, "tenant-503")
		if bc.idemKey != "" {
			badReq.Header.Set(headerIdempotencyKey, bc.idemKey)
		}
		badResp, badErr := srv.Client().Do(badReq)
		if badErr != nil {
			t.Fatalf("%s request failed: %v", bc.name, badErr)
		}
		var badEnv ErrorEnvelope
		_ = json.NewDecoder(badResp.Body).Decode(&badEnv)
		_ = badResp.Body.Close()
		if badResp.StatusCode != http.StatusBadRequest || badEnv.Code != ErrorCodeValidationFailed {
			t.Fatalf("%s: expected 400/%s, got %d/%s", bc.name, ErrorCodeValidationFailed, badResp.StatusCode, badEnv.Code)
		}
	}
}

func TestChromiumLithoBackend_RenderAndHealthCheck(t *testing.T) {
	t.Parallel()

	// Nil API checks.
	nilBackend := NewChromiumLithoBackend(nil)
	if err := nilBackend.HealthCheck(context.Background()); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("expected ErrCircuitOpen for nil API HealthCheck, got %v", err)
	}
	if _, err := nilBackend.RenderPDFA2b(context.Background(), nil, &RenderRequest{SourceType: "html", HTML: "<p>a</p>"}); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("expected ErrCircuitOpen for nil API RenderPDFA2b, got %v", err)
	}

	var capturedURL string
	var capturedOpts modchromium.PdfOptions
	apiMock := &fakeChromiumAPI{
		pdfFn: func(_ context.Context, _ *slog.Logger, targetURL, outputPath string, options modchromium.PdfOptions) error {
			capturedURL = targetURL
			capturedOpts = options
			return os.WriteFile(outputPath, buildDeterministicBaselinePDFA2b(&RenderRequest{SourceType: "html", HTML: "<p>ok</p>"}, "api-mock"), 0o600)
		},
	}
	backend := NewChromiumLithoBackend(apiMock)

	if err := backend.HealthCheck(context.Background()); err != nil {
		t.Fatalf("expected healthy backend, got %v", err)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := backend.HealthCheck(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from HealthCheck, got %v", err)
	}
	if _, err := backend.RenderPDFA2b(context.Background(), nil, nil); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("expected ErrInvalidSchema for nil req, got %v", err)
	}
	if _, err := backend.RenderPDFA2b(context.Background(), nil, &RenderRequest{SourceType: "ftp"}); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("expected ErrInvalidSchema for bad source_type, got %v", err)
	}

	// HTML render with options mapping.
	pdfBytes, err := backend.RenderPDFA2b(context.Background(), nil, &RenderRequest{
		SourceType: "html",
		HTML:       "<h1>Litho Test</h1>",
		Options: RenderOptions{
			PaperWidth:        8.5,
			PaperHeight:       11.0,
			MarginTop:         0.5,
			MarginBottom:      0.5,
			MarginLeft:        0.5,
			MarginRight:       0.5,
			Landscape:         true,
			PrintBackground:   true,
			PreferCSSPageSize: true,
			WaitDelay:         "100ms",
		},
	})
	if err != nil {
		t.Fatalf("RenderPDFA2b(html) failed: %v", err)
	}
	assertValidPDFA2b(t, pdfBytes)
	if !strings.HasPrefix(capturedURL, "file://") {
		t.Fatalf("expected file:// URL for HTML source, got %q", capturedURL)
	}
	if !capturedOpts.Landscape || !capturedOpts.PrintBackground || !capturedOpts.PreferCssPageSize || capturedOpts.WaitDelay != 100*time.Millisecond {
		t.Fatalf("unexpected mapped PdfOptions: %+v", capturedOpts)
	}

	// URL render.
	urlPDF, err := backend.RenderPDFA2b(context.Background(), nil, &RenderRequest{
		SourceType: "url",
		URL:        "https://example.com/page",
	})
	if err != nil {
		t.Fatalf("RenderPDFA2b(url) failed: %v", err)
	}
	assertValidPDFA2b(t, urlPDF)
	if capturedURL != "https://example.com/page" {
		t.Fatalf("expected URL passthrough, got %q", capturedURL)
	}

	// Chromium API failure propagation.
	failingBackend := NewChromiumLithoBackend(&fakeChromiumAPI{
		pdfFn: func(_ context.Context, _ *slog.Logger, _, _ string, _ modchromium.PdfOptions) error {
			return modchromium.ErrChromiumCrashed
		},
	})
	if _, err := failingBackend.RenderPDFA2b(context.Background(), nil, &RenderRequest{SourceType: "html", HTML: "<p>boom</p>"}); !errors.Is(err, modchromium.ErrChromiumCrashed) {
		t.Fatalf("expected ErrChromiumCrashed, got %v", err)
	}
}

func TestServiceAndClient_EndToEndSyncAsyncSSE(t *testing.T) {
	t.Parallel()

	gate := make(chan struct{})
	var useGate atomic.Bool
	backend := &fakeRenderBackend{
		renderFn: func(ctx context.Context, _ *slog.Logger, req *RenderRequest) ([]byte, error) {
			if useGate.Load() {
				select {
				case <-gate:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return buildDeterministicBaselinePDFA2b(req, "e2e-job"), nil
		},
	}
	adapter := newFastTestAdapter(backend, true)
	store, err := NewStateStore("")
	if err != nil {
		t.Fatalf("NewStateStore failed: %v", err)
	}
	svc := NewService(adapter, store, NewEventBroker(), NewAuthPolicy(AuthModePermissiveDev, nil), nil, 16)
	t.Cleanup(func() {
		_ = svc.Shutdown(context.Background())
	})
	srv := newTestEchoServer(t, svc)

	client := NewClient(srv.URL, "tenant-e2e", WithHTTPClient(srv.Client()))

	// 1. Sync submit + GetJob + DownloadArtifact (check headers directly too).
	syncRec, err := client.Submit(context.Background(), "idem-sync-1", &RenderRequest{
		SourceType: "html",
		HTML:       "<h1>Sync E2E</h1>",
	})
	if err != nil {
		t.Fatalf("sync Submit failed: %v", err)
	}
	if syncRec.Status != StatusCompleted {
		t.Fatalf("expected completed, got %q", syncRec.Status)
	}
	if err := VerifyAuditChain(syncRec); err != nil {
		t.Fatalf("VerifyAuditChain failed: %v", err)
	}

	fetched, err := client.GetJob(context.Background(), syncRec.ID)
	if err != nil {
		t.Fatalf("GetJob failed: %v", err)
	}
	if fetched.ID != syncRec.ID || fetched.AuditChecksum != syncRec.AuditChecksum {
		t.Fatalf("GetJob mismatch: got %+v, want %+v", fetched, syncRec)
	}

	artifactBytes, err := client.DownloadArtifact(context.Background(), syncRec.ID)
	if err != nil {
		t.Fatalf("DownloadArtifact failed: %v", err)
	}
	assertValidPDFA2b(t, artifactBytes)

	// Verify artifact response headers explicitly.
	artReq, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, fmt.Sprintf("%s%s/%s/artifact", srv.URL, RouteBasePath, syncRec.ID), nil)
	artReq.Header.Set(headerTenantID, "tenant-e2e")
	artResp, err := srv.Client().Do(artReq)
	if err != nil {
		t.Fatalf("raw artifact GET failed: %v", err)
	}
	_ = artResp.Body.Close()
	if artResp.Header.Get(headerAuditChecksum) != syncRec.AuditChecksum {
		t.Fatalf("expected X-Audit-Checksum=%q, got %q", syncRec.AuditChecksum, artResp.Header.Get(headerAuditChecksum))
	}
	if artResp.Header.Get(headerPDFProfile) != PDFProfilePDFA2b {
		t.Fatalf("expected X-PDF-Profile=%q, got %q", PDFProfilePDFA2b, artResp.Header.Get(headerPDFProfile))
	}

	// 2. Async submit (202 Accepted) + StreamEvents + late-subscriber replay.
	useGate.Store(true)
	asyncReqBody := `{"schema_version":"2026-01-v2","pdf_profile":"PDF/A-2b","source_type":"html","html":"<h1>Async E2E</h1>","async":true}`
	rawAsyncReq, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+RouteBasePath, strings.NewReader(asyncReqBody))
	rawAsyncReq.Header.Set("Content-Type", "application/json")
	rawAsyncReq.Header.Set(headerTenantID, "tenant-e2e")
	rawAsyncReq.Header.Set(headerIdempotencyKey, "idem-async-1")

	rawAsyncResp, err := srv.Client().Do(rawAsyncReq)
	if err != nil {
		t.Fatalf("async POST failed: %v", err)
	}
	var asyncCreated AsyncCreateResponse
	if decErr := json.NewDecoder(rawAsyncResp.Body).Decode(&asyncCreated); decErr != nil {
		_ = rawAsyncResp.Body.Close()
		t.Fatalf("decode 202 response failed: %v", decErr)
	}
	_ = rawAsyncResp.Body.Close()

	if rawAsyncResp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d", rawAsyncResp.StatusCode)
	}
	if asyncCreated.EventsURL == "" || asyncCreated.ArtifactURL == "" {
		t.Fatalf("expected hypermedia URLs in 202 response, got %+v", asyncCreated)
	}

	// Artifact requested while still in flight -> 409 with OWN01_NOT_FOUND (unwraps to ErrNotFound).
	_, err = client.DownloadArtifact(context.Background(), asyncCreated.ID)
	var artClientErr *ClientError
	if !errors.As(err, &artClientErr) || artClientErr.StatusCode != http.StatusConflict || artClientErr.Envelope.Code != ErrorCodeNotFound || !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected 409/%s (ErrNotFound) for unfinished artifact, got %v", ErrorCodeNotFound, err)
	}

	// Stream live events while releasing the gate.
	var liveEvents []CloudEvent
	streamDone := make(chan error, 1)
	go func() {
		streamDone <- client.StreamEvents(context.Background(), asyncCreated.ID, func(evt CloudEvent) error {
			liveEvents = append(liveEvents, evt)
			return nil
		})
	}()

	time.Sleep(25 * time.Millisecond)
	close(gate)
	useGate.Store(false)

	if err := <-streamDone; err != nil {
		t.Fatalf("StreamEvents failed: %v", err)
	}
	if len(liveEvents) < 3 {
		t.Fatalf("expected at least 3 ordered CloudEvents, got %d (%+v)", len(liveEvents), liveEvents)
	}
	lastEvt := liveEvents[len(liveEvents)-1]
	if lastEvt.Status != StatusCompleted || lastEvt.Progress != 100 || lastEvt.Type != EventTypeV1 {
		t.Fatalf("unexpected terminal CloudEvent: %+v", lastEvt)
	}
	for _, evt := range liveEvents {
		if evt.Type != EventTypeV1 || evt.SpecVersion != "1.0" || evt.Subject != asyncCreated.ID {
			t.Fatalf("invalid CloudEvent envelope: %+v", evt)
		}
	}

	// Late-subscriber replay receives full history up to COMPLETED and closes cleanly.
	var replayEvents []CloudEvent
	if err := client.StreamEvents(context.Background(), asyncCreated.ID, func(evt CloudEvent) error {
		replayEvents = append(replayEvents, evt)
		return nil
	}); err != nil {
		t.Fatalf("late-subscriber StreamEvents failed: %v", err)
	}
	if len(replayEvents) != len(liveEvents) || replayEvents[len(replayEvents)-1].Status != StatusCompleted {
		t.Fatalf("expected full replay matching %d events, got %d", len(liveEvents), len(replayEvents))
	}

	// 3. Inline SSE via Accept: text/event-stream on POST.
	inlineReq, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+RouteBasePath, strings.NewReader(`{"schema_version":"2026-01-v2","pdf_profile":"PDF/A-2b","source_type":"html","html":"<h1>Inline SSE</h1>"}`))
	inlineReq.Header.Set("Content-Type", "application/json")
	inlineReq.Header.Set("Accept", "text/event-stream")
	inlineReq.Header.Set(headerTenantID, "tenant-e2e")
	inlineReq.Header.Set(headerIdempotencyKey, "idem-inline-sse-1")

	inlineResp, err := srv.Client().Do(inlineReq)
	if err != nil {
		t.Fatalf("inline SSE POST failed: %v", err)
	}
	defer func() {
		_ = inlineResp.Body.Close()
	}()
	if inlineResp.StatusCode != http.StatusOK {
		t.Fatalf("inline SSE expected 200, got %d", inlineResp.StatusCode)
	}
	if !strings.Contains(inlineResp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("expected text/event-stream content type, got %q", inlineResp.Header.Get("Content-Type"))
	}

	var inlineEvents []CloudEvent
	if err := readSSEStream(context.Background(), bufio.NewReader(inlineResp.Body), func(evt CloudEvent) error {
		inlineEvents = append(inlineEvents, evt)
		return nil
	}); err != nil {
		t.Fatalf("read inline SSE stream failed: %v", err)
	}
	if len(inlineEvents) < 3 || inlineEvents[len(inlineEvents)-1].Status != StatusCompleted {
		t.Fatalf("unexpected inline SSE events: %+v", inlineEvents)
	}
}

func TestClient_ErrorsAndSSEParserEdgeCases(t *testing.T) {
	t.Parallel()

	// Nil/empty client guards.
	var nilClient *Client
	if _, err := nilClient.Submit(context.Background(), "k", &RenderRequest{}); err == nil {
		t.Fatal("expected error from nilClient.Submit")
	}
	if _, err := nilClient.GetJob(context.Background(), "id"); err == nil {
		t.Fatal("expected error from nilClient.GetJob")
	}
	if _, err := nilClient.DownloadArtifact(context.Background(), "id"); err == nil {
		t.Fatal("expected error from nilClient.DownloadArtifact")
	}
	if err := nilClient.StreamEvents(context.Background(), "id", func(CloudEvent) error { return nil }); err == nil {
		t.Fatal("expected error from nilClient.StreamEvents")
	}

	emptyClient := NewClient("", "t1", WithRole("reader"))
	if _, err := emptyClient.Submit(context.Background(), "k", &RenderRequest{}); err == nil {
		t.Fatal("expected error for empty baseURL")
	}

	c := NewClient("http://127.0.0.1:1", "t1")
	if _, err := c.Submit(context.Background(), "k", nil); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("expected ErrInvalidSchema for nil req, got %v", err)
	}
	if _, err := c.GetJob(context.Background(), "  "); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("expected ErrInvalidSchema for empty jobID, got %v", err)
	}
	if _, err := c.DownloadArtifact(context.Background(), ""); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("expected ErrInvalidSchema for empty jobID, got %v", err)
	}
	if err := c.StreamEvents(context.Background(), "id", nil); err == nil {
		t.Fatal("expected error for nil onEvent")
	}

	// ClientError Error() and Unwrap() mapping.
	errCases := []struct {
		err  *ClientError
		want error
	}{
		{&ClientError{StatusCode: 400, Envelope: ErrorEnvelope{Code: ErrorCodeValidationFailed, Message: "bad"}}, ErrInvalidSchema},
		{&ClientError{StatusCode: 401, Envelope: ErrorEnvelope{Code: ErrorCodeUnauthorized, Message: "no auth"}}, ErrUnauthorized},
		{&ClientError{StatusCode: 403, Envelope: ErrorEnvelope{Code: ErrorCodeForbidden, Message: "denied"}}, ErrForbidden},
		{&ClientError{StatusCode: 404, Envelope: ErrorEnvelope{Code: ErrorCodeNotFound, Message: "missing"}}, ErrNotFound},
		{&ClientError{StatusCode: 409, Envelope: ErrorEnvelope{Code: ErrorCodeConflict, Message: "dup"}}, ErrIdempotencyConflict},
		{&ClientError{StatusCode: 503, Envelope: ErrorEnvelope{Code: ErrorCodeProviderUnavailable, Message: "down"}}, ErrCircuitOpen},
		{&ClientError{StatusCode: 422, RawBody: "unprocessable"}, ErrInvalidSchema},
		{&ClientError{StatusCode: 401}, ErrUnauthorized},
		{&ClientError{StatusCode: 403}, ErrForbidden},
		{&ClientError{StatusCode: 404}, ErrNotFound},
		{&ClientError{StatusCode: 409}, ErrIdempotencyConflict},
		{&ClientError{StatusCode: 503}, ErrCircuitOpen},
	}
	for _, tc := range errCases {
		if tc.err.Error() == "" {
			t.Fatalf("expected non-empty Error() string for %+v", tc.err)
		}
		if !errors.Is(tc.err, tc.want) {
			t.Fatalf("expected %+v to unwrap to %v", tc.err, tc.want)
		}
	}

	// SSE parser: comments, multi-line JSON data, missing type/id fallback, EOF dispatch.
	ssePayload := ": keep-alive comment\n" +
		"event: " + EventTypeV1 + "\n" +
		"id: evt-1\n" +
		"data: {\"specversion\":\"1.0\",\n" +
		"data: \"subject\":\"job-1\",\"status\":\"completed\",\"progress\":100}\n\n" +
		"data: {\"specversion\":\"1.0\",\"subject\":\"job-1\",\"status\":\"failed\"}"

	var parsed []CloudEvent
	if err := readSSEStream(context.Background(), strings.NewReader(ssePayload), func(evt CloudEvent) error {
		parsed = append(parsed, evt)
		return nil
	}); err != nil {
		t.Fatalf("readSSEStream failed: %v", err)
	}
	if len(parsed) != 2 {
		t.Fatalf("expected 2 parsed SSE events, got %d", len(parsed))
	}
	if parsed[0].ID != "evt-1" || parsed[0].Type != EventTypeV1 || parsed[0].Status != StatusCompleted {
		t.Fatalf("unexpected first parsed event: %+v", parsed[0])
	}
	if parsed[1].Type != EventTypeV1 || parsed[1].Status != StatusFailed {
		t.Fatalf("unexpected second parsed event: %+v", parsed[1])
	}
}

func TestStateStore_DurablePersistenceAndTamperDetection(t *testing.T) {
	t.Parallel()

	statePath := filepath.Join(t.TempDir(), "state.json")
	store1, err := NewStateStore(statePath)
	if err != nil {
		t.Fatalf("NewStateStore(initial) failed: %v", err)
	}

	now := time.Date(2026, 12, 14, 3, 0, 0, 0, time.UTC)
	payload := []byte(`{"schema_version":"2026-01-v2","pdf_profile":"PDF/A-2b","source_type":"html","html":"<p>durable</p>"}`)
	payload, _ = json.Marshal(json.RawMessage(payload))
	payloadSum := sha256.Sum256(payload)
	payloadHex := hex.EncodeToString(payloadSum[:])

	rec := &StateRecord{
		ID:             "job-durable-1",
		TenantID:       "tenant-durable",
		IdempotencyKey: "idem-durable-1",
		Status:         StatusPending,
		PayloadJSON:    json.RawMessage(payload),
		PayloadSHA256:  payloadHex,
		PDFProfile:     PDFProfilePDFA2b,
		CorrelationID:  "corr-durable",
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	rec.AuditChecksum = ComputeAuditChecksum(rec)
	if err := TransitionState(rec, StatusValidated, "validated", now); err != nil {
		t.Fatalf("TransitionState validated failed: %v", err)
	}

	reserved, replayed, err := store1.Reserve(rec)
	if err != nil || replayed {
		t.Fatalf("Reserve failed: replayed=%v err=%v", replayed, err)
	}

	pdfBytes := buildDeterministicBaselinePDFA2b(&RenderRequest{SourceType: "html", HTML: "<p>durable</p>"}, reserved.ID)
	pdfSum := sha256.Sum256(pdfBytes)
	reserved.PDFBase64 = base64.StdEncoding.EncodeToString(pdfBytes)
	reserved.PDFSHA256 = hex.EncodeToString(pdfSum[:])
	reserved.PDFBytes = len(pdfBytes)

	if err := TransitionState(reserved, StatusRendering, "rendering", now); err != nil {
		t.Fatalf("TransitionState rendering failed: %v", err)
	}
	if err := TransitionState(reserved, StatusRemediating, "remediating", now); err != nil {
		t.Fatalf("TransitionState remediating failed: %v", err)
	}
	if err := TransitionState(reserved, StatusCompleted, "completed", now); err != nil {
		t.Fatalf("TransitionState completed failed: %v", err)
	}
	if err := store1.Update(reserved); err != nil {
		t.Fatalf("Update failed: %v", err)
	}

	// Verify table name persisted on disk.
	rawFile, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state.json failed: %v", err)
	}
	if !bytes.Contains(rawFile, []byte(TableNameState)) {
		t.Fatalf("expected persisted state.json to include table %q", TableNameState)
	}

	// Reload into a fresh StateStore and verify job + idempotency + audit chain survive restart.
	store2, err := NewStateStore(statePath)
	if err != nil {
		t.Fatalf("NewStateStore(reload) failed: %v", err)
	}
	if store2.Count() != 1 {
		t.Fatalf("expected Count()=1 after reload, got %d", store2.Count())
	}
	reloaded, err := store2.Get("tenant-durable", reserved.ID)
	if err != nil {
		t.Fatalf("Get after reload failed: %v", err)
	}
	if reloaded.AuditChecksum != reserved.AuditChecksum || reloaded.Status != StatusCompleted {
		t.Fatalf("reloaded record mismatch: got %+v", reloaded)
	}
	if err := VerifyAuditChain(reloaded); err != nil {
		t.Fatalf("VerifyAuditChain after reload failed: %v", err)
	}

	// Idempotency key survives restart.
	replayRec, wasReplayed, err := store2.Reserve(rec)
	if err != nil || !wasReplayed || replayRec.ID != reserved.ID {
		t.Fatalf("expected idempotency replay after reload, got (replayed=%v, id=%v, err=%v)", wasReplayed, replayRec, err)
	}

	// Different payload with same idempotency key after restart -> ErrIdempotencyConflict.
	conflictRec := cloneStateRecord(rec)
	conflictRec.PayloadSHA256 = strings.Repeat("9", 64)
	if _, _, err := store2.Reserve(conflictRec); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("expected ErrIdempotencyConflict after reload, got %v", err)
	}

	// Tamper with state.json (alter audit_checksum) -> rejected on load with ErrAuditChecksumMismatch.
	tampered := bytes.Replace(rawFile, []byte(reserved.AuditChecksum), []byte(strings.Repeat("0", 64)), 1)
	if err := os.WriteFile(statePath, tampered, 0o600); err != nil {
		t.Fatalf("write tampered state.json failed: %v", err)
	}
	if _, err := NewStateStore(statePath); !errors.Is(err, ErrAuditChecksumMismatch) {
		t.Fatalf("expected ErrAuditChecksumMismatch for tampered state file, got %v", err)
	}

	// Corrupted JSON -> rejected on load.
	corruptPath := filepath.Join(t.TempDir(), "corrupt.json")
	if err := os.WriteFile(corruptPath, []byte("{not-valid-json"), 0o600); err != nil {
		t.Fatalf("write corrupt.json failed: %v", err)
	}
	if _, err := NewStateStore(corruptPath); err == nil {
		t.Fatal("expected error loading corrupted JSON state file")
	}

	// Empty state file -> loads cleanly.
	emptyPath := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(emptyPath, []byte("   \n"), 0o600); err != nil {
		t.Fatalf("write empty.json failed: %v", err)
	}
	emptyStore, err := NewStateStore(emptyPath)
	if err != nil || emptyStore.Count() != 0 {
		t.Fatalf("expected clean empty store load, got count=%d err=%v", emptyStore.Count(), err)
	}
}

func TestModule_Lifecycle(t *testing.T) {
	t.Parallel()

	mod := new(Module)
	desc := mod.Descriptor()
	if desc.ID != "chromium_pdf_a_2b" {
		t.Fatalf("expected module ID chromium_pdf_a_2b, got %q", desc.ID)
	}
	if desc.New() == nil {
		t.Fatal("expected Descriptor.New() to return non-nil module")
	}

	stateFile := filepath.Join(t.TempDir(), "mod_state.json")
	fs := desc.FlagSet
	if err := fs.Set("chromium-pdf-a-2b-state-file", stateFile); err != nil {
		t.Fatalf("set state-file flag: %v", err)
	}
	if err := fs.Set("chromium-pdf-a-2b-auth-mode", AuthModeLocalRBAC); err != nil {
		t.Fatalf("set auth-mode flag: %v", err)
	}
	if err := fs.Set("chromium-pdf-a-2b-rbac-tokens", "tok-mod:tenant-mod:admin"); err != nil {
		t.Fatalf("set rbac-tokens flag: %v", err)
	}
	if err := fs.Set("chromium-pdf-a-2b-enable-fallback", "false"); err != nil {
		t.Fatalf("set enable-fallback flag: %v", err)
	}
	if err := fs.Set("chromium-pdf-a-2b-max-concurrent-jobs", "16"); err != nil {
		t.Fatalf("set max-concurrent-jobs flag: %v", err)
	}

	provider := &fakeChromiumProvider{api: &fakeChromiumAPI{}}
	gCtx := gotenberg.NewContext(
		gotenberg.ParsedFlags{FlagSet: fs},
		[]gotenberg.ModuleDescriptor{provider.Descriptor()},
	)

	if err := mod.Provision(gCtx); err != nil {
		t.Fatalf("Module.Provision failed: %v", err)
	}
	if err := mod.Validate(); err != nil {
		t.Fatalf("Module.Validate failed: %v", err)
	}

	report := mod.Report()
	if report.Name != "Chromium PDF/A-2b" || len(report.Fields) < 4 {
		t.Fatalf("unexpected Module.Report(): %+v", report)
	}

	routes, err := mod.Routes()
	if err != nil {
		t.Fatalf("Module.Routes failed: %v", err)
	}
	if len(routes) != 4 {
		t.Fatalf("expected 4 routes, got %d", len(routes))
	}

	if err := mod.Ready(context.Background()); err != nil {
		t.Fatalf("Module.Ready failed: %v", err)
	}
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := mod.Ready(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from Module.Ready, got %v", err)
	}

	// Checks pass when circuit is closed, fail with ErrCircuitOpen when open and fallback is disabled.
	checks, err := mod.Checks()
	if err != nil || len(checks) != 1 {
		t.Fatalf("expected 1 health check option, got len=%d err=%v", len(checks), err)
	}
	checker := health.NewChecker(append(checks, health.WithDisabledCache())...)
	if res := checker.Check(context.Background()); res.Status != health.StatusUp {
		t.Fatalf("expected health status up, got %+v", res)
	}

	for range DefaultCircuitFailureThreshold {
		mod.adapter.CircuitBreaker().RecordFailure()
	}
	if res := checker.Check(context.Background()); res.Status != health.StatusDown {
		t.Fatalf("expected health status down when circuit open and fallback disabled, got %+v", res)
	}

	if err := mod.Start(); err != nil {
		t.Fatalf("Module.Start failed: %v", err)
	}
	if mod.AsyncCount() != 0 {
		t.Fatalf("expected AsyncCount()=0, got %d", mod.AsyncCount())
	}
	if err := mod.Stop(context.Background()); err != nil {
		t.Fatalf("Module.Stop failed: %v", err)
	}

	// Disable routes check.
	mod.disableRoutes = true
	disabledRoutes, err := mod.Routes()
	if err != nil || disabledRoutes != nil {
		t.Fatalf("expected nil routes when disabled, got (%v, %v)", disabledRoutes, err)
	}

	// Validate error cases.
	badMod := &Module{
		authMode:          "invalid-mode",
		maxConcurrentJobs: 0,
		rbacTokensRaw:     "bad-token-entry",
	}
	if err := badMod.Validate(); err == nil {
		t.Fatal("expected Validate() error for invalid module settings")
	}

	// Provision error on malformed RBAC tokens.
	badFS := flag.NewFlagSet("bad", flag.ContinueOnError)
	badMod2 := new(Module)
	badFS.AddFlagSet(badMod2.Descriptor().FlagSet)
	_ = badFS.Set("chromium-pdf-a-2b-rbac-tokens", "not-valid")
	if err := badMod2.Provision(gotenberg.NewContext(gotenberg.ParsedFlags{FlagSet: badFS}, nil)); err == nil {
		t.Fatal("expected Provision error for malformed rbac tokens")
	}
}

func TestHardeningRegressions(t *testing.T) {
	t.Parallel()

	t.Run("fallback embeds real jobID and strips URL query secrets", func(t *testing.T) {
		t.Parallel()

		secretURL := "https://example.com/invoices/99?api_key=supersecret123&token=leaked#fragsecret"
		basePDF := buildDeterministicBaselinePDFA2b(&RenderRequest{
			SourceType: "url",
			URL:        secretURL,
			PDFProfile: PDFProfilePDFA2b,
		}, "job-real-42")
		assertValidPDFA2b(t, basePDF)
		if !bytes.Contains(basePDF, []byte("job-real-42")) {
			t.Fatalf("expected fallback PDF to embed real jobID")
		}
		for _, forbidden := range []string{"supersecret123", "leaked", "fragsecret", "api_key"} {
			if bytes.Contains(basePDF, []byte(forbidden)) {
				t.Fatalf("fallback PDF leaked URL secret %q", forbidden)
			}
		}

		// End-to-end through Service with open breaker verifies real job UUID is embedded and secrets stripped.
		backend := &fakeRenderBackend{}
		adapter := newFastTestAdapter(backend, true)
		for range DefaultCircuitFailureThreshold {
			adapter.CircuitBreaker().RecordFailure()
		}
		store, err := NewStateStore("")
		if err != nil {
			t.Fatalf("NewStateStore failed: %v", err)
		}
		svc := NewService(adapter, store, NewEventBroker(), NewAuthPolicy(AuthModePermissiveDev, nil), nil, 8)
		t.Cleanup(func() { _ = svc.Shutdown(context.Background()) })
		srv := newTestEchoServer(t, svc)

		client := NewClient(srv.URL, "tenant-fb-url", WithHTTPClient(srv.Client()))
		rec, err := client.Submit(context.Background(), "idem-fb-url", &RenderRequest{
			SourceType: "url",
			URL:        secretURL,
		})
		if err != nil {
			t.Fatalf("Submit fallback URL failed: %v", err)
		}
		if rec.Status != StatusDegradedFallback || !rec.DegradedFallbackUsed {
			t.Fatalf("expected degraded_fallback, got status=%q degraded=%v", rec.Status, rec.DegradedFallbackUsed)
		}
		artBytes, err := client.DownloadArtifact(context.Background(), rec.ID)
		if err != nil {
			t.Fatalf("DownloadArtifact failed: %v", err)
		}
		assertValidPDFA2b(t, artBytes)
		if !bytes.Contains(artBytes, []byte(rec.ID)) {
			t.Fatalf("expected service fallback PDF artifact to embed real job ID %q", rec.ID)
		}
		if bytes.Contains(artBytes, []byte("supersecret123")) || bytes.Contains(artBytes, []byte("leaked")) {
			t.Fatalf("service fallback PDF artifact leaked URL query secrets")
		}
	})

	t.Run("Client WithRole read-only sends X-Tenant-Role and gets 403 on Submit", func(t *testing.T) {
		t.Parallel()

		var capturedRoleHeader string
		spy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			capturedRoleHeader = r.Header.Get(headerTenantRole)
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(ErrorEnvelope{
				Code:    ErrorCodeForbidden,
				Message: "denied",
			})
		}))
		t.Cleanup(spy.Close)

		spyClient := NewClient(spy.URL, "tenant-ro", WithHTTPClient(spy.Client()), WithRole("read-only"))
		_, _ = spyClient.Submit(context.Background(), "idem-spy-ro", &RenderRequest{SourceType: "html", HTML: "<p>x</p>"})
		if capturedRoleHeader != "read-only" {
			t.Fatalf("expected X-Tenant-Role=read-only, got %q", capturedRoleHeader)
		}

		// End-to-end against real Service in local-rbac mode.
		backend := &fakeRenderBackend{}
		adapter := newFastTestAdapter(backend, true)
		store, err := NewStateStore("")
		if err != nil {
			t.Fatalf("NewStateStore failed: %v", err)
		}
		svc := NewService(adapter, store, NewEventBroker(), NewAuthPolicy(AuthModePermissiveDev, nil), nil, 8)
		t.Cleanup(func() { _ = svc.Shutdown(context.Background()) })
		srv := newTestEchoServer(t, svc)

		roClient := NewClient(srv.URL, "tenant-ro", WithHTTPClient(srv.Client()), WithRole("read-only"))
		_, err = roClient.Submit(context.Background(), "idem-ro-submit", &RenderRequest{SourceType: "html", HTML: "<p>x</p>"})
		var clientErr *ClientError
		if !errors.As(err, &clientErr) || clientErr.StatusCode != http.StatusForbidden || !errors.Is(err, ErrForbidden) {
			t.Fatalf("expected 403 ErrForbidden for WithRole(read-only) Submit, got %v", err)
		}
	})

	t.Run("HandleCreate returns 422 on DAG errors and 413 on oversized payload", func(t *testing.T) {
		t.Parallel()

		backend := &fakeRenderBackend{}
		adapter := newFastTestAdapter(backend, true)
		store, err := NewStateStore("")
		if err != nil {
			t.Fatalf("NewStateStore failed: %v", err)
		}
		svc := NewService(adapter, store, NewEventBroker(), NewAuthPolicy(AuthModePermissiveDev, nil), nil, 8)
		t.Cleanup(func() { _ = svc.Shutdown(context.Background()) })
		srv := newTestEchoServer(t, svc)

		// Cycle DAG -> 422 Unprocessable Entity.
		cycleBody := `{"schema_version":"2026-01-v2","pdf_profile":"PDF/A-2b","source_type":"html","html":"<p>x</p>","pipeline":[{"id":"a","op":"validate","depends_on":["b"]},{"id":"b","op":"checksum","depends_on":["a"]}]}`
		reqCycle, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+RouteBasePath, strings.NewReader(cycleBody))
		reqCycle.Header.Set("Content-Type", "application/json")
		reqCycle.Header.Set(headerTenantID, "tenant-422")
		reqCycle.Header.Set(headerIdempotencyKey, "idem-cycle-422")
		respCycle, err := srv.Client().Do(reqCycle)
		if err != nil {
			t.Fatalf("cycle POST failed: %v", err)
		}
		_ = respCycle.Body.Close()
		if respCycle.StatusCode != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422 for DAG cycle, got %d", respCycle.StatusCode)
		}

		// Too-complex DAG (> MaxPipelineNodes) -> 422 Unprocessable Entity.
		nodes := make([]PipelineNode, MaxPipelineNodes+1)
		for i := range nodes {
			nodes[i] = PipelineNode{ID: fmt.Sprintf("n%02d", i), Op: "validate"}
		}
		tooComplexBytes, _ := json.Marshal(&RenderRequest{
			SchemaVersion: SchemaVersionV2, PDFProfile: PDFProfilePDFA2b,
			SourceType: "html",
			HTML:       "<p>x</p>",
			Pipeline:   nodes,
		})
		reqComplex, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+RouteBasePath, bytes.NewReader(tooComplexBytes))
		reqComplex.Header.Set("Content-Type", "application/json")
		reqComplex.Header.Set(headerTenantID, "tenant-422")
		reqComplex.Header.Set(headerIdempotencyKey, "idem-complex-422")
		respComplex, err := srv.Client().Do(reqComplex)
		if err != nil {
			t.Fatalf("too-complex POST failed: %v", err)
		}
		_ = respComplex.Body.Close()
		if respComplex.StatusCode != http.StatusUnprocessableEntity {
			t.Fatalf("expected 422 for too-complex DAG, got %d", respComplex.StatusCode)
		}

		// Oversized payload (> MaxPayloadBytes) -> 413 Request Entity Too Large.
		oversized := bytes.Repeat([]byte("a"), MaxPayloadBytes+16)
		reqBig, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+RouteBasePath, bytes.NewReader(oversized))
		reqBig.Header.Set("Content-Type", "application/json")
		reqBig.Header.Set(headerTenantID, "tenant-413")
		reqBig.Header.Set(headerIdempotencyKey, "idem-big-413")
		respBig, err := srv.Client().Do(reqBig)
		if err != nil {
			t.Fatalf("oversized POST failed: %v", err)
		}
		_ = respBig.Body.Close()
		if respBig.StatusCode != http.StatusRequestEntityTooLarge {
			t.Fatalf("expected 413 for oversized payload, got %d", respBig.StatusCode)
		}
	})

	t.Run("HandleArtifact returns attachment Content-Disposition and X-Content-SHA256", func(t *testing.T) {
		t.Parallel()

		backend := &fakeRenderBackend{}
		adapter := newFastTestAdapter(backend, true)
		store, err := NewStateStore("")
		if err != nil {
			t.Fatalf("NewStateStore failed: %v", err)
		}
		svc := NewService(adapter, store, NewEventBroker(), NewAuthPolicy(AuthModePermissiveDev, nil), nil, 8)
		t.Cleanup(func() { _ = svc.Shutdown(context.Background()) })
		srv := newTestEchoServer(t, svc)

		client := NewClient(srv.URL, "tenant-art", WithHTTPClient(srv.Client()))
		rec, err := client.Submit(context.Background(), "idem-art-1", &RenderRequest{
			SourceType: "html",
			HTML:       "<h1>Artifact Headers</h1>",
		})
		if err != nil {
			t.Fatalf("Submit failed: %v", err)
		}

		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, fmt.Sprintf("%s%s/%s/artifact", srv.URL, RouteBasePath, rec.ID), nil)
		req.Header.Set(headerTenantID, "tenant-art")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("GET artifact failed: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()

		wantDisp := fmt.Sprintf(`attachment; filename="%s.pdf"`, rec.ID)
		if gotDisp := resp.Header.Get("Content-Disposition"); gotDisp != wantDisp {
			t.Fatalf("expected Content-Disposition %q, got %q", wantDisp, gotDisp)
		}
		sum := sha256.Sum256(body)
		wantSHA := hex.EncodeToString(sum[:])
		if gotSHA := resp.Header.Get(headerContentSHA256); gotSHA != wantSHA || gotSHA != rec.PDFSHA256 {
			t.Fatalf("expected X-Content-SHA256 %q (rec=%q), got %q", wantSHA, rec.PDFSHA256, gotSHA)
		}
	})

	t.Run("context.Canceled does not trip circuit breaker", func(t *testing.T) {
		t.Parallel()

		backend := &fakeRenderBackend{
			renderFn: func(ctx context.Context, _ *slog.Logger, _ *RenderRequest) ([]byte, error) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return nil, context.Canceled
			},
		}
		adapter := newFastTestAdapter(backend, false)

		for range DefaultCircuitFailureThreshold + 2 {
			canceledCtx, cancel := context.WithCancel(context.Background())
			cancel()
			_, _, err := adapter.RenderForJob(canceledCtx, "job-canceled", &RenderRequest{SourceType: "html", HTML: "<p>c</p>"}, "corr-c")
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled, got %v", err)
			}
		}

		snap := adapter.CircuitBreaker().Snapshot()
		if snap.State != CircuitStateClosed || snap.ConsecutiveFailures != 0 {
			t.Fatalf("expected circuit breaker closed with 0 failures after context.Canceled, got %+v", snap)
		}
	})

	t.Run("Last-Event-ID skips already-delivered events on SSE replay", func(t *testing.T) {
		t.Parallel()

		backend := &fakeRenderBackend{}
		adapter := newFastTestAdapter(backend, true)
		store, err := NewStateStore("")
		if err != nil {
			t.Fatalf("NewStateStore failed: %v", err)
		}
		svc := NewService(adapter, store, NewEventBroker(), NewAuthPolicy(AuthModePermissiveDev, nil), nil, 8)
		t.Cleanup(func() { _ = svc.Shutdown(context.Background()) })
		srv := newTestEchoServer(t, svc)

		client := NewClient(srv.URL, "tenant-sse-resume", WithHTTPClient(srv.Client()))
		rec, err := client.Submit(context.Background(), "idem-sse-resume", &RenderRequest{
			SourceType: "html",
			HTML:       "<h1>SSE Resume</h1>",
		})
		if err != nil {
			t.Fatalf("Submit failed: %v", err)
		}

		var allEvents []CloudEvent
		if err := client.StreamEvents(context.Background(), rec.ID, func(evt CloudEvent) error {
			allEvents = append(allEvents, evt)
			return nil
		}); err != nil {
			t.Fatalf("initial StreamEvents failed: %v", err)
		}
		if len(allEvents) < 3 {
			t.Fatalf("expected at least 3 events in replay history, got %d", len(allEvents))
		}

		// Reconnect with Last-Event-ID set to the 2nd event; should receive only subsequent events.
		lastSeenID := allEvents[1].ID
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, fmt.Sprintf("%s%s/%s/events", srv.URL, RouteBasePath, rec.ID), nil)
		req.Header.Set(headerTenantID, "tenant-sse-resume")
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set(headerLastEventID, lastSeenID)

		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("resumed SSE GET failed: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()

		var resumed []CloudEvent
		if err := readSSEStream(context.Background(), bufio.NewReader(resp.Body), func(evt CloudEvent) error {
			resumed = append(resumed, evt)
			return nil
		}); err != nil {
			t.Fatalf("readSSEStream on resumed SSE failed: %v", err)
		}

		wantRemaining := allEvents[2:]
		if len(resumed) != len(wantRemaining) {
			t.Fatalf("expected %d remaining events after Last-Event-ID %q, got %d", len(wantRemaining), lastSeenID, len(resumed))
		}
		for i := range wantRemaining {
			if resumed[i].ID != wantRemaining[i].ID {
				t.Fatalf("resumed event %d: expected ID %q, got %q", i, wantRemaining[i].ID, resumed[i].ID)
			}
		}
	})

	t.Run("ResilientAdapter SyncTimeout returns DefaultSyncTimeout", func(t *testing.T) {
		t.Parallel()

		var nilAdapter *ResilientAdapter
		if got := nilAdapter.SyncTimeout(); got != DefaultSyncTimeout {
			t.Fatalf("nil adapter SyncTimeout() = %v, want %v", got, DefaultSyncTimeout)
		}
		adapter := NewResilientAdapter(&fakeRenderBackend{}, nil, DefaultResilientAdapterConfig())
		if got := adapter.SyncTimeout(); got != DefaultSyncTimeout {
			t.Fatalf("SyncTimeout() = %v, want %v", got, DefaultSyncTimeout)
		}
		if DefaultSyncTimeout != 5000*time.Millisecond {
			t.Fatalf("DefaultSyncTimeout = %v, want 5000ms", DefaultSyncTimeout)
		}
	})

	t.Run("idempotent replay of failed 503 job returns 503 OWN01_PROVIDER_UNAVAILABLE", func(t *testing.T) {
		t.Parallel()

		backend := &fakeRenderBackend{
			renderFn: func(_ context.Context, _ *slog.Logger, _ *RenderRequest) ([]byte, error) {
				return nil, errors.New("permanent provider outage")
			},
		}
		adapter := newFastTestAdapter(backend, false)
		store, err := NewStateStore("")
		if err != nil {
			t.Fatalf("NewStateStore failed: %v", err)
		}
		svc := NewService(adapter, store, NewEventBroker(), NewAuthPolicy(AuthModePermissiveDev, nil), nil, 8)
		t.Cleanup(func() { _ = svc.Shutdown(context.Background()) })
		srv := newTestEchoServer(t, svc)

		body := `{"schema_version":"2026-01-v2","pdf_profile":"PDF/A-2b","source_type":"html","html":"<p>will fail</p>"}`
		doPost := func() (*http.Response, ErrorEnvelope) {
			req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+RouteBasePath, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(headerTenantID, "tenant-503-replay")
			req.Header.Set(headerIdempotencyKey, "idem-503-replay")
			resp, doErr := srv.Client().Do(req)
			if doErr != nil {
				t.Fatalf("POST failed: %v", doErr)
			}
			var env ErrorEnvelope
			_ = json.NewDecoder(resp.Body).Decode(&env)
			_ = resp.Body.Close()
			return resp, env
		}

		resp1, env1 := doPost()
		if resp1.StatusCode != http.StatusServiceUnavailable || env1.Code != ErrorCodeProviderUnavailable {
			t.Fatalf("first failed submit: expected 503/%s, got %d/%s", ErrorCodeProviderUnavailable, resp1.StatusCode, env1.Code)
		}
		callsAfterFirst := backend.renderCalls.Load()

		resp2, env2 := doPost()
		if resp2.StatusCode != http.StatusServiceUnavailable || env2.Code != ErrorCodeProviderUnavailable {
			t.Fatalf("replayed failed submit: expected 503/%s (not 200), got %d/%s", ErrorCodeProviderUnavailable, resp2.StatusCode, env2.Code)
		}
		if backend.renderCalls.Load() != callsAfterFirst {
			t.Fatalf("expected failed replay not to re-invoke backend: got %d vs %d", backend.renderCalls.Load(), callsAfterFirst)
		}
	})

	t.Run("HandleEvents on reloaded terminal job emits terminal CloudEvent without hanging", func(t *testing.T) {
		t.Parallel()

		statePath := filepath.Join(t.TempDir(), "reloaded_sse.json")
		store1, err := NewStateStore(statePath)
		if err != nil {
			t.Fatalf("NewStateStore(1) failed: %v", err)
		}
		svc1 := NewService(newFastTestAdapter(&fakeRenderBackend{}, true), store1, NewEventBroker(), NewAuthPolicy(AuthModePermissiveDev, nil), nil, 8)
		t.Cleanup(func() { _ = svc1.Shutdown(context.Background()) })
		srv1 := newTestEchoServer(t, svc1)

		c1 := NewClient(srv1.URL, "tenant-reload-sse", WithHTTPClient(srv1.Client()))
		rec, err := c1.Submit(context.Background(), "idem-reload-sse", &RenderRequest{
			SourceType: "html",
			HTML:       "<h1>Persisted Terminal</h1>",
		})
		if err != nil {
			t.Fatalf("initial Submit failed: %v", err)
		}

		// Reload into a fresh StateStore and a brand-new empty EventBroker.
		store2, err := NewStateStore(statePath)
		if err != nil {
			t.Fatalf("NewStateStore(2) failed: %v", err)
		}
		svc2 := NewService(newFastTestAdapter(&fakeRenderBackend{}, true), store2, NewEventBroker(), NewAuthPolicy(AuthModePermissiveDev, nil), nil, 8)
		t.Cleanup(func() { _ = svc2.Shutdown(context.Background()) })
		srv2 := newTestEchoServer(t, svc2)

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		c2 := NewClient(srv2.URL, "tenant-reload-sse", WithHTTPClient(srv2.Client()))
		var events []CloudEvent
		if err := c2.StreamEvents(ctx, rec.ID, func(evt CloudEvent) error {
			events = append(events, evt)
			return nil
		}); err != nil {
			t.Fatalf("StreamEvents on reloaded terminal job failed: %v", err)
		}
		if len(events) != 1 || events[0].Status != StatusCompleted || events[0].Progress != 100 || events[0].Subject != rec.ID {
			t.Fatalf("expected 1 synthesized terminal CloudEvent, got %+v", events)
		}
	})

	t.Run("canonical JSON idempotency hashing replays on different whitespace and key order", func(t *testing.T) {
		t.Parallel()

		backend := &fakeRenderBackend{}
		adapter := newFastTestAdapter(backend, true)
		store, err := NewStateStore("")
		if err != nil {
			t.Fatalf("NewStateStore failed: %v", err)
		}
		svc := NewService(adapter, store, NewEventBroker(), NewAuthPolicy(AuthModePermissiveDev, nil), nil, 8)
		t.Cleanup(func() { _ = svc.Shutdown(context.Background()) })
		srv := newTestEchoServer(t, svc)

		jsonA := `{"schema_version":"2026-01-v2","pdf_profile":"PDF/A-2b","source_type":"html","html":"<p>canonical</p>","metadata":{"b":"2","a":"1"}}`
		jsonB := "{\n  \"metadata\": { \"a\": \"1\", \"b\": \"2\" },\n  \"html\": \"<p>canonical</p>\",\n  \"schema_version\":\"2026-01-v2\", \"pdf_profile\":\"PDF/A-2b\", \"source_type\": \"html\"\n}"

		postJSON := func(body string) (*http.Response, StateRecord) {
			req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+RouteBasePath, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(headerTenantID, "tenant-canon")
			req.Header.Set(headerIdempotencyKey, "idem-canon-1")
			resp, doErr := srv.Client().Do(req)
			if doErr != nil {
				t.Fatalf("POST failed: %v", doErr)
			}
			var r StateRecord
			_ = json.NewDecoder(resp.Body).Decode(&r)
			_ = resp.Body.Close()
			return resp, r
		}

		respA, recA := postJSON(jsonA)
		if respA.StatusCode != http.StatusOK || respA.Header.Get(headerIdempotencyReplayed) != "false" {
			t.Fatalf("first canonical POST failed: status=%d replayed=%q", respA.StatusCode, respA.Header.Get(headerIdempotencyReplayed))
		}

		respB, recB := postJSON(jsonB)
		if respB.StatusCode != http.StatusOK || respB.Header.Get(headerIdempotencyReplayed) != "true" {
			t.Fatalf("second equivalent canonical POST expected 200 replayed=true, got status=%d replayed=%q", respB.StatusCode, respB.Header.Get(headerIdempotencyReplayed))
		}
		if recB.ID != recA.ID {
			t.Fatalf("expected same job ID on canonical replay, got %q vs %q", recB.ID, recA.ID)
		}
		if backend.renderCalls.Load() != 1 {
			t.Fatalf("expected backend called once for canonical replay, got %d", backend.renderCalls.Load())
		}
	})
}

func TestBoundedRetentionAndHelpers(t *testing.T) {
	t.Parallel()

	t.Run("StateStore Delete and nil guards", func(t *testing.T) {
		t.Parallel()

		store, err := NewStateStore("")
		if err != nil {
			t.Fatalf("NewStateStore failed: %v", err)
		}
		if _, _, err := store.Reserve(nil); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("expected ErrInvalidSchema on Reserve(nil), got %v", err)
		}
		if err := store.Update(nil); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("expected ErrInvalidSchema on Update(nil), got %v", err)
		}
		if err := store.Update(&StateRecord{ID: "missing"}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound on Update(missing), got %v", err)
		}

		now := time.Now().UTC()
		rec := &StateRecord{
			ID:             "job-del-1",
			TenantID:       "tenant-del",
			IdempotencyKey: "idem-del-1",
			Status:         StatusPending,
			PayloadSHA256:  strings.Repeat("a", 64),
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		rec.AuditChecksum = ComputeAuditChecksum(rec)
		if _, _, err := store.Reserve(rec); err != nil {
			t.Fatalf("Reserve failed: %v", err)
		}
		store.Delete("job-del-1")
		store.Delete("nonexistent")
		if store.Count() != 0 {
			t.Fatalf("expected Count()=0 after Delete, got %d", store.Count())
		}
		if _, err := store.Get("tenant-del", "job-del-1"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("expected ErrNotFound after Delete, got %v", err)
		}
	})

	t.Run("cloneRenderRequest deep copies pipeline and metadata", func(t *testing.T) {
		t.Parallel()

		if cloneRenderRequest(nil) != nil {
			t.Fatal("expected nil for cloneRenderRequest(nil)")
		}
		orig := &RenderRequest{
			SourceType: "html",
			HTML:       "<p>hi</p>",
			Metadata:   map[string]string{"k": "v"},
			Pipeline: []PipelineNode{
				{ID: "n1", Op: "validate", DependsOn: []string{"d0"}, Params: map[string]any{"p": 1}},
			},
		}
		cp := cloneRenderRequest(orig)
		cp.Metadata["k"] = "mutated"
		cp.Pipeline[0].DependsOn[0] = "mutated"
		cp.Pipeline[0].Params["p"] = 2

		if orig.Metadata["k"] != "v" || orig.Pipeline[0].DependsOn[0] != "d0" || orig.Pipeline[0].Params["p"] != 1 {
			t.Fatalf("cloneRenderRequest did not deep copy: orig=%+v", orig)
		}
	})

	t.Run("adapter helpers ProviderUnavailableError sleepWithContext and defaults", func(t *testing.T) {
		t.Parallel()

		cause := errors.New("root cause")
		pe := &ProviderUnavailableError{
			envelope: ErrorEnvelope{Code: ErrorCodeProviderUnavailable, Message: "down", Retryable: true},
			cause:    cause,
		}
		if !errors.Is(pe, cause) || !strings.Contains(pe.Error(), "root cause") {
			t.Fatalf("unexpected ProviderUnavailableError: %v", pe)
		}
		peNoCause := &ProviderUnavailableError{
			envelope: ErrorEnvelope{Code: ErrorCodeProviderUnavailable, Message: "down"},
		}
		if !strings.Contains(peNoCause.Error(), ErrorCodeProviderUnavailable) {
			t.Fatalf("unexpected ProviderUnavailableError without cause: %v", peNoCause)
		}

		// Zero config applies all SES-2 defaults.
		a := NewResilientAdapter(nil, nil, ResilientAdapterConfig{})
		if err := a.HealthCheck(context.Background()); !errors.Is(err, ErrCircuitOpen) {
			t.Fatalf("expected ErrCircuitOpen for nil backend HealthCheck, got %v", err)
		}

		if err := sleepWithContext(context.Background(), time.Millisecond); err != nil {
			t.Fatalf("sleepWithContext failed: %v", err)
		}
		cCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := sleepWithContext(cCtx, time.Second); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from sleepWithContext, got %v", err)
		}
	})

	t.Run("escapeXMLText and parseClientError edge cases", func(t *testing.T) {
		t.Parallel()

		escaped := escapeXMLText("a&b<c>d\"e'f\x01")
		if escaped != "a&amp;b&lt;c&gt;d&quot;e&apos;f " {
			t.Fatalf("unexpected escapeXMLText output: %q", escaped)
		}

		wrappedResp := &http.Response{
			StatusCode: http.StatusForbidden,
			Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"OWN01_FORBIDDEN","message":"no access"}}`)),
		}
		err := parseClientError(wrappedResp)
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("expected ErrForbidden for wrapped error envelope, got %v", err)
		}

		emptyResp := &http.Response{
			StatusCode: http.StatusInternalServerError,
			Body:       io.NopCloser(strings.NewReader("")),
		}
		if parseClientError(emptyResp).Error() == "" {
			t.Fatal("expected non-empty error string for empty error body")
		}
	})
}
