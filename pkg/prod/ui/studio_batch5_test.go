package ui_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/ui"
)

func TestServeStudioBatch5EndpointsAndTabs(t *testing.T) {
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
		"/api/v2/gootrjberg/voice-tts",
		"/api/v2/gootrjberg/neural-ocr",
		"/api/v2/gootrjberg/sovereign-bundle",
		"/api/v2/gootrjberg/plugin-runtime",
		"/api/v2/gootrjberg/i18n-pack",
	}
	for _, endpoint := range requiredEndpoints {
		if !strings.Contains(body, endpoint) {
			t.Errorf("studio HTML body missing Batch 5 endpoint %q", endpoint)
		}
	}

	requiredTabLabels := []string{
		"F29 Voice TTS",
		"F30 Neural OCR",
		"F31 Sovereign",
		"F32 Plugins",
		"F33 i18n/RTL",
	}
	for _, label := range requiredTabLabels {
		if !strings.Contains(body, label) {
			t.Errorf("studio HTML body missing Batch 5 tab label %q", label)
		}
	}
}
