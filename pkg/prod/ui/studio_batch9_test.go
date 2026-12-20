package ui_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/ui"
)

func TestServeStudioBatch9EndpointsAndTabs(t *testing.T) {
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
		"/api/v2/gootrjberg/fhir-clinical",
		"/api/v2/gootrjberg/currency-locale",
		"/api/v2/gootrjberg/page-budget",
		"/api/v2/gootrjberg/stem-typesetter",
		"/api/v2/gootrjberg/cad-blueprint",
	}
	for _, endpoint := range requiredEndpoints {
		if !strings.Contains(body, endpoint) {
			t.Errorf("studio HTML body missing Batch 9 endpoint %q", endpoint)
		}
	}

	requiredTabLabels := []string{
		"F49 FHIR",
		"F50 Locale",
		"F51 Page Budget",
		"F52 STEM",
		"F53 CAD/DXF",
	}
	for _, label := range requiredTabLabels {
		if !strings.Contains(body, label) {
			t.Errorf("studio HTML body missing Batch 9 tab label %q", label)
		}
	}
}
