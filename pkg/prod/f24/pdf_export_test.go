package f24_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f24"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func TestF24RealPDFGenerationAndQPDFVerification(t *testing.T) {
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f24.json"), nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	secret := []byte("unit-test-signing-secret-must-be-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	rawKey := "f24-operator-key-001"
	if err := store.UpsertAPIKey(context.Background(), db.APIKeyRecord{
		ID: "k-f24", TenantID: "t-pdf", ActorID: "ops", LookupHash: db.HashAPIKey(rawKey), Roles: []string{"operator"},
	}); err != nil {
		t.Fatalf("upsert key: %v", err)
	}

	h := f24.NewHandler(store, guard, prodruntime.NewTenantResilience(50, 100), prodruntime.NewEventRing())
	body := `{"template_ref":"invoice-v2","pdf_profile":"PDF/A-2b","render_engine":"chromium","html_body":"<h1>Quarterly Invoice #901</h1><p>Total: $4,200.00</p>"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/pdf-export", bytes.NewBufferString(body))
	req.Header.Set("X-API-Key", rawKey)
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var out f24.ExportJob
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !out.QPDFVerified || out.VerifiedPages != 1 || out.PDFBytesLen == 0 || out.PDFBase64 == "" {
		t.Fatalf("expected QPDF-verified real PDF artifact, got %+v", out)
	}
	rawPDF, err := base64.StdEncoding.DecodeString(out.PDFBase64)
	if err != nil || !bytes.HasPrefix(rawPDF, []byte("%PDF-")) {
		t.Fatalf("decoded PDF artifact missing %%PDF- header")
	}
}
