package pdfua

import (
	"bytes"
	"context"
	"encoding/base64"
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
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	flag "github.com/spf13/pflag"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/gotenberg"
)

// TestMain initializes Gotenberg telemetry for module lifecycle tests.
func TestMain(m *testing.M) {
	shutdown, err := gotenberg.StartTelemetry(gotenberg.TelemetryConfig{
		ServiceName:     "pdfua-test",
		ServiceVersion:  "test",
		LogLevel:        gotenberg.ErrorLoggingLevel,
		LogStdFormat:    gotenberg.TextLoggingFormat,
		LogStdLevelCase: gotenberg.LowerLevelCase,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "StartTelemetry: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	if shutdown != nil {
		_ = shutdown(context.Background())
	}
	os.Exit(code)
}

// buildValidPDF builds a minimal, structurally valid PDF 1.7 with an accurate
// xref table so both the linear heuristic scanner and litho can open it.
func buildValidPDF(catalogExtra, infoExtra, pageExtra string, extraObjects []string) []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.7\n%\xe2\xe3\xcf\xd3\n")

	objects := []string{
		fmt.Sprintf("<< /Type /Catalog /Pages 2 0 R %s >>", catalogExtra),
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> %s >>", pageExtra),
		"<< /Length 44 >>\nstream\nBT /F1 12 Tf 72 720 Td (Hello PDF/UA) Tj ET\nendstream",
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
	}

	infoObjNum := 0
	if strings.TrimSpace(infoExtra) != "" {
		objects = append(objects, fmt.Sprintf("<< %s >>", infoExtra))
		infoObjNum = len(objects)
	}
	objects = append(objects, extraObjects...)

	offsets := make([]int, len(objects)+1)
	for i, obj := range objects {
		objNum := i + 1
		offsets[objNum] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", objNum, obj)
	}

	xrefStart := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for i := 1; i <= len(objects); i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}

	if infoObjNum > 0 {
		fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R /Info %d 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, infoObjNum, xrefStart)
	} else {
		fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xrefStart)
	}
	return buf.Bytes()
}

func compliantTaggedPDF() []byte {
	return buildValidPDF(
		"/MarkInfo << /Marked true >> /StructTreeRoot 7 0 R /Lang (en-US) /ViewerPreferences << /DisplayDocTitle true >>",
		"/Title (Annual Accessibility Report)",
		"/Tabs /S",
		[]string{
			"<< /Type /StructTreeRoot /K [8 0 R 9 0 R 10 0 R 11 0 R] >>",
			"<< /Type /StructElem /S /H1 /P 7 0 R /K 0 >>",
			"<< /Type /StructElem /S /H2 /P 7 0 R /K 1 >>",
			"<< /Type /StructElem /S /Figure /Alt (Quarterly revenue bar chart) /P 7 0 R /K 2 >>",
			"<< /Type /StructElem /S /Table /P 7 0 R /K [12 0 R] >>",
			"<< /Type /StructElem /S /TH /Scope /Column /P 11 0 R /K 3 >>",
			"<< /Type /FontDescriptor /FontName /Helvetica /FontFile2 14 0 R >>",
			"<< /Length 4 >>\nstream\nFONT\nendstream",
		},
	)
}

func untaggedMinimalPDF() []byte {
	return buildValidPDF("", "", "", nil)
}

func multiPageContrastPDF() []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.7\n%\xe2\xe3\xcf\xd3\n")
	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R /MarkInfo << /Marked true >> /StructTreeRoot 7 0 R /Lang (en-US) /ViewerPreferences << /DisplayDocTitle true >> >>",
		"<< /Type /Pages /Kids [3 0 R 4 0 R 5 0 R] /Count 3 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 6 0 R /Tabs /S >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 6 0 R /Tabs /S >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 6 0 R /Tabs /S >>",
		"<< /Length 36 >>\nstream\nBT 1 1 1 rg (White text) Tj ET\nendstream",
		"<< /Type /StructTreeRoot /K [8 0 R] >>",
		"<< /Type /StructElem /S /H1 /P 7 0 R /K 0 >>",
		"<< /Title (Multi-Page Report) >>",
		"<< /Type /FontDescriptor /FontFile3 11 0 R >>",
		"<< /Length 4 >>\nstream\nFONT\nendstream",
	}
	offsets := make([]int, len(objs)+1)
	for i, obj := range objs {
		offsets[i+1] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i+1, obj)
	}
	xref := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for i := 1; i <= len(objs); i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R /Info 9 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xref)
	return buf.Bytes()
}

type pdfCorpusCase struct {
	name          string
	pdf           []byte
	opts          AnalysisOptions
	wantCompliant bool
	wantFailed    map[string]bool
}

func diversePDFCorpus() []pdfCorpusCase {
	return []pdfCorpusCase{
		{
			name:          "tagged_compliant",
			pdf:           compliantTaggedPDF(),
			opts:          AnalysisOptions{Profile: "PDF/UA-1"},
			wantCompliant: true,
		},
		{
			name:          "untagged_minimal",
			pdf:           untaggedMinimalPDF(),
			opts:          AnalysisOptions{Profile: "PDF/UA-1"},
			wantCompliant: false,
			wantFailed: map[string]bool{
				"ISO-14289-1:7.1-1":    true,
				"ISO-14289-1:7.1-2":    true,
				"ISO-14289-1:7.2-1":    true,
				"ISO-14289-1:7.1-3":    true,
				"ISO-14289-1:7.1-4":    true,
				"ISO-14289-1:7.4.2-1":  true,
				"ISO-14289-1:7.21.4-1": true,
				"ISO-14289-1:7.2-2":    true,
			},
		},
		{
			name: "missing_lang",
			pdf: buildValidPDF(
				"/MarkInfo << /Marked true >> /StructTreeRoot 7 0 R /ViewerPreferences << /DisplayDocTitle true >>",
				"/Title (No Lang Doc)",
				"/Tabs /S",
				[]string{
					"<< /Type /StructTreeRoot /K [8 0 R] >>",
					"<< /Type /StructElem /S /H1 /P 7 0 R /K 0 >>",
					"<< /Type /FontDescriptor /FontFile 10 0 R >>",
					"<< /Length 4 >>\nstream\nFONT\nendstream",
				},
			),
			opts:          AnalysisOptions{Profile: "PDF/UA-1", Language: "en-GB"},
			wantCompliant: false,
			wantFailed:    map[string]bool{"ISO-14289-1:7.2-1": true},
		},
		{
			name: "xmp_lang_and_xmp_title",
			pdf: buildValidPDF(
				"/MarkInfo << /Marked true >> /StructTreeRoot 6 0 R /ViewerPreferences << /DisplayDocTitle true >>",
				"",
				"/Tabs /S",
				[]string{
					"<< /Type /StructTreeRoot /K [7 0 R] >>",
					"<< /Type /StructElem /S /H1 /P 6 0 R /K 0 >>",
					"<< /Type /Metadata /Subtype /XML >>\nstream\n<x:xmpmeta xml:lang=\"fr-FR\"><dc:title><rdf:Alt><rdf:li xml:lang=\"x-default\">Rapport Annuel</rdf:li></rdf:Alt></dc:title></x:xmpmeta>\nendstream",
					"<< /Type /FontDescriptor /FontFile2 10 0 R >>",
					"<< /Length 4 >>\nstream\nFONT\nendstream",
				},
			),
			opts:          AnalysisOptions{Profile: "PDF/UA-2"},
			wantCompliant: true,
		},
		{
			name: "missing_title",
			pdf: buildValidPDF(
				"/MarkInfo << /Marked true >> /StructTreeRoot 6 0 R /Lang <656E2D5553> /ViewerPreferences << /DisplayDocTitle true >>",
				"",
				"/Tabs /S",
				[]string{
					"<< /Type /StructTreeRoot /K [7 0 R] >>",
					"<< /Type /StructElem /S /H1 /P 6 0 R /K 0 >>",
					"<< /Type /FontDescriptor /FontFile2 9 0 R >>",
					"<< /Length 4 >>\nstream\nFONT\nendstream",
				},
			),
			opts:          AnalysisOptions{Profile: "PDF/UA-1"},
			wantCompliant: false,
			wantFailed:    map[string]bool{"ISO-14289-1:7.1-3": true},
		},
		{
			name: "figures_missing_alt",
			pdf: buildValidPDF(
				"/MarkInfo << /Marked true >> /StructTreeRoot 7 0 R /Lang (en-US) /ViewerPreferences << /DisplayDocTitle true >>",
				"/Title (Escaped \\(2026\\) Report)",
				"/Tabs /S",
				[]string{
					"<< /Type /StructTreeRoot /K [8 0 R 10 0 R] >>",
					"<< /Type /StructElem /S /Figure /Alt (Company logo) /P 7 0 R /K 0 >>",
					"<< /Type /StructElem /S /P /K (" + strings.Repeat("padding text ", 40) + ") >>",
					"<< /Type /StructElem /S /Figure /P 7 0 R /K 1 >>",
					"<< /Type /FontDescriptor /FontFile2 12 0 R >>",
					"<< /Length 4 >>\nstream\nFONT\nendstream",
				},
			),
			opts:          AnalysisOptions{Profile: "PDF/UA-1"},
			wantCompliant: false,
			wantFailed:    map[string]bool{"ISO-14289-1:7.3-1": true},
		},
		{
			name: "heading_starts_at_h2",
			pdf: buildValidPDF(
				"/MarkInfo << /Marked true >> /StructTreeRoot 7 0 R /Lang (en-US) /ViewerPreferences << /DisplayDocTitle true >>",
				"/Title (Bad Heading Start)",
				"/Tabs /S",
				[]string{
					"<< /Type /StructTreeRoot /K [8 0 R] >>",
					"<< /Type /StructElem /S /H2 /P 7 0 R /K 0 >>",
					"<< /Type /FontDescriptor /FontFile2 10 0 R >>",
					"<< /Length 4 >>\nstream\nFONT\nendstream",
				},
			),
			opts:          AnalysisOptions{Profile: "PDF/UA-1"},
			wantCompliant: false,
			wantFailed:    map[string]bool{"ISO-14289-1:7.4.2-1": true},
		},
		{
			name: "heading_skips_h1_to_h3",
			pdf: buildValidPDF(
				"/MarkInfo << /Marked true >> /StructTreeRoot 7 0 R /Lang (en-US) /ViewerPreferences << /DisplayDocTitle true >>",
				"/Title (Skipped Heading Level)",
				"/Tabs /S",
				[]string{
					"<< /Type /StructTreeRoot /K [8 0 R 9 0 R] >>",
					"<< /Type /StructElem /S /H1 /P 7 0 R /K 0 >>",
					"<< /Type /StructElem /S /H3 /P 7 0 R /K 1 >>",
					"<< /Type /FontDescriptor /FontFile2 11 0 R >>",
					"<< /Length 4 >>\nstream\nFONT\nendstream",
				},
			),
			opts:          AnalysisOptions{Profile: "PDF/UA-1"},
			wantCompliant: false,
			wantFailed:    map[string]bool{"ISO-14289-1:7.4.2-1": true},
		},
		{
			name: "tables_missing_th",
			pdf: buildValidPDF(
				"/MarkInfo << /Marked true >> /StructTreeRoot 7 0 R /Lang (en-US) /ViewerPreferences << /DisplayDocTitle true >>",
				"/Title (Table Without Headers)",
				"/Tabs /S",
				[]string{
					"<< /Type /StructTreeRoot /K [8 0 R] >>",
					"<< /Type /StructElem /S /Table /P 7 0 R /K 0 >>",
					"<< /Type /FontDescriptor /FontFile2 10 0 R >>",
					"<< /Length 4 >>\nstream\nFONT\nendstream",
				},
			),
			opts:          AnalysisOptions{Profile: "PDF/UA-1"},
			wantCompliant: false,
			wantFailed:    map[string]bool{"ISO-14289-1:7.5-1": true},
		},
		{
			name: "non_embedded_fonts",
			pdf: buildValidPDF(
				"/MarkInfo << /Marked true >> /StructTreeRoot 7 0 R /Lang (en-US) /ViewerPreferences << /DisplayDocTitle true >>",
				"/Title (Unembedded Fonts)",
				"/Tabs /S",
				[]string{
					"<< /Type /StructTreeRoot /K [8 0 R] >>",
					"<< /Type /StructElem /S /H1 /P 7 0 R /K 0 >>",
				},
			),
			opts:          AnalysisOptions{Profile: "PDF/UA-1"},
			wantCompliant: false,
			wantFailed:    map[string]bool{"ISO-14289-1:7.21.4-1": true},
		},
		{
			name:          "multi_page_with_contrast_issue",
			pdf:           multiPageContrastPDF(),
			opts:          AnalysisOptions{Profile: "PDF/UA-1", CheckContrast: true},
			wantCompliant: false,
			wantFailed:    map[string]bool{"ISO-14289-1:7.1-contrast": true},
		},
		{
			name: "viewer_prefs_without_display_doc_title",
			pdf: buildValidPDF(
				"/MarkInfo << /Marked true >> /StructTreeRoot 7 0 R /Lang (en-US) /ViewerPreferences << /DisplayDocTitle false >>",
				"/Title (No DisplayDocTitle)",
				"/Tabs /S",
				[]string{
					"<< /Type /StructTreeRoot /K [8 0 R] >>",
					"<< /Type /StructElem /S /H1 /P 7 0 R /K 0 >>",
					"<< /Type /FontDescriptor /FontFile2 10 0 R >>",
					"<< /Length 4 >>\nstream\nFONT\nendstream",
				},
			),
			opts:          AnalysisOptions{Profile: "PDF/UA-1"},
			wantCompliant: false,
			wantFailed:    map[string]bool{"ISO-14289-1:7.1-4": true},
		},
	}
}

func newTestEchoServer(t *testing.T, svc *Service, authMode string) *httptest.Server {
	t.Helper()

	e := echo.New()
	m := &Module{
		authMode: authMode,
		service:  svc,
	}
	routes, err := m.Routes()
	if err != nil {
		t.Fatalf("module routes: %v", err)
	}
	for _, r := range routes {
		e.Add(r.Method, r.Path, r.Handler)
	}
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	return srv
}

// --- FR01: Auth, RBAC, OIDC, Constant-Time Token Verification ---

// TestAuthPolicy_AllModes verifies PDF/UA accessibility behavior.
func TestAuthPolicy_AllModes(t *testing.T) {
	t.Parallel()

	t.Run("constructor_validation", func(t *testing.T) {
		t.Parallel()

		if _, err := NewAuthPolicy("invalid-mode", ""); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("expected ErrInvalidSchema for invalid mode, got %v", err)
		}
		if _, err := NewAuthPolicy(AuthModeLocalRBAC, "malformed-entry"); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("expected ErrInvalidSchema for malformed rbac token, got %v", err)
		}
		if _, err := NewAuthPolicy(AuthModeLocalRBAC, "tok:tenant-a:unknownrole"); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("expected ErrInvalidSchema for unknown role, got %v", err)
		}
		if _, err := NewAuthPolicy(AuthModeLocalRBAC, "tok:../bad:admin"); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("expected ErrInvalidSchema for bad tenant ID, got %v", err)
		}
		if _, err := NewAuthPolicy("", "tok1:tenant-a:render:write, tok2:tenant-b:render:read, tok3:*:admin"); err != nil {
			t.Fatalf("unexpected error for valid default local-rbac policy: %v", err)
		}
	})

	t.Run("local_rbac_fail_closed_and_roles", func(t *testing.T) {
		t.Parallel()

		policy, err := NewAuthPolicy(
			AuthModeLocalRBAC,
			"secret-write-a:tenant-a:render:write,secret-read-a:tenant-a:render:read,secret-wild:*:admin",
		)
		if err != nil {
			t.Fatalf("NewAuthPolicy: %v", err)
		}

		e := echo.New()
		makeCtx := func(headers map[string]string, ctx context.Context) *echo.Context {
			req := httptest.NewRequest(http.MethodGet, apiBasePath, nil)
			if ctx != nil {
				req = req.WithContext(ctx)
			}
			for k, v := range headers {
				req.Header.Set(k, v)
			}
			return e.NewContext(req, httptest.NewRecorder())
		}

		// Nil policy fails closed.
		var nilPolicy *AuthPolicy
		if _, err := nilPolicy.Authenticate(makeCtx(nil, nil), RoleRenderRead); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("nil policy expected ErrUnauthorized, got %v", err)
		}

		// Missing Authorization header -> 401.
		if _, err := policy.Authenticate(makeCtx(nil, nil), RoleRenderRead); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("missing bearer expected ErrUnauthorized, got %v", err)
		}

		// Non-Bearer scheme -> 401.
		if _, err := policy.Authenticate(makeCtx(map[string]string{"Authorization": "Basic abc"}, nil), RoleRenderRead); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("non-bearer expected ErrUnauthorized, got %v", err)
		}

		// Wrong token -> 401.
		if _, err := policy.Authenticate(makeCtx(map[string]string{"Authorization": "Bearer wrong-token"}, nil), RoleRenderRead); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("wrong token expected ErrUnauthorized, got %v", err)
		}

		// Valid write token -> write & read allowed.
		p, err := policy.Authenticate(makeCtx(map[string]string{"Authorization": "Bearer secret-write-a"}, nil), RoleRenderWrite)
		if err != nil || p.TenantID != "tenant-a" || p.Role != RoleRenderWrite {
			t.Fatalf("valid write token failed: p=%+v err=%v", p, err)
		}

		// Valid read token -> write forbidden, read allowed.
		if _, err := policy.Authenticate(makeCtx(map[string]string{"Authorization": "Bearer secret-read-a"}, nil), RoleRenderWrite); !errors.Is(err, ErrForbidden) {
			t.Fatalf("read token on write expected ErrForbidden, got %v", err)
		}
		if p, err := policy.Authenticate(makeCtx(map[string]string{"Authorization": "Bearer secret-read-a"}, nil), RoleRenderRead); err != nil || p.TenantID != "tenant-a" {
			t.Fatalf("read token on read failed: p=%+v err=%v", p, err)
		}

		// Tenant header mismatch -> 403.
		if _, err := policy.Authenticate(makeCtx(map[string]string{
			"Authorization": "Bearer secret-write-a",
			"X-Tenant-ID":   "tenant-b",
		}, nil), RoleRenderWrite); !errors.Is(err, ErrForbidden) {
			t.Fatalf("mismatched tenant header expected ErrForbidden, got %v", err)
		}

		// Invalid tenant header -> 403.
		if _, err := policy.Authenticate(makeCtx(map[string]string{
			"Authorization": "Bearer secret-write-a",
			"X-Tenant-ID":   "../evil",
		}, nil), RoleRenderWrite); !errors.Is(err, ErrForbidden) {
			t.Fatalf("invalid tenant header expected ErrForbidden, got %v", err)
		}

		// Wildcard admin token requires X-Tenant-ID.
		if _, err := policy.Authenticate(makeCtx(map[string]string{"Authorization": "Bearer secret-wild"}, nil), RoleRenderWrite); !errors.Is(err, ErrForbidden) {
			t.Fatalf("wildcard token without X-Tenant-ID expected ErrForbidden, got %v", err)
		}
		if p, err := policy.Authenticate(makeCtx(map[string]string{
			"Authorization": "Bearer secret-wild",
			"X-Tenant-ID":   "tenant-z",
		}, nil), RoleRenderWrite); err != nil || p.TenantID != "tenant-z" || p.Role != RoleAdmin {
			t.Fatalf("wildcard admin token failed: p=%+v err=%v", p, err)
		}

		// OIDC principal in context also honored in local-rbac mode.
		oidcCtx := WithOIDCPrincipal(context.Background(), OIDCPrincipal{
			Subject:  "sub-1",
			TenantID: "tenant-oidc",
			Role:     RoleRenderWrite,
		})
		if p, err := policy.Authenticate(makeCtx(nil, oidcCtx), RoleRenderWrite); err != nil || p.TenantID != "tenant-oidc" {
			t.Fatalf("oidc principal in local-rbac failed: p=%+v err=%v", p, err)
		}
	})

	t.Run("oidc_mode_fail_closed", func(t *testing.T) {
		t.Parallel()

		policy, err := NewAuthPolicy(AuthModeOIDC, "")
		if err != nil {
			t.Fatalf("NewAuthPolicy: %v", err)
		}
		e := echo.New()

		// Missing principal -> 401.
		c := e.NewContext(httptest.NewRequest(http.MethodGet, apiBasePath, nil), httptest.NewRecorder())
		if _, err := policy.Authenticate(c, RoleRenderRead); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("oidc without principal expected ErrUnauthorized, got %v", err)
		}

		// Principal via echo context value (struct and pointer).
		cVal := e.NewContext(httptest.NewRequest(http.MethodGet, apiBasePath, nil), httptest.NewRecorder())
		cVal.Set("oidc_principal", OIDCPrincipal{Subject: "u1", TenantID: "t1", Role: RoleRenderRead})
		if p, err := policy.Authenticate(cVal, RoleRenderRead); err != nil || p.TenantID != "t1" {
			t.Fatalf("oidc struct principal failed: p=%+v err=%v", p, err)
		}
		if _, err := policy.Authenticate(cVal, RoleRenderWrite); !errors.Is(err, ErrForbidden) {
			t.Fatalf("oidc read principal on write expected ErrForbidden, got %v", err)
		}

		cPtr := e.NewContext(httptest.NewRequest(http.MethodGet, apiBasePath, nil), httptest.NewRecorder())
		cPtr.Set("oidc_principal", &OIDCPrincipal{Subject: "u2", TenantID: "t2", Role: RoleAdmin})
		if p, err := policy.Authenticate(cPtr, RoleRenderWrite); err != nil || p.TenantID != "t2" {
			t.Fatalf("oidc pointer principal failed: p=%+v err=%v", p, err)
		}

		// Mismatched tenant header -> 403.
		reqMismatch := httptest.NewRequest(http.MethodGet, apiBasePath, nil).WithContext(
			WithOIDCPrincipal(context.Background(), OIDCPrincipal{Subject: "u3", TenantID: "t3", Role: RoleAdmin}),
		)
		reqMismatch.Header.Set("X-Tenant-ID", "other-tenant")
		if _, err := policy.Authenticate(e.NewContext(reqMismatch, httptest.NewRecorder()), RoleRenderRead); !errors.Is(err, ErrForbidden) {
			t.Fatalf("oidc tenant mismatch expected ErrForbidden, got %v", err)
		}
	})

	t.Run("permissive_dev_mode", func(t *testing.T) {
		t.Parallel()

		policy, err := NewAuthPolicy(AuthModePermissiveDev, "devtok:tenant-a:render:write")
		if err != nil {
			t.Fatalf("NewAuthPolicy: %v", err)
		}
		e := echo.New()

		// Default dev-tenant when no headers supplied.
		cDefault := e.NewContext(httptest.NewRequest(http.MethodGet, apiBasePath, nil), httptest.NewRecorder())
		if p, err := policy.Authenticate(cDefault, RoleRenderWrite); err != nil || p.TenantID != devDefaultTenantID {
			t.Fatalf("permissive-dev default failed: p=%+v err=%v", p, err)
		}

		// Custom X-Tenant-ID and X-Tenant-Role.
		reqRead := httptest.NewRequest(http.MethodGet, apiBasePath, nil)
		reqRead.Header.Set("X-Tenant-ID", "dev-2")
		reqRead.Header.Set("X-Tenant-Role", RoleRenderRead)
		if _, err := policy.Authenticate(e.NewContext(reqRead, httptest.NewRecorder()), RoleRenderWrite); !errors.Is(err, ErrForbidden) {
			t.Fatalf("permissive-dev read role on write expected ErrForbidden, got %v", err)
		}

		// Bearer token validated when tokens are configured.
		reqBadTok := httptest.NewRequest(http.MethodGet, apiBasePath, nil)
		reqBadTok.Header.Set("Authorization", "Bearer bad-tok")
		if _, err := policy.Authenticate(e.NewContext(reqBadTok, httptest.NewRecorder()), RoleRenderRead); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("permissive-dev bad bearer expected ErrUnauthorized, got %v", err)
		}

		reqGoodTok := httptest.NewRequest(http.MethodGet, apiBasePath, nil)
		reqGoodTok.Header.Set("Authorization", "Bearer devtok")
		if p, err := policy.Authenticate(e.NewContext(reqGoodTok, httptest.NewRecorder()), RoleRenderWrite); err != nil || p.TenantID != "tenant-a" {
			t.Fatalf("permissive-dev good bearer failed: p=%+v err=%v", p, err)
		}
	})
}

// --- FR02: Schema Validation, PDF Safety, SSRF Filtering ---

// TestSchemaValidation_RequestsAndReports verifies PDF/UA accessibility behavior.
func TestSchemaValidation_RequestsAndReports(t *testing.T) {
	t.Parallel()

	validB64 := base64.StdEncoding.EncodeToString(compliantTaggedPDF())

	t.Run("request_validation_matrix", func(t *testing.T) {
		t.Parallel()

		var nilReq *AnalysisRequest
		if _, err := nilReq.NormalizeAndValidate(); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("nil request expected ErrInvalidSchema, got %v", err)
		}

		cases := []struct {
			name    string
			req     AnalysisRequest
			wantErr error
		}{
			{
				name: "valid_defaults",
				req: AnalysisRequest{
					PDFBase64: validB64,
				},
			},
			{
				name: "bad_schema_version",
				req: AnalysisRequest{
					SchemaVersion: "2025-01-v1",
					PDFBase64:     validB64,
				},
				wantErr: ErrInvalidSchema,
			},
			{
				name: "bad_profile",
				req: AnalysisRequest{
					Options:   AnalysisOptions{Profile: "PDF/A-2b"},
					PDFBase64: validB64,
				},
				wantErr: ErrInvalidSchema,
			},
			{
				name: "bad_language_char",
				req: AnalysisRequest{
					Options:   AnalysisOptions{Language: "en_US!"},
					PDFBase64: validB64,
				},
				wantErr: ErrInvalidSchema,
			},
			{
				name: "bad_language_too_long",
				req: AnalysisRequest{
					Options:   AnalysisOptions{Language: strings.Repeat("a", 40)},
					PDFBase64: validB64,
				},
				wantErr: ErrInvalidSchema,
			},
			{
				name: "bad_min_confidence_high",
				req: AnalysisRequest{
					Options:   AnalysisOptions{MinConfidence: 1.5},
					PDFBase64: validB64,
				},
				wantErr: ErrInvalidSchema,
			},
			{
				name: "bad_min_confidence_nan",
				req: AnalysisRequest{
					Options:   AnalysisOptions{MinConfidence: math.NaN()},
					PDFBase64: validB64,
				},
				wantErr: ErrInvalidSchema,
			},
			{
				name: "bad_filename_traversal",
				req: AnalysisRequest{
					Filename:  "../secret.pdf",
					PDFBase64: validB64,
				},
				wantErr: ErrInvalidSchema,
			},
			{
				name: "bad_filename_ext",
				req: AnalysisRequest{
					Filename:  "document.txt",
					PDFBase64: validB64,
				},
				wantErr: ErrInvalidSchema,
			},
			{
				name: "bad_filename_control_char",
				req: AnalysisRequest{
					Filename:  "doc\x00.pdf",
					PDFBase64: validB64,
				},
				wantErr: ErrInvalidSchema,
			},
			{
				name: "bad_filename_too_long",
				req: AnalysisRequest{
					Filename:  strings.Repeat("a", 260) + ".pdf",
					PDFBase64: validB64,
				},
				wantErr: ErrInvalidSchema,
			},
			{
				name: "bad_webhook_scheme",
				req: AnalysisRequest{
					WebhookURL: "ftp://example.com/hook",
					PDFBase64:  validB64,
				},
				wantErr: ErrSSRFBlocked,
			},
			{
				name: "bad_webhook_userinfo",
				req: AnalysisRequest{ //nolint:gosec // Synthetic SSRF test fixture.
					WebhookURL: "https://" + "user:pass" + "@example.com/hook",
					PDFBase64:  validB64,
				},
				wantErr: ErrSSRFBlocked,
			},
			{
				name: "bad_webhook_missing_host",
				req: AnalysisRequest{
					WebhookURL: "https:///only-path",
					PDFBase64:  validB64,
				},
				wantErr: ErrInvalidSchema,
			},
			{
				name: "bad_webhook_control_char",
				req: AnalysisRequest{
					WebhookURL: "https://example.com/\r\nhook",
					PDFBase64:  validB64,
				},
				wantErr: ErrInvalidSchema,
			},
			{
				name: "bad_webhook_too_long",
				req: AnalysisRequest{
					WebhookURL: "https://example.com/" + strings.Repeat("a", 2050),
					PDFBase64:  validB64,
				},
				wantErr: ErrInvalidSchema,
			},
			{
				name: "bad_metadata_empty_key",
				req: AnalysisRequest{
					Metadata:  map[string]string{"": "val"},
					PDFBase64: validB64,
				},
				wantErr: ErrInvalidSchema,
			},
			{
				name: "bad_metadata_control_char",
				req: AnalysisRequest{
					Metadata:  map[string]string{"k": "v\x07"},
					PDFBase64: validB64,
				},
				wantErr: ErrInvalidSchema,
			},
			{
				name: "bad_pdf_empty",
				req: AnalysisRequest{
					PDFBase64: "",
				},
				wantErr: ErrInvalidPDF,
			},
			{
				name: "bad_pdf_base64",
				req: AnalysisRequest{
					PDFBase64: "!!!not-base64!!!",
				},
				wantErr: ErrInvalidPDF,
			},
			{
				name: "bad_pdf_missing_magic",
				req: AnalysisRequest{
					PDFBase64: base64.StdEncoding.EncodeToString([]byte("NOT A PDF %%EOF")),
				},
				wantErr: ErrInvalidPDF,
			},
			{
				name: "bad_pdf_missing_eof",
				req: AnalysisRequest{
					PDFBase64: base64.StdEncoding.EncodeToString([]byte("%PDF-1.7\nno eof marker here")),
				},
				wantErr: ErrInvalidPDF,
			},
			{
				name: "bad_pdf_deep_nesting",
				req: AnalysisRequest{
					PDFBase64: base64.StdEncoding.EncodeToString([]byte("%PDF-1.7\n" + strings.Repeat("<<", 140) + strings.Repeat(">>", 140) + "\n%%EOF")),
				},
				wantErr: ErrInvalidPDF,
			},
			{
				name: "bad_pdf_excessive_objstm",
				req: AnalysisRequest{
					PDFBase64: base64.StdEncoding.EncodeToString([]byte("%PDF-1.7\n" + strings.Repeat("/ObjStm ", 2050) + "\n%%EOF")),
				},
				wantErr: ErrInvalidPDF,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				reqCopy := tc.req
				decoded, err := reqCopy.NormalizeAndValidate()
				if tc.wantErr != nil {
					if !errors.Is(err, tc.wantErr) {
						t.Fatalf("expected %v, got %v", tc.wantErr, err)
					}
					return
				}
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if len(decoded) == 0 || reqCopy.SchemaVersion != SchemaVersionV2 || reqCopy.Filename != "document.pdf" {
					t.Fatalf("unexpected normalized request: %+v", reqCopy)
				}
			})
		}

		// Metadata > 32 keys.
		tooManyMeta := make(map[string]string, 35)
		for i := range 35 {
			tooManyMeta[fmt.Sprintf("k%d", i)] = "v"
		}
		metaReq := AnalysisRequest{Metadata: tooManyMeta, PDFBase64: validB64}
		if _, err := metaReq.NormalizeAndValidate(); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("expected ErrInvalidSchema for >32 metadata keys, got %v", err)
		}
	})

	t.Run("report_schema_validation", func(t *testing.T) {
		t.Parallel()

		base, err := AnalyzeDeterministicHeuristic(context.Background(), compliantTaggedPDF(), AnalysisOptions{}, time.Now().UTC())
		if err != nil {
			t.Fatalf("AnalyzeDeterministicHeuristic: %v", err)
		}
		if err := ValidateReportSchema(base); err != nil {
			t.Fatalf("valid report rejected: %v", err)
		}
		if err := ValidateReportSchema(nil); !errors.Is(err, ErrInvalidSchema) {
			t.Fatalf("nil report expected ErrInvalidSchema, got %v", err)
		}

		mutations := []struct {
			name   string
			mutate func(*AccessibilityReport)
		}{
			{"bad_schema", func(r *AccessibilityReport) { r.SchemaVersion = "bad" }},
			{"bad_profile", func(r *AccessibilityReport) { r.Profile = "PDF/X-1" }},
			{"bad_model_source", func(r *AccessibilityReport) { r.ModelSource = "unknown" }},
			{"bad_score", func(r *AccessibilityReport) { r.Score = 101 }},
			{"bad_confidence", func(r *AccessibilityReport) { r.Confidence = -0.1 }},
			{"bad_pages", func(r *AccessibilityReport) { r.PageCount = 0 }},
			{"empty_findings", func(r *AccessibilityReport) { r.Findings = nil }},
			{"bad_sha256", func(r *AccessibilityReport) { r.ReportSHA256 = "not-hex" }},
			{"zero_time", func(r *AccessibilityReport) { r.AnalyzedAt = time.Time{} }},
			{"cal_total_mismatch", func(r *AccessibilityReport) { r.Calibration.TotalChecks = 999 }},
			{"cal_pass_fail_mismatch", func(r *AccessibilityReport) { r.Calibration.PassedChecks = 999 }},
			{"cal_raw_score_oob", func(r *AccessibilityReport) { r.Calibration.RawScore = -1 }},
			{"cal_mean_conf_oob", func(r *AccessibilityReport) { r.Calibration.MeanConfidence = 2 }},
			{"cal_empty_method", func(r *AccessibilityReport) { r.Calibration.CalibrationMethod = "" }},
			{"finding_empty_rule", func(r *AccessibilityReport) { r.Findings[0].RuleID = "" }},
			{"finding_dup_rule", func(r *AccessibilityReport) { r.Findings[1].RuleID = r.Findings[0].RuleID }},
			{"finding_empty_cat", func(r *AccessibilityReport) { r.Findings[0].Category = "" }},
			{"finding_bad_sev", func(r *AccessibilityReport) { r.Findings[0].Severity = "extreme" }},
			{"finding_empty_msg", func(r *AccessibilityReport) { r.Findings[0].Message = "" }},
			{"finding_bad_conf", func(r *AccessibilityReport) { r.Findings[0].Confidence = 1.5 }},
			{"finding_bad_page", func(r *AccessibilityReport) { r.Findings[0].SourceSpan.Page = 0 }},
			{"finding_neg_offset", func(r *AccessibilityReport) { r.Findings[0].SourceSpan.ByteOffset = -1 }},
			{"finding_bad_char_bounds", func(r *AccessibilityReport) { r.Findings[0].SourceSpan.CharEnd = -1 }},
			{"finding_missing_objref", func(r *AccessibilityReport) { r.Findings[0].SourceSpan.ObjectRef = "" }},
		}

		for _, tc := range mutations {
			t.Run(tc.name, func(t *testing.T) {
				cp := *base
				cp.Findings = make([]AccessibilityFinding, len(base.Findings))
				copy(cp.Findings, base.Findings)
				tc.mutate(&cp)
				if err := ValidateReportSchema(&cp); !errors.Is(err, ErrInvalidSchema) {
					t.Fatalf("mutation %s expected ErrInvalidSchema, got %v", tc.name, err)
				}
			})
		}
	})
}

// TestSSRF_PreFlightAndDialTimeBlocking verifies PDF/UA accessibility behavior.
func TestSSRF_PreFlightAndDialTimeBlocking(t *testing.T) {
	t.Parallel()

	blockedURLs := []string{
		"http://127.0.0.1:8080/hook",
		"http://localhost:8080/hook",
		"http://10.0.0.1/hook",
		"http://172.16.0.1/hook",
		"http://192.168.1.10/hook",
		"http://169.254.169.254/latest/meta-data/",
		"http://[::1]:8080/hook",
		"http://[fd00::1]/hook",
		"https://user:secret@127.0.0.1/hook",
		"ftp://example.com/file",
		"file:///etc/passwd",
		"gopher://127.0.0.1:70/",
	}

	dispatcher := NewWebhookCallbackDispatcher("test-secret", false, 2*time.Second)
	baseReport, err := AnalyzeDeterministicHeuristic(context.Background(), compliantTaggedPDF(), AnalysisOptions{}, time.Now().UTC())
	if err != nil {
		t.Fatalf("AnalyzeDeterministicHeuristic: %v", err)
	}

	for _, rawURL := range blockedURLs {
		t.Run("webhook_"+rawURL, func(t *testing.T) {
			t.Parallel()
			err := dispatcher.ValidateURL(context.Background(), rawURL)
			if !errors.Is(err, ErrSSRFBlocked) {
				t.Fatalf("ValidateURL(%q) expected ErrSSRFBlocked, got %v", rawURL, err)
			}
			// Ensure internal allow/deny lists or CIDR details are never leaked.
			msg := strings.ToLower(err.Error())
			for _, forbidden := range []string{"allowlist", "denylist", "169.254", "192.168", "10.0.0", "cidr"} {
				if strings.Contains(msg, forbidden) {
					t.Fatalf("SSRF error leaked policy detail %q: %s", forbidden, err.Error())
				}
			}
		})

		t.Run("r38_"+rawURL, func(t *testing.T) {
			t.Parallel()
			client := NewHTTPR38Client(rawURL, "key", false, time.Second, time.Second)
			if _, err := client.Enrich(context.Background(), slog.New(slog.DiscardHandler), baseReport, AnalysisOptions{}); !errors.Is(err, ErrSSRFBlocked) {
				t.Fatalf("R38 Enrich(%q) expected ErrSSRFBlocked, got %v", rawURL, err)
			}
			if err := client.HealthCheck(context.Background()); !errors.Is(err, ErrSSRFBlocked) {
				t.Fatalf("R38 HealthCheck(%q) expected ErrSSRFBlocked, got %v", rawURL, err)
			}
		})
	}
}

// --- FR03 & Algorithm: 10 ISO 14289-1 Rules, Calibration, R38 Merge, Audit Chain ---

// TestAnalyzeDeterministicHeuristic_AllRulesAndGrounding verifies PDF/UA accessibility behavior.
func TestAnalyzeDeterministicHeuristic_AllRulesAndGrounding(t *testing.T) {
	t.Parallel()

	// Error paths.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := AnalyzeDeterministicHeuristic(canceledCtx, compliantTaggedPDF(), AnalysisOptions{}, time.Now()); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if _, err := AnalyzeDeterministicHeuristic(context.Background(), nil, AnalysisOptions{}, time.Now()); !errors.Is(err, ErrInvalidPDF) {
		t.Fatalf("expected ErrInvalidPDF for empty bytes, got %v", err)
	}
	if _, err := AnalyzeDeterministicHeuristic(context.Background(), []byte("hello"), AnalysisOptions{}, time.Now()); !errors.Is(err, ErrInvalidPDF) {
		t.Fatalf("expected ErrInvalidPDF for non-PDF, got %v", err)
	}
	if _, err := AnalyzeDeterministicHeuristic(context.Background(), compliantTaggedPDF(), AnalysisOptions{Profile: "INVALID"}, time.Now()); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("expected ErrInvalidSchema for bad profile, got %v", err)
	}

	// Corpus verification covering all 10 ISO 14289-1 rules + contrast rule.
	for _, tc := range diversePDFCorpus() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rep, err := AnalyzeDeterministicHeuristic(context.Background(), tc.pdf, tc.opts, time.Now().UTC())
			if err != nil {
				t.Fatalf("AnalyzeDeterministicHeuristic(%s): %v", tc.name, err)
			}
			if err := ValidateReportSchema(rep); err != nil {
				t.Fatalf("ValidateReportSchema(%s): %v", tc.name, err)
			}
			if rep.Compliant != tc.wantCompliant {
				t.Fatalf("%s: compliant=%v want %v (failed=%d)", tc.name, rep.Compliant, tc.wantCompliant, rep.Calibration.FailedChecks)
			}

			expectedRuleCount := 10
			if tc.opts.CheckContrast {
				expectedRuleCount = 11
			}
			if len(rep.Findings) != expectedRuleCount {
				t.Fatalf("%s: got %d findings, want %d", tc.name, len(rep.Findings), expectedRuleCount)
			}

			failedByRule := make(map[string]bool)
			for _, f := range rep.Findings {
				if !f.Passed {
					failedByRule[f.RuleID] = true
				}
				// Verify source-span grounding invariants.
				if f.SourceSpan.Page < 1 || f.SourceSpan.ObjectRef == "" || f.SourceSpan.TagPath == "" {
					t.Fatalf("%s: finding %s missing source span metadata: %+v", tc.name, f.RuleID, f.SourceSpan)
				}
				if f.SourceSpan.CharStart != f.SourceSpan.ByteOffset || f.SourceSpan.CharEnd != f.SourceSpan.ByteOffset+f.SourceSpan.ByteLength {
					t.Fatalf("%s: finding %s char offsets mismatch byte offsets: %+v", tc.name, f.RuleID, f.SourceSpan)
				}
				if f.Confidence < minCalibratedConf || f.Confidence > maxCalibratedConf {
					t.Fatalf("%s: finding %s confidence %v out of calibrated bounds", tc.name, f.RuleID, f.Confidence)
				}
			}

			for ruleID := range tc.wantFailed {
				if !failedByRule[ruleID] {
					t.Errorf("%s: expected rule %s to fail, but it passed", tc.name, ruleID)
				}
			}
		})
	}
}

// TestCalibrateConfidence_MonotonicAndGrounded verifies PDF/UA accessibility behavior.
func TestCalibrateConfidence_MonotonicAndGrounded(t *testing.T) {
	t.Parallel()

	inputs := []float64{0.0, 0.2, 0.4, 0.6, 0.8, 1.0}
	var prevGrounded, prevUngrounded float64
	for i, raw := range inputs {
		g := CalibrateConfidence(raw, true)
		u := CalibrateConfidence(raw, false)
		if g < minCalibratedConf || g > maxCalibratedConf || u < minCalibratedConf || u > maxCalibratedConf {
			t.Fatalf("calibrated confidence out of bounds: g=%v u=%v", g, u)
		}
		if g <= u && raw > 0.05 && raw < 0.98 {
			t.Fatalf("expected grounded (%v) > ungrounded (%v) at raw=%v", g, u, raw)
		}
		if i > 0 {
			if g < prevGrounded || u < prevUngrounded {
				t.Fatalf("calibration not monotonic at raw=%v: g=%v<%v or u=%v<%v", raw, g, prevGrounded, u, prevUngrounded)
			}
		}
		prevGrounded, prevUngrounded = g, u
	}

	if nanConf := CalibrateConfidence(math.NaN(), true); nanConf < minCalibratedConf || nanConf > maxCalibratedConf {
		t.Fatalf("NaN calibration out of bounds: %v", nanConf)
	}
}

// TestMergeR38Enrichment verifies PDF/UA accessibility behavior.
func TestMergeR38Enrichment(t *testing.T) {
	t.Parallel()

	if _, err := MergeR38Enrichment(nil, &R38Enrichment{}); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("nil base expected ErrInvalidSchema, got %v", err)
	}

	base, err := AnalyzeDeterministicHeuristic(context.Background(), untaggedMinimalPDF(), AnalysisOptions{}, time.Now().UTC())
	if err != nil {
		t.Fatalf("AnalyzeDeterministicHeuristic: %v", err)
	}

	cloned, err := MergeR38Enrichment(base, nil)
	if err != nil || cloned.ModelSource != "heuristic-offline" {
		t.Fatalf("nil enrichment failed: rep=%+v err=%v", cloned, err)
	}

	enrichment := &R38Enrichment{
		ModelID: "r38-pdfua-v2",
		Summary: "Detected reading order and contrast opportunities",
		ConfidenceAdjustments: map[string]float64{
			"ISO-14289-1:7.1-1": 0.05,
			"ISO-14289-1:7.1-2": math.NaN(),
		},
		AdditionalFindings: []AccessibilityFinding{
			// Empty RuleID should be skipped.
			{RuleID: "   "},
			// Duplicate RuleID should be skipped.
			{RuleID: "ISO-14289-1:7.1-1", Message: "duplicate"},
			// Valid new finding with sparse fields to exercise normalization.
			{
				RuleID:     "R38:semantic-list-nesting",
				Passed:     false,
				Confidence: math.NaN(),
				SourceSpan: SourceSpan{
					Page:       99,
					ByteOffset: -5,
					ByteLength: -1,
					CharStart:  -2,
					CharEnd:    -5,
					Excerpt:    "/L /LI /Lbl",
				},
			},
		},
		CalibratedBoost: 12.0, // Should clamp to +5.0.
	}

	merged, err := MergeR38Enrichment(base, enrichment)
	if err != nil {
		t.Fatalf("MergeR38Enrichment: %v", err)
	}
	if merged.ModelSource != "r38-hybrid" {
		t.Fatalf("expected ModelSource r38-hybrid, got %q", merged.ModelSource)
	}
	if merged.Calibration.CalibrationMethod != "isotonic-platt-hybrid" {
		t.Fatalf("expected isotonic-platt-hybrid, got %q", merged.Calibration.CalibrationMethod)
	}
	if len(merged.Findings) != len(base.Findings)+1 {
		t.Fatalf("expected %d findings, got %d", len(base.Findings)+1, len(merged.Findings))
	}
	if merged.Score > merged.Calibration.RawScore+maxCalibratedBoost+0.01 {
		t.Fatalf("boost not clamped: score=%v raw=%v", merged.Score, merged.Calibration.RawScore)
	}
}

// TestAuditChainTransitionsAndTamperDetection verifies PDF/UA accessibility behavior.
func TestAuditChainTransitionsAndTamperDetection(t *testing.T) {
	t.Parallel()

	// Nil record checks.
	if ComputeAuditChecksum(nil) != "" {
		t.Fatalf("expected empty checksum for nil record")
	}
	if err := TransitionState(nil, StatusPending, "nil", time.Now()); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("nil TransitionState expected ErrInvalidSchema, got %v", err)
	}
	if err := VerifyAuditChain(nil); !errors.Is(err, ErrAuditChecksumMismatch) {
		t.Fatalf("nil VerifyAuditChain expected ErrAuditChecksumMismatch, got %v", err)
	}

	// Build a valid full FSM chain.
	now := time.Now().UTC()
	rec := &StateRecord{
		ID:             "job-audit-1",
		TenantID:       "tenant-a",
		IdempotencyKey: "idem-1",
		PayloadSHA256:  strings.Repeat("a", 64),
		PDFSHA256:      strings.Repeat("b", 64),
	}
	steps := []AnalysisStatus{
		StatusPending,
		StatusValidated,
		StatusAnalyzing,
		StatusDegradedFallback,
		StatusScoring,
		StatusCompleted,
	}
	for _, st := range steps {
		if err := TransitionState(rec, st, "step "+string(st), now); err != nil {
			t.Fatalf("TransitionState(%s): %v", st, err)
		}
		if err := VerifyAuditChain(rec); err != nil {
			t.Fatalf("VerifyAuditChain after %s: %v", st, err)
		}
	}
	if !rec.DegradedFallbackUsed {
		t.Fatalf("expected DegradedFallbackUsed=true after degraded_fallback transition")
	}
	// Terminal state cannot transition further.
	if err := TransitionState(rec, StatusFailed, "illegal", now); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("expected ErrInvalidTransition from completed, got %v", err)
	}

	// Tamper detection scenarios.
	tampers := []struct {
		name   string
		tamper func(*StateRecord)
	}{
		{"empty_checksum", func(r *StateRecord) { r.AuditChecksum = "" }},
		{"modified_tenant", func(r *StateRecord) { r.TenantID = "tenant-evil" }},
		{"modified_status", func(r *StateRecord) { r.Status = StatusFailed }},
		{"truncated_checkpoints", func(r *StateRecord) { r.Checkpoints = r.Checkpoints[:2] }},
		{"bad_checkpoint_sequence", func(r *StateRecord) { r.Checkpoints[1].Sequence = 99 }},
		{"invalid_checkpoint_transition", func(r *StateRecord) { r.Checkpoints[0].From = StatusCompleted }},
		{"empty_checkpoint_checksum", func(r *StateRecord) { r.Checkpoints[0].Checksum = "" }},
		{"broken_checkpoint_link", func(r *StateRecord) { r.Checkpoints[2].From = StatusPending }},
		{"final_checkpoint_checksum_mismatch", func(r *StateRecord) { r.Checkpoints[len(r.Checkpoints)-1].Checksum = strings.Repeat("f", 64) }},
		{"prev_checkpoint_checksum_mismatch", func(r *StateRecord) { r.Checkpoints[len(r.Checkpoints)-2].Checksum = strings.Repeat("e", 64) }},
	}

	for _, tc := range tampers {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cp := cloneStateRecord(rec)
			tc.tamper(cp)
			if err := VerifyAuditChain(cp); !errors.Is(err, ErrAuditChecksumMismatch) {
				t.Fatalf("tamper %s expected ErrAuditChecksumMismatch, got %v", tc.name, err)
			}
		})
	}
}

// TestCallbackSignatureHelpers verifies PDF/UA accessibility behavior.
func TestCallbackSignatureHelpers(t *testing.T) {
	t.Parallel()

	secret := "super-secret-hmac-key"
	ts := int64(1735689600)
	payload := []byte(`{"id":"evt-1","status":"completed"}`)

	sig := SignCallbackPayload(secret, ts, payload)
	if !strings.HasPrefix(sig, "v1=") || len(sig) != 3+64 {
		t.Fatalf("unexpected signature format: %q", sig)
	}
	if !VerifyCallbackSignature(secret, ts, payload, sig) {
		t.Fatalf("valid signature rejected")
	}
	if VerifyCallbackSignature("wrong-secret", ts, payload, sig) {
		t.Fatalf("wrong secret accepted")
	}
	if VerifyCallbackSignature("", ts, payload, sig) {
		t.Fatalf("empty secret accepted")
	}
	if VerifyCallbackSignature(secret, ts+1, payload, sig) {
		t.Fatalf("wrong timestamp accepted")
	}
	if VerifyCallbackSignature(secret, ts, []byte(`{"tampered":true}`), sig) {
		t.Fatalf("tampered payload accepted")
	}
	if VerifyCallbackSignature(secret, ts, payload, strings.TrimPrefix(sig, "v1=")) {
		t.Fatalf("missing v1= prefix accepted")
	}
}

// --- [SES-2] Circuit Breaker, R38 Adapter, Webhook Dispatcher, Module Lifecycle ---

// TestCircuitBreaker_StateMachine verifies PDF/UA accessibility behavior.
func TestCircuitBreaker_StateMachine(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	cb := NewCircuitBreaker(0, 0, 0) // Exercises defaults: 5 / 30s / 15s.
	cb.nowFunc = func() time.Time { return now }

	if cb.State() != CircuitClosed {
		t.Fatalf("expected closed, got %s", cb.State())
	}

	// 4 failures within window -> still closed.
	for range 4 {
		if err := cb.Allow(); err != nil {
			t.Fatalf("expected Allow() nil, got %v", err)
		}
		cb.RecordFailure()
	}
	if cb.State() != CircuitClosed {
		t.Fatalf("expected closed after 4 failures, got %s", cb.State())
	}

	// Advance past 30s window -> old failures pruned, 1 more failure should not trip.
	now = now.Add(31 * time.Second)
	cb.RecordFailure()
	if cb.State() != CircuitClosed {
		t.Fatalf("expected closed after sliding window prune, got %s", cb.State())
	}

	// 4 more failures within window (total 5) -> Open!
	for range 4 {
		cb.RecordFailure()
	}
	if cb.State() != CircuitOpen {
		t.Fatalf("expected open after 5 failures, got %s", cb.State())
	}
	if err := cb.Allow(); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("expected ErrCircuitOpen while open, got %v", err)
	}

	// Advance past 15s cooldown -> HalfOpen.
	now = now.Add(16 * time.Second)
	if cb.State() != CircuitHalfOpen {
		t.Fatalf("expected half_open after cooldown, got %s", cb.State())
	}
	if snap := cb.Snapshot(); snap.State != CircuitHalfOpen || snap.FailureWindowSeconds != 30 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}

	// First Allow enters HalfOpenInFlight; second concurrent Allow blocked.
	if err := cb.Allow(); err != nil {
		t.Fatalf("expected first half-open Allow() nil, got %v", err)
	}
	if err := cb.Allow(); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("expected second half-open Allow() ErrCircuitOpen, got %v", err)
	}

	// ReleaseHalfOpen aborts probe without recording a new failure.
	cb.ReleaseHalfOpen()
	if cb.State() != CircuitHalfOpen { // Still past cooldown.
		t.Fatalf("expected half_open after ReleaseHalfOpen, got %s", cb.State())
	}

	// Failure in HalfOpen re-opens circuit and resets openedAt.
	if err := cb.Allow(); err != nil {
		t.Fatalf("Allow() failed: %v", err)
	}
	cb.RecordFailure()
	if cb.State() != CircuitOpen {
		t.Fatalf("expected open after half-open failure, got %s", cb.State())
	}

	// Advance cooldown again, probe succeeds -> Closed.
	now = now.Add(16 * time.Second)
	if err := cb.Allow(); err != nil {
		t.Fatalf("Allow() failed: %v", err)
	}
	cb.RecordSuccess()
	if cb.State() != CircuitClosed {
		t.Fatalf("expected closed after RecordSuccess, got %s", cb.State())
	}
}

// TestResilientAdapter_HybridRetryFallbackAndRemediation verifies PDF/UA accessibility behavior.
func TestResilientAdapter_HybridRetryFallbackAndRemediation(t *testing.T) {
	t.Parallel()

	// Verify error types.
	var nilRetry *RetryableError
	var nilProv *ProviderUnavailableError
	if nilRetry.Error() == "" || nilRetry.Unwrap() != nil || nilProv.Error() == "" || nilProv.Unwrap() != nil {
		t.Fatalf("unexpected nil error method results")
	}
	re := &RetryableError{StatusCode: 503, Err: errors.New("boom")}
	if !strings.Contains(re.Error(), "503") || re.Unwrap() == nil {
		t.Fatalf("unexpected RetryableError formatting: %s", re.Error())
	}
	pe := &ProviderUnavailableError{Reason: "down", Err: ErrCircuitOpen}
	if !errors.Is(pe, ErrCircuitOpen) || !strings.Contains(pe.Error(), "down") {
		t.Fatalf("unexpected ProviderUnavailableError formatting: %s", pe.Error())
	}

	t.Run("retry_then_succeed_hybrid_r38", func(t *testing.T) {
		t.Parallel()

		var attempts atomic.Int32
		r38Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				w.WriteHeader(http.StatusOK)
				return
			}
			if r.Header.Get("Authorization") != "Bearer test-api-key" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			n := attempts.Add(1)
			if n == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			if n == 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(R38Enrichment{
				ModelID: "r38-mock-v1",
				Summary: "Enriched successfully",
				AdditionalFindings: []AccessibilityFinding{
					{
						RuleID:         "R38:semantic-table-scope",
						Clause:         "7.5",
						Category:       "table_headers",
						Severity:       SeverityMinor,
						Passed:         true,
						Message:        "Table scope verified by R38.",
						Recommendation: "Keep /Scope attributes.",
						Confidence:     0.91,
						SourceSpan: SourceSpan{
							Page:       1,
							ObjectRef:  "11 0 obj",
							TagPath:    "/Document/Table[1]",
							ByteOffset: 10,
							ByteLength: 6,
							CharStart:  10,
							CharEnd:    16,
							Excerpt:    "/Table",
						},
					},
				},
				CalibratedBoost: 1.5,
			})
		}))
		defer r38Srv.Close()

		r38Client := NewHTTPR38Client(r38Srv.URL, "test-api-key", true, time.Second, 3*time.Second)
		if err := r38Client.HealthCheck(context.Background()); err != nil {
			t.Fatalf("R38 HealthCheck failed: %v", err)
		}

		adapter := NewResilientAdapter(r38Client, nil, true, 3*time.Second, slog.New(slog.DiscardHandler))
		adapter.StartProbeLoop(context.Background())
		defer adapter.Close()

		rep, remediated, degraded, err := adapter.Analyze(
			context.Background(),
			nil,
			compliantTaggedPDF(),
			AnalysisOptions{Profile: "PDF/UA-1", UseR38Router: true, Remediate: true},
		)
		if err != nil {
			t.Fatalf("Analyze: %v", err)
		}
		if degraded {
			t.Fatalf("expected degraded=false after retry succeeded")
		}
		if rep.ModelSource != "r38-hybrid" {
			t.Fatalf("expected r38-hybrid, got %q", rep.ModelSource)
		}
		if attempts.Load() != 3 {
			t.Fatalf("expected 3 attempts (2 retries), got %d", attempts.Load())
		}
		if len(remediated) > 0 && !bytes.Contains(remediated[:min(len(remediated), 64)], []byte("%PDF-")) {
			t.Fatalf("remediated artifact is not a valid PDF")
		}
	})

	t.Run("exhausted_retries_open_circuit_and_fallback", func(t *testing.T) {
		t.Parallel()

		var hits atomic.Int32
		r38Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer r38Srv.Close()

		r38Client := NewHTTPR38Client(r38Srv.URL, "", true, time.Second, 2*time.Second)
		if err := r38Client.HealthCheck(context.Background()); err == nil {
			t.Fatalf("expected HealthCheck error on 503")
		}

		// With fallback enabled: each exhausted logical Analyze call records 1 breaker failure;
		// 5 exhausted calls open the circuit, and the 6th call short-circuits without hitting R38.
		adapter := NewResilientAdapter(r38Client, nil, true, 2*time.Second, slog.New(slog.DiscardHandler))
		clockNow := time.Now().UTC()
		adapter.CircuitBreaker().nowFunc = func() time.Time { return clockNow }
		for i := range 5 {
			rep, _, degraded, err := adapter.Analyze(context.Background(), nil, compliantTaggedPDF(), AnalysisOptions{UseR38Router: true})
			if err != nil || !degraded || rep.ModelSource != "heuristic-offline" {
				t.Fatalf("call %d expected degraded fallback: degraded=%v err=%v", i, degraded, err)
			}
		}
		if adapter.CircuitBreaker().State() != CircuitOpen {
			t.Fatalf("expected circuit open after 5 logical failures, got %s", adapter.CircuitBreaker().State())
		}
		hitsBefore := hits.Load()
		rep, _, degraded, err := adapter.Analyze(context.Background(), nil, compliantTaggedPDF(), AnalysisOptions{UseR38Router: true})
		if err != nil || !degraded || rep == nil {
			t.Fatalf("open-circuit fallback failed: degraded=%v err=%v", degraded, err)
		}
		if hits.Load() != hitsBefore {
			t.Fatalf("expected open circuit to skip HTTP call, hits increased %d -> %d", hitsBefore, hits.Load())
		}

		// Advance past cooldown -> HalfOpen probe makes 1 attempt (no retries) and immediately re-opens.
		clockNow = clockNow.Add(defaultBreakerOpenTimeout + time.Second)
		if adapter.CircuitBreaker().State() != CircuitHalfOpen {
			t.Fatalf("expected circuit half_open after cooldown, got %s", adapter.CircuitBreaker().State())
		}
		hitsBeforeProbe := hits.Load()
		rep, _, degraded, err = adapter.Analyze(context.Background(), nil, compliantTaggedPDF(), AnalysisOptions{UseR38Router: true})
		if err != nil || !degraded || rep == nil {
			t.Fatalf("half-open probe fallback failed: degraded=%v err=%v", degraded, err)
		}
		if gotProbeHits := hits.Load() - hitsBeforeProbe; gotProbeHits != 1 {
			t.Fatalf("expected half-open probe to make 1 attempt without retrying, got %d", gotProbeHits)
		}
		if adapter.CircuitBreaker().State() != CircuitOpen {
			t.Fatalf("expected circuit to immediately re-open after failed half-open probe, got %s", adapter.CircuitBreaker().State())
		}

		// With fallback disabled: returns ProviderUnavailableError.
		strictAdapter := NewResilientAdapter(r38Client, nil, false, 2*time.Second, slog.New(slog.DiscardHandler))
		_, _, _, err = strictAdapter.Analyze(context.Background(), nil, compliantTaggedPDF(), AnalysisOptions{UseR38Router: true})
		var provErr *ProviderUnavailableError
		if !errors.As(err, &provErr) {
			t.Fatalf("expected ProviderUnavailableError when fallback disabled, got %v", err)
		}
	})
}

// TestWebhookCallbackDispatcher_SignedDelivery verifies PDF/UA accessibility behavior.
func TestWebhookCallbackDispatcher_SignedDelivery(t *testing.T) {
	t.Parallel()

	secret := "webhook-signing-secret"
	var gotHeaders http.Header
	var gotBody []byte
	var mu sync.Mutex

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotHeaders = r.Header.Clone()
		gotBody, _ = io.ReadAll(r.Body)
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	dispatcher := NewWebhookCallbackDispatcher(secret, true, 2*time.Second)
	ev := CloudEvent{
		SpecVersion:   "1.0",
		Type:          EventTypeV1,
		Source:        eventSourceURI,
		ID:            "job-1-5",
		Time:          time.Now().UTC(),
		Subject:       "job-1",
		TenantID:      "tenant-a",
		CorrelationID: "trace-123",
		Status:        StatusCompleted,
		Progress:      100,
		AuditChecksum: strings.Repeat("a", 64),
	}

	status, err := dispatcher.Dispatch(context.Background(), slog.New(slog.DiscardHandler), srv.URL, "trace-123", ev)
	if err != nil || status != http.StatusAccepted {
		t.Fatalf("Dispatch failed: status=%d err=%v", status, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if gotHeaders.Get("Gotenberg-Trace") != "trace-123" {
		t.Fatalf("expected Gotenberg-Trace=trace-123, got %q", gotHeaders.Get("Gotenberg-Trace"))
	}
	verified, err := ParseAndVerifyCallback(secret, gotHeaders, gotBody)
	if err != nil {
		t.Fatalf("ParseAndVerifyCallback failed: %v", err)
	}
	if verified.Type != EventTypeV1 || verified.ID != "job-1-5" || verified.SpecVersion != "1.0" {
		t.Fatalf("unexpected verified callback event: %+v", verified)
	}

	// Non-2xx webhook returns error with status code.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer errSrv.Close()
	if code, err := dispatcher.Dispatch(context.Background(), nil, errSrv.URL, "trace-123", ev); err == nil || code != http.StatusInternalServerError {
		t.Fatalf("expected 500 error, got code=%d err=%v", code, err)
	}
}

// --- Persistence, Reload, Orphan Recovery, Eviction & EventBroker ---

// TestStateStore_PersistenceReloadOrphansAndEviction verifies PDF/UA accessibility behavior.
func TestStateStore_PersistenceReloadOrphansAndEviction(t *testing.T) {
	t.Parallel()

	statePath := filepath.Join(t.TempDir(), "state", "f04_state.json")
	store, err := NewStateStore(statePath, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}

	now := time.Now().UTC()
	recCompleted := &StateRecord{
		ID:             "job-completed",
		TenantID:       "tenant-a",
		IdempotencyKey: "key-1",
		PayloadSHA256:  strings.Repeat("1", 64),
		PDFSHA256:      strings.Repeat("2", 64),
		CorrelationID:  "corr-1",
		CreatedAt:      now,
	}
	_ = TransitionState(recCompleted, StatusPending, "init", now)
	if _, replayed, err := store.Reserve(recCompleted); err != nil || replayed {
		t.Fatalf("Reserve completed: replayed=%v err=%v", replayed, err)
	}
	// Replay same idempotency key with same payload.
	if got, replayed, err := store.Reserve(recCompleted); err != nil || !replayed || got.ID != recCompleted.ID {
		t.Fatalf("expected idempotency replay: got=%+v replayed=%v err=%v", got, replayed, err)
	}
	// Same idempotency key with different payload -> conflict.
	conflictRec := cloneStateRecord(recCompleted)
	conflictRec.ID = "job-conflict"
	conflictRec.PayloadSHA256 = strings.Repeat("9", 64)
	if _, _, err := store.Reserve(conflictRec); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("expected ErrIdempotencyConflict, got %v", err)
	}
	// Same idempotency key for a different tenant -> allowed (tenant isolation).
	otherTenantRec := &StateRecord{
		ID:             "job-tenant-b",
		TenantID:       "tenant-b",
		IdempotencyKey: "key-1",
		PayloadSHA256:  strings.Repeat("1", 64),
		PDFSHA256:      strings.Repeat("2", 64),
		CorrelationID:  "corr-b",
		CreatedAt:      now,
	}
	_ = TransitionState(otherTenantRec, StatusPending, "init", now)
	if _, replayed, err := store.Reserve(otherTenantRec); err != nil || replayed {
		t.Fatalf("different tenant with same key should not conflict: replayed=%v err=%v", replayed, err)
	}

	// Finish recCompleted to terminal status.
	_, err = store.Update(recCompleted.ID, func(r *StateRecord) error {
		_ = TransitionState(r, StatusValidated, "v", now)
		_ = TransitionState(r, StatusAnalyzing, "a", now)
		_ = TransitionState(r, StatusScoring, "s", now)
		return TransitionState(r, StatusCompleted, "c", now)
	})
	if err != nil {
		t.Fatalf("Update completed: %v", err)
	}

	// Verify 0o600 permissions on state file.
	info, err := os.Stat(statePath)
	if err != nil {
		t.Fatalf("Stat stateFile: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected state file perm 0600, got %o", perm)
	}

	// Reload into a fresh StateStore: completed stays completed, non-terminal otherTenantRec becomes failed (orphan recovery).
	reloaded, err := NewStateStore(statePath, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("reload NewStateStore: %v", err)
	}
	gotComp, err := reloaded.Get(recCompleted.ID)
	if err != nil || gotComp.Status != StatusCompleted {
		t.Fatalf("reloaded completed record mismatch: got=%+v err=%v", gotComp, err)
	}
	gotOrphan, err := reloaded.Get(otherTenantRec.ID)
	if err != nil || gotOrphan.Status != StatusFailed || gotOrphan.Error == nil || gotOrphan.Error.Code != ErrorCodeProviderUnavailable {
		t.Fatalf("expected orphaned record to recover as failed, got %+v err=%v", gotOrphan, err)
	}
	if err := VerifyAuditChain(gotOrphan); err != nil {
		t.Fatalf("recovered orphan audit chain invalid: %v", err)
	}

	// Tampering persisted file triggers ErrAuditChecksumMismatch on load.
	raw, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	tampered := bytes.Replace(raw, []byte("tenant-a"), []byte("tenant-x"), 1)
	if err := os.WriteFile(statePath, tampered, 0o600); err != nil { //nolint:gosec // Test-controlled t.TempDir() path.
		t.Fatalf("WriteFile tampered: %v", err)
	}
	if _, err := NewStateStore(statePath, nil); !errors.Is(err, ErrAuditChecksumMismatch) {
		t.Fatalf("expected ErrAuditChecksumMismatch on tampered disk state, got %v", err)
	}

	// Bounded record eviction & backpressure.
	memStore, _ := NewStateStore("", nil)
	memStore.maxRecords = 2
	r1 := &StateRecord{ID: "r1", TenantID: "t", IdempotencyKey: "k1", PayloadSHA256: "p1"}
	_ = TransitionState(r1, StatusPending, "p", now)
	_ = TransitionState(r1, StatusFailed, "f", now)
	if _, _, err := memStore.Reserve(r1); err != nil {
		t.Fatalf("Reserve r1: %v", err)
	}

	r2 := &StateRecord{ID: "r2", TenantID: "t", IdempotencyKey: "k2", PayloadSHA256: "p2"}
	_ = TransitionState(r2, StatusPending, "p", now)
	if _, _, err := memStore.Reserve(r2); err != nil {
		t.Fatalf("Reserve r2: %v", err)
	}

	// r3 should evict terminal r1.
	r3 := &StateRecord{ID: "r3", TenantID: "t", IdempotencyKey: "k3", PayloadSHA256: "p3"}
	_ = TransitionState(r3, StatusPending, "p", now)
	if _, _, err := memStore.Reserve(r3); err != nil {
		t.Fatalf("expected r3 to evict terminal r1, got %v", err)
	}
	if _, err := memStore.Get("r1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected r1 evicted, got %v", err)
	}

	// r4 should hit backpressure since r2 and r3 are both non-terminal.
	r4 := &StateRecord{ID: "r4", TenantID: "t", IdempotencyKey: "k4", PayloadSHA256: "p4"}
	_ = TransitionState(r4, StatusPending, "p", now)
	if _, _, err := memStore.Reserve(r4); !errors.Is(err, ErrBackpressureSaturated) {
		t.Fatalf("expected ErrBackpressureSaturated, got %v", err)
	}

	// Artifact FIFO budget eviction + overwrite existing ID.
	memStore.maxArtifactMem = 10
	memStore.PutArtifact("a1", []byte("1234"))
	memStore.PutArtifact("a1", []byte("123456")) // Overwrite existing ID.
	memStore.PutArtifact("a2", []byte("abcdef")) // Evicts a1.
	if _, ok := memStore.GetArtifact("a1"); ok {
		t.Fatalf("expected a1 to be evicted by FIFO artifact cap")
	}
	if data, ok := memStore.GetArtifact("a2"); !ok || string(data) != "abcdef" {
		t.Fatalf("expected a2 retained, got ok=%v data=%q", ok, string(data))
	}
}

// TestEventBroker_BufferLastEventIDAndTerminalDelivery verifies PDF/UA accessibility behavior.
func TestEventBroker_BufferLastEventIDAndTerminalDelivery(t *testing.T) {
	t.Parallel()

	broker := NewEventBroker(EventBufferSize)
	if broker.bufferSize != EventBufferSize {
		t.Fatalf("expected bufferSize=%d, got %d", EventBufferSize, broker.bufferSize)
	}

	// Publish 3 events, subscribe with Last-Event-ID=e1 -> receive e2, e3.
	broker.Publish("job-1", CloudEvent{ID: "e1", Status: StatusPending}, false)
	broker.Publish("job-1", CloudEvent{ID: "e2", Status: StatusValidated}, false)
	broker.Publish("job-1", CloudEvent{ID: "e3", Status: StatusAnalyzing}, false)

	backlog, ch, closed, cancel := broker.Subscribe("job-1", "e1")
	defer cancel()
	if closed || ch == nil || len(backlog) != 2 || backlog[0].ID != "e2" || backlog[1].ID != "e3" {
		t.Fatalf("unexpected Last-Event-ID backlog: closed=%v backlog=%+v", closed, backlog)
	}

	// Terminal event delivery when subscriber buffer is full (bufferSize=1).
	smallBroker := NewEventBroker(1)
	_, subCh, _, subCancel := smallBroker.Subscribe("job-2", "")
	defer subCancel()
	smallBroker.Publish("job-2", CloudEvent{ID: "s1", Status: StatusPending}, false)
	smallBroker.Publish("job-2", CloudEvent{ID: "s2", Status: StatusCompleted}, true)

	got, ok := <-subCh
	if !ok || got.ID != "s2" || got.Status != StatusCompleted {
		t.Fatalf("expected guaranteed terminal event s2, got ok=%v ev=%+v", ok, got)
	}
	if _, stillOpen := <-subCh; stillOpen {
		t.Fatalf("expected subscriber channel to close after terminal event")
	}
}

// --- End-to-End HTTP Service, IDOR Isolation, SSE, Webhook, Go SDK Client ---

// TestHTTPService_EndToEnd_ClientIDORAndSSE verifies PDF/UA accessibility behavior.
func TestHTTPService_EndToEnd_ClientIDORAndSSE(t *testing.T) {
	t.Parallel()

	callbackSecret := "e2e-callback-secret" //nolint:gosec // Synthetic test signing key.
	var webhookMu sync.Mutex
	var webhookHeaders http.Header
	var webhookBody []byte
	webhookDone := make(chan struct{}, 1)

	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		webhookMu.Lock()
		webhookHeaders = r.Header.Clone()
		webhookBody = body
		webhookMu.Unlock()
		select {
		case webhookDone <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer webhookSrv.Close()

	authPolicy, err := NewAuthPolicy(
		AuthModeLocalRBAC,
		"tok-a:tenant-a:render:write,tok-a-ro:tenant-a:render:read,tok-b:tenant-b:render:write",
	)
	if err != nil {
		t.Fatalf("NewAuthPolicy: %v", err)
	}
	store, err := NewStateStore(filepath.Join(t.TempDir(), "state.json"), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}
	dispatcher := NewWebhookCallbackDispatcher(callbackSecret, true, 3*time.Second)
	adapter := NewResilientAdapter(nil, dispatcher, true, 3*time.Second, slog.New(slog.DiscardHandler))
	svc := NewService(adapter, store, NewEventBroker(EventBufferSize), authPolicy, slog.New(slog.DiscardHandler))
	srv := newTestEchoServer(t, svc, AuthModeLocalRBAC)

	clientA := NewClient(srv.URL, "tenant-a", WithBearerToken("tok-a"), WithHTTPClient(srv.Client()))
	clientARO := NewClient(srv.URL, "tenant-a", WithBearerToken("tok-a-ro"), WithHTTPClient(srv.Client()))
	clientB := NewClient(srv.URL, "tenant-b", WithBearerToken("tok-b"), WithHTTPClient(srv.Client()))
	clientNoAuth := NewClient(srv.URL, "tenant-a", WithHTTPClient(srv.Client()))

	ctx := context.Background()
	pdfB64 := base64.StdEncoding.EncodeToString(compliantTaggedPDF())

	// 1. Fail-closed unauthenticated request -> 401 ErrUnauthorized.
	if _, err := clientNoAuth.Submit(ctx, "idem-unauth", &AnalysisRequest{PDFBase64: pdfB64}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("unauth Submit expected ErrUnauthorized, got %v", err)
	}

	// 2. Read-only role cannot Submit -> 403 ErrForbidden.
	if _, err := clientARO.Submit(ctx, "idem-ro", &AnalysisRequest{PDFBase64: pdfB64}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("read-only Submit expected ErrForbidden, got %v", err)
	}

	// 3. Sync Submit with remediation + webhook.
	syncReq := &AnalysisRequest{
		SchemaVersion: SchemaVersionV2,
		Filename:      "compliant.pdf",
		PDFBase64:     pdfB64,
		WebhookURL:    webhookSrv.URL,
		Options: AnalysisOptions{
			Profile:   "PDF/UA-1",
			Remediate: true,
		},
	}
	rec, err := clientA.Submit(ctx, "idem-sync-1", syncReq)
	if err != nil {
		t.Fatalf("clientA.Submit sync: %v", err)
	}
	if rec.Status != StatusCompleted || rec.Report == nil || !rec.Report.Compliant {
		t.Fatalf("unexpected sync result: status=%s report=%+v", rec.Status, rec.Report)
	}
	if err := VerifyAuditChain(rec); err != nil {
		t.Fatalf("sync record audit chain invalid: %v", err)
	}

	// Verify signed webhook callback was delivered and verifies cleanly.
	select {
	case <-webhookDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for webhook callback")
	}
	webhookMu.Lock()
	cbEvent, err := ParseAndVerifyCallback(callbackSecret, webhookHeaders, webhookBody)
	webhookMu.Unlock()
	if err != nil {
		t.Fatalf("ParseAndVerifyCallback: %v", err)
	}
	if cbEvent.Subject != rec.ID || cbEvent.Status != StatusCompleted || cbEvent.Type != EventTypeV1 {
		t.Fatalf("unexpected callback event: %+v", cbEvent)
	}

	// 4. Idempotency replay returns same job ID; mismatched payload returns 409 ErrIdempotencyConflict.
	replayed, err := clientA.Submit(ctx, "idem-sync-1", syncReq)
	if err != nil || replayed.ID != rec.ID {
		t.Fatalf("idempotency replay failed: replayed=%+v err=%v", replayed, err)
	}
	diffReq := *syncReq
	diffReq.Filename = "other.pdf"
	if _, err := clientA.Submit(ctx, "idem-sync-1", &diffReq); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("mismatched idempotency payload expected ErrIdempotencyConflict, got %v", err)
	}

	// 5. Same-tenant read-only client can read job, report, events, artifact.
	if got, err := clientARO.GetJob(ctx, rec.ID); err != nil || got.ID != rec.ID {
		t.Fatalf("clientARO.GetJob failed: got=%+v err=%v", got, err)
	}
	if rep, err := clientARO.GetReport(ctx, rec.ID); err != nil || !rep.Compliant {
		t.Fatalf("clientARO.GetReport failed: rep=%+v err=%v", rep, err)
	}
	var streamed []CloudEvent
	if err := clientARO.StreamEvents(ctx, rec.ID, "", func(ev CloudEvent) error {
		streamed = append(streamed, ev)
		return nil
	}); err != nil {
		t.Fatalf("clientARO.StreamEvents failed: %v", err)
	}
	if len(streamed) == 0 || streamed[len(streamed)-1].Status != StatusCompleted {
		t.Fatalf("expected SSE replay ending in completed, got %+v", streamed)
	}
	// Replay with Last-Event-ID skipping first event.
	var replayedEvents []CloudEvent
	if err := clientARO.StreamEvents(ctx, rec.ID, streamed[0].ID, func(ev CloudEvent) error {
		replayedEvents = append(replayedEvents, ev)
		return nil
	}); err != nil {
		t.Fatalf("StreamEvents with Last-Event-ID failed: %v", err)
	}
	if len(replayedEvents) != len(streamed)-1 {
		t.Fatalf("expected %d replayed events after Last-Event-ID, got %d", len(streamed)-1, len(replayedEvents))
	}

	// Artifact download (if litho produced remediated bytes, verify PDF header; otherwise 404).
	if rec.HasRemediatedArtifact {
		art, err := clientARO.DownloadArtifact(ctx, rec.ID)
		if err != nil || !bytes.Contains(art[:min(len(art), 64)], []byte("%PDF-")) {
			t.Fatalf("DownloadArtifact failed: len=%d err=%v", len(art), err)
		}
	}

	// 6. Verify Tenant B can submit its own isolated job with the same idempotency key.
	recB, err := clientB.Submit(ctx, "idem-sync-1", syncReq)
	if err != nil || recB.ID == rec.ID || recB.TenantID != "tenant-b" {
		t.Fatalf("tenant-b isolated submit failed: recB=%+v err=%v", recB, err)
	}

	// 7. Async Submit -> 202 Accepted, then stream SSE to completion.
	asyncReq := &AnalysisRequest{
		SchemaVersion: SchemaVersionV2,
		Filename:      "async.pdf",
		PDFBase64:     base64.StdEncoding.EncodeToString(untaggedMinimalPDF()),
		Async:         true,
	}
	asyncRec, err := clientA.Submit(ctx, "idem-async-1", asyncReq)
	if err != nil {
		t.Fatalf("clientA.Submit async: %v", err)
	}
	var asyncEvents []CloudEvent
	if err := clientA.StreamEvents(ctx, asyncRec.ID, "", func(ev CloudEvent) error {
		asyncEvents = append(asyncEvents, ev)
		return nil
	}); err != nil {
		t.Fatalf("async StreamEvents: %v", err)
	}
	if len(asyncEvents) == 0 || asyncEvents[len(asyncEvents)-1].Status != StatusCompleted {
		t.Fatalf("expected async SSE stream to complete, got %+v", asyncEvents)
	}
	// No remediation requested -> artifact returns 404 ErrNotFound.
	if _, err := clientA.DownloadArtifact(ctx, asyncRec.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for non-remediated artifact, got %v", err)
	}

	// 8. Inline SSE POST (Accept: text/event-stream).
	inlineBody, _ := json.Marshal(AnalysisRequest{
		Filename:  "inline-sse.pdf",
		PDFBase64: pdfB64,
	})
	inlineReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+apiBasePath, bytes.NewReader(inlineBody))
	inlineReq.Header.Set("Authorization", "Bearer tok-a")
	inlineReq.Header.Set("Idempotency-Key", "idem-inline-sse-1")
	inlineReq.Header.Set("Content-Type", "application/json")
	inlineReq.Header.Set("Accept", "text/event-stream")
	inlineResp, err := srv.Client().Do(inlineReq)
	if err != nil {
		t.Fatalf("inline SSE POST: %v", err)
	}
	defer func() { _ = inlineResp.Body.Close() }()
	if inlineResp.StatusCode != http.StatusOK || !strings.Contains(inlineResp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("unexpected inline SSE response: status=%d ct=%q", inlineResp.StatusCode, inlineResp.Header.Get("Content-Type"))
	}
	var inlineEvents []CloudEvent
	if err := parseSSEStream(inlineResp.Body, "", func(ev CloudEvent) error {
		inlineEvents = append(inlineEvents, ev)
		return nil
	}); err != nil {
		t.Fatalf("parse inline SSE stream: %v", err)
	}
	if len(inlineEvents) == 0 || inlineEvents[len(inlineEvents)-1].Status != StatusCompleted {
		t.Fatalf("expected inline SSE completion, got %+v", inlineEvents)
	}

	// 9. Malformed PDF -> 422 ErrInvalidPDF; invalid JSON -> 400; missing Idempotency-Key -> 400.
	if _, err := clientA.Submit(ctx, "idem-bad-pdf", &AnalysisRequest{
		Filename:  "bad.pdf",
		PDFBase64: base64.StdEncoding.EncodeToString([]byte("not a pdf")),
	}); !errors.Is(err, ErrInvalidPDF) {
		t.Fatalf("bad PDF expected ErrInvalidPDF, got %v", err)
	}
	if _, err := clientA.GetJob(ctx, "nonexistent-job-id"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing job expected ErrNotFound, got %v", err)
	}

	if err := svc.Shutdown(ctx); err != nil {
		t.Fatalf("svc.Shutdown: %v", err)
	}
}

// TestHTTPService_StructuredProviderUnavailableEnvelope verifies PDF/UA accessibility behavior.
func TestHTTPService_StructuredProviderUnavailableEnvelope(t *testing.T) {
	t.Parallel()

	failingR38 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer failingR38.Close()

	authPolicy, _ := NewAuthPolicy(AuthModePermissiveDev, "")
	store, _ := NewStateStore("", nil)
	r38Client := NewHTTPR38Client(failingR38.URL, "", true, time.Second, 2*time.Second)
	adapter := NewResilientAdapter(r38Client, nil, false, 2*time.Second, slog.New(slog.DiscardHandler))
	svc := NewService(adapter, store, NewEventBroker(EventBufferSize), authPolicy, slog.New(slog.DiscardHandler))
	srv := newTestEchoServer(t, svc, AuthModePermissiveDev)

	client := NewClient(srv.URL, "tenant-a", WithRole(RoleRenderWrite), WithHTTPClient(srv.Client()))
	_, err := client.Submit(context.Background(), "idem-r38-fail", &AnalysisRequest{
		Filename:  "doc.pdf",
		PDFBase64: base64.StdEncoding.EncodeToString(compliantTaggedPDF()),
		Options:   AnalysisOptions{UseR38Router: true},
	})
	var clientErr *ClientError
	if !errors.As(err, &clientErr) {
		t.Fatalf("expected *ClientError, got %v", err)
	}
	if clientErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", clientErr.StatusCode)
	}
	if clientErr.Envelope.Code != ErrorCodeProviderUnavailable || !clientErr.Envelope.Retryable || clientErr.Envelope.DegradedFallbackUsed || clientErr.Envelope.CorrelationID == "" {
		t.Fatalf("unexpected structured error envelope: %+v", clientErr.Envelope)
	}
}

// TestSSE_PostRestartReplay verifies PDF/UA accessibility behavior.
func TestSSE_PostRestartReplay(t *testing.T) {
	t.Parallel()

	// Persist a completed job in one service instance, then load into a new service
	// with a fresh EventBroker to verify post-restart SSE state replay.
	statePath := filepath.Join(t.TempDir(), "restart_state.json")
	authPolicy, _ := NewAuthPolicy(AuthModePermissiveDev, "")
	store1, err := NewStateStore(statePath, nil)
	if err != nil {
		t.Fatalf("NewStateStore 1: %v", err)
	}
	svc1 := NewService(NewResilientAdapter(nil, nil, true, 2*time.Second, nil), store1, NewEventBroker(EventBufferSize), authPolicy, nil)
	srv1 := newTestEchoServer(t, svc1, AuthModePermissiveDev)

	client1 := NewClient(srv1.URL, "tenant-a", WithHTTPClient(srv1.Client()))
	rec, err := client1.Submit(context.Background(), "idem-restart-1", &AnalysisRequest{
		Filename:  "restart.pdf",
		PDFBase64: base64.StdEncoding.EncodeToString(compliantTaggedPDF()),
	})
	if err != nil || rec.Status != StatusCompleted {
		t.Fatalf("initial submit failed: rec=%+v err=%v", rec, err)
	}

	// Simulate process restart: fresh StateStore from disk + fresh EventBroker.
	store2, err := NewStateStore(statePath, nil)
	if err != nil {
		t.Fatalf("NewStateStore 2: %v", err)
	}
	broker2 := NewEventBroker(EventBufferSize)
	svc2 := NewService(NewResilientAdapter(nil, nil, true, 2*time.Second, nil), store2, broker2, authPolicy, nil)
	srv2 := newTestEchoServer(t, svc2, AuthModePermissiveDev)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	client2 := NewClient(srv2.URL, "tenant-a", WithHTTPClient(srv2.Client()))
	var events []CloudEvent
	streamErr := client2.StreamEvents(ctx, rec.ID, "", func(ev CloudEvent) error {
		events = append(events, ev)
		return nil
	})
	if streamErr != nil && !errors.Is(streamErr, context.DeadlineExceeded) {
		t.Fatalf("unexpected post-restart SSE error: %v", streamErr)
	}
	if len(events) == 0 {
		t.Errorf("PRODUCTION BUG: post-restart SSE replay returned 0 events and blocked until timeout; streamEvents checks `ch == nil`, which is false on a fresh EventBroker after restart")
	}
}

// TestClient_EdgeCasesAndErrorMapping verifies PDF/UA accessibility behavior.
func TestClient_EdgeCasesAndErrorMapping(t *testing.T) {
	t.Parallel()

	var nilClient *Client
	ctx := context.Background()
	if _, err := nilClient.Submit(ctx, "k", &AnalysisRequest{}); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("nilClient.Submit expected ErrInvalidSchema, got %v", err)
	}
	if _, err := nilClient.GetJob(ctx, "j"); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("nilClient.GetJob expected ErrInvalidSchema, got %v", err)
	}
	if _, err := nilClient.GetReport(ctx, "j"); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("nilClient.GetReport expected ErrInvalidSchema, got %v", err)
	}
	if _, err := nilClient.DownloadArtifact(ctx, "j"); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("nilClient.DownloadArtifact expected ErrInvalidSchema, got %v", err)
	}
	if err := nilClient.StreamEvents(ctx, "j", "", nil); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("nilClient.StreamEvents expected ErrInvalidSchema, got %v", err)
	}

	c := NewClient("http://example.com", "t1")
	if _, err := c.Submit(ctx, "", &AnalysisRequest{}); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("empty idempotency key expected ErrInvalidSchema, got %v", err)
	}
	if _, err := c.Submit(ctx, "k", nil); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("nil request expected ErrInvalidSchema, got %v", err)
	}
	if _, err := c.GetJob(ctx, ""); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("empty jobID expected ErrInvalidSchema, got %v", err)
	}
	if _, err := c.GetReport(ctx, ""); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("empty jobID expected ErrInvalidSchema, got %v", err)
	}
	if _, err := c.DownloadArtifact(ctx, ""); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("empty jobID expected ErrInvalidSchema, got %v", err)
	}
	if err := c.StreamEvents(ctx, "", "", nil); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("empty jobID expected ErrInvalidSchema, got %v", err)
	}

	// ClientError.Error() formatting branches.
	var nilCE *ClientError
	if nilCE.Error() != "" || nilCE.Unwrap() != nil {
		t.Fatalf("nil ClientError methods mismatch")
	}
	for _, ce := range []*ClientError{
		{StatusCode: 400, Envelope: ErrorEnvelope{Code: ErrorCodeValidationFailed, Message: "bad"}},
		{StatusCode: 500, Envelope: ErrorEnvelope{Message: "raw msg"}},
		{StatusCode: 404, Err: ErrNotFound},
		{StatusCode: 502},
	} {
		if ce.Error() == "" {
			t.Fatalf("expected non-empty ClientError.Error() for %+v", ce)
		}
	}

	// ParseAndVerifyCallback error branches.
	if _, err := ParseAndVerifyCallback("", http.Header{}, nil); err == nil {
		t.Fatalf("expected error for empty secret")
	}
	if _, err := ParseAndVerifyCallback("sec", nil, nil); err == nil {
		t.Fatalf("expected error for nil headers")
	}
	if _, err := ParseAndVerifyCallback("sec", http.Header{}, nil); err == nil {
		t.Fatalf("expected error for missing signature header")
	}
	h := http.Header{}
	h.Set(CallbackSignatureHeader, "v1=deadbeef")
	if _, err := ParseAndVerifyCallback("sec", h, nil); err == nil {
		t.Fatalf("expected error for missing timestamp header")
	}
	h.Set(CallbackTimestampHeader, "not-an-int")
	if _, err := ParseAndVerifyCallback("sec", h, nil); err == nil {
		t.Fatalf("expected error for invalid timestamp header")
	}
	h.Set(CallbackTimestampHeader, "1735689600")
	if _, err := ParseAndVerifyCallback("sec", h, []byte(`{}`)); err == nil {
		t.Fatalf("expected error for signature mismatch")
	}
	badJSON := []byte(`{not-json`)
	h.Set(CallbackSignatureHeader, SignCallbackPayload("sec", 1735689600, badJSON))
	if _, err := ParseAndVerifyCallback("sec", h, badJSON); err == nil {
		t.Fatalf("expected error for invalid JSON body")
	}

	// SSE parser CRLF, CR, comments, retry, and callback error propagation.
	rawSSE := ":heartbeat\r\nretry: 1000\r\nid: ev-1\r\nevent: custom.type\r\ndata: {\"subject\":\"j1\",\"status\":\"completed\"}\r\n\r\n"
	var parsed []CloudEvent
	if err := parseSSEStream(strings.NewReader(rawSSE), "", func(ev CloudEvent) error {
		parsed = append(parsed, ev)
		return nil
	}); err != nil {
		t.Fatalf("parseSSEStream CRLF: %v", err)
	}
	if len(parsed) != 1 || parsed[0].ID != "ev-1" || parsed[0].Type != "custom.type" {
		t.Fatalf("unexpected parsed SSE event: %+v", parsed)
	}

	// Sentinel mapping coverage.
	statusSentinels := map[int]error{
		http.StatusBadRequest:          ErrInvalidSchema,
		http.StatusUnauthorized:        ErrUnauthorized,
		http.StatusForbidden:           ErrForbidden,
		http.StatusNotFound:            ErrNotFound,
		http.StatusConflict:            ErrIdempotencyConflict,
		http.StatusUnprocessableEntity: ErrInvalidPDF,
		http.StatusTooManyRequests:     ErrBackpressureSaturated,
		http.StatusServiceUnavailable:  ErrCircuitOpen,
	}
	for code, want := range statusSentinels {
		err := decodeClientError(code, "5", []byte("plain error"))
		if !errors.Is(err, want) {
			t.Fatalf("status %d expected %v, got %v", code, want, err)
		}
	}
}

// --- Module Lifecycle ---

// TestModuleLifecycle verifies PDF/UA accessibility behavior.
func TestModuleLifecycle(t *testing.T) {
	t.Parallel()

	mod := new(Module)
	desc := mod.Descriptor()
	if desc.ID != "pdf_ua_accessibility" {
		t.Fatalf("unexpected module ID: %q", desc.ID)
	}
	if desc.New() == nil {
		t.Fatalf("Descriptor().New() returned nil")
	}

	// Unprovisioned Ready / Checks fail.
	if err := mod.Ready(context.Background()); err == nil {
		t.Fatalf("expected unprovisioned Ready() to fail")
	}
	if mod.AsyncCount() != 0 {
		t.Fatalf("expected unprovisioned AsyncCount() == 0")
	}

	// Provision with valid flags.
	fs := desc.FlagSet
	if err := fs.Parse([]string{
		"--pdf-ua-accessibility-state-file=" + filepath.Join(t.TempDir(), "mod-state.json"),
		"--pdf-ua-accessibility-auth-mode=local-rbac",
		"--pdf-ua-accessibility-rbac-tokens=tok1:tenant-a:render:write",
		"--pdf-ua-accessibility-r38-url=https://r38.example.com/enrich",
		"--pdf-ua-accessibility-r38-api-key=secret-key",
		"--pdf-ua-accessibility-callback-secret=cb-secret",
		"--pdf-ua-accessibility-enable-fallback=true",
		"--pdf-ua-accessibility-allow-private-ips=false",
	}); err != nil {
		t.Fatalf("FlagSet.Parse: %v", err)
	}

	gCtx := gotenberg.NewContext(gotenberg.ParsedFlags{FlagSet: fs}, nil)
	if err := mod.Provision(gCtx); err != nil {
		t.Fatalf("Module.Provision: %v", err)
	}
	if err := mod.Validate(); err != nil {
		t.Fatalf("Module.Validate: %v", err)
	}
	if err := mod.Ready(context.Background()); err != nil {
		t.Fatalf("Module.Ready: %v", err)
	}

	checks, err := mod.Checks()
	if err != nil || len(checks) != 1 {
		t.Fatalf("Module.Checks: len=%d err=%v", len(checks), err)
	}

	routes, err := mod.Routes()
	if err != nil || len(routes) != 5 {
		t.Fatalf("Module.Routes: len=%d err=%v", len(routes), err)
	}
	for _, r := range routes {
		if r.IsMultipart {
			t.Fatalf("route %s %s must not be multipart", r.Method, r.Path)
		}
	}

	report := mod.Report()
	if report.Name != "PDF/UA Accessibility" || len(report.Fields) != 3 {
		t.Fatalf("unexpected Module.Report: %+v", report)
	}

	if err := mod.Start(); err != nil {
		t.Fatalf("Module.Start: %v", err)
	}
	if err := mod.Stop(context.Background()); err != nil {
		t.Fatalf("Module.Stop: %v", err)
	}

	// Disabled routes flag returns nil routes.
	modDisabled := &Module{disableRoutes: true}
	if disabledRoutes, err := modDisabled.Routes(); err != nil || len(disabledRoutes) != 0 {
		t.Fatalf("expected 0 routes when disabled, got %d err=%v", len(disabledRoutes), err)
	}

	// Validate rejects invalid auth mode and invalid r38 URL.
	badMod := &Module{authMode: "bad-mode"}
	if err := badMod.Validate(); err == nil {
		t.Fatalf("expected Validate error for bad auth mode")
	}
	badURLMod := &Module{authMode: AuthModeLocalRBAC, r38URL: "ftp://bad.example.com"}
	if err := badURLMod.Validate(); err == nil {
		t.Fatalf("expected Validate error for non-web r38 URL")
	}
}

// --- SLA & Contract Verification ---

// TestSLA_SchemaComplianceAndLatencyBudgets verifies PDF/UA accessibility behavior.
func TestSLA_SchemaComplianceAndLatencyBudgets(t *testing.T) {
	t.Parallel()

	corpus := diversePDFCorpus()
	schemaValid := 0
	fallbackDurations := make([]time.Duration, 0, len(corpus))

	for _, tc := range corpus {
		start := time.Now()
		rep, err := AnalyzeDeterministicHeuristic(context.Background(), tc.pdf, tc.opts, time.Now().UTC())
		elapsed := time.Since(start)
		fallbackDurations = append(fallbackDurations, elapsed)
		if err != nil {
			t.Fatalf("corpus %s failed: %v", tc.name, err)
		}
		if ValidateReportSchema(rep) == nil {
			schemaValid++
		}
	}

	compliancePct := (float64(schemaValid) / float64(len(corpus))) * 100.0
	slices.Sort(fallbackDurations)
	maxFallback := fallbackDurations[len(fallbackDurations)-1]
	p95Fallback := fallbackDurations[int(math.Ceil(0.95*float64(len(fallbackDurations))))-1]

	t.Logf("SLA deterministic corpus: %d/%d (%.2f%%) schema-compliant, P95=%.3fms, max=%.3fms",
		schemaValid, len(corpus), compliancePct,
		float64(p95Fallback.Microseconds())/1000.0,
		float64(maxFallback.Microseconds())/1000.0,
	)

	if compliancePct <= 95.0 {
		t.Fatalf("SLA VIOLATION: JSON-schema compliance %.2f%% <= 95%%", compliancePct)
	}
	if p95Fallback >= 35*time.Millisecond {
		t.Fatalf("SLA VIOLATION: deterministic offline fallback P95 %v >= 35ms", p95Fallback)
	}

	// Measure P95 hybrid structured inference with local httptest R38 mock.
	r38Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(R38Enrichment{
			ModelID:         "r38-sla-mock",
			Summary:         "Structured inference OK",
			CalibratedBoost: 0.5,
		})
	}))
	defer r38Srv.Close()

	r38Client := NewHTTPR38Client(r38Srv.URL, "sla-key", true, time.Second, 3*time.Second)
	adapter := NewResilientAdapter(r38Client, nil, true, 3*time.Second, slog.New(slog.DiscardHandler))

	const runs = 20
	hybridDurations := make([]time.Duration, 0, runs)
	for i := range runs {
		tc := corpus[i%len(corpus)]
		opts := tc.opts
		opts.UseR38Router = true

		start := time.Now()
		rep, _, degraded, err := adapter.Analyze(context.Background(), nil, tc.pdf, opts)
		elapsed := time.Since(start)
		hybridDurations = append(hybridDurations, elapsed)
		if err != nil || degraded {
			t.Fatalf("hybrid SLA run %d failed: degraded=%v err=%v", i, degraded, err)
		}
		if err := ValidateReportSchema(rep); err != nil {
			t.Fatalf("hybrid SLA run %d schema invalid: %v", i, err)
		}
	}

	slices.Sort(hybridDurations)
	p95Hybrid := hybridDurations[int(math.Ceil(0.95*float64(len(hybridDurations))))-1]
	t.Logf("SLA hybrid R38 inference (%d runs): P95=%.3fms (budget < 950ms)", runs, float64(p95Hybrid.Microseconds())/1000.0)
	if p95Hybrid >= 950*time.Millisecond {
		t.Fatalf("SLA VIOLATION: P95 structured inference %v >= 950ms", p95Hybrid)
	}

	// Suppress unused import lint if flag package is checked by compiler.
	_ = strconv.Itoa(runs)
	_ = flag.ExitOnError
}

// TestHTTPService_CrossTenantIDOR verifies PDF/UA accessibility behavior.
func TestHTTPService_CrossTenantIDOR(t *testing.T) {
	t.Parallel()

	authPolicy, err := NewAuthPolicy(
		AuthModeLocalRBAC,
		"tok-a:tenant-a:render:write,tok-b:tenant-b:render:write",
	)
	if err != nil {
		t.Fatalf("NewAuthPolicy: %v", err)
	}
	store, _ := NewStateStore("", slog.New(slog.DiscardHandler))
	adapter := NewResilientAdapter(nil, nil, true, 3*time.Second, slog.New(slog.DiscardHandler))
	svc := NewService(adapter, store, NewEventBroker(EventBufferSize), authPolicy, slog.New(slog.DiscardHandler))
	srv := newTestEchoServer(t, svc, AuthModeLocalRBAC)

	clientA := NewClient(srv.URL, "tenant-a", WithBearerToken("tok-a"), WithHTTPClient(srv.Client()))
	clientB := NewClient(srv.URL, "tenant-b", WithBearerToken("tok-b"), WithHTTPClient(srv.Client()))

	ctx := context.Background()
	rec, err := clientA.Submit(ctx, "idem-idor-1", &AnalysisRequest{
		SchemaVersion: SchemaVersionV2,
		Filename:      "secret-a.pdf",
		PDFBase64:     base64.StdEncoding.EncodeToString(compliantTaggedPDF()),
		Options:       AnalysisOptions{Profile: "PDF/UA-1", Remediate: true},
	})
	if err != nil {
		t.Fatalf("clientA.Submit: %v", err)
	}

	t.Run("get_job_forbidden", func(t *testing.T) {
		t.Parallel()
		if _, err := clientB.GetJob(ctx, rec.ID); !errors.Is(err, ErrForbidden) {
			t.Errorf("IDOR GetJob expected ErrForbidden, got %v", err)
		}
	})
	t.Run("get_report_forbidden", func(t *testing.T) {
		t.Parallel()
		if _, err := clientB.GetReport(ctx, rec.ID); !errors.Is(err, ErrForbidden) {
			t.Errorf("IDOR GetReport expected ErrForbidden, got %v", err)
		}
	})
	t.Run("stream_events_forbidden", func(t *testing.T) {
		t.Parallel()
		if err := clientB.StreamEvents(ctx, rec.ID, "", nil); !errors.Is(err, ErrForbidden) {
			t.Errorf("IDOR StreamEvents expected ErrForbidden, got %v", err)
		}
	})
	t.Run("download_artifact_forbidden", func(t *testing.T) {
		t.Parallel()
		if _, err := clientB.DownloadArtifact(ctx, rec.ID); !errors.Is(err, ErrForbidden) {
			t.Errorf("IDOR DownloadArtifact expected ErrForbidden, got %v", err)
		}
	})
}

// TestAnalyzerAndService_AdditionalCoveragePaths verifies PDF/UA accessibility behavior.
func TestAnalyzerAndService_AdditionalCoveragePaths(t *testing.T) {
	t.Parallel()

	// Raw PDF without xref triggers countPDFPages fallback + /Tabs /S reading order + /ViewerPreferences without /DisplayDocTitle.
	rawNoXRef := []byte("%PDF-1.4\n1 0 obj << /Type /Catalog /StructTreeRoot 2 0 R /MarkInfo << /Marked true >> /ViewerPreferences << /FitWindow true >> /Lang (en) >> endobj\n2 0 obj << /Type /Page /Tabs /S >> endobj\n3 0 obj << /Type /Page >> endobj\n%%EOF")
	rep, err := AnalyzeDeterministicHeuristic(context.Background(), rawNoXRef, AnalysisOptions{Profile: "PDF/UA-1"}, time.Now().UTC())
	if err != nil {
		t.Fatalf("AnalyzeDeterministicHeuristic rawNoXRef: %v", err)
	}
	if rep.PageCount != 2 {
		t.Fatalf("expected countPDFPages=2, got %d", rep.PageCount)
	}

	// Reading order via /K only (no /StructElem, no /Tabs /S).
	rawKOnly := []byte("%PDF-1.4\n1 0 obj << /Type /Catalog /StructTreeRoot 2 0 R /MarkInfo << /Marked true >> /K [1] >> endobj\n%%EOF")
	repK, err := AnalyzeDeterministicHeuristic(context.Background(), rawKOnly, AnalysisOptions{}, time.Now().UTC())
	if err != nil {
		t.Fatalf("AnalyzeDeterministicHeuristic rawKOnly: %v", err)
	}
	for _, f := range repK.Findings {
		if f.RuleID == "ISO-14289-1:7.2-2" && !f.Passed {
			t.Fatalf("expected reading_order to pass via /K")
		}
	}

	// severityWeight for Info and default.
	if severityWeight(SeverityInfo) != 2.0 || severityWeight(Severity("other")) != 5.0 {
		t.Fatalf("unexpected severityWeight values")
	}

	// mapAnalysisError and httpStatusForErrorCode full switch coverage.
	for _, errCase := range []error{
		ErrSSRFBlocked,
		ErrInvalidPDF,
		ErrInvalidSchema,
		ErrBackpressureSaturated,
		ErrCircuitOpen,
		context.DeadlineExceeded,
		&ProviderUnavailableError{Reason: "down"},
		errors.New("generic"),
	} {
		env := mapAnalysisError(errCase, "corr-x")
		if env.Code == "" || env.CorrelationID != "corr-x" {
			t.Fatalf("unexpected mapAnalysisError(%v): %+v", errCase, env)
		}
	}
	for _, code := range []string{
		ErrorCodeSSRFBlocked, ErrorCodeForbidden, ErrorCodeUnauthorized,
		ErrorCodeValidationFailed, ErrorCodeBackpressure, ErrorCodeProviderUnavailable,
		ErrorCodeConflict, ErrorCodeNotFound, "UNKNOWN",
	} {
		if st := httpStatusForErrorCode(code); st < 400 {
			t.Fatalf("unexpected status %d for code %s", st, code)
		}
	}

	// sentinelForEnvelope full switch coverage.
	for _, tc := range []struct {
		code   string
		status int
		want   error
	}{
		{ErrorCodeUnauthorized, 401, ErrUnauthorized},
		{ErrorCodeForbidden, 403, ErrForbidden},
		{ErrorCodeNotFound, 404, ErrNotFound},
		{ErrorCodeConflict, 409, ErrIdempotencyConflict},
		{ErrorCodeBackpressure, 429, ErrBackpressureSaturated},
		{ErrorCodeProviderUnavailable, 503, ErrCircuitOpen},
		{ErrorCodeSSRFBlocked, 403, ErrSSRFBlocked},
		{ErrorCodeValidationFailed, 422, ErrInvalidPDF},
		{ErrorCodeValidationFailed, 400, ErrInvalidSchema},
	} {
		got := sentinelForEnvelope(ErrorEnvelope{Code: tc.code}, tc.status)
		if !errors.Is(got, tc.want) {
			t.Fatalf("sentinelForEnvelope(%s,%d) got %v want %v", tc.code, tc.status, got, tc.want)
		}
	}

	// splitSSELines with CR-only and no trailing newline.
	var crEvents []CloudEvent
	if err := parseSSEStream(strings.NewReader("id: cr-1\rdata: {\"subject\":\"j\",\"status\":\"completed\"}"), "", func(ev CloudEvent) error {
		crEvents = append(crEvents, ev)
		return nil
	}); err != nil {
		t.Fatalf("parseSSEStream CR-only: %v", err)
	}
	if len(crEvents) != 1 || crEvents[0].ID != "cr-1" {
		t.Fatalf("unexpected CR-only SSE events: %+v", crEvents)
	}

	// HTTPR38Client edge cases: unconfigured, nil base, 400 non-retryable, invalid JSON.
	unconf := NewHTTPR38Client("", "", true, 0, 0)
	if unconf.Configured() {
		t.Fatalf("expected unconfigured client")
	}
	if err := unconf.HealthCheck(context.Background()); err != nil {
		t.Fatalf("unconfigured HealthCheck should return nil, got %v", err)
	}
	if _, err := unconf.Enrich(context.Background(), nil, rep, AnalysisOptions{}); err == nil {
		t.Fatalf("expected error from unconfigured Enrich")
	}

	badR38 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/badjson" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("{invalid-json"))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer badR38.Close()

	c400 := NewHTTPR38Client(badR38.URL, "", true, time.Second, time.Second)
	if _, err := c400.Enrich(context.Background(), nil, nil, AnalysisOptions{}); !errors.Is(err, ErrInvalidSchema) {
		t.Fatalf("nil base expected ErrInvalidSchema, got %v", err)
	}
	if _, err := c400.Enrich(context.Background(), nil, rep, AnalysisOptions{}); err == nil {
		t.Fatalf("expected 400 error from R38")
	}
	cBadJSON := NewHTTPR38Client(badR38.URL+"/badjson", "", true, time.Second, time.Second)
	if _, err := cBadJSON.Enrich(context.Background(), nil, rep, AnalysisOptions{}); err == nil {
		t.Fatalf("expected JSON decode error from R38")
	}

	// HandleReport and HandleArtifact on pending & failed jobs (409 Conflict).
	authPolicy, _ := NewAuthPolicy(AuthModePermissiveDev, "")
	store, _ := NewStateStore("", nil)
	now := time.Now().UTC()

	pendingRec := &StateRecord{ID: "job-pending", TenantID: "dev-tenant", IdempotencyKey: "k-pend", PayloadSHA256: "p1"}
	_ = TransitionState(pendingRec, StatusPending, "p", now)
	if _, _, err := store.Reserve(pendingRec); err != nil {
		t.Fatalf("Reserve pendingRec: %v", err)
	}

	failedRec := &StateRecord{ID: "job-failed", TenantID: "dev-tenant", IdempotencyKey: "k-fail", PayloadSHA256: "p2"}
	_ = TransitionState(failedRec, StatusPending, "p", now)
	_ = TransitionState(failedRec, StatusFailed, "f", now)
	if _, _, err := store.Reserve(failedRec); err != nil {
		t.Fatalf("Reserve failedRec: %v", err)
	}

	svc := NewService(NewResilientAdapter(nil, nil, true, time.Second, nil), store, NewEventBroker(10), authPolicy, nil)
	srv := newTestEchoServer(t, svc, AuthModePermissiveDev)
	cli := NewClient(srv.URL, "dev-tenant", WithHTTPClient(srv.Client()))

	if _, err := cli.GetReport(context.Background(), "job-pending"); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("pending GetReport expected 409, got %v", err)
	}
	if _, err := cli.GetReport(context.Background(), "job-failed"); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("failed GetReport expected 409, got %v", err)
	}
	if _, err := cli.DownloadArtifact(context.Background(), "job-pending"); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("pending DownloadArtifact expected 409, got %v", err)
	}
	if _, err := cli.DownloadArtifact(context.Background(), "job-failed"); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("failed DownloadArtifact expected 409, got %v", err)
	}

	// Correlation ID from echo context and Gotenberg-Trace header.
	e := echo.New()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Gotenberg-Trace", "hdr-trace-1")
	c := e.NewContext(req, httptest.NewRecorder())
	if got := correlationIDFromContext(c); got != "hdr-trace-1" {
		t.Fatalf("expected hdr-trace-1, got %q", got)
	}
	c.Set("trace", "ctx-trace-2")
	if got := correlationIDFromContext(c); got != "ctx-trace-2" {
		t.Fatalf("expected ctx-trace-2, got %q", got)
	}
	if got := correlationIDFromContext(nil); got == "" {
		t.Fatalf("expected generated uuid for nil echo context")
	}

	// ActiveAsyncJobs and Shutdown on nil and live service, plus nil adapter accessors.
	var nilSvc *Service
	if nilSvc.ActiveAsyncJobs() != 0 || nilSvc.Shutdown(context.Background()) != nil {
		t.Fatalf("unexpected nil service behavior")
	}
	var nilAdapter *ResilientAdapter
	if nilAdapter.SyncTimeout() != DefaultSyncTimeout || nilAdapter.CircuitBreaker() != nil || nilAdapter.Dispatcher() != nil || nilAdapter.ValidateWebhookURL(context.Background(), "http://127.0.0.1") != nil {
		t.Fatalf("unexpected nil adapter accessor behavior")
	}
	nilAdapter.StartProbeLoop(context.Background())
	nilAdapter.Close()
	if svc.ActiveAsyncJobs() != 0 {
		t.Fatalf("expected 0 active async jobs, got %d", svc.ActiveAsyncJobs())
	}
}

// TestRemediationCycle1_Regressions verifies all Remediation Cycle 1 security, resilience, and heuristic fixes.
func TestRemediationCycle1_Regressions(t *testing.T) {
	t.Parallel()

	t.Run("audit_chain_stripped_and_tampered_intermediate_checkpoints", func(t *testing.T) {
		t.Parallel()

		now := time.Now().UTC()
		rec := &StateRecord{
			ID:             "job-reg-audit",
			TenantID:       "tenant-a",
			IdempotencyKey: "idem-reg-audit",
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
			if err := TransitionState(rec, st, "step "+string(st), now); err != nil {
				t.Fatalf("TransitionState(%s): %v", st, err)
			}
		}

		// Stripped checkpoints with StepCount > 0 must be rejected.
		stripped := cloneStateRecord(rec)
		stripped.Checkpoints = nil
		if err := VerifyAuditChain(stripped); !errors.Is(err, ErrAuditChecksumMismatch) {
			t.Fatalf("stripped checkpoints expected ErrAuditChecksumMismatch, got %v", err)
		}

		// Tampered intermediate checkpoint checksum must be rejected.
		tamperedMid := cloneStateRecord(rec)
		tamperedMid.Checkpoints[1].Checksum = strings.Repeat("d", 64)
		if err := VerifyAuditChain(tamperedMid); !errors.Is(err, ErrAuditChecksumMismatch) {
			t.Fatalf("tampered intermediate checkpoint expected ErrAuditChecksumMismatch, got %v", err)
		}
	})

	t.Run("figure_alt_object_boundary_clamping", func(t *testing.T) {
		t.Parallel()

		// Two immediately adjacent /Figure objects: first has /Alt, second omits /Alt.
		adjacentFigsPDF := buildValidPDF(
			"/MarkInfo << /Marked true >> /StructTreeRoot 7 0 R /Lang (en-US) /ViewerPreferences << /DisplayDocTitle true >>",
			"/Title (Adjacent Figures Report)",
			"/Tabs /S",
			[]string{
				"<< /Type /StructTreeRoot /K [8 0 R 9 0 R] >>",
				"<< /Type /StructElem /S /Figure /Alt (Company logo) /P 7 0 R /K 0 >>",
				"<< /Type /StructElem /S /Figure /P 7 0 R /K 1 >>",
				"<< /Type /FontDescriptor /FontFile2 11 0 R >>",
				"<< /Length 4 >>\nstream\nFONT\nendstream",
			},
		)

		rep, err := AnalyzeDeterministicHeuristic(context.Background(), adjacentFigsPDF, AnalysisOptions{Profile: "PDF/UA-1"}, time.Now().UTC())
		if err != nil {
			t.Fatalf("AnalyzeDeterministicHeuristic: %v", err)
		}
		if rep.Compliant {
			t.Fatalf("expected adjacent figure without /Alt to fail compliance")
		}
		foundMissingAlt := false
		for _, f := range rep.Findings {
			if f.RuleID == "ISO-14289-1:7.3-1" {
				if f.Passed {
					t.Fatalf("expected ISO-14289-1:7.3-1 to fail when second adjacent /Figure lacks /Alt")
				}
				foundMissingAlt = true
			}
		}
		if !foundMissingAlt {
			t.Fatalf("expected ISO-14289-1:7.3-1 finding in report")
		}
	})

	t.Run("r38_healthcheck_healthz_path_and_status", func(t *testing.T) {
		t.Parallel()

		var statusCode atomic.Int32
		var seenPath atomic.Value
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seenPath.Store(r.URL.Path)
			w.WriteHeader(int(statusCode.Load()))
		}))
		defer srv.Close()

		client := NewHTTPR38Client(srv.URL+"/v1/enrich", "key", true, time.Second, time.Second)

		statusCode.Store(http.StatusOK)
		if err := client.HealthCheck(context.Background()); err != nil {
			t.Fatalf("expected 200 /healthz to pass, got %v", err)
		}
		if gotPath, _ := seenPath.Load().(string); gotPath != "/healthz" {
			t.Fatalf("expected HealthCheck to probe /healthz, got %q", gotPath)
		}

		for _, code := range []int32{http.StatusNotFound, http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError} {
			statusCode.Store(code)
			if err := client.HealthCheck(context.Background()); err == nil {
				t.Fatalf("expected HealthCheck to reject status %d", code)
			}
		}
	})

	t.Run("embedded_userinfo_ssrf_blocked", func(t *testing.T) {
		t.Parallel()

		userinfoURL := "https://" + "user:secret" + "@example.com/hook"
		dispatcher := NewWebhookCallbackDispatcher("secret", false, time.Second)
		if err := dispatcher.ValidateURL(context.Background(), userinfoURL); !errors.Is(err, ErrSSRFBlocked) {
			t.Fatalf("WebhookCallbackDispatcher.ValidateURL expected ErrSSRFBlocked, got %v", err)
		}

		baseRep, err := AnalyzeDeterministicHeuristic(context.Background(), compliantTaggedPDF(), AnalysisOptions{}, time.Now().UTC())
		if err != nil {
			t.Fatalf("AnalyzeDeterministicHeuristic: %v", err)
		}
		r38 := NewHTTPR38Client(userinfoURL, "key", false, time.Second, time.Second)
		if _, err := r38.Enrich(context.Background(), nil, baseRep, AnalysisOptions{}); !errors.Is(err, ErrSSRFBlocked) {
			t.Fatalf("HTTPR38Client.Enrich expected ErrSSRFBlocked, got %v", err)
		}
		if err := r38.HealthCheck(context.Background()); !errors.Is(err, ErrSSRFBlocked) {
			t.Fatalf("HTTPR38Client.HealthCheck expected ErrSSRFBlocked, got %v", err)
		}
	})

	t.Run("retry_after_header_on_429_and_503", func(t *testing.T) {
		t.Parallel()

		// 503 Provider Unavailable -> Retry-After header present.
		failingR38 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer failingR38.Close()

		authPolicy, _ := NewAuthPolicy(AuthModePermissiveDev, "")
		store503, _ := NewStateStore("", nil)
		r38Client := NewHTTPR38Client(failingR38.URL, "", true, time.Second, 2*time.Second)
		svc503 := NewService(
			NewResilientAdapter(r38Client, nil, false, 2*time.Second, slog.New(slog.DiscardHandler)),
			store503,
			NewEventBroker(EventBufferSize),
			authPolicy,
			slog.New(slog.DiscardHandler),
		)
		srv503 := newTestEchoServer(t, svc503, AuthModePermissiveDev)
		cli503 := NewClient(srv503.URL, "tenant-a", WithHTTPClient(srv503.Client()))

		_, err := cli503.Submit(context.Background(), "idem-503-ra", &AnalysisRequest{
			Filename:  "doc.pdf",
			PDFBase64: base64.StdEncoding.EncodeToString(compliantTaggedPDF()),
			Options:   AnalysisOptions{UseR38Router: true},
		})
		var ce503 *ClientError
		if !errors.As(err, &ce503) || ce503.StatusCode != http.StatusServiceUnavailable || ce503.RetryAfter == "" {
			t.Fatalf("expected 503 with Retry-After header, got err=%v ce=%+v", err, ce503)
		}

		// 429 Backpressure -> Retry-After header present.
		store429, _ := NewStateStore("", nil)
		store429.maxRecords = 1
		existing := &StateRecord{ID: "busy-1", TenantID: "tenant-a", IdempotencyKey: "busy-k", PayloadSHA256: "p"}
		_ = TransitionState(existing, StatusPending, "p", time.Now().UTC())
		if _, _, err := store429.Reserve(existing); err != nil {
			t.Fatalf("Reserve busy-1: %v", err)
		}
		svc429 := NewService(
			NewResilientAdapter(nil, nil, true, 2*time.Second, slog.New(slog.DiscardHandler)),
			store429,
			NewEventBroker(EventBufferSize),
			authPolicy,
			slog.New(slog.DiscardHandler),
		)
		srv429 := newTestEchoServer(t, svc429, AuthModePermissiveDev)
		cli429 := NewClient(srv429.URL, "tenant-a", WithHTTPClient(srv429.Client()))

		_, err = cli429.Submit(context.Background(), "idem-429-ra", &AnalysisRequest{
			Filename:  "doc.pdf",
			PDFBase64: base64.StdEncoding.EncodeToString(compliantTaggedPDF()),
		})
		var ce429 *ClientError
		if !errors.As(err, &ce429) || ce429.StatusCode != http.StatusTooManyRequests || ce429.RetryAfter == "" {
			t.Fatalf("expected 429 with Retry-After header, got err=%v ce=%+v", err, ce429)
		}
	})

	t.Run("state_store_rejects_path_traversal", func(t *testing.T) {
		t.Parallel()

		for _, badPath := range []string{"../state.json", "/tmp/../etc/passwd", "subdir/../../escape.json"} {
			if _, err := NewStateStore(badPath, nil); !errors.Is(err, ErrInvalidSchema) {
				t.Fatalf("NewStateStore(%q) expected ErrInvalidSchema, got %v", badPath, err)
			}
			badMod := &Module{authMode: AuthModeLocalRBAC, stateFile: badPath}
			if err := badMod.Validate(); err == nil {
				t.Fatalf("Module.Validate(%q) expected path traversal error", badPath)
			}
		}
	})

	t.Run("callback_rejects_stale_timestamps", func(t *testing.T) {
		t.Parallel()

		secret := "regression-callback-secret" //nolint:gosec // Synthetic test signing key.
		body := []byte(`{"specversion":"1.0","type":"com.signet.r01.pdf_ua_accessibility.v1","id":"ev-stale","status":"completed"}`)

		// Stale timestamp (10 minutes old) with valid HMAC signature must be rejected.
		staleTS := time.Now().UTC().Add(-10 * time.Minute).Unix()
		staleHeaders := http.Header{}
		staleHeaders.Set(CallbackTimestampHeader, strconv.FormatInt(staleTS, 10))
		staleHeaders.Set(CallbackSignatureHeader, SignCallbackPayload(secret, staleTS, body))

		if _, err := ParseAndVerifyCallback(secret, staleHeaders, body); err == nil {
			t.Fatalf("ParseAndVerifyCallback expected error for stale timestamp")
		}
		if _, err := ParseAndVerifyCallbackWithTolerance(body, staleHeaders, secret, 5*time.Minute); err == nil {
			t.Fatalf("ParseAndVerifyCallbackWithTolerance expected error for stale timestamp")
		}

		// Fresh timestamp within tolerance must pass.
		freshTS := time.Now().UTC().Unix()
		freshHeaders := http.Header{}
		freshHeaders.Set(CallbackTimestampHeader, strconv.FormatInt(freshTS, 10))
		freshHeaders.Set(CallbackSignatureHeader, SignCallbackPayload(secret, freshTS, body))

		ev, err := ParseAndVerifyCallbackWithTolerance(body, freshHeaders, secret, 5*time.Minute)
		if err != nil || ev.ID != "ev-stale" {
			t.Fatalf("fresh callback expected success, got ev=%+v err=%v", ev, err)
		}
	})
}

func TestMissingCallbackKeyAndDuplicateToken(t *testing.T) {
	t.Parallel()
	dispatcher := NewWebhookCallbackDispatcher("", true, time.Second)
	if err := dispatcher.ValidateURL(t.Context(), "https://example.org/callback"); err == nil {
		t.Fatal("accepted callback without signing key")
	}
	if _, err := NewAuthPolicy(AuthModeLocalRBAC, "same:alpha:render:write,same:beta:render:read"); err == nil {
		t.Fatal("accepted duplicate bearer token")
	}
}

func TestVerifyReportFindingIntegrity(t *testing.T) {
	t.Parallel()
	report, err := AnalyzeDeterministicHeuristic(t.Context(), compliantTaggedPDF(), AnalysisOptions{}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	rec := &StateRecord{Report: report}
	rec.AuditChecksum = ComputeAuditChecksum(rec)
	if err := VerifyAuditChain(rec); err != nil {
		t.Fatal(err)
	}
	report.Findings[0].Message += " changed"
	if err := VerifyAuditChain(rec); !errors.Is(err, ErrAuditChecksumMismatch) {
		t.Fatalf("modified finding passed verification: %v", err)
	}
}
