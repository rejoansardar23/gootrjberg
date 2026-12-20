package ui_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/ui"
)

func TestServeStudioBatch6EndpointsAndTabs(t *testing.T) {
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
		"/api/v2/gootrjberg/pwa-sync",
		"/api/v2/gootrjberg/autonomous-agent",
		"/api/v2/gootrjberg/geo-replication",
		"/api/v2/gootrjberg/federation-sharing",
		"/api/v2/gootrjberg/standalone-web",
	}
	for _, endpoint := range requiredEndpoints {
		if !strings.Contains(body, endpoint) {
			t.Errorf("studio HTML body missing Batch 6 endpoint %q", endpoint)
		}
	}

	requiredTabLabels := []string{
		"F34 PWA Sync",
		"F35 Agent v2",
		"F36 Geo-Repl",
		"F37 Federation",
		"F38 Web App",
	}
	for _, label := range requiredTabLabels {
		if !strings.Contains(body, label) {
			t.Errorf("studio HTML body missing Batch 6 tab label %q", label)
		}
	}
}
