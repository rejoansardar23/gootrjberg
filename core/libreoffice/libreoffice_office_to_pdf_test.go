package libreoffice

import (
	"archive/zip"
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
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexliesenfeld/health"
	"github.com/labstack/echo/v5"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/gotenberg"
	libreofficeapi "github.com/rejoansardar23/gootrjberg/v9/pkg/modules/libreoffice/api"
)

// TestMain initializes telemetry once for the core/libreoffice test suite.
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
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_ = shutdown(ctx)
	cancel()
	os.Exit(code)
}

type stubBackend struct {
	convertFn   func(ctx context.Context, logger *slog.Logger, req *ConvertRequest) ([]byte, error)
	healthFn    func(ctx context.Context) error
	calls       atomic.Int64
	inFlight    atomic.Int64
	maxInFlight atomic.Int64
}

func (b *stubBackend) ConvertToPDF(ctx context.Context, logger *slog.Logger, req *ConvertRequest) ([]byte, error) {
	b.calls.Add(1)
	cur := b.inFlight.Add(1)
	defer b.inFlight.Add(-1)

	for {
		prev := b.maxInFlight.Load()
		if cur <= prev || b.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}

	if b.convertFn != nil {
		return b.convertFn(ctx, logger, req)
	}
	return GenerateDeterministicFallbackPDF(ctx, req, "stub-pdf")
}

func (b *stubBackend) HealthCheck(ctx context.Context) error {
	if b.healthFn != nil {
		return b.healthFn(ctx)
	}
	return nil
}

type testZIPItem struct {
	name      string
	content   []byte
	encrypted bool
	symlink   bool
	method    uint16
}

func buildTestZIP(t *testing.T, items []testZIPItem) string {
	t.Helper()
	zipPath := filepath.Join(t.TempDir(), "bundle.zip")
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatalf("create zip file: %v", err)
	}

	zw := zip.NewWriter(f)
	for _, item := range items {
		hdr := &zip.FileHeader{
			Name:   item.name,
			Method: item.method,
		}
		if hdr.Method == 0 {
			hdr.Method = zip.Deflate
		}
		if item.encrypted {
			hdr.Flags |= 0x1
		}
		if item.symlink {
			hdr.SetMode(os.ModeSymlink | 0o777)
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatalf("create zip header %q: %v", item.name, err)
		}
		if _, err := w.Write(item.content); err != nil {
			t.Fatalf("write zip entry %q: %v", item.name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip writer: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close zip file: %v", err)
	}
	return zipPath
}

type testServiceStack struct {
	store   *StateStore
	adapter *ResilientAdapter
	bp      *BackpressureController
	cache   *DeterministicCache
	broker  *EventBroker
	auth    *AuthPolicy
	service *Service
	echo    *echo.Echo
	server  *httptest.Server
}

func newTestServiceStack(
	t *testing.T,
	backend ConversionBackend,
	authMode string,
	rawTokens string,
	stateFile string,
	enableFallback bool,
	maxWorkers int,
	maxQueue int,
) *testServiceStack {
	t.Helper()
	logger := slog.New(slog.DiscardHandler)

	store, err := NewStateStore(stateFile, 5000)
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}
	auth, err := NewAuthPolicy(authMode, rawTokens)
	if err != nil {
		t.Fatalf("NewAuthPolicy: %v", err)
	}
	adapter := NewResilientAdapter(backend, logger, AdapterConfig{
		ConnectTimeout:   200 * time.Millisecond,
		SyncTimeout:      2 * time.Second,
		MediaPDFTimeout:  5 * time.Second,
		MaxRetries:       1,
		EnableFallback:   enableFallback,
		ProbeInterval:    50 * time.Millisecond,
		FailureThreshold: 5,
		FailureWindow:    30 * time.Second,
	})
	if maxWorkers <= 0 {
		maxWorkers = 8
	}
	if maxQueue < 0 {
		maxQueue = 32
	}
	bp := NewBackpressureController(1, maxWorkers, maxQueue, defaultTargetLatency)
	cache := NewDeterministicCache(512, 32<<20)
	broker := NewEventBroker(5000)

	svc, err := NewService(ServiceConfig{
		Store:        store,
		Adapter:      adapter,
		Backpressure: bp,
		Cache:        cache,
		Broker:       broker,
		Auth:         auth,
		Logger:       logger,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	e := echo.New()
	e.POST(routeBasePath, svc.HandleCreate)
	e.GET(routeBasePath+"/:id", svc.HandleGet)
	e.GET(routeBasePath+"/:id/events", svc.HandleEvents)
	e.GET(routeBasePath+"/:id/artifact", svc.HandleArtifact)

	srv := httptest.NewServer(e)

	t.Cleanup(func() {
		srv.Close()
		svc.Close()
		adapter.Close()
	})

	return &testServiceStack{
		store:   store,
		adapter: adapter,
		bp:      bp,
		cache:   cache,
		broker:  broker,
		auth:    auth,
		service: svc,
		echo:    e,
		server:  srv,
	}
}

func makeValidDoc(name, content string) DocumentInput {
	return DocumentInput{
		Filename:      name,
		ContentType:   "application/octet-stream",
		ContentBase64: base64.StdEncoding.EncodeToString([]byte(content)),
	}
}

type mockProviderModule struct {
	libreofficeapi.ProviderMock
}

func (m *mockProviderModule) Descriptor() gotenberg.ModuleDescriptor {
	return gotenberg.ModuleDescriptor{
		ID:  "mock_libreoffice_provider",
		New: func() gotenberg.Module { return m },
	}
}

var (
	_ gotenberg.Module        = (*mockProviderModule)(nil)
	_ libreofficeapi.Provider = (*mockProviderModule)(nil)
)

// TestNormalizeAndValidate verifies schema defaults and validation rules.
func TestNormalizeAndValidate(t *testing.T) {
	t.Parallel()

	t.Run("nil request rejected", func(t *testing.T) {
		t.Parallel()
		var req *ConvertRequest
		if err := req.NormalizeAndValidate(); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("expected ErrInvalidSchema, got %v", err)
		}
	})

	t.Run("defaults applied for schema version and pdf profile", func(t *testing.T) {
		t.Parallel()
		req := &ConvertRequest{
			Documents: []DocumentInput{makeValidDoc("  report.docx  ", "hello")},
		}
		if err := req.NormalizeAndValidate(); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if req.SchemaVersion != SchemaVersionV2 {
			t.Fatalf("expected default schema %q, got %q", SchemaVersionV2, req.SchemaVersion)
		}
		if req.Options.PDFProfile != DefaultPDFProfile {
			t.Fatalf("expected default profile %q, got %q", DefaultPDFProfile, req.Options.PDFProfile)
		}
		if req.Documents[0].Filename != "report.docx" {
			t.Fatalf("expected trimmed filename report.docx, got %q", req.Documents[0].Filename)
		}
	})

	t.Run("macro extensions blocked by default and allowed when enabled", func(t *testing.T) {
		t.Parallel()
		macros := []string{".docm", ".xlsm", ".pptm", ".dotm", ".xltm", ".potm", ".xlam", ".ppam"}
		for _, ext := range macros {
			req := &ConvertRequest{
				Documents: []DocumentInput{makeValidDoc("file"+ext, "macro payload")},
			}
			if err := req.NormalizeAndValidate(); !errors.Is(err, ErrMacroBlocked) {
				t.Fatalf("ext %s: expected ErrMacroBlocked, got %v", ext, err)
			}

			reqAllow := &ConvertRequest{
				Options:   ConvertOptions{AllowMacros: true},
				Documents: []DocumentInput{makeValidDoc("file"+ext, "macro payload")},
			}
			if err := reqAllow.NormalizeAndValidate(); err != nil {
				t.Fatalf("ext %s with AllowMacros=true: unexpected error: %v", ext, err)
			}
		}
	})

	tooManyDocs := make([]DocumentInput, MaxBatchDocuments+1)
	for i := range tooManyDocs {
		tooManyDocs[i] = makeValidDoc(fmt.Sprintf("doc-%d.docx", i), "x")
	}

	tooManyMeta := make(map[string]string, maxMetadataKeys+1)
	for i := range maxMetadataKeys + 1 {
		tooManyMeta[fmt.Sprintf("k%d", i)] = "v"
	}

	oversizedBase64 := base64.StdEncoding.EncodeToString(make([]byte, MaxDocumentBytes+1))

	cases := []struct {
		name    string
		req     ConvertRequest
		wantErr error
	}{
		{
			name: "unsupported schema version",
			req: ConvertRequest{
				SchemaVersion: "2025-01-v1",
				Documents:     []DocumentInput{makeValidDoc("a.docx", "x")},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "unsupported pdf profile",
			req: ConvertRequest{
				Options:   ConvertOptions{PDFProfile: "PDF/X-4"},
				Documents: []DocumentInput{makeValidDoc("a.docx", "x")},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "pdfa4 with pdfua rejected",
			req: ConvertRequest{
				Options:   ConvertOptions{PDFProfile: "PDF/A-4", PDFUA: true},
				Documents: []DocumentInput{makeValidDoc("a.docx", "x")},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name:    "empty documents rejected",
			req:     ConvertRequest{},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "exceeds max batch documents",
			req: ConvertRequest{
				Documents: tooManyDocs,
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "unsupported extension",
			req: ConvertRequest{
				Documents: []DocumentInput{makeValidDoc("script.exe", "mz")},
			},
			wantErr: ErrUnsupportedFormat,
		},
		{
			name: "missing extension",
			req: ConvertRequest{
				Documents: []DocumentInput{makeValidDoc("README", "hello")},
			},
			wantErr: ErrUnsupportedFormat,
		},
		{
			name: "invalid base64",
			req: ConvertRequest{
				Documents: []DocumentInput{{Filename: "a.docx", ContentBase64: "%%%not-base64%%%"}},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "empty base64",
			req: ConvertRequest{
				Documents: []DocumentInput{{Filename: "a.docx", ContentBase64: "   "}},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "oversized document",
			req: ConvertRequest{
				Documents: []DocumentInput{{Filename: "big.docx", ContentBase64: oversizedBase64}},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "paper width without height",
			req: ConvertRequest{
				Options:   ConvertOptions{PaperWidth: 8.5},
				Documents: []DocumentInput{makeValidDoc("a.docx", "x")},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "paper height without width",
			req: ConvertRequest{
				Options:   ConvertOptions{PaperHeight: 11.0},
				Documents: []DocumentInput{makeValidDoc("a.docx", "x")},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "negative paper dimensions",
			req: ConvertRequest{
				Options:   ConvertOptions{PaperWidth: -1, PaperHeight: 11},
				Documents: []DocumentInput{makeValidDoc("a.docx", "x")},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "excessive paper dimensions",
			req: ConvertRequest{
				Options:   ConvertOptions{PaperWidth: 201, PaperHeight: 11},
				Documents: []DocumentInput{makeValidDoc("a.docx", "x")},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "nan paper width",
			req: ConvertRequest{
				Options:   ConvertOptions{PaperWidth: math.NaN(), PaperHeight: 11},
				Documents: []DocumentInput{makeValidDoc("a.docx", "x")},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "inf paper height",
			req: ConvertRequest{
				Options:   ConvertOptions{PaperWidth: 8.5, PaperHeight: math.Inf(1)},
				Documents: []DocumentInput{makeValidDoc("a.docx", "x")},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "negative quality",
			req: ConvertRequest{
				Options:   ConvertOptions{Quality: -1},
				Documents: []DocumentInput{makeValidDoc("a.docx", "x")},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "quality above 100",
			req: ConvertRequest{
				Options:   ConvertOptions{Quality: 101},
				Documents: []DocumentInput{makeValidDoc("a.docx", "x")},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "page ranges with control char",
			req: ConvertRequest{
				Options:   ConvertOptions{PageRanges: "1-2\n3"},
				Documents: []DocumentInput{makeValidDoc("a.docx", "x")},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "locale too long",
			req: ConvertRequest{
				Options:   ConvertOptions{Locale: strings.Repeat("a", maxLocaleLen+1)},
				Documents: []DocumentInput{makeValidDoc("a.docx", "x")},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "metadata exceeds key limit",
			req: ConvertRequest{
				Metadata:  tooManyMeta,
				Documents: []DocumentInput{makeValidDoc("a.docx", "x")},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "metadata empty key",
			req: ConvertRequest{
				Metadata:  map[string]string{"": "val"},
				Documents: []DocumentInput{makeValidDoc("a.docx", "x")},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "metadata value too long",
			req: ConvertRequest{
				Metadata:  map[string]string{"k": strings.Repeat("v", maxMetadataValueLen+1)},
				Documents: []DocumentInput{makeValidDoc("a.docx", "x")},
			},
			wantErr: ErrInvalidSchema,
		},
		{
			name: "valid complete request",
			req: ConvertRequest{
				SchemaVersion: SchemaVersionV2,
				Options: ConvertOptions{
					PDFProfile:  "PDF/A-3b",
					PDFUA:       true,
					PaperWidth:  8.5,
					PaperHeight: 11.0,
					Quality:     95,
					PageRanges:  "1-3",
					Locale:      "en-US",
				},
				Metadata:  map[string]string{"dept": "finance"},
				Documents: []DocumentInput{makeValidDoc("invoice.xlsx", "sheet")},
			},
			wantErr: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := tc.req
			err := req.NormalizeAndValidate()
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("expected nil error, got %v", err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected error %v, got %v", tc.wantErr, err)
			}
		})
	}
}

// TestSanitizeFilenameAndIdentifierInjection verifies path traversal and identifier injection defenses.
func TestSanitizeFilenameAndIdentifierInjection(t *testing.T) {
	t.Parallel()

	badFilenames := []string{
		"",
		"   ",
		".",
		"..",
		"../secret.docx",
		"sub/file.docx",
		`sub\file.docx`,
		"a..b.docx",
		"file\x00.docx",
		"file\n.docx",
		"file\x7f.docx",
		strings.Repeat("a", MaxFilenameLen+1) + ".docx",
	}
	for _, name := range badFilenames {
		if _, err := SanitizeFilename(name); !errors.Is(err, ErrInvalidSchema) {
			t.Errorf("SanitizeFilename(%q): expected ErrInvalidSchema, got %v", name, err)
		}
	}

	badIDs := []string{
		"",
		"../tenant",
		"tenant/other",
		`tenant\second`,
		"tenant id",
		"tenant;drop",
		"tenant\x00a",
		strings.Repeat("t", MaxTenantIDLen+1),
	}
	for _, id := range badIDs {
		if err := ValidateTenantID(id); !errors.Is(err, ErrInvalidSchema) {
			t.Errorf("ValidateTenantID(%q): expected ErrInvalidSchema, got %v", id, err)
		}
		if err := ValidateIdempotencyKey(id); !errors.Is(err, ErrInvalidSchema) {
			t.Errorf("ValidateIdempotencyKey(%q): expected ErrInvalidSchema, got %v", id, err)
		}
	}

	validIDs := []string{"tenant-1", "org_42:user@example.com", "job.v2-abc"}
	for _, id := range validIDs {
		if err := ValidateTenantID(id); err != nil {
			t.Errorf("ValidateTenantID(%q): unexpected error: %v", id, err)
		}
	}
}

// FuzzSanitizeFilename fuzzes filename sanitization invariants.
func FuzzSanitizeFilename(f *testing.F) {
	seeds := []string{"report.docx", "../evil.docx", "a/b.txt", `a\b.txt`, "null\x00.docx", "..", ".", strings.Repeat("x", 300)}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, input string) {
		clean, err := SanitizeFilename(input)
		if err != nil {
			return
		}
		if clean == "" || len(clean) > MaxFilenameLen {
			t.Fatalf("invalid cleaned length: %q", clean)
		}
		if strings.ContainsAny(clean, "/\\") || strings.Contains(clean, "..") || strings.ContainsRune(clean, '\x00') {
			t.Fatalf("unsafe filename passed sanitization: %q", clean)
		}
	})
}

// FuzzValidateSafeIdentifier fuzzes safe identifier validation invariants.
func FuzzValidateSafeIdentifier(f *testing.F) {
	seeds := []string{"tenant-a", "../admin", "a/b", "key\x00", "ok_1:2@3.4", "bad space", strings.Repeat("z", 200)}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, input string) {
		if err := ValidateSafeIdentifier("id", input, MaxTenantIDLen); err != nil {
			return
		}
		if input == "" || len(input) > MaxTenantIDLen || strings.Contains(input, "..") || strings.ContainsAny(input, "/\\\x00 ") {
			t.Fatalf("unsafe identifier passed validation: %q", input)
		}
	})
}

// TestExtractSafeArchive verifies ZIP extraction security limits and filtering.
func TestExtractSafeArchive(t *testing.T) {
	t.Parallel()

	t.Run("valid zip with macOS junk skipped", func(t *testing.T) {
		t.Parallel()
		zipPath := buildTestZIP(t, []testZIPItem{
			{name: "__MACOSX/._a.docx", content: []byte("junk")},
			{name: "._hidden.docx", content: []byte("junk")},
			{name: "docs/b.txt", content: []byte("second")},
			{name: "docs/a.docx", content: []byte("first")},
		})
		destDir := t.TempDir()
		paths, err := ExtractSafeArchive(zipPath, destDir, 10, 100, false)
		if err != nil {
			t.Fatalf("ExtractSafeArchive failed: %v", err)
		}
		if len(paths) != 2 {
			t.Fatalf("expected 2 extracted files, got %d (%v)", len(paths), paths)
		}
		if filepath.Base(paths[0]) != "a.docx" || filepath.Base(paths[1]) != "b.txt" {
			t.Fatalf("expected sorted [a.docx b.txt], got %v", paths)
		}
	})

	t.Run("symlink entry rejected", func(t *testing.T) {
		t.Parallel()
		zipPath := buildTestZIP(t, []testZIPItem{
			{name: "link.docx", content: []byte("/etc/passwd"), symlink: true},
		})
		if _, err := ExtractSafeArchive(zipPath, t.TempDir(), 10, 100, false); !errors.Is(err, ErrArchiveUnsafe) {
			t.Fatalf("expected ErrArchiveUnsafe for symlink entry, got %v", err)
		}
	})

	t.Run("zip slip rejected", func(t *testing.T) {
		t.Parallel()
		for _, badName := range []string{"../evil.docx", `sub\evil.docx`, "/etc/evil.docx", "bad\x00.docx"} {
			zipPath := buildTestZIP(t, []testZIPItem{{name: badName, content: []byte("boom")}})
			_, err := ExtractSafeArchive(zipPath, t.TempDir(), 10, 100, false)
			if !errors.Is(err, ErrArchiveUnsafe) {
				t.Fatalf("name %q: expected ErrArchiveUnsafe, got %v", badName, err)
			}
		}
	})

	t.Run("zip bomb ratio rejected", func(t *testing.T) {
		t.Parallel()
		// Highly compressible zeros easily exceed a 5x decompression ratio.
		bombData := bytes.Repeat([]byte("A"), 256*1024)
		zipPath := buildTestZIP(t, []testZIPItem{{name: "bomb.txt", content: bombData, method: zip.Deflate}})
		_, err := ExtractSafeArchive(zipPath, t.TempDir(), 10, 5, false)
		if !errors.Is(err, ErrArchiveUnsafe) {
			t.Fatalf("expected ErrArchiveUnsafe for zip bomb, got %v", err)
		}
	})

	t.Run("encrypted entry rejected", func(t *testing.T) {
		t.Parallel()
		zipPath := buildTestZIP(t, []testZIPItem{{name: "secret.docx", content: []byte("enc"), encrypted: true}})
		_, err := ExtractSafeArchive(zipPath, t.TempDir(), 10, 100, false)
		if !errors.Is(err, ErrArchiveUnsafe) {
			t.Fatalf("expected ErrArchiveUnsafe for encrypted zip, got %v", err)
		}
	})

	t.Run("max entries enforced", func(t *testing.T) {
		t.Parallel()
		zipPath := buildTestZIP(t, []testZIPItem{
			{name: "1.txt", content: []byte("1")},
			{name: "2.txt", content: []byte("2")},
			{name: "3.txt", content: []byte("3")},
		})
		_, err := ExtractSafeArchive(zipPath, t.TempDir(), 2, 100, false)
		if !errors.Is(err, ErrArchiveUnsafe) {
			t.Fatalf("expected ErrArchiveUnsafe for max entries, got %v", err)
		}
	})

	t.Run("nested zip rejected", func(t *testing.T) {
		t.Parallel()
		zipPath := buildTestZIP(t, []testZIPItem{{name: "inner.zip", content: []byte("PK")}})
		_, err := ExtractSafeArchive(zipPath, t.TempDir(), 10, 100, false)
		if !errors.Is(err, ErrArchiveUnsafe) {
			t.Fatalf("expected ErrArchiveUnsafe for nested zip, got %v", err)
		}
	})

	t.Run("macro inside zip blocked by default and allowed when enabled", func(t *testing.T) {
		t.Parallel()
		zipPath := buildTestZIP(t, []testZIPItem{{name: "macro.docm", content: []byte("vba")}})
		if _, err := ExtractSafeArchive(zipPath, t.TempDir(), 10, 100, false); !errors.Is(err, ErrMacroBlocked) {
			t.Fatalf("expected ErrMacroBlocked, got %v", err)
		}
		paths, err := ExtractSafeArchive(zipPath, t.TempDir(), 10, 100, true)
		if err != nil || len(paths) != 1 {
			t.Fatalf("expected macro extraction when allowed, got paths=%v err=%v", paths, err)
		}
	})

	t.Run("empty arguments and corrupt archive rejected", func(t *testing.T) {
		t.Parallel()
		if _, err := ExtractSafeArchive("", t.TempDir(), 10, 100, false); !errors.Is(err, ErrArchiveUnsafe) {
			t.Fatalf("expected ErrArchiveUnsafe for empty path, got %v", err)
		}
		badPath := filepath.Join(t.TempDir(), "corrupt.zip")
		if err := os.WriteFile(badPath, []byte("not a zip"), 0o600); err != nil {
			t.Fatalf("write corrupt file: %v", err)
		}
		if _, err := ExtractSafeArchive(badPath, t.TempDir(), 10, 100, false); !errors.Is(err, ErrArchiveUnsafe) {
			t.Fatalf("expected ErrArchiveUnsafe for corrupt zip, got %v", err)
		}
	})
}

// TestStreamDecodeBase64ToFile verifies streaming base64 decoding, SHA-256, and size limits.
func TestStreamDecodeBase64ToFile(t *testing.T) {
	t.Parallel()

	payload := []byte("Deterministic Office payload for streaming base64 verification.")
	encoded := base64.StdEncoding.EncodeToString(payload)
	dst := filepath.Join(t.TempDir(), "nested", "doc.docx")

	n, digest, err := StreamDecodeBase64ToFile(strings.NewReader(encoded), dst, int64(len(payload)))
	if err != nil {
		t.Fatalf("StreamDecodeBase64ToFile failed: %v", err)
	}
	if n != int64(len(payload)) {
		t.Fatalf("expected %d bytes, got %d", len(payload), n)
	}
	wantSum := sha256.Sum256(payload)
	if digest != hex.EncodeToString(wantSum[:]) {
		t.Fatalf("SHA-256 mismatch: got %s, want %x", digest, wantSum)
	}
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatalf("stat decoded file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions, got %o", info.Mode().Perm())
	}

	// Enforce maxBytes limit and verify partial file removal.
	overPath := filepath.Join(t.TempDir(), "over.docx")
	if _, _, err := StreamDecodeBase64ToFile(strings.NewReader(encoded), overPath, int64(len(payload)-1)); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("expected ErrInvalidSchema when exceeding maxBytes, got %v", err)
	}
	if _, err := os.Stat(overPath); !os.IsNotExist(err) {
		t.Fatalf("expected oversized destination file to be removed")
	}

	// Edge validation errors.
	if _, _, err := StreamDecodeBase64ToFile(nil, overPath, 10); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("expected ErrInvalidSchema for nil reader, got %v", err)
	}
	if _, _, err := StreamDecodeBase64ToFile(strings.NewReader(encoded), "", 10); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("expected ErrInvalidSchema for empty path, got %v", err)
	}
	if _, _, err := StreamDecodeBase64ToFile(strings.NewReader(encoded), overPath, 0); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("expected ErrInvalidSchema for zero maxBytes, got %v", err)
	}
	if _, _, err := StreamDecodeBase64ToFile(strings.NewReader("!!!bad!!!"), overPath, 100); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("expected ErrInvalidSchema for corrupt base64, got %v", err)
	}
	if _, _, err := StreamDecodeBase64ToFile(strings.NewReader(""), overPath, 100); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("expected ErrInvalidSchema for empty payload, got %v", err)
	}
}

// TestAuthPolicy verifies local-rbac, OIDC, permissive-dev, and constant-time token matching.
func TestAuthPolicy(t *testing.T) {
	t.Parallel()

	t.Run("constructor validation", func(t *testing.T) {
		t.Parallel()
		if _, err := NewAuthPolicy("invalid-mode", ""); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("expected ErrInvalidSchema for invalid mode, got %v", err)
		}
		if _, err := NewAuthPolicy("local-rbac", "badformat"); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("expected ErrInvalidSchema for malformed token entry, got %v", err)
		}
		if _, err := NewAuthPolicy("local-rbac", "tok::admin"); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("expected ErrInvalidSchema for empty tenant field, got %v", err)
		}
		if _, err := NewAuthPolicy("local-rbac", "tok:../bad:admin"); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("expected ErrInvalidSchema for unsafe tenant id, got %v", err)
		}
	})

	t.Run("local-rbac fail-closed and multi-token constant-time matching", func(t *testing.T) {
		t.Parallel()
		rawTokens := "tok-first:tenant-a:viewer,tok-mid:tenant-b:operator,tok-last:*:*"
		policy, err := NewAuthPolicy(string(AuthModeLocalRBAC), rawTokens)
		if err != nil {
			t.Fatalf("NewAuthPolicy failed: %v", err)
		}

		e := echo.New()
		runAuth := func(headers map[string]string, requiredRole string) (OIDCPrincipal, error) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, routeBasePath, nil)
			for k, v := range headers {
				req.Header.Set(k, v)
			}
			c := e.NewContext(req, httptest.NewRecorder())
			return policy.AuthorizeEcho(c, requiredRole)
		}

		// Missing token -> 401 (ErrUnauthorized).
		if _, err := runAuth(nil, "write"); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("missing token: expected ErrUnauthorized, got %v", err)
		}
		// Wrong token -> 401 (ErrUnauthorized).
		if _, err := runAuth(map[string]string{"Authorization": "Bearer wrong-token"}, "write"); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("wrong token: expected ErrUnauthorized, got %v", err)
		}
		// Wrong tenant -> 403 (ErrForbidden).
		if _, err := runAuth(map[string]string{"Authorization": "Bearer tok-mid", "X-Tenant-ID": "tenant-a"}, "write"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("wrong tenant: expected ErrForbidden, got %v", err)
		}
		// Insufficient role (viewer trying to write) -> 403 (ErrForbidden).
		if _, err := runAuth(map[string]string{"Authorization": "Bearer tok-first", "X-Tenant-ID": "tenant-a"}, "write"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("insufficient role: expected ErrForbidden, got %v", err)
		}
		// Viewer reading own tenant -> succeeds.
		p, err := runAuth(map[string]string{"Authorization": "Bearer tok-first", "X-Tenant-ID": "tenant-a"}, "read")
		if err != nil || p.TenantID != "tenant-a" || p.Role != "viewer" {
			t.Fatalf("viewer read failed: p=%+v err=%v", p, err)
		}
		// Valid operator token via X-API-Key -> succeeds.
		p, err = runAuth(map[string]string{"X-API-Key": "tok-mid", "X-Tenant-ID": "tenant-b"}, "write")
		if err != nil || p.TenantID != "tenant-b" || p.Role != "operator" {
			t.Fatalf("operator write failed: p=%+v err=%v", p, err)
		}
		// Wildcard tenant requires X-Tenant-ID.
		if _, err := runAuth(map[string]string{"Authorization": "Bearer tok-last"}, "write"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("wildcard without tenant header: expected ErrForbidden, got %v", err)
		}
		p, err = runAuth(map[string]string{"Authorization": "Bearer tok-last", "X-Tenant-ID": "tenant-c", "X-Tenant-Role": "operator"}, "write")
		if err != nil || p.TenantID != "tenant-c" || p.Role != "operator" {
			t.Fatalf("wildcard token failed: p=%+v err=%v", p, err)
		}
	})

	t.Run("oidc mode fail-closed without verified principal and succeeds with verified principal", func(t *testing.T) {
		t.Parallel()
		policy, err := NewAuthPolicy(string(AuthModeOIDC), "")
		if err != nil {
			t.Fatalf("NewAuthPolicy failed: %v", err)
		}
		e := echo.New()

		// Without verified OIDCPrincipal -> fail closed with ErrUnauthorized.
		reqNoOIDC := httptest.NewRequestWithContext(t.Context(), http.MethodGet, routeBasePath, nil)
		reqNoOIDC.Header.Set("X-Tenant-ID", "tenant-a")
		if _, err := policy.AuthorizeEcho(e.NewContext(reqNoOIDC, httptest.NewRecorder()), "read"); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("oidc without principal: expected ErrUnauthorized, got %v", err)
		}

		// With verified OIDCPrincipal via request context -> succeeds.
		ctxWithPrincipal := WithOIDCPrincipal(t.Context(), OIDCPrincipal{
			Subject:  "sub-123",
			TenantID: "tenant-oidc",
			Role:     "operator",
		})
		reqWithOIDC := httptest.NewRequestWithContext(ctxWithPrincipal, http.MethodPost, routeBasePath, nil)
		reqWithOIDC.Header.Set("X-Tenant-ID", "tenant-oidc")
		p, err := policy.AuthorizeEcho(e.NewContext(reqWithOIDC, httptest.NewRecorder()), "write")
		if err != nil || p.TenantID != "tenant-oidc" || p.Subject != "sub-123" {
			t.Fatalf("oidc with verified principal failed: p=%+v err=%v", p, err)
		}

		// Tenant header mismatch against verified OIDCPrincipal -> 403 ErrForbidden.
		reqMismatch := httptest.NewRequestWithContext(ctxWithPrincipal, http.MethodPost, routeBasePath, nil)
		reqMismatch.Header.Set("X-Tenant-ID", "other-tenant")
		if _, err := policy.AuthorizeEcho(e.NewContext(reqMismatch, httptest.NewRecorder()), "write"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("oidc tenant mismatch: expected ErrForbidden, got %v", err)
		}

		// Verified principal via Echo context keys.
		cEcho := e.NewContext(httptest.NewRequestWithContext(t.Context(), http.MethodGet, routeBasePath, nil), httptest.NewRecorder())
		cEcho.Set("oidcTenantID", "tenant-echo")
		cEcho.Set("oidcRole", "viewer")
		cEcho.Set("oidcSubject", "sub-echo")
		p, err = policy.AuthorizeEcho(cEcho, "read")
		if err != nil || p.TenantID != "tenant-echo" {
			t.Fatalf("oidc via echo keys failed: p=%+v err=%v", p, err)
		}
		if _, err := policy.AuthorizeEcho(cEcho, "write"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("oidc viewer write: expected ErrForbidden, got %v", err)
		}
	})

	t.Run("permissive-dev mode", func(t *testing.T) {
		t.Parallel()
		policy, err := NewAuthPolicy(string(AuthModePermissiveDev), "")
		if err != nil {
			t.Fatalf("NewAuthPolicy failed: %v", err)
		}
		e := echo.New()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, routeBasePath, nil)
		p, err := policy.AuthorizeEcho(e.NewContext(req, httptest.NewRecorder()), "write")
		if err != nil || p.TenantID != "dev-tenant" || p.Role != "admin" {
			t.Fatalf("permissive-dev default failed: p=%+v err=%v", p, err)
		}

		reqViewer := httptest.NewRequestWithContext(t.Context(), http.MethodPost, routeBasePath, nil)
		reqViewer.Header.Set("X-Tenant-ID", "custom-dev")
		reqViewer.Header.Set("X-Tenant-Role", "viewer")
		if _, err := policy.AuthorizeEcho(e.NewContext(reqViewer, httptest.NewRecorder()), "write"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("permissive-dev viewer write: expected ErrForbidden, got %v", err)
		}
	})
}

// TestCrossTenantIDORIsolation verifies strict tenant isolation with zero data leakage.
func TestCrossTenantIDORIsolation(t *testing.T) {
	t.Parallel()

	stack := newTestServiceStack(
		t,
		&stubBackend{},
		string(AuthModeLocalRBAC),
		"tok-a:tenant-a:operator,tok-b:tenant-b:operator",
		"",
		true,
		4,
		16,
	)

	clientA := NewClient(stack.server.URL, "tenant-a", WithBearerToken("tok-a"), WithRole("operator"))
	clientB := NewClient(stack.server.URL, "tenant-b", WithBearerToken("tok-b"), WithRole("operator"))

	req := &ConvertRequest{
		Documents: []DocumentInput{makeValidDoc("confidential-a.docx", "tenant-a-secret-payload")},
	}
	recA, err := clientA.Submit(t.Context(), "shared-idem-key-1", req)
	if err != nil {
		t.Fatalf("tenant A submit failed: %v", err)
	}
	if recA.Status != StatusCompleted {
		t.Fatalf("expected completed status, got %s", recA.Status)
	}

	assertForbiddenNoLeak := func(t *testing.T, resp *http.Response) {
		t.Helper()
		defer func() { _ = resp.Body.Close() }()
		bodyBytes, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read response body: %v", err)
		}
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 Forbidden, got %d: %s", resp.StatusCode, string(bodyBytes))
		}
		var env ErrorEnvelope
		if err := json.Unmarshal(bodyBytes, &env); err != nil {
			t.Fatalf("unmarshal error envelope: %v", err)
		}
		if env.Code != ErrorCodeForbidden {
			t.Fatalf("expected %s, got %s", ErrorCodeForbidden, env.Code)
		}
		bodyStr := string(bodyBytes)
		for _, secret := range []string{recA.ID, recA.PDFSHA256, recA.AuditChecksum, "tenant-a", "%PDF-"} {
			if secret != "" && strings.Contains(bodyStr, secret) {
				t.Fatalf("cross-tenant 403 response leaked %q: %s", secret, bodyStr)
			}
		}
	}

	httpClient := stack.server.Client()
	for _, path := range []string{
		fmt.Sprintf("%s/%s", routeBasePath, recA.ID),
		fmt.Sprintf("%s/%s/events", routeBasePath, recA.ID),
		fmt.Sprintf("%s/%s/artifact", routeBasePath, recA.ID),
	} {
		httpReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, stack.server.URL+path, nil)
		if err != nil {
			t.Fatalf("build request %s: %v", path, err)
		}
		httpReq.Header.Set("Authorization", "Bearer tok-b")
		httpReq.Header.Set("X-Tenant-ID", "tenant-b")
		resp, err := httpClient.Do(httpReq)
		if err != nil {
			t.Fatalf("do request %s: %v", path, err)
		}
		assertForbiddenNoLeak(t, resp)
		_ = resp.Body.Close()
	}

	// Tenant B attempting to impersonate tenant A via header with tok-b must also get 403.
	spoofReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("%s%s/%s", stack.server.URL, routeBasePath, recA.ID), nil)
	if err != nil {
		t.Fatalf("build spoof request: %v", err)
	}
	spoofReq.Header.Set("Authorization", "Bearer tok-b")
	spoofReq.Header.Set("X-Tenant-ID", "tenant-a")
	spoofResp, err := httpClient.Do(spoofReq)
	if err != nil {
		t.Fatalf("do spoof request: %v", err)
	}
	assertForbiddenNoLeak(t, spoofResp)
	_ = spoofResp.Body.Close()

	// Tenant B using the same idempotency key succeeds independently with a distinct job ID.
	recB, err := clientB.Submit(t.Context(), "shared-idem-key-1", req)
	if err != nil {
		t.Fatalf("tenant B submit with same idempotency key failed: %v", err)
	}
	if recB.ID == recA.ID || recB.TenantID != "tenant-b" {
		t.Fatalf("expected isolated job for tenant-b, got %+v", recB)
	}
}

// TestIdempotencyCanonicalDeduplicationAndConflict verifies canonical replay, 409 conflicts, and failed replay.
func TestIdempotencyCanonicalDeduplicationAndConflict(t *testing.T) {
	t.Parallel()

	backend := &stubBackend{}
	stack := newTestServiceStack(t, backend, string(AuthModeLocalRBAC), "tok-a:tenant-a:operator", "", false, 4, 16)
	httpClient := stack.server.Client()

	docB64 := base64.StdEncoding.EncodeToString([]byte("canonical-test-doc"))
	json1 := fmt.Sprintf(`{"documents":[{"filename":"doc.docx","content_base64":%q}],"options":{"pdf_profile":"PDF/A-2b","landscape":true}}`, docB64)
	// Semantically identical JSON with different whitespace and key ordering.
	json2 := fmt.Sprintf("{\n  \"options\": {\n    \"landscape\": true,\n    \"pdf_profile\": \"PDF/A-2b\"\n  },\n  \"documents\": [\n    {\n      \"content_base64\": %q,\n      \"filename\": \"doc.docx\"\n    }\n  ]\n}", docB64)
	jsonDifferent := fmt.Sprintf(`{"documents":[{"filename":"doc.docx","content_base64":%q}],"options":{"pdf_profile":"PDF/A-2b","landscape":false}}`, docB64)

	postRaw := func(idemKey, body string) (int, http.Header, []byte) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, stack.server.URL+routeBasePath, strings.NewReader(body))
		if err != nil {
			t.Fatalf("build POST: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer tok-a")
		req.Header.Set("X-Tenant-ID", "tenant-a")
		req.Header.Set("Idempotency-Key", idemKey)
		resp, err := httpClient.Do(req)
		if err != nil {
			t.Fatalf("execute POST: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read POST body: %v", err)
		}
		return resp.StatusCode, resp.Header.Clone(), b
	}

	status1, _, body1 := postRaw("idem-canon-1", json1)
	if status1 != http.StatusOK {
		t.Fatalf("first POST expected 200, got %d: %s", status1, body1)
	}
	var rec1 StateRecord
	if err := json.Unmarshal(body1, &rec1); err != nil {
		t.Fatalf("unmarshal rec1: %v", err)
	}

	status2, hdr2, body2 := postRaw("idem-canon-1", json2)
	if status2 != http.StatusOK {
		t.Fatalf("replayed POST expected 200, got %d: %s", status2, body2)
	}
	if hdr2.Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected X-Idempotency-Replayed=true, got %q", hdr2.Get("X-Idempotency-Replayed"))
	}
	var rec2 StateRecord
	if err := json.Unmarshal(body2, &rec2); err != nil {
		t.Fatalf("unmarshal rec2: %v", err)
	}
	if rec2.ID != rec1.ID {
		t.Fatalf("expected same job ID %s on replay, got %s", rec1.ID, rec2.ID)
	}
	if backend.calls.Load() != 1 {
		t.Fatalf("expected backend called once, got %d", backend.calls.Load())
	}

	// Different payload with same idempotency key -> 409 OWN01_IDEMPOTENCY_CONFLICT.
	statusConflict, _, bodyConflict := postRaw("idem-canon-1", jsonDifferent)
	if statusConflict != http.StatusConflict {
		t.Fatalf("expected 409 Conflict, got %d: %s", statusConflict, bodyConflict)
	}
	var envConflict ErrorEnvelope
	if err := json.Unmarshal(bodyConflict, &envConflict); err != nil {
		t.Fatalf("unmarshal conflict envelope: %v", err)
	}
	if envConflict.Code != ErrorCodeConflict {
		t.Fatalf("expected %s, got %s", ErrorCodeConflict, envConflict.Code)
	}

	// Failed job replay returns 503 with stored ErrorEnvelope.
	failDocB64 := base64.StdEncoding.EncodeToString([]byte("uncached-fail-doc"))
	jsonFail := fmt.Sprintf(`{"documents":[{"filename":"fail.docx","content_base64":%q}]}`, failDocB64)
	backend.convertFn = func(_ context.Context, _ *slog.Logger, _ *ConvertRequest) ([]byte, error) {
		return nil, libreofficeapi.ErrCrashed
	}
	statusFail1, _, _ := postRaw("idem-fail-1", jsonFail)
	if statusFail1 != http.StatusServiceUnavailable {
		t.Fatalf("initial failed job expected 503, got %d", statusFail1)
	}
	statusFail2, hdrFail2, bodyFail2 := postRaw("idem-fail-1", jsonFail)
	if statusFail2 != http.StatusServiceUnavailable {
		t.Fatalf("replayed failed job expected 503, got %d: %s", statusFail2, bodyFail2)
	}
	if hdrFail2.Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected X-Idempotency-Replayed=true on failed replay")
	}
	var envFail ErrorEnvelope
	if err := json.Unmarshal(bodyFail2, &envFail); err != nil {
		t.Fatalf("unmarshal failed replay envelope: %v", err)
	}
	if envFail.Code != ErrorCodeProviderUnavailable || !envFail.Retryable {
		t.Fatalf("unexpected failed replay envelope: %+v", envFail)
	}
}

// TestStateMachineAndAuditChain verifies FSM transitions and tamper-evident audit chains.
func TestStateMachineAndAuditChain(t *testing.T) {
	t.Parallel()

	if !CanTransition("", StatusPending) || !CanTransition(StatusPending, StatusValidated) || !CanTransition(StatusFinalizing, StatusCompleted) {
		t.Fatalf("expected valid FSM transitions to return true")
	}
	if CanTransition(StatusCompleted, StatusPending) || CanTransition(StatusPending, StatusCompleted) || CanTransition("unknown", StatusPending) {
		t.Fatalf("expected invalid FSM transitions to return false")
	}
	if err := TransitionState(nil, StatusPending, "nil", time.Now()); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("expected ErrInvalidTransition for nil record, got %v", err)
	}

	rec := &StateRecord{
		ID:             "lo-fsm-1",
		TenantID:       "tenant-a",
		IdempotencyKey: "key-1",
		PayloadSHA256:  "abc",
		ContentDigest:  "def",
		PDFProfile:     DefaultPDFProfile,
	}
	now := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)
	for _, st := range []JobStatus{StatusPending, StatusValidated, StatusConverting, StatusFinalizing, StatusCompleted} {
		if err := TransitionState(rec, st, string(st), now); err != nil {
			t.Fatalf("transition to %s failed: %v", st, err)
		}
		now = now.Add(time.Second)
	}
	if err := TransitionState(rec, StatusFailed, "cannot leave terminal", now); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("expected ErrInvalidTransition from terminal state, got %v", err)
	}
	if err := VerifyAuditChain(rec); err != nil {
		t.Fatalf("VerifyAuditChain failed on valid record: %v", err)
	}

	earlier := cloneStateRecord(rec)
	earlier.Checkpoints[0].Checksum = strings.Repeat("0", 64)
	if !errors.Is(VerifyAuditChain(earlier), ErrAuditChecksumMismatch) {
		t.Fatal("altered intermediate checkpoint accepted")
	}
	// Tamper detection scenarios.
	if err := VerifyAuditChain(nil); !errors.Is(err, ErrAuditChecksumMismatch) {
		t.Fatalf("expected ErrAuditChecksumMismatch for nil record, got %v", err)
	}

	tamperedChecksum := cloneStateRecord(rec)
	tamperedChecksum.AuditChecksum = "0000"
	if err := VerifyAuditChain(tamperedChecksum); !errors.Is(err, ErrAuditChecksumMismatch) {
		t.Fatalf("expected ErrAuditChecksumMismatch for tampered checksum, got %v", err)
	}

	tamperedStatus := cloneStateRecord(rec)
	tamperedStatus.Status = StatusFailed
	if err := VerifyAuditChain(tamperedStatus); !errors.Is(err, ErrAuditChecksumMismatch) {
		t.Fatalf("expected ErrAuditChecksumMismatch for tampered status, got %v", err)
	}

	tamperedCheckpoints := cloneStateRecord(rec)
	tamperedCheckpoints.Checkpoints[1].Sequence = 99
	if err := VerifyAuditChain(tamperedCheckpoints); !errors.Is(err, ErrAuditChecksumMismatch) {
		t.Fatalf("expected ErrAuditChecksumMismatch for tampered checkpoint sequence, got %v", err)
	}

	tamperedIllegal := cloneStateRecord(rec)
	tamperedIllegal.Checkpoints[1].From = StatusCompleted
	tamperedIllegal.Checkpoints[1].To = StatusPending
	if err := VerifyAuditChain(tamperedIllegal); !errors.Is(err, ErrAuditChecksumMismatch) {
		t.Fatalf("expected ErrAuditChecksumMismatch for illegal checkpoint transition, got %v", err)
	}

	tamperedEmptyCP := cloneStateRecord(rec)
	tamperedEmptyCP.Checkpoints[0].Checksum = ""
	if err := VerifyAuditChain(tamperedEmptyCP); !errors.Is(err, ErrAuditChecksumMismatch) {
		t.Fatalf("expected ErrAuditChecksumMismatch for empty checkpoint checksum, got %v", err)
	}

	tamperedPrev := cloneStateRecord(rec)
	tamperedPrev.Checkpoints[len(tamperedPrev.Checkpoints)-2].Checksum = "badprev"
	if err := VerifyAuditChain(tamperedPrev); !errors.Is(err, ErrAuditChecksumMismatch) {
		t.Fatalf("expected ErrAuditChecksumMismatch for mismatched prev checksum, got %v", err)
	}
}

// TestStateStoreBoundedEvictionAndDurablePersistence verifies FIFO eviction, 0600 persistence, and tamper detection.
func TestStateStoreBoundedEvictionAndDurablePersistence(t *testing.T) {
	t.Parallel()

	stateFile := filepath.Join(t.TempDir(), "state", "f02_state.json")
	store, err := NewStateStore(stateFile, 3)
	if err != nil {
		t.Fatalf("NewStateStore failed: %v", err)
	}

	makeRec := func(id, key string, terminal bool) *StateRecord {
		r := &StateRecord{
			ID:             id,
			TenantID:       "tenant-a",
			IdempotencyKey: key,
			PayloadSHA256:  "hash-" + id,
			ContentDigest:  "dig-" + id,
			PDFProfile:     DefaultPDFProfile,
		}
		if err := TransitionState(r, StatusPending, "accepted", time.Now().UTC()); err != nil {
			t.Fatalf("TransitionState pending: %v", err)
		}
		if terminal {
			if err := TransitionState(r, StatusValidated, "val", time.Now().UTC()); err != nil {
				t.Fatalf("TransitionState validated: %v", err)
			}
			r.PDFBase64 = base64.StdEncoding.EncodeToString([]byte("%PDF-1.7\n%%EOF\n"))
			r.PDFBytes = len("%PDF-1.7\n%%EOF\n")
			r.PDFSHA256 = fmt.Sprintf("%x", sha256.Sum256([]byte("%PDF-1.7\n%%EOF\n")))
			if err := TransitionState(r, StatusCompleted, "done", time.Now().UTC()); err != nil {
				t.Fatalf("TransitionState completed: %v", err)
			}
		}
		return r
	}

	for i := 1; i <= 4; i++ {
		rec := makeRec(fmt.Sprintf("lo-evict-%d", i), fmt.Sprintf("key-%d", i), true)
		if _, _, err := store.Reserve("tenant-a", rec.IdempotencyKey, rec.PayloadSHA256, rec); err != nil {
			t.Fatalf("Reserve %d failed: %v", i, err)
		}
	}

	// First record must have been evicted FIFO (maxRecords=3).
	if _, err := store.Get("tenant-a", "lo-evict-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected lo-evict-1 to be evicted, got %v", err)
	}
	if _, err := store.Get("tenant-a", "lo-evict-4"); err != nil {
		t.Fatalf("expected lo-evict-4 to exist, got %v", err)
	}

	// Verify atomic durable file permissions are strictly 0600.
	info, err := os.Stat(stateFile)
	if err != nil {
		t.Fatalf("stat state file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected state file mode 0600, got %o", info.Mode().Perm())
	}

	// Reload into a fresh StateStore and verify record and artifact restoration.
	reloaded, err := NewStateStore(stateFile, 10)
	if err != nil {
		t.Fatalf("reload StateStore failed: %v", err)
	}
	gotRec, pdfBytes, err := reloaded.GetArtifact("tenant-a", "lo-evict-4")
	if err != nil {
		t.Fatalf("GetArtifact after reload failed: %v", err)
	}
	if gotRec.Status != StatusCompleted || !bytes.HasPrefix(pdfBytes, []byte("%PDF-")) {
		t.Fatalf("unexpected reloaded artifact: status=%s len=%d", gotRec.Status, len(pdfBytes))
	}

	// Tamper with persisted JSON on disk and confirm reload rejects with ErrAuditChecksumMismatch.
	raw, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatalf("read state file: %v", err)
	}
	tampered := bytes.Replace(raw, []byte(`"completed"`), []byte(`"failed"`), 1)
	if err := os.WriteFile(filepath.Clean(stateFile), tampered, 0o600); err != nil { //nolint:gosec // Test-controlled temp state file.
		t.Fatalf("write tampered state file: %v", err)
	}
	if _, err := NewStateStore(stateFile, 10); !errors.Is(err, ErrAuditChecksumMismatch) {
		t.Fatalf("expected ErrAuditChecksumMismatch on tampered reload, got %v", err)
	}
}

// TestCircuitBreakerLifecycle verifies closed, open, half-open, and recovery transitions.
func TestCircuitBreakerLifecycle(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
	cb := NewCircuitBreaker(5, 30*time.Second, 15*time.Second)
	cb.now = func() time.Time { return now }

	if cb.State() != CircuitClosed || !cb.Allow() {
		t.Fatalf("expected new breaker closed and allowing")
	}

	// 4 failures remain closed.
	for range 4 {
		cb.RecordFailure()
		now = now.Add(time.Second)
	}
	if cb.State() != CircuitClosed {
		t.Fatalf("expected closed after 4 failures, got %s", cb.State())
	}

	// 5th failure within 30s trips open.
	cb.RecordFailure()
	if cb.State() != CircuitOpen || cb.Allow() {
		t.Fatalf("expected open breaker after 5 failures")
	}
	snap := cb.Snapshot()
	if snap.State != CircuitOpen || snap.ConsecutiveFailures != 5 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}

	// After probe interval, transitions to half-open and admits a single probe.
	now = now.Add(15 * time.Second)
	if cb.State() != CircuitHalfOpen {
		t.Fatalf("expected half-open after probe interval, got %s", cb.State())
	}
	if !cb.Allow() {
		t.Fatalf("expected first half-open probe to be allowed")
	}
	if cb.Allow() {
		t.Fatalf("expected second concurrent half-open probe to be rejected")
	}

	// Failure in half-open immediately re-opens.
	cb.RecordFailure()
	if cb.State() != CircuitOpen {
		t.Fatalf("expected re-open after half-open failure, got %s", cb.State())
	}

	// Advance past probe interval again and succeed -> closes breaker.
	now = now.Add(15 * time.Second)
	if !cb.Allow() {
		t.Fatalf("expected half-open probe after second cooldown")
	}
	cb.RecordSuccess()
	if cb.State() != CircuitClosed || cb.Snapshot().ConsecutiveFailures != 0 {
		t.Fatalf("expected closed breaker with 0 failures after success, got %+v", cb.Snapshot())
	}

	// Window expiry resets consecutive failure count.
	cb.RecordFailure()
	now = now.Add(31 * time.Second)
	cb.RecordFailure()
	if cb.Snapshot().ConsecutiveFailures != 1 {
		t.Fatalf("expected failure window reset to 1, got %d", cb.Snapshot().ConsecutiveFailures)
	}
}

// TestResilientAdapterRetriesFallbackAndErrors verifies retries, fallback SLA, and error handling.
func TestResilientAdapterRetriesFallbackAndErrors(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.DiscardHandler)
	sampleReq := &ConvertRequest{
		SchemaVersion: SchemaVersionV2,
		Options:       ConvertOptions{PDFProfile: DefaultPDFProfile},
		Documents:     []DocumentInput{makeValidDoc("proposal.docx", "content")},
	}

	t.Run("retries 3 times on transient errors then generates fallback under 500ms", func(t *testing.T) {
		t.Parallel()
		transientErrs := []error{
			libreofficeapi.ErrCrashed,
			libreofficeapi.ErrMemoryLimitExceeded,
			gotenberg.ErrMaximumQueueSizeExceeded,
			context.DeadlineExceeded,
		}
		var idx atomic.Int64
		backend := &stubBackend{
			convertFn: func(_ context.Context, _ *slog.Logger, _ *ConvertRequest) ([]byte, error) {
				i := int(idx.Add(1) - 1)
				return nil, transientErrs[i%len(transientErrs)]
			},
		}
		adapter := NewResilientAdapter(backend, logger, AdapterConfig{
			MaxRetries:       3,
			EnableFallback:   true,
			FailureThreshold: 10,
			FailureWindow:    30 * time.Second,
			ProbeInterval:    15 * time.Second,
		})
		defer adapter.Close()

		res, err := adapter.Convert(t.Context(), sampleReq, "job-fallback-1")
		if err != nil {
			t.Fatalf("expected fallback success, got error: %v", err)
		}
		if res.Attempts != 4 {
			t.Fatalf("expected 4 total attempts (1 initial + 3 retries), got %d", res.Attempts)
		}
		if !res.DegradedFallback {
			t.Fatalf("expected DegradedFallback=true")
		}
		if !bytes.HasPrefix(res.PDFBytes, []byte("%PDF-")) {
			t.Fatalf("fallback PDF missing %%PDF- header")
		}

		// Measure standalone fallback generation latency (< 500ms SLA) and determinism.
		fbStart := time.Now()
		fb1, err := GenerateDeterministicFallbackPDF(t.Context(), sampleReq, "job-sla-check")
		fbElapsed := time.Since(fbStart)
		if err != nil {
			t.Fatalf("GenerateDeterministicFallbackPDF failed: %v", err)
		}
		if fbElapsed >= 500*time.Millisecond {
			t.Fatalf("fallback PDF generation took %v, exceeding 500ms SLA", fbElapsed)
		}
		fb2, err := GenerateDeterministicFallbackPDF(t.Context(), sampleReq, "job-sla-check")
		if err != nil {
			t.Fatalf("second GenerateDeterministicFallbackPDF failed: %v", err)
		}
		if !bytes.Equal(fb1, fb2) {
			t.Fatalf("expected byte-for-byte deterministic fallback PDF")
		}
		if !bytes.Contains(fb1, []byte(`pdfaid:part="2"`)) && !bytes.Contains(fb1, []byte("pdfaid:part")) {
			t.Fatalf("expected PDF/A-2b XMP metadata in fallback PDF")
		}
		t.Logf("fallback_pdf_latency=%v bytes=%d", fbElapsed, len(fb1))
	})

	t.Run("fallback disabled returns ProviderUnavailableError", func(t *testing.T) {
		t.Parallel()
		backend := &stubBackend{
			convertFn: func(_ context.Context, _ *slog.Logger, _ *ConvertRequest) ([]byte, error) {
				return nil, &RetryableError{Err: errors.New("engine busy")}
			},
		}
		adapter := NewResilientAdapter(backend, logger, AdapterConfig{
			MaxRetries:       1,
			EnableFallback:   false,
			FailureThreshold: 5,
		})
		defer adapter.Close()

		_, err := adapter.Convert(t.Context(), sampleReq, "job-unavail")
		var provErr *ProviderUnavailableError
		if !errors.As(err, &provErr) {
			t.Fatalf("expected *ProviderUnavailableError, got %v", err)
		}
		if provErr.Code != ErrorCodeProviderUnavailable || !provErr.Retryable {
			t.Fatalf("unexpected ProviderUnavailableError: %+v", provErr)
		}
	})

	t.Run("context.Canceled does not trip circuit breaker", func(t *testing.T) {
		t.Parallel()
		backend := &stubBackend{
			convertFn: func(_ context.Context, _ *slog.Logger, _ *ConvertRequest) ([]byte, error) {
				return nil, context.Canceled
			},
		}
		adapter := NewResilientAdapter(backend, logger, AdapterConfig{
			MaxRetries:       3,
			EnableFallback:   true,
			FailureThreshold: 2,
		})
		defer adapter.Close()

		for range 3 {
			_, err := adapter.Convert(t.Context(), sampleReq, "job-cancel")
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected context.Canceled, got %v", err)
			}
		}
		if adapter.Breaker().State() != CircuitClosed || adapter.Breaker().Snapshot().ConsecutiveFailures != 0 {
			t.Fatalf("context.Canceled must not trip breaker: %+v", adapter.Breaker().Snapshot())
		}
	})

	t.Run("probe loop recovers half-open breaker", func(t *testing.T) {
		t.Parallel()
		backend := &stubBackend{
			healthFn: func(_ context.Context) error { return nil },
		}
		adapter := NewResilientAdapter(backend, logger, AdapterConfig{
			ConnectTimeout:   100 * time.Millisecond,
			ProbeInterval:    15 * time.Millisecond,
			FailureThreshold: 1,
		})
		adapter.Breaker().RecordFailure()
		if adapter.Breaker().State() != CircuitOpen {
			t.Fatalf("expected open breaker")
		}

		adapter.StartProbeLoop(t.Context())
		defer adapter.Close()

		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) {
			if adapter.Breaker().State() == CircuitClosed && adapter.Healthy() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("expected probe loop to close half-open breaker, state=%s healthy=%v", adapter.Breaker().State(), adapter.Healthy())
	})
}

// TestLibreOfficeConverterBackend verifies single, ZIP batch, and merged conversions.
func TestLibreOfficeConverterBackend(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.DiscardHandler)
	basePDF, err := GenerateDeterministicFallbackPDF(t.Context(), &ConvertRequest{
		Documents: []DocumentInput{{Filename: "page.docx"}},
	}, "mock-lo-pdf")
	if err != nil {
		t.Fatalf("GenerateDeterministicFallbackPDF: %v", err)
	}

	t.Run("single document conversion with option mapping", func(t *testing.T) {
		t.Parallel()
		var gotOpts libreofficeapi.Options
		mock := &libreofficeapi.ApiMock{
			PdfMock: func(_ context.Context, _ *slog.Logger, _, outputPath string, options libreofficeapi.Options) error {
				gotOpts = options
				return os.WriteFile(outputPath, basePDF, 0o600)
			},
			ExtensionsMock: func() []string { return []string{".docx", ".xlsx"} },
		}
		backend := NewLibreOfficeConverterBackend(mock)
		if err := backend.HealthCheck(t.Context()); err != nil {
			t.Fatalf("HealthCheck failed: %v", err)
		}

		req := &ConvertRequest{
			Options: ConvertOptions{
				Landscape:                true,
				PageRanges:               "1-2",
				PDFProfile:               "PDF/A-2b",
				PDFUA:                    true,
				PaperWidth:               8.5,
				PaperHeight:              11.0,
				Quality:                  85,
				LosslessImageCompression: true,
				SinglePageSheets:         true,
				SkipEmptyPages:           true,
				ExportBookmarks:          true,
				FailOnMissingFonts:       true,
				Locale:                   "en-US",
			},
			Documents: []DocumentInput{makeValidDoc("single.docx", "doc bytes")},
		}
		out, err := backend.ConvertToPDF(t.Context(), logger, req)
		if err != nil {
			t.Fatalf("ConvertToPDF single failed: %v", err)
		}
		if !bytes.Equal(out, basePDF) {
			t.Fatalf("single PDF output mismatch")
		}
		if !gotOpts.Landscape || gotOpts.PageRanges != "1-2" || gotOpts.PdfFormats.PdfA != "PDF/A-2b" || !gotOpts.PdfFormats.PdfUa || gotOpts.Quality != 85 || gotOpts.Locale != "en-US" {
			t.Fatalf("unexpected mapped options: %+v", gotOpts)
		}
	})

	t.Run("zip archive batch and multi-document merge", func(t *testing.T) {
		t.Parallel()
		var convertedFiles []string
		mock := &libreofficeapi.ApiMock{
			PdfMock: func(_ context.Context, _ *slog.Logger, inputPath, outputPath string, _ libreofficeapi.Options) error {
				convertedFiles = append(convertedFiles, filepath.Base(inputPath))
				return os.WriteFile(outputPath, basePDF, 0o600)
			},
			ExtensionsMock: func() []string { return []string{".docx", ".txt"} },
		}
		backend := NewLibreOfficeConverterBackend(mock)

		zipPath := buildTestZIP(t, []testZIPItem{
			{name: "a.docx", content: []byte("alpha")},
			{name: "b.txt", content: []byte("beta")},
		})
		zipBytes, err := os.ReadFile(zipPath)
		if err != nil {
			t.Fatalf("read zip: %v", err)
		}

		req := &ConvertRequest{
			Merge: true,
			Documents: []DocumentInput{
				{Filename: "batch.zip", ContentBase64: base64.StdEncoding.EncodeToString(zipBytes)},
				makeValidDoc("extra.docx", "gamma"),
			},
		}
		merged, err := backend.ConvertToPDF(t.Context(), logger, req)
		if err != nil {
			t.Fatalf("ConvertToPDF zip+merge failed: %v", err)
		}
		if !bytes.HasPrefix(merged, []byte("%PDF-")) {
			t.Fatalf("merged output missing %%PDF- header")
		}
		if len(convertedFiles) != 3 {
			t.Fatalf("expected 3 converted files, got %v", convertedFiles)
		}
	})

	t.Run("converter error propagation and health check errors", func(t *testing.T) {
		t.Parallel()
		mock := &libreofficeapi.ApiMock{
			PdfMock: func(_ context.Context, _ *slog.Logger, _, _ string, _ libreofficeapi.Options) error {
				return libreofficeapi.ErrCrashed
			},
			ExtensionsMock: func() []string { return nil },
		}
		backend := NewLibreOfficeConverterBackend(mock)
		if err := backend.HealthCheck(t.Context()); err == nil {
			t.Fatalf("expected HealthCheck error for zero extensions")
		}
		_, err := backend.ConvertToPDF(t.Context(), logger, &ConvertRequest{
			Documents: []DocumentInput{makeValidDoc("crash.docx", "x")},
		})
		if !errors.Is(err, libreofficeapi.ErrCrashed) {
			t.Fatalf("expected ErrCrashed propagation, got %v", err)
		}

		nilBackend := NewLibreOfficeConverterBackend(nil)
		var retryable *RetryableError
		if _, err := nilBackend.ConvertToPDF(t.Context(), logger, &ConvertRequest{Documents: []DocumentInput{makeValidDoc("a.docx", "x")}}); !errors.As(err, &retryable) {
			t.Fatalf("expected RetryableError for nil converter, got %v", err)
		}
		if err := nilBackend.HealthCheck(t.Context()); err == nil {
			t.Fatalf("expected HealthCheck error for nil converter")
		}
	})
}

// TestHTTPStreamingAsyncSSEAndArtifact verifies async POST, SSE replay, and artifact downloads.
func TestHTTPStreamingAsyncSSEAndArtifact(t *testing.T) {
	t.Parallel()

	gate := make(chan struct{})
	backend := &stubBackend{
		convertFn: func(ctx context.Context, _ *slog.Logger, req *ConvertRequest) ([]byte, error) {
			select {
			case <-gate:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return GenerateDeterministicFallbackPDF(ctx, req, "async-pdf")
		},
	}

	stateFile := filepath.Join(t.TempDir(), "state.json")
	stack := newTestServiceStack(t, backend, string(AuthModeLocalRBAC), "tok-a:tenant-a:operator", stateFile, true, 4, 16)
	httpClient := stack.server.Client()
	client := NewClient(stack.server.URL, "tenant-a", WithBearerToken("tok-a"), WithRole("operator"), WithHTTPClient(httpClient))

	// 1. Async POST returns 202 with events_url and artifact_url.
	asyncReqPayload, err := json.Marshal(&ConvertRequest{
		Async:     true,
		Documents: []DocumentInput{makeValidDoc("async.docx", "async body")},
	})
	if err != nil {
		t.Fatalf("marshal async req: %v", err)
	}
	httpReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, stack.server.URL+routeBasePath, bytes.NewReader(asyncReqPayload))
	if err != nil {
		t.Fatalf("build async POST: %v", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer tok-a")
	httpReq.Header.Set("X-Tenant-ID", "tenant-a")
	httpReq.Header.Set("Idempotency-Key", "async-job-1")
	resp, err := httpClient.Do(httpReq)
	if err != nil {
		t.Fatalf("do async POST: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d: %s", resp.StatusCode, body)
	}
	var asyncResp asyncCreateResponse
	if err := json.Unmarshal(body, &asyncResp); err != nil {
		t.Fatalf("unmarshal async response: %v", err)
	}
	if !strings.HasSuffix(asyncResp.EventsURL, "/events") || !strings.HasSuffix(asyncResp.ArtifactURL, "/artifact") {
		t.Fatalf("missing events_url or artifact_url: %+v", asyncResp)
	}

	// 2. GET /:id/artifact while pending/converting returns 409 Conflict.
	pendingArtReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, stack.server.URL+asyncResp.ArtifactURL, nil)
	if err != nil {
		t.Fatalf("build pending artifact GET: %v", err)
	}
	pendingArtReq.Header.Set("Authorization", "Bearer tok-a")
	pendingArtReq.Header.Set("X-Tenant-ID", "tenant-a")
	pendingArtResp, err := httpClient.Do(pendingArtReq)
	if err != nil {
		t.Fatalf("do pending artifact GET: %v", err)
	}
	_ = pendingArtResp.Body.Close()
	if pendingArtResp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 while pending, got %d", pendingArtResp.StatusCode)
	}

	// Release backend and stream SSE events to completion.
	close(gate)
	var allEvents []CloudEvent
	if err := client.StreamEvents(t.Context(), asyncResp.ID, func(ev CloudEvent) error {
		allEvents = append(allEvents, ev)
		return nil
	}); err != nil {
		t.Fatalf("StreamEvents failed: %v", err)
	}
	if len(allEvents) < 2 || allEvents[len(allEvents)-1].Status != StatusCompleted {
		t.Fatalf("expected events ending in completed, got %d events: %+v", len(allEvents), allEvents)
	}

	// 3. Resume GET /:id/events with Last-Event-ID returns only subsequent events.
	firstID := allEvents[0].ID
	var resumedEvents []CloudEvent
	if err := client.StreamEvents(WithLastEventID(t.Context(), firstID), asyncResp.ID, func(ev CloudEvent) error {
		resumedEvents = append(resumedEvents, ev)
		return nil
	}); err != nil {
		t.Fatalf("StreamEvents with Last-Event-ID failed: %v", err)
	}
	if len(resumedEvents) != len(allEvents)-1 {
		t.Fatalf("expected %d resumed events after %s, got %d", len(allEvents)-1, firstID, len(resumedEvents))
	}

	// 4. GET /:id/artifact returns application/pdf with integrity headers.
	artReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, stack.server.URL+asyncResp.ArtifactURL, nil)
	if err != nil {
		t.Fatalf("build artifact GET: %v", err)
	}
	artReq.Header.Set("Authorization", "Bearer tok-a")
	artReq.Header.Set("X-Tenant-ID", "tenant-a")
	artResp, err := httpClient.Do(artReq)
	if err != nil {
		t.Fatalf("do artifact GET: %v", err)
	}
	pdfBytes, _ := io.ReadAll(artResp.Body)
	_ = artResp.Body.Close()
	if artResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for artifact, got %d", artResp.StatusCode)
	}
	if !strings.HasPrefix(artResp.Header.Get("Content-Type"), "application/pdf") {
		t.Fatalf("expected application/pdf, got %q", artResp.Header.Get("Content-Type"))
	}
	sum := sha256.Sum256(pdfBytes)
	if artResp.Header.Get("X-Content-SHA256") != hex.EncodeToString(sum[:]) {
		t.Fatalf("X-Content-SHA256 header mismatch")
	}
	if artResp.Header.Get("X-Audit-Checksum") == "" || artResp.Header.Get("X-Cache-Hit") == "" {
		t.Fatalf("missing required integrity headers: audit=%q cache=%q", artResp.Header.Get("X-Audit-Checksum"), artResp.Header.Get("X-Cache-Hit"))
	}

	// 5. Inline SSE POST (Accept: text/event-stream).
	inlineReqPayload, err := json.Marshal(&ConvertRequest{
		Documents: []DocumentInput{makeValidDoc("inline.docx", "inline sse body")},
	})
	if err != nil {
		t.Fatalf("marshal inline SSE req: %v", err)
	}
	inlineReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, stack.server.URL+routeBasePath, bytes.NewReader(inlineReqPayload))
	if err != nil {
		t.Fatalf("build inline SSE POST: %v", err)
	}
	inlineReq.Header.Set("Content-Type", "application/json")
	inlineReq.Header.Set("Accept", "text/event-stream")
	inlineReq.Header.Set("Authorization", "Bearer tok-a")
	inlineReq.Header.Set("X-Tenant-ID", "tenant-a")
	inlineReq.Header.Set("Idempotency-Key", "inline-sse-1")
	inlineResp, err := httpClient.Do(inlineReq)
	if err != nil {
		t.Fatalf("do inline SSE POST: %v", err)
	}
	defer func() { _ = inlineResp.Body.Close() }()
	if inlineResp.StatusCode != http.StatusOK || !strings.HasPrefix(inlineResp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("unexpected inline SSE status/type: %d %q", inlineResp.StatusCode, inlineResp.Header.Get("Content-Type"))
	}
	var inlineEvents []CloudEvent
	if err := parseSSEStream(inlineResp.Body, "", func(ev CloudEvent) error {
		inlineEvents = append(inlineEvents, ev)
		return nil
	}); err != nil {
		t.Fatalf("parse inline SSE stream: %v", err)
	}
	if len(inlineEvents) == 0 || inlineEvents[len(inlineEvents)-1].Status != StatusCompleted {
		t.Fatalf("expected inline SSE events ending in completed, got %+v", inlineEvents)
	}

	// 6. Post-restart reloaded terminal job SSE replay synthesizes terminal CloudEvent.
	restarted := newTestServiceStack(t, &stubBackend{}, string(AuthModeLocalRBAC), "tok-a:tenant-a:operator", stateFile, true, 4, 16)
	restartedClient := NewClient(restarted.server.URL, "tenant-a", WithBearerToken("tok-a"), WithRole("operator"))
	var synthEvents []CloudEvent
	if err := restartedClient.StreamEvents(t.Context(), asyncResp.ID, func(ev CloudEvent) error {
		synthEvents = append(synthEvents, ev)
		return nil
	}); err != nil {
		t.Fatalf("restarted StreamEvents failed: %v", err)
	}
	if len(synthEvents) != 1 || synthEvents[0].Status != StatusCompleted || synthEvents[0].Progress != 100 {
		t.Fatalf("expected 1 synthesized terminal CloudEvent after restart, got %+v", synthEvents)
	}
}

// TestGRPCBidirectionalStream verifies bidirectional gRPC streaming, chunking, and auth.
func TestGRPCBidirectionalStream(t *testing.T) {
	t.Parallel()

	// Produce > 130 KiB PDF so 64 KiB artifact chunking emits at least 3 chunks.
	basePDF, err := GenerateDeterministicFallbackPDF(t.Context(), &ConvertRequest{
		Documents: []DocumentInput{{Filename: "large.docx"}},
	}, "grpc-large")
	if err != nil {
		t.Fatalf("GenerateDeterministicFallbackPDF: %v", err)
	}
	largePDF := append(bytes.Clone(basePDF), bytes.Repeat([]byte("%padding\n"), 16000)...)

	backend := &stubBackend{
		convertFn: func(_ context.Context, _ *slog.Logger, _ *ConvertRequest) ([]byte, error) {
			return bytes.Clone(largePDF), nil
		},
	}
	stack := newTestServiceStack(t, backend, string(AuthModeLocalRBAC), "tok-a:tenant-a:operator", "", true, 4, 16)

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen loopback tcp: %v", err)
	}
	srv := grpc.NewServer()
	RegisterGRPCServer(srv, stack.service)
	go func() {
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		srv.GracefulStop()
		_ = ln.Close()
	})

	conn, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
	})

	// 1. Client.StreamConvertGRPC: init + eof, live CloudEvents, 64 KiB chunk reassembly, final record.
	client := NewClient(stack.server.URL, "tenant-a", WithBearerToken("tok-a"), WithRole("operator"))
	var events []CloudEvent
	rec, artifact, err := client.StreamConvertGRPC(t.Context(), conn, "grpc-idem-1", &ConvertRequest{
		Documents: []DocumentInput{makeValidDoc("grpc.docx", "hello grpc")},
	}, func(ev CloudEvent) error {
		events = append(events, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("StreamConvertGRPC failed: %v", err)
	}
	if rec == nil || rec.Status != StatusCompleted {
		t.Fatalf("expected completed record, got %+v", rec)
	}
	if len(events) == 0 {
		t.Fatalf("expected live CloudEvents over gRPC stream")
	}
	if !bytes.Equal(artifact, largePDF) {
		t.Fatalf("reassembled gRPC artifact mismatch: got %d bytes, want %d bytes", len(artifact), len(largePDF))
	}

	// 2. Idempotent replay over gRPC returns same job ID and artifact.
	replayRec, replayArt, err := client.StreamConvertGRPC(t.Context(), conn, "grpc-idem-1", &ConvertRequest{
		Documents: []DocumentInput{makeValidDoc("grpc.docx", "hello grpc")},
	}, nil)
	if err != nil {
		t.Fatalf("replayed StreamConvertGRPC failed: %v", err)
	}
	if replayRec == nil || replayRec.ID != rec.ID || !bytes.Equal(replayArt, largePDF) {
		t.Fatalf("unexpected gRPC replay: rec=%+v artLen=%d", replayRec, len(replayArt))
	}

	// 3. Raw gRPC bidirectional stream sending chunk frames.
	md := metadata.Pairs("x-tenant-id", "tenant-a", "authorization", "Bearer tok-a", "x-tenant-role", "operator")
	streamCtx := metadata.NewOutgoingContext(t.Context(), md)
	desc := &grpc.StreamDesc{StreamName: "StreamConvert", ServerStreams: true, ClientStreams: true}
	rawStream, err := conn.NewStream(streamCtx, desc, GRPCMethodStreamConvert, grpc.CallContentSubtype(GRPCJSONCodecName))
	if err != nil {
		t.Fatalf("open raw gRPC stream: %v", err)
	}
	if err := rawStream.SendMsg(&StreamFrame{
		Kind:           "init",
		TenantID:       "tenant-a",
		IdempotencyKey: "grpc-chunk-1",
		Role:           "operator",
		BearerToken:    "tok-a",
		Request:        &ConvertRequest{Options: ConvertOptions{PDFProfile: DefaultPDFProfile}},
	}); err != nil {
		t.Fatalf("send init: %v", err)
	}
	if err := rawStream.SendMsg(&StreamFrame{Kind: "chunk", Filename: "streamed.txt", Chunk: []byte("part-1-")}); err != nil {
		t.Fatalf("send chunk 1: %v", err)
	}
	if err := rawStream.SendMsg(&StreamFrame{Kind: "chunk", Filename: "streamed.txt", Chunk: []byte("part-2")}); err != nil {
		t.Fatalf("send chunk 2: %v", err)
	}
	if err := rawStream.SendMsg(&StreamFrame{Kind: "eof"}); err != nil {
		t.Fatalf("send eof: %v", err)
	}
	_ = rawStream.CloseSend()

	var chunkArtifactCount int
	var gotRecord *StateRecord
	for {
		var frame StreamFrame
		err := rawStream.RecvMsg(&frame)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("recv raw stream frame: %v", err)
		}
		switch frame.Kind {
		case "artifact":
			chunkArtifactCount++
		case "record":
			gotRecord = frame.Record
		case "error":
			t.Fatalf("unexpected error frame: %+v", frame.Error)
		}
	}
	if chunkArtifactCount < 3 {
		t.Fatalf("expected >= 3 64KiB artifact chunks, got %d", chunkArtifactCount)
	}
	if gotRecord == nil || gotRecord.Status != StatusCompleted {
		t.Fatalf("expected completed record from chunked gRPC stream, got %+v", gotRecord)
	}

	// 4. Unauthorized gRPC stream returns ClientError wrapping ErrUnauthorized.
	badClient := NewClient(stack.server.URL, "tenant-a", WithBearerToken("wrong-token"), WithRole("operator"))
	_, _, err = badClient.StreamConvertGRPC(t.Context(), conn, "grpc-unauth-1", &ConvertRequest{
		Documents: []DocumentInput{makeValidDoc("unauth.docx", "x")},
	}, nil)
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized on bad gRPC token, got %v", err)
	}
}

// TestClientSDK verifies the Go SDK client methods and error unwrapping.
func TestClientSDK(t *testing.T) {
	t.Parallel()

	stack := newTestServiceStack(t, &stubBackend{}, string(AuthModeLocalRBAC), "tok-a:tenant-a:operator", "", true, 4, 16)
	client := NewClient(stack.server.URL, "tenant-a", WithBearerToken("tok-a"), WithRole("operator"))

	// Submit, GetJob, DownloadArtifact, StreamEventsFrom.
	rec, err := client.Submit(t.Context(), "sdk-job-1", &ConvertRequest{
		Documents: []DocumentInput{makeValidDoc("sdk.docx", "sdk content")},
	})
	if err != nil {
		t.Fatalf("Submit failed: %v", err)
	}
	got, err := client.GetJob(t.Context(), rec.ID)
	if err != nil || got.ID != rec.ID {
		t.Fatalf("GetJob failed: got=%+v err=%v", got, err)
	}
	pdfBytes, err := client.DownloadArtifact(t.Context(), rec.ID)
	if err != nil || !bytes.HasPrefix(pdfBytes, []byte("%PDF-")) {
		t.Fatalf("DownloadArtifact failed: len=%d err=%v", len(pdfBytes), err)
	}
	var streamed []CloudEvent
	if err := client.StreamEventsFrom(t.Context(), rec.ID, "", func(ev CloudEvent) error {
		streamed = append(streamed, ev)
		return nil
	}); err != nil || len(streamed) == 0 {
		t.Fatalf("StreamEventsFrom failed: count=%d err=%v", len(streamed), err)
	}

	// Validation guards on client arguments.
	if _, err := client.Submit(t.Context(), "k", nil); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("expected ErrInvalidSchema for nil Submit req, got %v", err)
	}
	if _, err := client.GetJob(t.Context(), ""); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("expected ErrInvalidSchema for empty GetJob id, got %v", err)
	}
	if _, err := client.DownloadArtifact(t.Context(), ""); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("expected ErrInvalidSchema for empty DownloadArtifact id, got %v", err)
	}
	if err := client.StreamEventsFrom(t.Context(), "", "", nil); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("expected ErrInvalidSchema for empty StreamEventsFrom id, got %v", err)
	}

	// ClientError.Unwrap() mapping across API error codes.
	if _, err := client.GetJob(t.Context(), "lo-does-not-exist"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
	if _, err := client.Submit(t.Context(), "sdk-macro-1", &ConvertRequest{
		Documents: []DocumentInput{makeValidDoc("bad.docm", "macro")},
	}); !errors.Is(err, ErrMacroBlocked) {
		t.Fatalf("expected ErrMacroBlocked, got %v", err)
	}

	ce := &ClientError{
		StatusCode: http.StatusTooManyRequests,
		Envelope:   ErrorEnvelope{Code: ErrorCodeBackpressure, Message: "saturated"},
		Err:        ErrBackpressureSaturated,
	}
	if !errors.Is(ce, ErrBackpressureSaturated) || !strings.Contains(ce.Error(), ErrorCodeBackpressure) {
		t.Fatalf("unexpected ClientError behavior: %v", ce.Error())
	}
}

// TestDeterministicCacheTenantIsolationAndLRU verifies tenant isolation and LRU eviction.
func TestDeterministicCacheTenantIsolationAndLRU(t *testing.T) {
	t.Parallel()

	// Entry-count LRU eviction + tenant isolation + defensive copy.
	cache := NewDeterministicCache(2, 1024*1024)
	cache.Put("tenant-a", "digest-1", []byte("pdf-a-1"), "sha-1")
	cache.Put("tenant-a", "digest-2", []byte("pdf-a-2"), "sha-2")

	// Tenant B must never see Tenant A's cached artifact.
	if _, _, ok := cache.Get("tenant-b", "digest-1"); ok {
		t.Fatalf("cache leaked tenant-a entry to tenant-b")
	}

	// Access digest-1 to make digest-2 LRU; verify defensive copy.
	got1, sha1, ok := cache.Get("tenant-a", "digest-1")
	if !ok || sha1 != "sha-1" || string(got1) != "pdf-a-1" {
		t.Fatalf("unexpected cache hit: ok=%v sha=%s val=%q", ok, sha1, got1)
	}
	got1[0] = 'X'
	got1Again, _, _ := cache.Get("tenant-a", "digest-1")
	if string(got1Again) != "pdf-a-1" {
		t.Fatalf("cache did not return defensive copy")
	}

	// Inserting digest-3 evicts digest-2 (LRU).
	cache.Put("tenant-a", "digest-3", []byte("pdf-a-3"), "sha-3")
	if _, _, ok := cache.Get("tenant-a", "digest-2"); ok {
		t.Fatalf("expected digest-2 to be evicted by entry limit")
	}

	// Byte-budget LRU eviction (items <= maxTotalBytes/4 = 100 bytes).
	byteCache := NewDeterministicCache(10, 400)
	// Oversized item (> 100 bytes) is skipped.
	byteCache.Put("tenant-a", "oversized", bytes.Repeat([]byte("z"), 101), "sha-over")
	if _, _, ok := byteCache.Get("tenant-a", "oversized"); ok {
		t.Fatalf("expected oversized item to be skipped")
	}
	for i := 1; i <= 5; i++ {
		byteCache.Put("tenant-a", fmt.Sprintf("b-%d", i), bytes.Repeat([]byte("x"), 100), fmt.Sprintf("sha-%d", i))
	}
	stats := byteCache.Stats()
	if stats.Bytes > 400 || stats.Entries > 4 {
		t.Fatalf("byte budget exceeded: %+v", stats)
	}
	if _, _, ok := byteCache.Get("tenant-a", "b-1"); ok {
		t.Fatalf("expected b-1 to be evicted by byte budget")
	}
}

// TestCacheHitDeterminismSLA verifies >= 99.5% cache-hit determinism across repeated requests.
func TestCacheHitDeterminismSLA(t *testing.T) {
	t.Parallel()

	backend := &stubBackend{}
	stack := newTestServiceStack(t, backend, string(AuthModeLocalRBAC), "tok-a:tenant-a:operator", "", true, 8, 64)
	client := NewClient(stack.server.URL, "tenant-a", WithBearerToken("tok-a"), WithRole("operator"))

	req := &ConvertRequest{
		SchemaVersion: SchemaVersionV2,
		Options:       ConvertOptions{PDFProfile: DefaultPDFProfile},
		Documents:     []DocumentInput{makeValidDoc("deterministic.docx", "identical document content")},
	}

	const totalRequests = 250
	var baselineSHA string
	cacheHits := 0

	for i := range totalRequests {
		rec, err := client.Submit(t.Context(), fmt.Sprintf("det-key-%d", i), req)
		if err != nil {
			t.Fatalf("request %d failed: %v", i, err)
		}
		if i == 0 {
			baselineSHA = rec.PDFSHA256
		} else if rec.PDFSHA256 != baselineSHA {
			t.Fatalf("request %d SHA-256 mismatch: got %s, want %s", i, rec.PDFSHA256, baselineSHA)
		}
		if rec.CacheHit {
			cacheHits++
		}
	}

	hitRate := float64(cacheHits) / float64(totalRequests) * 100.0
	if hitRate < 99.5 {
		t.Fatalf("cache hit rate %.2f%% is below 99.5%% SLA", hitRate)
	}
	if backend.calls.Load() != 1 {
		t.Fatalf("expected exactly 1 backend conversion, got %d", backend.calls.Load())
	}
	t.Logf("cache_determinism_sha256_match=100%% cache_hit_rate=%.2f%% (%d/%d)", hitRate, cacheHits, totalRequests)
}

// TestBackpressureControllerAndBurstLoad verifies adaptive limits and 5x burst saturation.
func TestBackpressureControllerAndBurstLoad(t *testing.T) {
	t.Parallel()

	t.Run("adaptive limit reduction and recovery", func(t *testing.T) {
		t.Parallel()
		bp := NewBackpressureController(1, 3, 2, 10*time.Millisecond)
		rel, err := bp.Acquire(t.Context())
		if err != nil {
			t.Fatalf("Acquire failed: %v", err)
		}
		// Slow/failed release reduces currentLimit from 3 to 2.
		rel(50*time.Millisecond, true)
		if bp.Stats().CurrentLimit != 2 {
			t.Fatalf("expected CurrentLimit=2 after failure, got %d", bp.Stats().CurrentLimit)
		}
		// 4 consecutive healthy releases restore CurrentLimit to 3.
		for range healthyStreakThreshold {
			r, err := bp.Acquire(t.Context())
			if err != nil {
				t.Fatalf("Acquire failed: %v", err)
			}
			r(1*time.Millisecond, false)
		}
		if bp.Stats().CurrentLimit != 3 {
			t.Fatalf("expected CurrentLimit=3 after healthy streak, got %d", bp.Stats().CurrentLimit)
		}
	})

	t.Run("5x burst load enforces bounded workers and 429 saturation", func(t *testing.T) {
		t.Parallel()
		const (
			maxWorkers = 4
			maxQueue   = 4
			burstSize  = maxWorkers * 5 // 20 concurrent unique requests
		)
		backend := &stubBackend{
			convertFn: func(ctx context.Context, _ *slog.Logger, req *ConvertRequest) ([]byte, error) {
				select {
				case <-time.After(60 * time.Millisecond):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return GenerateDeterministicFallbackPDF(ctx, req, "burst-pdf")
			},
		}
		stack := newTestServiceStack(t, backend, string(AuthModeLocalRBAC), "tok-a:tenant-a:operator", "", true, maxWorkers, maxQueue)
		client := NewClient(stack.server.URL, "tenant-a", WithBearerToken("tok-a"), WithRole("operator"))

		var (
			wg        sync.WaitGroup
			okCount   atomic.Int64
			rateCount atomic.Int64
			errCount  atomic.Int64
		)

		for i := range burstSize {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				req := &ConvertRequest{
					Documents: []DocumentInput{makeValidDoc(fmt.Sprintf("burst-%d.docx", idx), fmt.Sprintf("unique-body-%d", idx))},
				}
				_, err := client.Submit(t.Context(), fmt.Sprintf("burst-idem-%d", idx), req)
				if err == nil {
					okCount.Add(1)
					return
				}
				var ce *ClientError
				if errors.As(err, &ce) && ce.StatusCode == http.StatusTooManyRequests && ce.Envelope.Code == ErrorCodeBackpressure {
					rateCount.Add(1)
					return
				}
				errCount.Add(1)
			}(i)
		}
		wg.Wait()

		if errCount.Load() != 0 {
			t.Fatalf("expected 0 unexpected errors during 5x burst, got %d", errCount.Load())
		}
		if rateCount.Load() == 0 {
			t.Fatalf("expected 429 OWN01_BACKPRESSURE_LIMIT responses under 5x burst, got 0")
		}
		if okCount.Load() == 0 {
			t.Fatalf("expected some requests to succeed under 5x burst, got 0")
		}
		if maxObs := backend.maxInFlight.Load(); maxObs > maxWorkers {
			t.Fatalf("in-flight workers exceeded maxWorkers=%d: observed %d", maxWorkers, maxObs)
		}
		t.Logf("burst_5x: ok=%d rejected_429=%d max_in_flight=%d", okCount.Load(), rateCount.Load(), backend.maxInFlight.Load())
	})
}

// TestBatchTurnaroundP95SLA verifies P95 batch turnaround stays under 650ms.
func TestBatchTurnaroundP95SLA(t *testing.T) {
	t.Parallel()

	basePDF, err := GenerateDeterministicFallbackPDF(t.Context(), &ConvertRequest{
		Documents: []DocumentInput{{Filename: "p95.docx"}},
	}, "p95-seed")
	if err != nil {
		t.Fatalf("GenerateDeterministicFallbackPDF: %v", err)
	}
	backend := &stubBackend{
		convertFn: func(_ context.Context, _ *slog.Logger, _ *ConvertRequest) ([]byte, error) {
			return bytes.Clone(basePDF), nil
		},
	}
	stack := newTestServiceStack(t, backend, string(AuthModeLocalRBAC), "tok-a:tenant-a:operator", "", true, 8, 64)
	client := NewClient(stack.server.URL, "tenant-a", WithBearerToken("tok-a"), WithRole("operator"))

	const samples = 50
	durations := make([]time.Duration, 0, samples)
	for i := range samples {
		req := &ConvertRequest{
			Merge: true,
			Documents: []DocumentInput{
				makeValidDoc(fmt.Sprintf("p95-a-%d.docx", i), fmt.Sprintf("doc-a-%d", i)),
				makeValidDoc(fmt.Sprintf("p95-b-%d.xlsx", i), fmt.Sprintf("doc-b-%d", i)),
			},
		}
		start := time.Now()
		rec, err := client.Submit(t.Context(), fmt.Sprintf("p95-idem-%d", i), req)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("batch %d failed: %v", i, err)
		}
		if rec.Status != StatusCompleted {
			t.Fatalf("batch %d expected completed, got %s", i, rec.Status)
		}
		durations = append(durations, elapsed)
	}

	slices.Sort(durations)
	p95Idx := int(math.Ceil(0.95*float64(len(durations)))) - 1
	p95 := durations[p95Idx]
	if p95 >= 650*time.Millisecond {
		t.Fatalf("P95 batch turnaround %v exceeds 650ms SLA", p95)
	}
	t.Logf("p95_batch_turnaround=%v (samples=%d, max=%v)", p95, samples, durations[len(durations)-1])
}

// TestModuleLifecycle verifies Gotenberg module provisioning, validation, routes, checks, and shutdown.
func TestModuleLifecycle(t *testing.T) {
	t.Parallel()

	mod := new(Module)
	desc := mod.Descriptor()
	if desc.ID != "libreoffice_office_to_pdf" || desc.FlagSet == nil || desc.New == nil {
		t.Fatalf("unexpected module descriptor: %+v", desc)
	}

	fs := desc.FlagSet
	if err := fs.Set("libreoffice-office-to-pdf-state-file", filepath.Join(t.TempDir(), "mod_state.json")); err != nil {
		t.Fatalf("set state-file flag: %v", err)
	}
	if err := fs.Set("libreoffice-office-to-pdf-auth-mode", string(AuthModeLocalRBAC)); err != nil {
		t.Fatalf("set auth-mode flag: %v", err)
	}
	if err := fs.Set("libreoffice-office-to-pdf-rbac-tokens", "mod-tok:tenant-mod:operator"); err != nil {
		t.Fatalf("set rbac-tokens flag: %v", err)
	}
	if err := fs.Set("libreoffice-office-to-pdf-grpc-addr", "127.0.0.1:0"); err != nil {
		t.Fatalf("set grpc-addr flag: %v", err)
	}

	mockConv := &libreofficeapi.ApiMock{
		PdfMock: func(_ context.Context, _ *slog.Logger, _, _ string, _ libreofficeapi.Options) error {
			return nil
		},
		ExtensionsMock: func() []string { return []string{".docx"} },
	}
	providerMod := &mockProviderModule{
		LibreOfficeMock: func() (libreofficeapi.Converter, error) {
			return mockConv, nil
		},
	}

	ctx := gotenberg.NewContext(
		gotenberg.ParsedFlags{FlagSet: fs},
		[]gotenberg.ModuleDescriptor{providerMod.Descriptor()},
	)

	if err := mod.Provision(ctx); err != nil {
		t.Fatalf("Provision failed: %v", err)
	}
	if err := mod.Validate(); err != nil {
		t.Fatalf("Validate failed: %v", err)
	}
	if err := mod.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if err := mod.Ready(t.Context()); err != nil {
		t.Fatalf("Ready failed: %v", err)
	}
	if mod.AsyncCount() != 0 {
		t.Fatalf("expected AsyncCount 0, got %d", mod.AsyncCount())
	}

	report := mod.Report()
	if report.Name != "LibreOffice Office-to-PDF v2" || len(report.Fields) < 3 {
		t.Fatalf("unexpected Report: %+v", report)
	}

	routes, err := mod.Routes()
	if err != nil || len(routes) != 4 {
		t.Fatalf("expected 4 routes, got %d (err=%v)", len(routes), err)
	}

	checks, err := mod.Checks()
	if err != nil || len(checks) != 1 {
		t.Fatalf("expected 1 health check, got %d (err=%v)", len(checks), err)
	}
	checker := health.NewChecker(append([]health.CheckerOption{health.WithCacheDuration(0)}, checks...)...)
	if res := checker.Check(t.Context()); res.Status != health.StatusUp {
		t.Fatalf("expected health check UP, got %s", res.Status)
	}

	// Open circuit with fallback disabled should report health check DOWN.
	mod.enableFallback = false
	for range DefaultCircuitFailureThreshold {
		mod.adapter.Breaker().RecordFailure()
	}
	if res := checker.Check(t.Context()); res.Status != health.StatusDown {
		t.Fatalf("expected health check DOWN when circuit open and fallback disabled, got %s", res.Status)
	}

	// Disabled routes return nil.
	mod.disableRoutes = true
	if disabledRoutes, err := mod.Routes(); err != nil || len(disabledRoutes) != 0 {
		t.Fatalf("expected 0 routes when disabled, got %d (err=%v)", len(disabledRoutes), err)
	}

	if err := mod.Stop(t.Context()); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}

	// Validate rejects invalid configuration values.
	badMod := &Module{
		authMode:          "bad-mode",
		maxConcurrentJobs: 0,
		maxQueueDepth:     -1,
	}
	if err := badMod.Validate(); err == nil {
		t.Fatalf("expected Validate error for invalid Module config")
	}
}

// TestAdditionalCoverageEdgeCases verifies error helpers, SSE parsing, broker eviction, and service defaults.
func TestAdditionalCoverageEdgeCases(t *testing.T) {
	t.Parallel()

	t.Run("error types and adapter defaults", func(t *testing.T) {
		t.Parallel()
		cause := errors.New("root cause")
		pe := &ProviderUnavailableError{Code: ErrorCodeProviderUnavailable, Message: "down", Retryable: true, Cause: cause}
		if !errors.Is(pe, cause) || !strings.Contains(pe.Error(), "root cause") {
			t.Fatalf("unexpected ProviderUnavailableError: %s", pe.Error())
		}
		peNoCause := &ProviderUnavailableError{Code: ErrorCodeProviderUnavailable, Message: "down"}
		if peNoCause.Error() != "OWN01_PROVIDER_UNAVAILABLE: down" {
			t.Fatalf("unexpected ProviderUnavailableError without cause: %s", peNoCause.Error())
		}

		re := &RetryableError{Err: cause}
		if !errors.Is(re, cause) || re.Error() != "root cause" {
			t.Fatalf("unexpected RetryableError: %s", re.Error())
		}
		if (&RetryableError{}).Error() != "retryable backend error" {
			t.Fatalf("unexpected nil RetryableError message")
		}

		cbDefault := NewCircuitBreaker(0, 0, 0)
		if cbDefault.Snapshot().FailureThreshold != DefaultCircuitFailureThreshold {
			t.Fatalf("expected default failure threshold")
		}

		adapter := NewResilientAdapter(nil, nil, AdapterConfig{EnableFallback: true})
		defer adapter.Close()
		if adapter.ConnectTimeout() != DefaultConnectTimeout || adapter.MediaPDFTimeout() != DefaultMediaPDFTimeout {
			t.Fatalf("unexpected default adapter timeouts")
		}
		res, err := adapter.Convert(t.Context(), &ConvertRequest{Documents: []DocumentInput{makeValidDoc("a.docx", "x")}}, "nil-backend")
		if err != nil || !res.DegradedFallback {
			t.Fatalf("expected fallback for nil backend, got res=%+v err=%v", res, err)
		}
	})

	t.Run("backpressure waiter cancellation and defaults", func(t *testing.T) {
		t.Parallel()
		bp := NewBackpressureController(0, 0, -1, 0)
		if bp.Stats().CurrentLimit != 1 {
			t.Fatalf("expected min limit 1, got %d", bp.Stats().CurrentLimit)
		}

		bp2 := NewBackpressureController(1, 1, 2, 100*time.Millisecond)
		rel, err := bp2.Acquire(t.Context())
		if err != nil {
			t.Fatalf("first Acquire failed: %v", err)
		}
		defer rel(time.Millisecond, false)

		waitCtx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
		defer cancel()
		if _, err := bp2.Acquire(waitCtx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded for canceled waiter, got %v", err)
		}
		if bp2.Stats().Queued != 0 {
			t.Fatalf("expected waiter removed from queue, got queued=%d", bp2.Stats().Queued)
		}
	})

	t.Run("cache update existing key and defaults", func(t *testing.T) {
		t.Parallel()
		c := NewDeterministicCache(0, 0)
		if _, _, ok := c.Get("", "x"); ok {
			t.Fatalf("expected miss for empty tenant")
		}
		c.Put("t1", "d1", []byte("v1"), "sha1")
		c.Put("t1", "d1", []byte("v2"), "sha2")
		got, sha, ok := c.Get("t1", "d1")
		if !ok || string(got) != "v2" || sha != "sha2" {
			t.Fatalf("expected updated cache value v2, got %q %s %v", got, sha, ok)
		}
	})

	t.Run("content digest ordering determinism and errors", func(t *testing.T) {
		t.Parallel()
		if _, err := ComputeContentDigest(nil); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("expected ErrInvalidSchema for nil request, got %v", err)
		}
		dA := makeValidDoc("a.docx", "alpha")
		dB := makeValidDoc("b.docx", "beta")
		dig1, err := ComputeContentDigest(&ConvertRequest{Documents: []DocumentInput{dA, dB}})
		if err != nil {
			t.Fatalf("ComputeContentDigest 1: %v", err)
		}
		dig2, err := ComputeContentDigest(&ConvertRequest{Documents: []DocumentInput{dB, dA}})
		if err != nil {
			t.Fatalf("ComputeContentDigest 2: %v", err)
		}
		if dig1 != dig2 {
			t.Fatalf("expected order-independent digest, got %s vs %s", dig1, dig2)
		}
		if _, err := ComputeContentDigest(&ConvertRequest{Documents: []DocumentInput{{Filename: "a.docx", ContentBase64: "!!!"}}}); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("expected ErrInvalidSchema for bad base64, got %v", err)
		}
	})

	t.Run("event broker bounded history eviction and full buffer terminal delivery", func(t *testing.T) {
		t.Parallel()
		broker := NewEventBroker(2)
		broker.Publish("job-1", CloudEvent{ID: "job-1-1", Status: StatusCompleted}, true)
		broker.Publish("job-2", CloudEvent{ID: "job-2-1", Status: StatusCompleted}, true)
		broker.Publish("job-3", CloudEvent{ID: "job-3-1", Status: StatusCompleted}, true)

		replay, _, unsub, closed := broker.Subscribe("job-1", "")
		unsub()
		if len(replay) != 0 || closed {
			t.Fatalf("expected job-1 history evicted, got len=%d closed=%v", len(replay), closed)
		}

		// Unknown lastEventID replays all events.
		replay3, _, unsub3, closed3 := broker.Subscribe("job-3", "unknown-id")
		unsub3()
		if len(replay3) != 1 || !closed3 {
			t.Fatalf("expected full replay on unknown lastEventID, got len=%d closed=%v", len(replay3), closed3)
		}

		// Fill subscriber buffer and ensure terminal event is still delivered.
		_, ch, unsubLive, _ := broker.Subscribe("job-live", "")
		defer unsubLive()
		for i := range subscriberBufferSize + 2 {
			broker.Publish("job-live", CloudEvent{ID: fmt.Sprintf("live-%d", i), Status: StatusConverting}, false)
		}
		broker.Publish("job-live", CloudEvent{ID: "live-final", Status: StatusCompleted}, true)
		var lastStatus JobStatus
		for ev := range ch {
			lastStatus = ev.Status
		}
		if lastStatus != StatusCompleted {
			t.Fatalf("expected guaranteed terminal StatusCompleted delivery, got %s", lastStatus)
		}
	})

	t.Run("client SSE parser and error mapping coverage", func(t *testing.T) {
		t.Parallel()
		// Exercise CRLF, CR, comments, id with NUL ignored, retry, and fallback event type.
		rawSSE := ": keepalive\r\nid: ev-1\r\nevent: custom.ev\r\nretry: 1000\r\ndata: {\"status\":\"converting\",\"progress\":50}\r\n\r\nid: bad\x00id\rdata: {\"status\":\"completed\",\"progress\":100}\r\r"
		var parsed []CloudEvent
		if err := parseSSEStream(strings.NewReader(rawSSE), "", func(ev CloudEvent) error {
			parsed = append(parsed, ev)
			return nil
		}); err != nil {
			t.Fatalf("parseSSEStream failed: %v", err)
		}
		if len(parsed) != 2 || parsed[0].ID != "ev-1" || parsed[0].Type != "custom.ev" || parsed[1].Type != EventTypeV1 {
			t.Fatalf("unexpected parsed SSE events: %+v", parsed)
		}

		// Exercise decodeClientError, sentinelForStatus, validationSentinel, statusForErrorCode, ClientError.Error.
		for _, status := range []int{
			http.StatusBadRequest,
			http.StatusUnauthorized,
			http.StatusForbidden,
			http.StatusNotFound,
			http.StatusConflict,
			http.StatusUnprocessableEntity,
			http.StatusTooManyRequests,
			http.StatusServiceUnavailable,
			http.StatusInternalServerError,
		} {
			err := decodeClientError(status, []byte("plain error text"))
			var ce *ClientError
			if !errors.As(err, &ce) || ce.StatusCode != status {
				t.Fatalf("decodeClientError(%d) failed: %v", status, err)
			}
			_ = ce.Error()
		}
		if (&ClientError{StatusCode: 500}).Error() != "libreoffice client error (status 500)" {
			t.Fatalf("unexpected status-only ClientError.Error()")
		}
		for _, code := range []string{
			ErrorCodeValidationFailed,
			ErrorCodeUnauthorized,
			ErrorCodeForbidden,
			ErrorCodeNotFound,
			ErrorCodeConflict,
			ErrorCodeBackpressure,
			ErrorCodeProviderUnavailable,
			"UNKNOWN_CODE",
		} {
			_ = statusForErrorCode(code)
			_ = sentinelForEnvelope(ErrorEnvelope{Code: code, Message: "archive unsafe"}, http.StatusBadRequest)
		}
		if !errors.Is(validationSentinel("unsupported format", http.StatusBadRequest), ErrUnsupportedFormat) {
			t.Fatalf("expected ErrUnsupportedFormat")
		}
		if !errors.Is(validationSentinel("other", http.StatusUnprocessableEntity), ErrMacroBlocked) {
			t.Fatalf("expected ErrMacroBlocked for 422")
		}
	})

	t.Run("service constructor defaults and gRPC metadata auth", func(t *testing.T) {
		t.Parallel()
		if _, err := NewService(ServiceConfig{}); err == nil {
			t.Fatalf("expected error for nil Store")
		}
		store, _ := NewStateStore("", 10)
		if _, err := NewService(ServiceConfig{Store: store}); err == nil {
			t.Fatalf("expected error for nil Adapter")
		}
		adapter := NewResilientAdapter(&stubBackend{}, slog.New(slog.DiscardHandler), AdapterConfig{EnableFallback: true})
		defer adapter.Close()
		svc, err := NewService(ServiceConfig{Store: store, Adapter: adapter})
		if err != nil {
			t.Fatalf("NewService with defaults failed: %v", err)
		}
		svc.Close()

		policy, err := NewAuthPolicy(string(AuthModeLocalRBAC), "grpc-tok:tenant-g:operator")
		if err != nil {
			t.Fatalf("NewAuthPolicy: %v", err)
		}
		mdCtx := metadata.NewIncomingContext(t.Context(), metadata.Pairs(
			"x-api-key", "grpc-tok",
			"x-tenant-id", "tenant-g",
			"x-role", "operator",
		))
		p, err := policy.AuthorizeGRPC(mdCtx, "", "", "", "write")
		if err != nil || p.TenantID != "tenant-g" {
			t.Fatalf("AuthorizeGRPC via metadata failed: p=%+v err=%v", p, err)
		}
	})

	t.Run("HTTP degraded fallback flow and invalid request handling", func(t *testing.T) {
		t.Parallel()
		backend := &stubBackend{
			convertFn: func(_ context.Context, _ *slog.Logger, _ *ConvertRequest) ([]byte, error) {
				return nil, libreofficeapi.ErrCrashed
			},
		}
		stack := newTestServiceStack(t, backend, string(AuthModeLocalRBAC), "tok-a:tenant-a:operator", "", true, 4, 16)
		client := NewClient(stack.server.URL, "tenant-a", WithBearerToken("tok-a"), WithRole("operator"))

		rec, err := client.Submit(t.Context(), "degraded-http-1", &ConvertRequest{
			Documents: []DocumentInput{makeValidDoc("fallback.docx", "hello")},
		})
		if err != nil {
			t.Fatalf("degraded fallback Submit failed: %v", err)
		}
		if rec.Status != StatusDegradedFallback || !rec.DegradedFallbackUsed {
			t.Fatalf("expected StatusDegradedFallback, got %+v", rec)
		}

		// Invalid JSON body -> 400.
		badReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, stack.server.URL+routeBasePath, strings.NewReader("{bad json"))
		badReq.Header.Set("Authorization", "Bearer tok-a")
		badReq.Header.Set("X-Tenant-ID", "tenant-a")
		badReq.Header.Set("Idempotency-Key", "bad-json-1")
		badResp, err := stack.server.Client().Do(badReq)
		if err != nil {
			t.Fatalf("do bad JSON POST: %v", err)
		}
		_ = badResp.Body.Close()
		if badResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid JSON, got %d", badResp.StatusCode)
		}
	})
}

// TestRemediationCycle1Regressions verifies all security and resilience fixes from Remediation Cycle 1.
func TestRemediationCycle1Regressions(t *testing.T) {
	t.Parallel()

	t.Run("rbac render roles and colon tenant parsing", func(t *testing.T) {
		t.Parallel()
		rawTokens := "tok-w:tenant:sub:render:write,tok-r:tenant:sub:render:read,tok-wild:*:*" //nolint:gosec // Test RBAC token fixture.
		policy, err := NewAuthPolicy(string(AuthModeLocalRBAC), rawTokens)
		if err != nil {
			t.Fatalf("NewAuthPolicy failed: %v", err)
		}

		e := echo.New()
		runAuth := func(headers map[string]string, requiredRole string) (OIDCPrincipal, error) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, routeBasePath, nil)
			for k, v := range headers {
				req.Header.Set(k, v)
			}
			return policy.AuthorizeEcho(e.NewContext(req, httptest.NewRecorder()), requiredRole)
		}

		pWrite, err := runAuth(map[string]string{
			"Authorization": "Bearer tok-w",
			"X-Tenant-ID":   "tenant:sub",
			"X-Tenant-Role": "render:write",
		}, "write")
		if err != nil || pWrite.TenantID != "tenant:sub" || pWrite.Role != "render:write" {
			t.Fatalf("render:write auth failed: p=%+v err=%v", pWrite, err)
		}

		pRead, err := runAuth(map[string]string{
			"Authorization": "Bearer tok-r",
			"X-Tenant-ID":   "tenant:sub",
			"X-Tenant-Role": "render:read",
		}, "read")
		if err != nil || pRead.TenantID != "tenant:sub" || pRead.Role != "render:read" {
			t.Fatalf("render:read auth failed: p=%+v err=%v", pRead, err)
		}

		if _, err := runAuth(map[string]string{
			"Authorization": "Bearer tok-r",
			"X-Tenant-ID":   "tenant:sub",
			"X-Tenant-Role": "render:read",
		}, "write"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("render:read must not satisfy write: got %v", err)
		}

		// Wildcard token honoring X-Tenant-Role: render:write and render:read.
		pWildW, err := runAuth(map[string]string{
			"Authorization": "Bearer tok-wild",
			"X-Tenant-ID":   "tenant:other",
			"X-Tenant-Role": "render:write",
		}, "write")
		if err != nil || pWildW.Role != "render:write" {
			t.Fatalf("wildcard render:write failed: p=%+v err=%v", pWildW, err)
		}
		if _, err := runAuth(map[string]string{
			"Authorization": "Bearer tok-wild",
			"X-Tenant-ID":   "tenant:other",
			"X-Tenant-Role": "render:read",
		}, "write"); !errors.Is(err, ErrForbidden) {
			t.Fatalf("wildcard render:read must fail write: got %v", err)
		}
	})

	t.Run("oidc empty principal role fails closed even with caller admin header", func(t *testing.T) {
		t.Parallel()
		policy, err := NewAuthPolicy(string(AuthModeOIDC), "")
		if err != nil {
			t.Fatalf("NewAuthPolicy failed: %v", err)
		}
		e := echo.New()
		ctx := WithOIDCPrincipal(t.Context(), OIDCPrincipal{
			Subject:  "sub-empty-role",
			TenantID: "tenant-oidc",
			Role:     "",
		})
		for _, required := range []string{"read", "write"} {
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, routeBasePath, nil)
			req.Header.Set("X-Tenant-ID", "tenant-oidc")
			req.Header.Set("X-Tenant-Role", "admin")
			if _, err := policy.AuthorizeEcho(e.NewContext(req, httptest.NewRecorder()), required); !errors.Is(err, ErrForbidden) {
				t.Fatalf("oidc empty role (%s): expected ErrForbidden, got %v", required, err)
			}
		}
	})

	t.Run("handle create returns 422 for macros and unsafe zips including async", func(t *testing.T) {
		t.Parallel()
		stack := newTestServiceStack(t, &stubBackend{}, string(AuthModeLocalRBAC), "tok-a:tenant-a:render:write", "", true, 4, 16)
		httpClient := stack.server.Client()

		postJSON := func(idemKey string, payload any) (int, ErrorEnvelope) {
			raw, err := json.Marshal(payload)
			if err != nil {
				t.Fatalf("marshal payload: %v", err)
			}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, stack.server.URL+routeBasePath, bytes.NewReader(raw))
			if err != nil {
				t.Fatalf("build request: %v", err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer tok-a")
			req.Header.Set("X-Tenant-ID", "tenant-a")
			req.Header.Set("Idempotency-Key", idemKey)
			resp, err := httpClient.Do(req)
			if err != nil {
				t.Fatalf("execute request: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			body, _ := io.ReadAll(resp.Body)
			var env ErrorEnvelope
			_ = json.Unmarshal(body, &env)
			return resp.StatusCode, env
		}

		// Macro-blocked document -> 422 OWN01_VALIDATION_FAILED.
		status, env := postJSON("reg-macro-sync", &ConvertRequest{
			Documents: []DocumentInput{makeValidDoc("evil.docm", "vba")},
		})
		if status != http.StatusUnprocessableEntity || env.Code != ErrorCodeValidationFailed {
			t.Fatalf("macro doc expected 422 %s, got %d %+v", ErrorCodeValidationFailed, status, env)
		}

		// Unsafe zip (zip-slip) with async: true -> 422 upfront before accepting 202.
		badZipPath := buildTestZIP(t, []testZIPItem{{name: "../escape.docx", content: []byte("boom")}})
		badZipBytes, err := os.ReadFile(badZipPath)
		if err != nil {
			t.Fatalf("read bad zip: %v", err)
		}
		status, env = postJSON("reg-zip-async", &ConvertRequest{
			Async: true,
			Documents: []DocumentInput{{
				Filename:      "evil.zip",
				ContentBase64: base64.StdEncoding.EncodeToString(badZipBytes),
			}},
		})
		if status != http.StatusUnprocessableEntity || env.Code != ErrorCodeValidationFailed {
			t.Fatalf("unsafe async zip expected 422 %s, got %d %+v", ErrorCodeValidationFailed, status, env)
		}

		// Exercise upfront ZIP validation for symlink, encrypted, nested zip, macro zip, and corrupt zip.
		zipCases := []struct {
			name  string
			items []testZIPItem
			raw   []byte
		}{
			{name: "symlink", items: []testZIPItem{{name: "link.docx", content: []byte("/etc/passwd"), symlink: true}}},
			{name: "encrypted", items: []testZIPItem{{name: "enc.docx", content: []byte("secret"), encrypted: true}}},
			{name: "nested", items: []testZIPItem{{name: "inner.zip", content: []byte("PK")}}},
			{name: "macro", items: []testZIPItem{{name: "bad.docm", content: []byte("vba")}}},
			{name: "corrupt", raw: []byte("not-a-zip")},
		}
		for _, zc := range zipCases {
			zipData := zc.raw
			if len(zipData) == 0 {
				zp := buildTestZIP(t, zc.items)
				var rerr error
				zipData, rerr = os.ReadFile(zp)
				if rerr != nil {
					t.Fatalf("read zip %s: %v", zc.name, rerr)
				}
			}
			st, e := postJSON("reg-zip-"+zc.name, &ConvertRequest{
				Async: true,
				Documents: []DocumentInput{{
					Filename:      zc.name + ".zip",
					ContentBase64: base64.StdEncoding.EncodeToString(zipData),
				}},
			})
			if st != http.StatusUnprocessableEntity || e.Code != ErrorCodeValidationFailed {
				t.Fatalf("zip case %s expected 422 %s, got %d %+v", zc.name, ErrorCodeValidationFailed, st, e)
			}
		}

		// Valid ZIP with macOS junk passes upfront validation.
		okZipPath := buildTestZIP(t, []testZIPItem{
			{name: "__MACOSX/._a.docx", content: []byte("junk")},
			{name: "ok.docx", content: []byte("valid")},
		})
		okZipBytes, err := os.ReadFile(okZipPath)
		if err != nil {
			t.Fatalf("read valid zip: %v", err)
		}
		stOK, _ := postJSON("reg-zip-valid", &ConvertRequest{
			Documents: []DocumentInput{{
				Filename:      "ok.zip",
				ContentBase64: base64.StdEncoding.EncodeToString(okZipBytes),
			}},
		})
		if stOK != http.StatusOK {
			t.Fatalf("valid zip expected 200, got %d", stOK)
		}
	})

	t.Run("retry-after header on 429 and 503 and 409 non-retryable failed artifact", func(t *testing.T) {
		t.Parallel()
		// 1. 503 Retry-After + failed replay Retry-After + HandleArtifact 409 Retryable=false.
		failBackend := &stubBackend{
			convertFn: func(_ context.Context, _ *slog.Logger, _ *ConvertRequest) ([]byte, error) {
				return nil, libreofficeapi.ErrCrashed
			},
		}
		stack := newTestServiceStack(t, failBackend, string(AuthModeLocalRBAC), "tok-a:tenant-a:operator", "", false, 4, 16)
		httpClient := stack.server.Client()

		payload, _ := json.Marshal(&ConvertRequest{
			Documents: []DocumentInput{makeValidDoc("fail.docx", "boom")},
		})

		doPost := func(idemKey string) (int, http.Header) {
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, stack.server.URL+routeBasePath, bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer tok-a")
			req.Header.Set("X-Tenant-ID", "tenant-a")
			req.Header.Set("Idempotency-Key", idemKey)
			resp, err := httpClient.Do(req)
			if err != nil {
				t.Fatalf("POST failed: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			_, _ = io.Copy(io.Discard, resp.Body)
			return resp.StatusCode, resp.Header.Clone()
		}

		st1, hdr1 := doPost("retry-after-503")
		if st1 != http.StatusServiceUnavailable || hdr1.Get("Retry-After") == "" {
			t.Fatalf("initial 503 expected Retry-After header, got status=%d retry-after=%q", st1, hdr1.Get("Retry-After"))
		}
		st2, hdr2 := doPost("retry-after-503")
		if st2 != http.StatusServiceUnavailable || hdr2.Get("Retry-After") == "" {
			t.Fatalf("replayed 503 expected Retry-After header, got status=%d retry-after=%q", st2, hdr2.Get("Retry-After"))
		}

		// Locate failed job ID and verify GET /:id/artifact returns 409 with Retryable=false.
		stack.store.mu.RLock()
		var failedJobID string
		for id, rec := range stack.store.records {
			if rec.Status == StatusFailed {
				failedJobID = id
				break
			}
		}
		stack.store.mu.RUnlock()
		if failedJobID == "" {
			t.Fatalf("expected failed job record in store")
		}

		artReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("%s%s/%s/artifact", stack.server.URL, routeBasePath, failedJobID), nil)
		artReq.Header.Set("Authorization", "Bearer tok-a")
		artReq.Header.Set("X-Tenant-ID", "tenant-a")
		artResp, err := httpClient.Do(artReq)
		if err != nil {
			t.Fatalf("GET failed artifact: %v", err)
		}
		artBody, _ := io.ReadAll(artResp.Body)
		_ = artResp.Body.Close()
		var artEnv ErrorEnvelope
		_ = json.Unmarshal(artBody, &artEnv)
		if artResp.StatusCode != http.StatusConflict || artEnv.Retryable {
			t.Fatalf("expected 409 with Retryable=false for failed job artifact, got status=%d env=%+v", artResp.StatusCode, artEnv)
		}

		// 2. 429 Retry-After when backpressure queue is saturated (maxWorkers=1, maxQueue=0).
		blockCh := make(chan struct{})
		slowBackend := &stubBackend{
			convertFn: func(ctx context.Context, _ *slog.Logger, req *ConvertRequest) ([]byte, error) {
				select {
				case <-blockCh:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return GenerateDeterministicFallbackPDF(ctx, req, "slow")
			},
		}
		bpStack := newTestServiceStack(t, slowBackend, string(AuthModeLocalRBAC), "tok-a:tenant-a:operator", "", true, 1, 0)
		bpClient := bpStack.server.Client()

		inFlightDone := make(chan struct{})
		go func() {
			defer close(inFlightDone)
			p, _ := json.Marshal(&ConvertRequest{Documents: []DocumentInput{makeValidDoc("first.docx", "one")}})
			r, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, bpStack.server.URL+routeBasePath, bytes.NewReader(p))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Authorization", "Bearer tok-a")
			r.Header.Set("X-Tenant-ID", "tenant-a")
			r.Header.Set("Idempotency-Key", "bp-first")
			resp, err := bpClient.Do(r)
			if err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
		}()

		// Wait for the first worker slot to be occupied.
		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) && bpStack.bp.Stats().InFlight == 0 {
			time.Sleep(5 * time.Millisecond)
		}

		p2, _ := json.Marshal(&ConvertRequest{Documents: []DocumentInput{makeValidDoc("second.docx", "two")}})
		r2, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, bpStack.server.URL+routeBasePath, bytes.NewReader(p2))
		r2.Header.Set("Content-Type", "application/json")
		r2.Header.Set("Authorization", "Bearer tok-a")
		r2.Header.Set("X-Tenant-ID", "tenant-a")
		r2.Header.Set("Idempotency-Key", "bp-second")
		resp429, err := bpClient.Do(r2)
		if err != nil {
			close(blockCh)
			<-inFlightDone
			t.Fatalf("POST 429 check failed: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp429.Body)
		_ = resp429.Body.Close()
		close(blockCh)
		<-inFlightDone

		if resp429.StatusCode != http.StatusTooManyRequests || resp429.Header.Get("Retry-After") == "" {
			t.Fatalf("expected 429 with Retry-After header, got status=%d retry-after=%q", resp429.StatusCode, resp429.Header.Get("Retry-After"))
		}
	})

	t.Run("state store loadFromDisk transitions orphaned non-terminal jobs to failed", func(t *testing.T) {
		t.Parallel()
		stateFile := filepath.Join(t.TempDir(), "orphaned.json")
		store, err := NewStateStore(stateFile, 10)
		if err != nil {
			t.Fatalf("NewStateStore: %v", err)
		}

		rec := &StateRecord{
			ID:             "lo-orphan-1",
			TenantID:       "tenant-a",
			IdempotencyKey: "orphan-key-1",
			PayloadSHA256:  "sha-orphan",
			ContentDigest:  "dig-orphan",
			PDFProfile:     DefaultPDFProfile,
		}
		if err := TransitionState(rec, StatusPending, "accepted", time.Now().UTC()); err != nil {
			t.Fatalf("TransitionState pending: %v", err)
		}
		if _, _, err := store.Reserve("tenant-a", rec.IdempotencyKey, rec.PayloadSHA256, rec); err != nil {
			t.Fatalf("Reserve orphan: %v", err)
		}

		// Reload into a fresh Service and verify orphaned job became StatusFailed and SSE terminates cleanly.
		restarted := newTestServiceStack(t, &stubBackend{}, string(AuthModeLocalRBAC), "tok-a:tenant-a:operator", stateFile, true, 4, 16)
		gotRec, err := restarted.store.Get("tenant-a", "lo-orphan-1")
		if err != nil {
			t.Fatalf("reloaded Get failed: %v", err)
		}
		if gotRec.Status != StatusFailed || gotRec.Error == nil {
			t.Fatalf("expected orphaned job transitioned to StatusFailed with Error, got %+v", gotRec)
		}
		if err := VerifyAuditChain(gotRec); err != nil {
			t.Fatalf("reloaded orphaned job audit chain invalid: %v", err)
		}

		client := NewClient(restarted.server.URL, "tenant-a", WithBearerToken("tok-a"), WithRole("operator"))
		var events []CloudEvent
		if err := client.StreamEvents(t.Context(), "lo-orphan-1", func(ev CloudEvent) error {
			events = append(events, ev)
			return nil
		}); err != nil {
			t.Fatalf("SSE replay for recovered orphaned job failed: %v", err)
		}
		if len(events) != 1 || events[0].Status != StatusFailed {
			t.Fatalf("expected 1 terminal failed CloudEvent, got %+v", events)
		}
	})

	t.Run("grpc StreamConvert rejects chunk before init and unauthenticated init immediately", func(t *testing.T) {
		t.Parallel()
		stack := newTestServiceStack(t, &stubBackend{}, string(AuthModeLocalRBAC), "tok-a:tenant-a:operator", "", true, 4, 16)

		var lc net.ListenConfig
		ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen tcp: %v", err)
		}
		srv := grpc.NewServer()
		RegisterGRPCServer(srv, stack.service)
		go func() {
			_ = srv.Serve(ln)
		}()
		t.Cleanup(func() {
			srv.GracefulStop()
			_ = ln.Close()
		})

		conn, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			t.Fatalf("grpc.NewClient: %v", err)
		}
		t.Cleanup(func() { _ = conn.Close() })

		desc := &grpc.StreamDesc{StreamName: "StreamConvert", ServerStreams: true, ClientStreams: true}

		// 1. Sending chunk before init receives immediate validation error frame without eof.
		s1, err := conn.NewStream(t.Context(), desc, GRPCMethodStreamConvert, grpc.CallContentSubtype(GRPCJSONCodecName))
		if err != nil {
			t.Fatalf("open stream 1: %v", err)
		}
		if err := s1.SendMsg(&StreamFrame{Kind: "chunk", Filename: "doc.txt", Chunk: []byte("data")}); err != nil {
			t.Fatalf("send chunk before init: %v", err)
		}
		var errFrame1 StreamFrame
		if err := s1.RecvMsg(&errFrame1); err != nil {
			t.Fatalf("recv error frame 1: %v", err)
		}
		if errFrame1.Kind != "error" || errFrame1.Error == nil || errFrame1.Error.Code != ErrorCodeValidationFailed {
			t.Fatalf("expected immediate %s error frame for chunk before init, got %+v", ErrorCodeValidationFailed, errFrame1)
		}

		// 2. Sending unauthenticated init receives immediate unauthorized error frame without eof.
		s2, err := conn.NewStream(t.Context(), desc, GRPCMethodStreamConvert, grpc.CallContentSubtype(GRPCJSONCodecName))
		if err != nil {
			t.Fatalf("open stream 2: %v", err)
		}
		if err := s2.SendMsg(&StreamFrame{
			Kind:           "init",
			TenantID:       "tenant-a",
			IdempotencyKey: "grpc-unauth-imm",
			BearerToken:    "invalid-token",
		}); err != nil {
			t.Fatalf("send unauth init: %v", err)
		}
		var errFrame2 StreamFrame
		if err := s2.RecvMsg(&errFrame2); err != nil {
			t.Fatalf("recv error frame 2: %v", err)
		}
		if errFrame2.Kind != "error" || errFrame2.Error == nil || errFrame2.Error.Code != ErrorCodeUnauthorized {
			t.Fatalf("expected immediate %s error frame for unauthenticated init, got %+v", ErrorCodeUnauthorized, errFrame2)
		}
	})

	t.Run("circuit breaker ReleaseHalfOpen prevents lockout on context.Canceled", func(t *testing.T) {
		t.Parallel()
		now := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
		var callCount atomic.Int64
		backend := &stubBackend{
			convertFn: func(ctx context.Context, _ *slog.Logger, req *ConvertRequest) ([]byte, error) {
				if callCount.Add(1) == 1 {
					return nil, context.Canceled
				}
				return GenerateDeterministicFallbackPDF(ctx, req, "recovered")
			},
		}
		adapter := NewResilientAdapter(backend, slog.New(slog.DiscardHandler), AdapterConfig{
			FailureThreshold: 1,
			FailureWindow:    30 * time.Second,
			ProbeInterval:    10 * time.Second,
			MaxRetries:       0,
			EnableFallback:   true,
		})
		defer adapter.Close()

		cb := adapter.Breaker()
		cb.now = func() time.Time { return now }
		cb.RecordFailure()
		if cb.State() != CircuitOpen {
			t.Fatalf("expected CircuitOpen")
		}

		// Advance past probe interval -> first probe is canceled, ReleaseHalfOpen frees slot.
		now = now.Add(11 * time.Second)
		req := &ConvertRequest{Documents: []DocumentInput{makeValidDoc("probe.docx", "x")}}
		if _, err := adapter.Convert(t.Context(), req, "probe-cancel"); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled on first half-open probe, got %v", err)
		}

		// Next probe must be admitted (not locked out) and close the circuit on success.
		res, err := adapter.Convert(t.Context(), req, "probe-recover")
		if err != nil || res.DegradedFallback {
			t.Fatalf("expected second half-open probe to succeed without lockout, got res=%+v err=%v", res, err)
		}
		if cb.State() != CircuitClosed {
			t.Fatalf("expected CircuitClosed after recovery probe, got %s", cb.State())
		}
	})

	t.Run("resilient adapter immediate fallback under 500ms on missing binary", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			err  error
		}{
			{name: "os.ErrNotExist", err: os.ErrNotExist},
			{name: "exec.ErrNotFound", err: exec.ErrNotFound},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				backend := &stubBackend{
					convertFn: func(_ context.Context, _ *slog.Logger, _ *ConvertRequest) ([]byte, error) {
						return nil, tc.err
					},
				}
				adapter := NewResilientAdapter(backend, slog.New(slog.DiscardHandler), AdapterConfig{
					MaxRetries:     3,
					EnableFallback: true,
				})
				defer adapter.Close()

				start := time.Now()
				res, err := adapter.Convert(t.Context(), &ConvertRequest{
					Documents: []DocumentInput{makeValidDoc("missing-bin.docx", "hello")},
				}, "missing-bin-"+tc.name)
				elapsed := time.Since(start)
				if err != nil {
					t.Fatalf("expected immediate fallback, got err=%v", err)
				}
				if !res.DegradedFallback || res.Attempts != 1 {
					t.Fatalf("expected immediate single-attempt fallback, got degraded=%v attempts=%d", res.DegradedFallback, res.Attempts)
				}
				if elapsed >= 500*time.Millisecond {
					t.Fatalf("immediate fallback took %v, exceeding 500ms SLA", elapsed)
				}
				if !bytes.HasPrefix(res.PDFBytes, []byte("%PDF-")) {
					t.Fatalf("fallback output missing %%PDF- header")
				}
				t.Logf("missing_binary_fallback_%s=%v", tc.name, elapsed)
			})
		}
	})
}

// TestLibreOfficeErrorClassificationAndReplayStatus verifies conversion error classification and HTTP status mapping.
func TestLibreOfficeErrorClassificationAndReplayStatus(t *testing.T) {
	t.Parallel()

	t.Run("LibreOfficeConverterBackend error classification", func(t *testing.T) {
		t.Parallel()
		logger := slog.New(slog.DiscardHandler)
		req := &ConvertRequest{
			Documents: []DocumentInput{makeValidDoc("classify.docx", "payload")},
		}

		clientCases := []struct {
			name string
			err  error
		}{
			{name: "ErrInvalidPdfFormats", err: libreofficeapi.ErrInvalidPdfFormats},
			{name: "ErrInvalidPassword", err: libreofficeapi.ErrInvalidPassword},
			{name: "ErrLoadFailed", err: libreofficeapi.ErrLoadFailed},
			{name: "MissingFontsError", err: &libreofficeapi.MissingFontsError{Fonts: []string{"Minion Pro"}}},
			{name: "context.Canceled", err: context.Canceled},
		}

		for _, tc := range clientCases {
			mock := &libreofficeapi.ApiMock{
				PdfMock: func(_ context.Context, _ *slog.Logger, _, _ string, _ libreofficeapi.Options) error {
					return tc.err
				},
				ExtensionsMock: func() []string { return []string{".docx"} },
			}
			backend := NewLibreOfficeConverterBackend(mock)
			_, err := backend.ConvertToPDF(t.Context(), logger, req)
			if err == nil {
				t.Fatalf("%s: expected error, got nil", tc.name)
			}
			var retryable *RetryableError
			if errors.As(err, &retryable) {
				t.Fatalf("%s: must not be wrapped as RetryableError, got %v", tc.name, err)
			}
			if tc.name == "MissingFontsError" {
				var mf *libreofficeapi.MissingFontsError
				if !errors.As(err, &mf) {
					t.Fatalf("expected *MissingFontsError unwrap, got %v", err)
				}
			} else if !errors.Is(err, tc.err) {
				t.Fatalf("%s: expected errors.Is match, got %v", tc.name, err)
			}
		}

		// Generic lok startup failure wraps in RetryableError and triggers immediate fallback.
		lokErr := errors.New("start lok: exit status 1")
		lokMock := &libreofficeapi.ApiMock{
			PdfMock: func(_ context.Context, _ *slog.Logger, _, _ string, _ libreofficeapi.Options) error {
				return lokErr
			},
			ExtensionsMock: func() []string { return []string{".docx"} },
		}
		lokBackend := NewLibreOfficeConverterBackend(lokMock)
		_, gotLokErr := lokBackend.ConvertToPDF(t.Context(), logger, req)
		var retryable *RetryableError
		if !errors.As(gotLokErr, &retryable) {
			t.Fatalf("expected lok startup failure wrapped in RetryableError, got %v", gotLokErr)
		}
		if !isImmediateUnavailableError(gotLokErr) {
			t.Fatalf("expected isImmediateUnavailableError=true for %v", gotLokErr)
		}

		adapter := NewResilientAdapter(lokBackend, logger, AdapterConfig{
			MaxRetries:     3,
			EnableFallback: true,
		})
		defer adapter.Close()
		res, err := adapter.Convert(t.Context(), req, "lok-startup-fallback")
		if err != nil || !res.DegradedFallback || res.Attempts != 1 {
			t.Fatalf("expected immediate single-attempt fallback on lok startup error, got res=%+v err=%v", res, err)
		}
	})

	t.Run("statusForErrorEnvelope and classifyHTTPStatus mappings", func(t *testing.T) {
		t.Parallel()
		envCases := []struct {
			name string
			env  *ErrorEnvelope
			want int
		}{
			{name: "nil envelope", env: nil, want: http.StatusServiceUnavailable},
			{name: "unauthorized", env: &ErrorEnvelope{Code: ErrorCodeUnauthorized}, want: http.StatusUnauthorized},
			{name: "forbidden", env: &ErrorEnvelope{Code: ErrorCodeForbidden}, want: http.StatusForbidden},
			{name: "not found", env: &ErrorEnvelope{Code: ErrorCodeNotFound}, want: http.StatusNotFound},
			{name: "conflict", env: &ErrorEnvelope{Code: ErrorCodeConflict}, want: http.StatusConflict},
			{name: "backpressure", env: &ErrorEnvelope{Code: ErrorCodeBackpressure}, want: http.StatusTooManyRequests},
			{name: "validation failed", env: &ErrorEnvelope{Code: ErrorCodeValidationFailed}, want: http.StatusUnprocessableEntity},
			{name: "provider unavailable", env: &ErrorEnvelope{Code: ErrorCodeProviderUnavailable}, want: http.StatusServiceUnavailable},
			{name: "unknown code", env: &ErrorEnvelope{Code: "OTHER"}, want: http.StatusServiceUnavailable},
		}
		for _, tc := range envCases {
			if got := statusForErrorEnvelope(tc.env); got != tc.want {
				t.Fatalf("statusForErrorEnvelope(%s) = %d, want %d", tc.name, got, tc.want)
			}
		}

		stack := newTestServiceStack(t, &stubBackend{}, string(AuthModeLocalRBAC), "tok-a:tenant-a:operator", "", false, 4, 16)
		svcCases := []struct {
			name     string
			err      error
			wantCode int
			wantErr  string
		}{
			{name: "RetryableError", err: &RetryableError{Err: errors.New("pool restart")}, wantCode: http.StatusServiceUnavailable, wantErr: ErrorCodeProviderUnavailable},
			{name: "ErrBackpressureSaturated", err: ErrBackpressureSaturated, wantCode: http.StatusTooManyRequests, wantErr: ErrorCodeBackpressure},
			{name: "ErrMacroBlocked", err: ErrMacroBlocked, wantCode: http.StatusUnprocessableEntity, wantErr: ErrorCodeValidationFailed},
			{name: "ErrArchiveUnsafe", err: ErrArchiveUnsafe, wantCode: http.StatusUnprocessableEntity, wantErr: ErrorCodeValidationFailed},
			{name: "ErrInvalidSchema", err: ErrInvalidSchema, wantCode: http.StatusBadRequest, wantErr: ErrorCodeValidationFailed},
			{name: "unknown internal", err: errors.New("unexpected"), wantCode: http.StatusServiceUnavailable, wantErr: ErrorCodeProviderUnavailable},
		}
		for _, tc := range svcCases {
			gotStatus, gotEnv := stack.service.classifyHTTPStatus(tc.err, "corr-test")
			if gotStatus != tc.wantCode || gotEnv.Code != tc.wantErr {
				t.Fatalf("classifyHTTPStatus(%s) = (%d, %s), want (%d, %s)", tc.name, gotStatus, gotEnv.Code, tc.wantCode, tc.wantErr)
			}
		}

		if isImmediateUnavailableError(nil) || isTransientConversionError(nil) {
			t.Fatalf("expected nil errors to be non-transient and non-immediate")
		}
		if (&Module{}).AsyncCount() != 0 {
			t.Fatalf("expected AsyncCount=0 on uninitialized Module")
		}

		e := echo.New()
		r1 := httptest.NewRequestWithContext(t.Context(), http.MethodGet, routeBasePath, nil)
		r1.Header.Set("Gotenberg-Trace", "trace-1")
		if got := correlationIDFromEcho(e.NewContext(r1, httptest.NewRecorder())); got != "trace-1" {
			t.Fatalf("expected trace-1, got %q", got)
		}
		r2 := httptest.NewRequestWithContext(t.Context(), http.MethodGet, routeBasePath, nil)
		r2.Header.Set("X-Correlation-ID", "corr-2")
		if got := correlationIDFromEcho(e.NewContext(r2, httptest.NewRecorder())); got != "corr-2" {
			t.Fatalf("expected corr-2, got %q", got)
		}
	})
}
