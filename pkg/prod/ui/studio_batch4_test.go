package ui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestServeStudioBatch4Endpoints(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/studio/prod", nil)
	rec := httptest.NewRecorder()

	ServeStudio(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d", http.StatusOK, rec.Code)
	}

	expectedHeaders := map[string]string{
		"Content-Type":           "text/html; charset=utf-8",
		"Cache-Control":          "no-store",
		"X-Content-Type-Options": "nosniff",
	}
	for header, want := range expectedHeaders {
		if got := rec.Header().Get(header); got != want {
			t.Errorf("header %s: expected %q, got %q", header, want, got)
		}
	}

	body := rec.Body.String()
	requiredPrefixes := []string{
		// Batch 4 API endpoint prefixes (R01-F24..R01-F28)
		"/api/v2/gootrjberg/pdf-export",
		"/api/v2/gootrjberg/feature-flags",
		"/api/v2/gootrjberg/email-edge",
		"/api/v2/gootrjberg/sso-scim",
		"/api/v2/gootrjberg/lightrag-graph",
	}
	for _, prefix := range requiredPrefixes {
		if !strings.Contains(body, prefix) {
			t.Errorf("studio HTML body missing Batch 4 API endpoint prefix %q", prefix)
		}
	}
}
