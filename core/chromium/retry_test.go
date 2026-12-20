package chromium

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rejoansardar23/vendor-gootenberg-litho/pkg/pdf"
)

func TestRetryStillEnforcesIdentityAndCanonicalPayload(t *testing.T) {
	e, payload := setupSLABenchmarkEcho(t)
	for _, tc := range []struct {
		name, tenant, token string
		body                []byte
		status              int
	}{
		{"accepted", "tenant-sla", "bench", payload, http.StatusOK},
		{"different encoding", "tenant-sla", "bench", append([]byte(" "), payload...), http.StatusOK},
		{"tenant mismatch", "other", "bench", payload, http.StatusForbidden},
		{"revoked", "tenant-sla", "invalid", payload, http.StatusUnauthorized},
		{"changed", "tenant-sla", "bench", bytes.ReplaceAll(payload, []byte("SLA"), []byte("other")), http.StatusConflict},
		{"malformed", "tenant-sla", "bench", payload[1:], http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, RouteBasePath, bytes.NewReader(tc.body))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set(headerTenantID, tc.tenant)
			r.Header.Set("Authorization", "Bearer "+tc.token)
			r.Header.Set(headerIdempotencyKey, "idem-sla-control")
			e.ServeHTTP(w, r)
			if w.Code != tc.status || (w.Header().Get(headerIdempotencyReplayed) == "true") != (tc.status == http.StatusOK) {
				t.Fatalf("status %d, replay %q", w.Code, w.Header().Get(headerIdempotencyReplayed))
			}
		})
	}
}

func TestSummaryResourcesKeepJobsSeparate(t *testing.T) {
	if fallbackResources() == nil {
		t.Fatal("cannot prepare summary font and color profile")
	}
	for _, id := range []string{"first-job", "second-job", "compact", "first-job"} {
		req := &RenderRequest{SourceType: "url", URL: "https://example.org/" + id + "?private=abc"}
		req.Options.Landscape = id == "second-job"
		if id == "compact" {
			req.Options.PaperWidth, req.Options.PaperHeight = 4, 6
		}
		start := time.Now()
		data, err := GenerateDeterministicFallbackPDFA2b(t.Context(), req, id)
		elapsed := time.Since(start)
		if err != nil || elapsed >= 500*time.Millisecond {
			t.Fatalf("fallback in %v: %v", elapsed, err)
		}
		t.Logf("validated summary in %v", elapsed)
		other, box := "second-job", "612.00 792.00"
		if id == "compact" {
			box = "288.00 432.00"
		}
		if req.Options.Landscape {
			other, box = "first-job", "792.00 612.00"
		}
		if bytes.Contains(data, []byte(other)) || bytes.Contains(data, []byte("private=abc")) ||
			!bytes.Contains(data, []byte("/MediaBox [0 0 "+box+"]")) || !bytes.Contains(data, []byte("fallback "+id+"</rdf:li>")) {
			t.Fatal("invalid job metadata, geometry or URL redaction")
		}
		reader, err := pdf.Open(t.Context(), bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		content, err := reader.ExtractText(t.Context(), 1)
		_ = reader.Close()
		if err != nil || !strings.Contains(content, "Job ID: "+id) || !strings.Contains(content, "example.org/"+id) {
			t.Fatalf("unexpected rendered content %q: %v", content, err)
		}
	}
}
