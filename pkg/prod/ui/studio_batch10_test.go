package ui_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/ui"
)

func TestServeStudioBatch10EndpointsAndTabs(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/studio/prod", nil)
	rec := httptest.NewRecorder()

	ui.ServeStudio(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d", http.StatusOK, rec.Code)
	}

	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("header Cache-Control: expected %q, got %q", "no-store", got)
	}

	body := rec.Body.String()

	requiredEndpoints := []string{
		"/api/v2/gootrjberg/epub-dual-publish",
		"/api/v2/gootrjberg/security-microprint",
		"/api/v2/gootrjberg/wcag-proofing",
		"/api/v2/gootrjberg/progressive-preview",
		"/api/v2/gootrjberg/ink-optimizer",
	}
	for _, endpoint := range requiredEndpoints {
		if !strings.Contains(body, endpoint) {
			t.Errorf("studio HTML body missing Batch 10 endpoint %q", endpoint)
		}
	}

	requiredTabLabels := []string{
		"F54 EPUB 3",
		"F55 Microprint",
		"F56 WCAG Proof",
		"F57 Preview SSE",
		"F58 Ink TAC",
	}
	for _, label := range requiredTabLabels {
		if !strings.Contains(body, label) {
			t.Errorf("studio HTML body missing Batch 10 tab label %q", label)
		}
	}
}
