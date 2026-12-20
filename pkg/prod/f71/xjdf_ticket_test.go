package f71_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f71"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF71Handler(t *testing.T) (*f71.Handler, *db.DurableStore, string, string, string) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f71.json"), nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	secret := []byte("f71-test-signing-secret-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	opKey, viewerKey, otherKey := "f71-op-a", "f71-view-a", "f71-op-b"
	for _, k := range []db.APIKeyRecord{
		{ID: "k1", TenantID: "tenant-a", ActorID: "op-a", LookupHash: db.HashAPIKey(opKey), Roles: []string{"operator"}},
		{ID: "k2", TenantID: "tenant-a", ActorID: "view-a", LookupHash: db.HashAPIKey(viewerKey), Roles: []string{"viewer"}},
		{ID: "k3", TenantID: "tenant-b", ActorID: "op-b", LookupHash: db.HashAPIKey(otherKey), Roles: []string{"operator"}},
	} {
		if err := store.UpsertAPIKey(context.Background(), k); err != nil {
			t.Fatalf("seed key: %v", err)
		}
	}
	h := f71.NewHandler(store, guard, prodruntime.NewTenantResilience(100, 200), prodruntime.NewEventRing())
	return h, store, opKey, viewerKey, otherKey
}

func TestXJDFTicketLifecycleAndValidation(t *testing.T) {
	h, store, opKey, viewerKey, otherKey := setupF71Handler(t)

	// Unauth 401
	rec401 := httptest.NewRecorder()
	h.ServeCreate(rec401, httptest.NewRequest(http.MethodPost, f71.EventSource, strings.NewReader(`{}`)))
	if rec401.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec401.Code)
	}

	// Viewer 403 on create
	req403 := httptest.NewRequest(http.MethodPost, f71.EventSource, strings.NewReader(`{}`))
	req403.Header.Set("X-API-Key", viewerKey)
	rec403 := httptest.NewRecorder()
	h.ServeCreate(rec403, req403)
	if rec403.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec403.Code)
	}

	// SSRF webhook rejection (400)
	for _, badURL := range []string{
		"http://127.0.0.1/hook",
		"http://169.254.169.254/latest/meta-data/",
		"https://127.0.0.1/hook",
		"https://localhost/hook",
		"https://10.0.0.5/hook",
		"https://192.168.1.10/hook",
	} {
		ssrfBody := `{"job_name":"SSRF Test","paper_stock":"300gsm_matte_art","quantity":100,"press_webhook_url":"` + badURL + `"}`
		reqSSRF := httptest.NewRequest(http.MethodPost, f71.EventSource, strings.NewReader(ssrfBody))
		reqSSRF.Header.Set("X-API-Key", opKey)
		recSSRF := httptest.NewRecorder()
		h.ServeCreate(recSSRF, reqSSRF)
		if recSSRF.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for SSRF url %q, got %d: %s", badURL, recSSRF.Code, recSSRF.Body.String())
		}
	}

	// Create 201
	body := `{"job_name":"Autumn Catalog","press_vendor":"HEIDELBERG","paper_stock":"300gsm_matte_art","duplex":true,"binding":"PERFECT_BIND","quantity":2500,"shipping_destination":"Chicago Warehouse A","press_webhook_url":"https://press.example.com/xjdf/callback"}`
	req := httptest.NewRequest(http.MethodPost, f71.EventSource, bytes.NewBufferString(body))
	req.Header.Set("X-API-Key", opKey)
	req.Header.Set("Idempotency-Key", "idem-f71-1")
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", rec.Header().Get("Cache-Control"))
	}

	var created f71.Record
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !created.XMLValid || created.XJDFVersion != "2.2" || created.PressVendor != "HEIDELBERG" || created.Binding != "PERFECT_BIND" || !created.Duplex {
		t.Fatalf("unexpected created record: %+v", created)
	}

	// Verify SHA-256 matches serialized XML bytes
	sum := sha256.Sum256([]byte(created.XJDFXML))
	if created.XJDFSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("sha256 mismatch: got %s", created.XJDFSHA256)
	}

	// Verify well-formed XJDF 2.2 XML structure
	for _, token := range []string{
		`xmlns="http://www.CIP4.org/JDFSchema_2_0"`,
		`Version="2.2"`,
		`JobPartID="JP1"`,
		`Types="DigitalPrinting ConventionalPrinting Binding"`,
		`<ResourceSet Name="Media"`,
		`<ResourceSet Name="LayoutPreparationParams"`,
		`<ResourceSet Name="BindingIntent"`,
		`<ResourceSet Name="Component" Amount="2500"`,
		`<AuditPool>`,
	} {
		if !strings.Contains(created.XJDFXML, token) {
			t.Fatalf("expected XJDF XML to contain %q, got:\n%s", token, created.XJDFXML)
		}
	}
	var parsed any
	if err := xml.Unmarshal([]byte(created.XJDFXML), &struct {
		XMLName xml.Name `xml:"XJDF"`
	}{}); err != nil {
		_ = parsed
		t.Fatalf("xml failed to unmarshal: %v", err)
	}

	// Idempotency replay 200
	reqRep := httptest.NewRequest(http.MethodPost, f71.EventSource, bytes.NewBufferString(body))
	reqRep.Header.Set("X-API-Key", opKey)
	reqRep.Header.Set("Idempotency-Key", "idem-f71-1")
	recRep := httptest.NewRecorder()
	h.ServeCreate(recRep, reqRep)
	if recRep.Code != http.StatusOK || recRep.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected 200 replay, got %d", recRep.Code)
	}

	// Idempotency conflict 409 (same key, different payload)
	diffBody := `{"job_name":"Different Job","paper_stock":"300gsm_matte_art","quantity":100}`
	reqIdemConflict := httptest.NewRequest(http.MethodPost, f71.EventSource, bytes.NewBufferString(diffBody))
	reqIdemConflict.Header.Set("X-API-Key", opKey)
	reqIdemConflict.Header.Set("Idempotency-Key", "idem-f71-1")
	recIdemConflict := httptest.NewRecorder()
	h.ServeCreate(recIdemConflict, reqIdemConflict)
	if recIdemConflict.Code != http.StatusConflict {
		t.Fatalf("expected 409 idempotency conflict, got %d", recIdemConflict.Code)
	}

	// List 200 (viewer allowed)
	reqList := httptest.NewRequest(http.MethodGet, f71.EventSource, nil)
	reqList.Header.Set("X-API-Key", viewerKey)
	recList := httptest.NewRecorder()
	h.ServeList(recList, reqList)
	if recList.Code != http.StatusOK {
		t.Fatalf("expected 200 list, got %d", recList.Code)
	}

	// Get 200 (viewer allowed)
	reqGet := httptest.NewRequest(http.MethodGet, f71.EventSource+"/item/"+created.ID, nil)
	reqGet.Header.Set("X-API-Key", viewerKey)
	recGet := httptest.NewRecorder()
	h.ServeGet(recGet, reqGet, created.ID)
	if recGet.Code != http.StatusOK {
		t.Fatalf("expected 200 get, got %d", recGet.Code)
	}

	// Artifact download 200 with XJDF (<?xml) header and SHA-256
	reqDL := httptest.NewRequest(http.MethodGet, f71.EventSource+"?id="+created.ID+"&download=true", nil)
	reqDL.Header.Set("X-API-Key", viewerKey)
	recDL := httptest.NewRecorder()
	h.ServeGet(recDL, reqDL, created.ID)
	if recDL.Code != http.StatusOK || recDL.Header().Get("X-Artifact-SHA256") == "" || !strings.HasPrefix(recDL.Body.String(), "<?xml") {
		t.Fatalf("expected 200 XJDF artifact with <?xml header and X-Artifact-SHA256, got status=%d sha=%q len=%d", recDL.Code, recDL.Header().Get("X-Artifact-SHA256"), recDL.Body.Len())
	}

	// Cross-tenant 404
	reqCross := httptest.NewRequest(http.MethodGet, f71.EventSource+"/item/"+created.ID, nil)
	reqCross.Header.Set("X-API-Key", otherKey)
	recCross := httptest.NewRecorder()
	h.ServeGet(recCross, reqCross, created.ID)
	if recCross.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant, got %d", recCross.Code)
	}

	// Update 200 + stale 409
	updBody := `{"expected_version":1,"quantity":5000,"paper_stock":"350gsm_silk","binding":"WIRE_O","duplex":false}`
	reqUpd := httptest.NewRequest(http.MethodPut, f71.EventSource+"/update/"+created.ID, strings.NewReader(updBody))
	reqUpd.Header.Set("X-API-Key", opKey)
	recUpd := httptest.NewRecorder()
	h.ServeUpdate(recUpd, reqUpd, created.ID)
	if recUpd.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d: %s", recUpd.Code, recUpd.Body.String())
	}
	var updated f71.Record
	if err := json.Unmarshal(recUpd.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 || updated.Quantity != 5000 || updated.PaperStock != "350gsm_silk" || updated.Binding != "WIRE_O" || updated.Duplex {
		t.Fatalf("unexpected updated record: %+v", updated)
	}
	if !strings.Contains(updated.XJDFXML, `Amount="5000"`) {
		t.Fatalf("expected updated XML to reflect Amount=5000")
	}

	reqStale := httptest.NewRequest(http.MethodPut, f71.EventSource+"/update/"+created.ID, strings.NewReader(`{"expected_version":1,"quantity":10}`))
	reqStale.Header.Set("X-API-Key", opKey)
	recStale := httptest.NewRecorder()
	h.ServeUpdate(recStale, reqStale, created.ID)
	if recStale.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale update, got %d", recStale.Code)
	}

	// Delete 200 + immutable usage ledger
	before, _ := store.TotalUsage(context.Background(), "tenant-a", f71.FeatureID)
	reqDel := httptest.NewRequest(http.MethodDelete, f71.EventSource+"/delete/"+created.ID, nil)
	reqDel.Header.Set("X-API-Key", opKey)
	recDel := httptest.NewRecorder()
	h.ServeDelete(recDel, reqDel, created.ID)
	if recDel.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", recDel.Code)
	}
	after, _ := store.TotalUsage(context.Background(), "tenant-a", f71.FeatureID)
	if after != before || after < 2500 {
		t.Fatalf("usage ledger must remain immutable: before=%d after=%d", before, after)
	}

	// Get after soft delete -> 404
	reqGetDeleted := httptest.NewRequest(http.MethodGet, f71.EventSource+"/item/"+created.ID, nil)
	reqGetDeleted.Header.Set("X-API-Key", opKey)
	recGetDeleted := httptest.NewRecorder()
	h.ServeGet(recGetDeleted, reqGetDeleted, created.ID)
	if recGetDeleted.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", recGetDeleted.Code)
	}
}
