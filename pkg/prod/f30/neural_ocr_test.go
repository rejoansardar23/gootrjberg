package f30_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/engine"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f30"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func TestF30RealPDFTextExtractionViaPDFToText(t *testing.T) {
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f30.json"), nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	secret := []byte("unit-test-signing-secret-must-be-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	rawKey := "f30-operator-key-001"
	if err := store.UpsertAPIKey(context.Background(), db.APIKeyRecord{
		ID: "k-f30", TenantID: "t-ocr", ActorID: "ops", LookupHash: db.HashAPIKey(rawKey), Roles: []string{"operator"},
	}); err != nil {
		t.Fatalf("upsert key: %v", err)
	}

	pdfBytes, err := engine.BuildPDF([][]string{{"ACME Purchase Order 7781"}, {"Line Item: Cloud Render Nodes"}}, engine.PDFOptions{Title: "PO-7781"})
	if err != nil {
		t.Fatalf("build sample pdf: %v", err)
	}
	payload := map[string]any{
		"attachment_name":  "po-7781.pdf",
		"mime_type":        "application/pdf",
		"pages":            1,
		"confidence_score": 0.94,
		"pdf_base64":       base64.StdEncoding.EncodeToString(pdfBytes),
	}
	rawBody, _ := json.Marshal(payload)

	h := f30.NewHandler(store, guard, prodruntime.NewTenantResilience(50, 100), prodruntime.NewEventRing())
	req := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/neural-ocr", bytes.NewReader(rawBody))
	req.Header.Set("X-API-Key", rawKey)
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var out f30.OCRJob
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Pages != 2 || !strings.Contains(out.SampleText, "Purchase Order 7781") || len(out.WordBoxes) == 0 {
		t.Fatalf("expected real 2-page PDF text extraction, got pages=%d text=%q boxes=%d", out.Pages, out.SampleText, len(out.WordBoxes))
	}
}
