package f64_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f64"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF64Handler(t *testing.T) (*f64.Handler, *db.DurableStore, string, string, string) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f64.json"), nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	guard, err := auth.NewGuard(store, []byte("f64-test-signing-secret-at-least-32-bytes"))
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	opKey, viewerKey, otherKey := "f64-op-a", "f64-view-a", "f64-op-b"
	for _, k := range []db.APIKeyRecord{
		{ID: "k1", TenantID: "tenant-a", ActorID: "op-a", LookupHash: db.HashAPIKey(opKey), Roles: []string{"operator"}},
		{ID: "k2", TenantID: "tenant-a", ActorID: "view-a", LookupHash: db.HashAPIKey(viewerKey), Roles: []string{"viewer"}},
		{ID: "k3", TenantID: "tenant-b", ActorID: "op-b", LookupHash: db.HashAPIKey(otherKey), Roles: []string{"operator"}},
	} {
		if err := store.UpsertAPIKey(context.Background(), k); err != nil {
			t.Fatalf("seed key: %v", err)
		}
	}
	return f64.NewHandler(store, guard, prodruntime.NewTenantResilience(100, 200), prodruntime.NewEventRing()), store, opKey, viewerKey, otherKey
}

func TestThermalZPLEPLHybridLifecycle(t *testing.T) {
	h, store, opKey, viewerKey, otherKey := setupF64Handler(t)

	rec401 := httptest.NewRecorder()
	h.ServeCreate(rec401, httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/thermal-zpl", strings.NewReader(`{}`)))
	if rec401.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec401.Code)
	}

	req403 := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/thermal-zpl", strings.NewReader(`{}`))
	req403.Header.Set("X-API-Key", viewerKey)
	rec403 := httptest.NewRecorder()
	h.ServeCreate(rec403, req403)
	if rec403.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec403.Code)
	}

	body := `{"label_title":"Shipping Label","printer_dpi":203,"format":"BOTH","width_in":4.0,"height_in":6.0,"barcode_data":"1Z999AA10123456784","lines":["Ship To: Acme","Ludhiana IN"]}`
	req := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/thermal-zpl", bytes.NewBufferString(body))
	req.Header.Set("X-API-Key", opKey)
	req.Header.Set("Idempotency-Key", "idem-f64-1")
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var created f64.Record
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !created.QPDFVerified || !strings.HasPrefix(created.ZPLStream, "^XA") || !strings.Contains(created.EPLStream, "P1") || created.WidthDots != 812 {
		t.Fatalf("unexpected thermal output: %+v", created)
	}

	// Cross-tenant 404
	reqCross := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/thermal-zpl/item/"+created.ID, nil)
	reqCross.Header.Set("X-API-Key", otherKey)
	recCross := httptest.NewRecorder()
	h.ServeGet(recCross, reqCross, created.ID)
	if recCross.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", recCross.Code)
	}

	// Artifact download 200 with ZPL (^XA) header and SHA-256
	reqDL := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/thermal-zpl?id="+created.ID+"&download=true", nil)
	reqDL.Header.Set("X-API-Key", viewerKey)
	recDL := httptest.NewRecorder()
	h.ServeGet(recDL, reqDL, created.ID)
	if recDL.Code != http.StatusOK || recDL.Header().Get("X-Artifact-SHA256") == "" || !strings.HasPrefix(recDL.Body.String(), "^XA") {
		t.Fatalf("expected 200 ZPL artifact with ^XA header and X-Artifact-SHA256, got status=%d sha=%q len=%d", recDL.Code, recDL.Header().Get("X-Artifact-SHA256"), recDL.Body.Len())
	}

	// Update 200 + stale 409
	reqUpd := httptest.NewRequest(http.MethodPut, "/api/v2/gootrjberg/thermal-zpl/update/"+created.ID, strings.NewReader(`{"expected_version":1,"printer_dpi":300}`))
	reqUpd.Header.Set("X-API-Key", opKey)
	recUpd := httptest.NewRecorder()
	h.ServeUpdate(recUpd, reqUpd, created.ID)
	if recUpd.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d", recUpd.Code)
	}
	reqStale := httptest.NewRequest(http.MethodPut, "/api/v2/gootrjberg/thermal-zpl/update/"+created.ID, strings.NewReader(`{"expected_version":1,"printer_dpi":203}`))
	reqStale.Header.Set("X-API-Key", opKey)
	recStale := httptest.NewRecorder()
	h.ServeUpdate(recStale, reqStale, created.ID)
	if recStale.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale, got %d", recStale.Code)
	}

	// Delete 200 + immutable ledger
	before, _ := store.TotalUsage(context.Background(), "tenant-a", f64.FeatureID)
	reqDel := httptest.NewRequest(http.MethodDelete, "/api/v2/gootrjberg/thermal-zpl/delete/"+created.ID, nil)
	reqDel.Header.Set("X-API-Key", opKey)
	recDel := httptest.NewRecorder()
	h.ServeDelete(recDel, reqDel, created.ID)
	if recDel.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", recDel.Code)
	}
	after, _ := store.TotalUsage(context.Background(), "tenant-a", f64.FeatureID)
	if after != before || after < 1 {
		t.Fatalf("usage ledger must remain immutable: before=%d after=%d", before, after)
	}
}
