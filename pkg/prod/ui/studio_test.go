package ui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestServeStudio(t *testing.T) {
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
	requiredSubstrings := []string{
		"Gootrjberg Production Studio",
		// Batch 1 API endpoint prefixes (R01-F09..R01-F13)
		"/api/v2/gootrjberg/rebac",
		"/api/v2/gootrjberg/ai-router",
		"/api/v2/gootrjberg/telemetry",
		"/api/v2/gootrjberg/mcp",
		"/api/v2/gootrjberg/cloudevents",
		// Batch 2 API endpoint prefixes (R01-F14..R01-F18)
		"/api/v2/gootrjberg/search",
		"/api/v2/gootrjberg/ci-suite",
		"/api/v2/gootrjberg/sdk-keys",
		"/api/v2/gootrjberg/storage-partitions",
		"/api/v2/gootrjberg/e2ee-vault",
	}
	for _, sub := range requiredSubstrings {
		if !strings.Contains(body, sub) {
			t.Errorf("studio HTML body missing required substring %q", sub)
		}
	}
}
