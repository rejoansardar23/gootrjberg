package ui_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/ui"
)

func TestServeStudioBatch14EndpointsAndTabs(t *testing.T) {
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
		"/api/v2/gootrjberg/sla-preemption",
		"/api/v2/gootrjberg/bidi-mirror",
		"/api/v2/gootrjberg/image-upscale",
		"/api/v2/gootrjberg/sovereign-einvoice",
		"/api/v2/gootrjberg/sign-ready-acroform",
	}
	for _, endpoint := range requiredEndpoints {
		if !strings.Contains(body, endpoint) {
			t.Errorf("studio HTML body missing Batch 14 endpoint %q", endpoint)
		}
	}

	requiredTabLabels := []string{
		"F74 SLA Preempt",
		"F75 BiDi Mirror",
		"F76 Image Upscale",
		"F77 E-Invoice",
		"F78 Sign-Ready",
	}
	for _, label := range requiredTabLabels {
		if !strings.Contains(body, label) {
			t.Errorf("studio HTML body missing Batch 14 tab label %q", label)
		}
	}
}
