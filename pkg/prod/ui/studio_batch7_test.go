package ui_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/ui"
)

func TestServeStudioBatch7EndpointsAndTabs(t *testing.T) {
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
		"/api/v2/gootrjberg/standalone-desktop",
		"/api/v2/gootrjberg/platform-integration",
		"/api/v2/gootrjberg/pdfx6-preflight",
		"/api/v2/gootrjberg/pdfvt3-streaming",
		"/api/v2/gootrjberg/typst-typesetter",
	}
	for _, endpoint := range requiredEndpoints {
		if !strings.Contains(body, endpoint) {
			t.Errorf("studio HTML body missing Batch 7 endpoint %q", endpoint)
		}
	}

	requiredTabLabels := []string{
		"F39 Desktop",
		"F40 Platform",
		"F41 PDF/X-6",
		"F42 PDF/VT-3",
		"F43 Typst",
	}
	for _, label := range requiredTabLabels {
		if !strings.Contains(body, label) {
			t.Errorf("studio HTML body missing Batch 7 tab label %q", label)
		}
	}
}
