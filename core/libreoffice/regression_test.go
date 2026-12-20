package libreoffice

import (
	"bytes"
	"context"
	"crypto/sha256"
	"log/slog"
	"os"

	"path/filepath"
	"strings"
	"testing"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/models"
	litho "github.com/rejoansardar23/vendor-gootenberg-litho/pkg/pdf"

	libreofficeapi "github.com/rejoansardar23/gootrjberg/v9/pkg/modules/libreoffice/api"
)

// Substitute only the Office process. Use the actual merger, API, cache and artifact endpoint.
func TestMergeOrderOnCacheHit(t *testing.T) {
	backend := NewLibreOfficeConverterBackend(&libreofficeapi.ApiMock{
		PdfMock: func(_ context.Context, _ *slog.Logger, in, out string, _ libreofficeapi.Options) error {
			name := filepath.Base(in)
			sum := sha256.Sum256([]byte(name))
			return os.WriteFile(out, buildBaselinePDFA2b(name, "PDF/A-2b", []string{name}, sum[:16]), 0600)
		},
		ExtensionsMock: func() []string { return []string{".docx"} },
	})
	stack := newTestServiceStack(t, backend, string(AuthModePermissiveDev), "", "", false, 2, 4)
	client := NewClient(stack.server.URL, "tenant-a", WithHTTPClient(stack.server.Client()))
	a, b := makeValidDoc("first.docx", "document one"), makeValidDoc("second.docx", "document two")
	firstPage := func(data []byte) string {
		reader, err := litho.Open(t.Context(), bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = reader.Close() }()
		out, err := reader.ExtractText(t.Context(), 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(out, "\n") {
			if strings.HasPrefix(line, "Job ID: ") {
				return strings.TrimPrefix(line, "Job ID: ")
			}
		}
		t.Fatalf("page label missing in %q", out)
		return ""
	}
	submit := func(key string, docs []DocumentInput, merge, hit bool) string {
		r, err := client.Submit(t.Context(), key, &ConvertRequest{Merge: merge, Documents: docs})
		if err != nil {
			t.Fatal(err)
		}
		if r.CacheHit != hit {
			t.Fatalf("cache hit for %s = %t, want %t", key, r.CacheHit, hit)
		}
		data, err := client.DownloadArtifact(t.Context(), r.ID)
		if err != nil {
			t.Fatal(err)
		}
		label := firstPage(data)
		t.Logf("%s, cache hit=%t, page one=%s", key, r.CacheHit, label)
		return label
	}
	fresh, err := backend.ConvertToPDF(t.Context(), nil, &ConvertRequest{Merge: true, Documents: []DocumentInput{b, a}})
	if err != nil {
		t.Fatal(err)
	}
	want := firstPage(fresh)
	if want != b.Filename {
		t.Fatalf("invalid control page %q", want)
	}
	t.Logf("uncached reverse order starts with %s", want)
	for _, mode := range []struct {
		name  string
		merge bool
	}{{"explicit", true}, {"legacy", false}} {
		if got := submit(mode.name+"-original", []DocumentInput{a, b}, mode.merge, false); got != a.Filename {
			t.Fatalf("first page %q", got)
		}
		if got := submit(mode.name+"-reverse", []DocumentInput{b, a}, mode.merge, false); got != want {
			t.Fatalf("reverse first page %q, want %q", got, want)
		}
		if got := submit(mode.name+"-warm", []DocumentInput{b, a}, mode.merge, true); got != want {
			t.Fatalf("warm reverse first page %q, want %q", got, want)
		}
	}
}

func TestFallbackPDFContentAndConformance(t *testing.T) {
	req := &ConvertRequest{Documents: []DocumentInput{makeValidDoc("receipt.docx", "receipt")}}
	data, err := GenerateDeterministicFallbackPDF(t.Context(), req, "job-42")
	if err != nil {
		t.Fatal(err)
	}
	r, err := litho.Open(t.Context(), bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	violations, err := r.ValidatePDFAReport(t.Context(), models.PDFA2b)
	if err != nil || len(violations) != 0 {
		t.Fatalf("fallback PDF/A-2b validation: %v, %v", violations, err)
	}
	page, err := r.ExtractText(t.Context(), 1)
	if err != nil || !strings.Contains(page, "job-42") || !strings.Contains(page, "receipt.docx") {
		t.Fatalf("summary missing identifiers: %q %v", page, err)
	}
}
