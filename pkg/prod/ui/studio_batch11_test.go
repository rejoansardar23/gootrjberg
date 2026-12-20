package ui_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/ui"
)

func TestServeStudioBatch11EndpointsAndTabs(t *testing.T) {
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
		"/api/v2/gootrjberg/master-toc",
		"/api/v2/gootrjberg/chart-data-table",
		"/api/v2/gootrjberg/manifest-runner",
		"/api/v2/gootrjberg/design-frame-pdf",
		"/api/v2/gootrjberg/legal-pleading",
	}
	for _, endpoint := range requiredEndpoints {
		if !strings.Contains(body, endpoint) {
			t.Errorf("studio HTML body missing Batch 11 endpoint %q", endpoint)
		}
	}

	requiredTabLabels := []string{
		"F59 Master TOC",
		"F60 Chart Table",
		"F61 Manifest",
		"F62 Design Frame",
		"F63 Pleading",
	}
	for _, label := range requiredTabLabels {
		if !strings.Contains(body, label) {
			t.Errorf("studio HTML body missing Batch 11 tab label %q", label)
		}
	}
}
