package ui_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/ui"
)

func TestServeStudioBatch13EndpointsAndTabs(t *testing.T) {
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
		"/api/v2/gootrjberg/edge-pops",
		"/api/v2/gootrjberg/pdf-aes256-seal",
		"/api/v2/gootrjberg/xjdf-ticket",
		"/api/v2/gootrjberg/table-carry-forward",
		"/api/v2/gootrjberg/pdf-3d-embed",
	}
	for _, endpoint := range requiredEndpoints {
		if !strings.Contains(body, endpoint) {
			t.Errorf("studio HTML body missing Batch 13 endpoint %q", endpoint)
		}
	}

	requiredTabLabels := []string{
		"F69 Edge PoPs",
		"F70 AES-256 Seal",
		"F71 XJDF Ticket",
		"F72 Carry-Fwd",
		"F73 3D PRC/U3D",
	}
	for _, label := range requiredTabLabels {
		if !strings.Contains(body, label) {
			t.Errorf("studio HTML body missing Batch 13 tab label %q", label)
		}
	}
}
