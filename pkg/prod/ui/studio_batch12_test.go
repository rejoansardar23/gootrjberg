package ui_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/ui"
)

func TestServeStudioBatch12EndpointsAndTabs(t *testing.T) {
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
		"/api/v2/gootrjberg/thermal-zpl",
		"/api/v2/gootrjberg/deterministic-sandbox",
		"/api/v2/gootrjberg/pdf-ocg-layers",
		"/api/v2/gootrjberg/glyph-auditor",
		"/api/v2/gootrjberg/canary-shadow-diff",
	}
	for _, endpoint := range requiredEndpoints {
		if !strings.Contains(body, endpoint) {
			t.Errorf("studio HTML body missing Batch 12 endpoint %q", endpoint)
		}
	}

	requiredTabLabels := []string{
		"F64 ZPL/EPL",
		"F65 Freeze",
		"F66 OCG Layers",
		"F67 Glyphs",
		"F68 Canary Diff",
	}
	for _, label := range requiredTabLabels {
		if !strings.Contains(body, label) {
			t.Errorf("studio HTML body missing Batch 12 tab label %q", label)
		}
	}
}
