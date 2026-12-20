package ui_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/ui"
)

func TestServeStudioBatch8EndpointsAndTabs(t *testing.T) {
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
		"/api/v2/gootrjberg/ixbrl-filing",
		"/api/v2/gootrjberg/vector-barcode",
		"/api/v2/gootrjberg/spot-color",
		"/api/v2/gootrjberg/booklet-imposition",
		"/api/v2/gootrjberg/braille-exporter",
	}
	for _, endpoint := range requiredEndpoints {
		if !strings.Contains(body, endpoint) {
			t.Errorf("studio HTML body missing Batch 8 endpoint %q", endpoint)
		}
	}

	requiredTabLabels := []string{
		"F44 iXBRL",
		"F45 Barcodes",
		"F46 Spot-Color",
		"F47 Imposition",
		"F48 Braille",
	}
	for _, label := range requiredTabLabels {
		if !strings.Contains(body, label) {
			t.Errorf("studio HTML body missing Batch 8 tab label %q", label)
		}
	}
}
