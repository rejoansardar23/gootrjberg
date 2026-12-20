package f70_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f70"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF70Handler(t *testing.T) (*f70.Handler, *db.DurableStore, string, string, string) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f70.json"), nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	guard, err := auth.NewGuard(store, []byte("f70-test-signing-secret-at-least-32-bytes"))
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	opKey, viewerKey, otherKey := "f70-op-a", "f70-view-a", "f70-op-b"
	for _, k := range []db.APIKeyRecord{
		{ID: "k1", TenantID: "tenant-a", ActorID: "op-a", LookupHash: db.HashAPIKey(opKey), Roles: []string{"operator"}},
		{ID: "k2", TenantID: "tenant-a", ActorID: "view-a", LookupHash: db.HashAPIKey(viewerKey), Roles: []string{"viewer"}},
		{ID: "k3", TenantID: "tenant-b", ActorID: "op-b", LookupHash: db.HashAPIKey(otherKey), Roles: []string{"operator"}},
	} {
		if err := store.UpsertAPIKey(context.Background(), k); err != nil {
			t.Fatalf("seed key: %v", err)
		}
	}
	return f70.NewHandler(store, guard, prodruntime.NewTenantResilience(100, 200), prodruntime.NewEventRing()), store, opKey, viewerKey, otherKey
}

func TestPDF20AES256GCMSealingAndZeroSecretPersistence(t *testing.T) {
	h, store, opKey, viewerKey, otherKey := setupF70Handler(t)

	secretPwd := "SuperSecretEphemeralPass!99"
	body := `{"document_title":"FY26 Payslip","kms_key_id":"kms-r08-payroll-1","ephemeral_password":"` + secretPwd + `","allow_print":true,"allow_copy":false,"lines":["Employee: Rejoan","Net Pay: 150000"]}`
	req := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/pdf-aes256-seal", bytes.NewBufferString(body))
	req.Header.Set("X-API-Key", opKey)
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), secretPwd) {
		t.Fatalf("plaintext ephemeral password leaked in HTTP response!")
	}
	var created f70.Record
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !created.QPDFVerified || !created.RoundTripDecrypted || !created.PasswordProtected || created.WrappedDEKBase64 == "" {
		t.Fatalf("unexpected seal record: %+v", created)
	}

	// Verify persisted row contains zero plaintext secret
	row, err := store.GetRow(context.Background(), f70.TableName, "tenant-a", created.ID)
	if err != nil {
		t.Fatalf("get row: %v", err)
	}
	if strings.Contains(string(row.Payload), secretPwd) {
		t.Fatalf("plaintext ephemeral password leaked in durable store!")
	}

	// Download 200 (real qpdf AES-256 R6 encrypted PDF)
	reqDL := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/pdf-aes256-seal/item/"+created.ID+"?download=true", nil)
	reqDL.Header.Set("X-API-Key", viewerKey)
	recDL := httptest.NewRecorder()
	h.ServeGet(recDL, reqDL, created.ID)
	if recDL.Code != http.StatusOK {
		t.Fatalf("expected 200 download, got %d: %s", recDL.Code, recDL.Body.String())
	}
	if recDL.Header().Get("Content-Type") != "application/pdf" {
		t.Fatalf("expected application/pdf Content-Type, got %q", recDL.Header().Get("Content-Type"))
	}
	dlBytes := recDL.Body.Bytes()
	if !bytes.HasPrefix(dlBytes, []byte("%PDF-")) {
		t.Fatalf("expected %%PDF- header in downloaded sealed PDF")
	}
	if !strings.Contains(string(dlBytes), "/Encrypt") {
		t.Fatalf("expected /Encrypt dictionary in downloaded sealed PDF")
	}
	if strings.Contains(string(dlBytes), secretPwd) {
		t.Fatalf("plaintext ephemeral password leaked in downloaded sealed PDF!")
	}

	// Viewer 403
	req403 := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/pdf-aes256-seal", strings.NewReader(body))
	req403.Header.Set("X-API-Key", viewerKey)
	rec403 := httptest.NewRecorder()
	h.ServeCreate(rec403, req403)
	if rec403.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec403.Code)
	}

	// Cross-tenant 404 (JSON and download)
	reqCross := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/pdf-aes256-seal/item/"+created.ID, nil)
	reqCross.Header.Set("X-API-Key", otherKey)
	recCross := httptest.NewRecorder()
	h.ServeGet(recCross, reqCross, created.ID)
	if recCross.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", recCross.Code)
	}

	reqCrossDL := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/pdf-aes256-seal/item/"+created.ID+"?download=true", nil)
	reqCrossDL.Header.Set("X-API-Key", otherKey)
	recCrossDL := httptest.NewRecorder()
	h.ServeGet(recCrossDL, reqCrossDL, created.ID)
	if recCrossDL.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant download, got %d", recCrossDL.Code)
	}

	// Delete + artifact removed + immutable ledger
	before, _ := store.TotalUsage(context.Background(), "tenant-a", f70.FeatureID)
	reqDel := httptest.NewRequest(http.MethodDelete, "/api/v2/gootrjberg/pdf-aes256-seal/delete/"+created.ID, nil)
	reqDel.Header.Set("X-API-Key", opKey)
	recDel := httptest.NewRecorder()
	h.ServeDelete(recDel, reqDel, created.ID)
	if recDel.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", recDel.Code)
	}
	reqPostDelDL := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/pdf-aes256-seal/item/"+created.ID+"?download=true", nil)
	reqPostDelDL.Header.Set("X-API-Key", viewerKey)
	recPostDelDL := httptest.NewRecorder()
	h.ServeGet(recPostDelDL, reqPostDelDL, created.ID)
	if recPostDelDL.Code != http.StatusNotFound {
		t.Fatalf("expected 404 download after delete, got %d", recPostDelDL.Code)
	}
	after, _ := store.TotalUsage(context.Background(), "tenant-a", f70.FeatureID)
	if after != before || after < 1 {
		t.Fatalf("usage ledger must remain immutable: before=%d after=%d", before, after)
	}
}
