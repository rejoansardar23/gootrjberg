package f65_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f65"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF65Handler(t *testing.T) (*f65.Handler, *db.DurableStore, string, string, string) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f65.json"), nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	secret := []byte("f65-test-signing-secret-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	opKey, viewerKey, otherKey := "f65-op-a", "f65-view-a", "f65-op-b"
	for _, k := range []db.APIKeyRecord{
		{ID: "k1", TenantID: "tenant-a", ActorID: "op-a", LookupHash: db.HashAPIKey(opKey), Roles: []string{"operator"}},
		{ID: "k2", TenantID: "tenant-a", ActorID: "view-a", LookupHash: db.HashAPIKey(viewerKey), Roles: []string{"viewer"}},
		{ID: "k3", TenantID: "tenant-b", ActorID: "op-b", LookupHash: db.HashAPIKey(otherKey), Roles: []string{"operator"}},
	} {
		if err := store.UpsertAPIKey(context.Background(), k); err != nil {
			t.Fatalf("seed key: %v", err)
		}
	}
	h := f65.NewHandler(store, guard, prodruntime.NewTenantResilience(100, 200), prodruntime.NewEventRing())
	return h, store, opKey, viewerKey, otherKey
}

func TestDeterministicSandboxLifecycle(t *testing.T) {
	h, store, opKey, viewerKey, otherKey := setupF65Handler(t)

	// Unauth 401
	rec401 := httptest.NewRecorder()
	h.ServeCreate(rec401, httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/deterministic-sandbox", strings.NewReader(`{}`)))
	if rec401.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec401.Code)
	}

	// Viewer 403 on write
	req403 := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/deterministic-sandbox", strings.NewReader(`{}`))
	req403.Header.Set("X-API-Key", viewerKey)
	rec403 := httptest.NewRecorder()
	h.ServeCreate(rec403, req403)
	if rec403.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec403.Code)
	}

	// Validation 400: invalid RFC3339 timestamp
	badBody := `{"document_ref":"invoice-2026","frozen_timestamp_rfc3339":"not-a-timestamp","rng_seed":42}`
	reqBad := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/deterministic-sandbox", strings.NewReader(badBody))
	reqBad.Header.Set("X-API-Key", opKey)
	recBad := httptest.NewRecorder()
	h.ServeCreate(recBad, reqBad)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid RFC3339, got %d: %s", recBad.Code, recBad.Body.String())
	}

	// Create 201 (first run)
	body := `{"document_ref":"invoice-2026","frozen_timestamp_rfc3339":"2026-06-15T12:00:00Z","timezone":"America/New_York","locale":"en-US","rng_seed":1337,"geo_lat":40.7128,"geo_lon":-74.0060,"content_lines":["Deterministic audit snapshot"]}`
	req := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/deterministic-sandbox", bytes.NewBufferString(body))
	req.Header.Set("X-API-Key", opKey)
	req.Header.Set("Idempotency-Key", "idem-f65-1")
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", rec.Header().Get("Cache-Control"))
	}
	var created f65.Record
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !created.ReproducibleVerified || !created.QPDFVerified || created.PDFBytes <= 0 || created.PDFSHA256 == "" || created.ShimSHA256 == "" {
		t.Fatalf("unexpected sandbox record: %+v", created)
	}
	for _, want := range []string{"Date.now", "Math.random", "Intl.DateTimeFormat", "navigator.geolocation.getCurrentPosition", "Page.addScriptToEvaluateOnNewDocument"} {
		if !strings.Contains(created.CDPShimJS, want) {
			t.Fatalf("expected CDP shim to contain %q", want)
		}
	}

	// Repeat create with identical frozen inputs (no idempotency key) -> bit-for-bit identical pdf_sha256 & shim_sha256
	reqRepeat := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/deterministic-sandbox", bytes.NewBufferString(body))
	reqRepeat.Header.Set("X-API-Key", opKey)
	recRepeat := httptest.NewRecorder()
	h.ServeCreate(recRepeat, reqRepeat)
	if recRepeat.Code != http.StatusCreated {
		t.Fatalf("expected 201 on repeated create, got %d: %s", recRepeat.Code, recRepeat.Body.String())
	}
	var created2 f65.Record
	if err := json.Unmarshal(recRepeat.Body.Bytes(), &created2); err != nil {
		t.Fatalf("unmarshal second: %v", err)
	}
	if created2.PDFSHA256 != created.PDFSHA256 || created2.ShimSHA256 != created.ShimSHA256 || !created2.ReproducibleVerified {
		t.Fatalf("expected bit-for-bit identical hashes: first=%s/%s second=%s/%s", created.PDFSHA256, created.ShimSHA256, created2.PDFSHA256, created2.ShimSHA256)
	}

	// Idempotency replay 200
	reqRep := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/deterministic-sandbox", bytes.NewBufferString(body))
	reqRep.Header.Set("X-API-Key", opKey)
	reqRep.Header.Set("Idempotency-Key", "idem-f65-1")
	recRep := httptest.NewRecorder()
	h.ServeCreate(recRep, reqRep)
	if recRep.Code != http.StatusOK || recRep.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected 200 replay, got %d", recRep.Code)
	}

	// Idempotency conflict 409 with same key & different payload
	conflictBody := `{"document_ref":"invoice-2026","frozen_timestamp_rfc3339":"2026-06-15T12:00:00Z","rng_seed":9999}`
	reqConf := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/deterministic-sandbox", bytes.NewBufferString(conflictBody))
	reqConf.Header.Set("X-API-Key", opKey)
	reqConf.Header.Set("Idempotency-Key", "idem-f65-1")
	recConf := httptest.NewRecorder()
	h.ServeCreate(recConf, reqConf)
	if recConf.Code != http.StatusConflict {
		t.Fatalf("expected 409 idempotency conflict, got %d: %s", recConf.Code, recConf.Body.String())
	}

	// List 200 (viewer allowed)
	reqList := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/deterministic-sandbox", nil)
	reqList.Header.Set("X-API-Key", viewerKey)
	recList := httptest.NewRecorder()
	h.ServeList(recList, reqList)
	if recList.Code != http.StatusOK {
		t.Fatalf("expected 200 list, got %d", recList.Code)
	}

	// Get 200 (viewer allowed)
	reqGet := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/deterministic-sandbox/"+created.ID, nil)
	reqGet.Header.Set("X-API-Key", viewerKey)
	recGet := httptest.NewRecorder()
	h.ServeGet(recGet, reqGet, created.ID)
	if recGet.Code != http.StatusOK {
		t.Fatalf("expected 200 get, got %d", recGet.Code)
	}

	// Download 200 (real deterministic PDF artifact)
	reqDL := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/deterministic-sandbox/"+created.ID+"?download=true", nil)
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
		t.Fatalf("expected %%PDF- header in downloaded artifact")
	}
	dlStr := string(dlBytes)
	if !strings.Contains(dlStr, "/ID [<") || !strings.Contains(dlStr, "/ModDate (D:20260101000000Z)") {
		t.Fatalf("expected deterministic PDF /ID [< and /ModDate (D:20260101000000Z) markers")
	}

	// Cross-tenant 404 (JSON and download)
	reqCross := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/deterministic-sandbox/"+created.ID, nil)
	reqCross.Header.Set("X-API-Key", otherKey)
	recCross := httptest.NewRecorder()
	h.ServeGet(recCross, reqCross, created.ID)
	if recCross.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant, got %d", recCross.Code)
	}

	reqCrossDL := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/deterministic-sandbox/"+created.ID+"?download=true", nil)
	reqCrossDL.Header.Set("X-API-Key", otherKey)
	recCrossDL := httptest.NewRecorder()
	h.ServeGet(recCrossDL, reqCrossDL, created.ID)
	if recCrossDL.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant download, got %d", recCrossDL.Code)
	}

	// Update 200 + stale optimistic lock 409
	reqUpd := httptest.NewRequest(http.MethodPut, "/api/v2/gootrjberg/deterministic-sandbox/"+created.ID, strings.NewReader(`{"expected_version":1,"timezone":"UTC","locale":"en-GB","rng_seed":2026}`))
	reqUpd.Header.Set("X-API-Key", opKey)
	recUpd := httptest.NewRecorder()
	h.ServeUpdate(recUpd, reqUpd, created.ID)
	if recUpd.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d: %s", recUpd.Code, recUpd.Body.String())
	}
	var updated f65.Record
	if err := json.Unmarshal(recUpd.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 || updated.Timezone != "UTC" || updated.Locale != "en-GB" || updated.RNGSeed != 2026 || !updated.ReproducibleVerified || !updated.QPDFVerified {
		t.Fatalf("unexpected updated record: %+v", updated)
	}

	reqStale := httptest.NewRequest(http.MethodPut, "/api/v2/gootrjberg/deterministic-sandbox/"+created.ID, strings.NewReader(`{"expected_version":1,"timezone":"Europe/London"}`))
	reqStale.Header.Set("X-API-Key", opKey)
	recStale := httptest.NewRecorder()
	h.ServeUpdate(recStale, reqStale, created.ID)
	if recStale.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale version, got %d", recStale.Code)
	}

	// Delete 200 + artifact removed + immutable usage ledger
	before, _ := store.TotalUsage(context.Background(), "tenant-a", f65.FeatureID)
	reqDel := httptest.NewRequest(http.MethodDelete, "/api/v2/gootrjberg/deterministic-sandbox/"+created.ID, nil)
	reqDel.Header.Set("X-API-Key", opKey)
	recDel := httptest.NewRecorder()
	h.ServeDelete(recDel, reqDel, created.ID)
	if recDel.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", recDel.Code)
	}
	reqPostDelDL := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/deterministic-sandbox/"+created.ID+"?download=true", nil)
	reqPostDelDL.Header.Set("X-API-Key", viewerKey)
	recPostDelDL := httptest.NewRecorder()
	h.ServeGet(recPostDelDL, reqPostDelDL, created.ID)
	if recPostDelDL.Code != http.StatusNotFound {
		t.Fatalf("expected 404 download after delete, got %d", recPostDelDL.Code)
	}
	after, _ := store.TotalUsage(context.Background(), "tenant-a", f65.FeatureID)
	if after != before || after < 2 {
		t.Fatalf("usage ledger must remain immutable: before=%d after=%d", before, after)
	}
}
