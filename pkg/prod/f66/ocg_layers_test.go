package f66_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/engine"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f66"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF66Handler(t *testing.T) (*f66.Handler, *db.DurableStore, string, string, string) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f66.json"), nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	secret := []byte("f66-test-signing-secret-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	opKey, viewerKey, otherKey := "f66-op-a", "f66-view-a", "f66-op-b"
	for _, k := range []db.APIKeyRecord{
		{ID: "k1", TenantID: "tenant-a", ActorID: "op-a", LookupHash: db.HashAPIKey(opKey), Roles: []string{"operator"}},
		{ID: "k2", TenantID: "tenant-a", ActorID: "view-a", LookupHash: db.HashAPIKey(viewerKey), Roles: []string{"viewer"}},
		{ID: "k3", TenantID: "tenant-b", ActorID: "op-b", LookupHash: db.HashAPIKey(otherKey), Roles: []string{"operator"}},
	} {
		if err := store.UpsertAPIKey(context.Background(), k); err != nil {
			t.Fatalf("seed key: %v", err)
		}
	}
	h := f66.NewHandler(store, guard, prodruntime.NewTenantResilience(100, 200), prodruntime.NewEventRing())
	return h, store, opKey, viewerKey, otherKey
}

func TestBuildOCGPDFQPDFVerified(t *testing.T) {
	layers := []f66.LayerSpec{
		{Name: "English Base", Content: "Annual report text", DefaultVisible: true, UsageMode: "both", Language: "en"},
		{Name: "Print Bleed Marks", Content: "Crop (3mm) \\ safe", DefaultVisible: false, UsageMode: "print_only"},
		{Name: "Interactive Notes", Content: "Screen-only callout", DefaultVisible: true, UsageMode: "screen_only", Language: "en-US"},
	}
	pdfBytes, visible, hidden, err := f66.BuildOCGPDF("Multi-Layer Spec", layers)
	if err != nil {
		t.Fatalf("BuildOCGPDF: %v", err)
	}
	if visible != 2 || hidden != 1 {
		t.Fatalf("expected visible=2 hidden=1, got visible=%d hidden=%d", visible, hidden)
	}
	for _, token := range []string{"/OCProperties", "/OCGs [", "/ON [", "/OFF [", "/Type /OCG", "/ViewState", "/PrintState", "BDC", "EMC"} {
		if !bytes.Contains(pdfBytes, []byte(token)) {
			t.Fatalf("expected PDF to contain %q", token)
		}
	}
	res, err := engine.RunQPDFCheck(context.Background(), pdfBytes)
	if err != nil {
		t.Fatalf("RunQPDFCheck error: %v", err)
	}
	if !res.Valid {
		t.Fatalf("expected valid QPDF check, got %+v", res)
	}
}

func TestOCGLayersLifecycle(t *testing.T) {
	h, store, opKey, viewerKey, otherKey := setupF66Handler(t)

	// Unauth 401
	rec401 := httptest.NewRecorder()
	h.ServeCreate(rec401, httptest.NewRequest(http.MethodPost, f66.EventSource, strings.NewReader(`{}`)))
	if rec401.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec401.Code)
	}

	// Viewer 403
	req403 := httptest.NewRequest(http.MethodPost, f66.EventSource, strings.NewReader(`{}`))
	req403.Header.Set("X-API-Key", viewerKey)
	rec403 := httptest.NewRecorder()
	h.ServeCreate(rec403, req403)
	if rec403.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec403.Code)
	}

	// Duplicate layer name 400
	dupBody := `{"document_title":"Dup Test","layers":[{"name":"Watermark","content":"DRAFT","default_visible":true},{"name":"watermark","content":"COPY","default_visible":false}]}`
	reqDup := httptest.NewRequest(http.MethodPost, f66.EventSource, bytes.NewBufferString(dupBody))
	reqDup.Header.Set("X-API-Key", opKey)
	recDup := httptest.NewRecorder()
	h.ServeCreate(recDup, reqDup)
	if recDup.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for duplicate layer name, got %d: %s", recDup.Code, recDup.Body.String())
	}

	// Create 201
	body := `{"document_title":"Architectural Blueprint","layers":[{"name":"Base Plan","content":"Floor 1 geometry","default_visible":true,"usage_mode":"both","language":"en"},{"name":"Print Guides","content":"Trim and registration","default_visible":false,"usage_mode":"print_only"},{"name":"Reviewer Hints","content":"Hover tips","default_visible":true,"usage_mode":"screen_only"}]}`
	req := httptest.NewRequest(http.MethodPost, f66.EventSource, bytes.NewBufferString(body))
	req.Header.Set("X-API-Key", opKey)
	req.Header.Set("Idempotency-Key", "idem-f66-1")
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", rec.Header().Get("Cache-Control"))
	}
	var created f66.Record
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !created.QPDFVerified || !created.OCPropertiesPresent || created.LayerCount != 3 || created.VisibleLayers != 2 || created.HiddenLayers != 1 || created.PDFBytes <= 0 || created.PDFSHA256 == "" {
		t.Fatalf("unexpected OCG record: %+v", created)
	}

	// Idempotency replay 200
	reqRep := httptest.NewRequest(http.MethodPost, f66.EventSource, bytes.NewBufferString(body))
	reqRep.Header.Set("X-API-Key", opKey)
	reqRep.Header.Set("Idempotency-Key", "idem-f66-1")
	recRep := httptest.NewRecorder()
	h.ServeCreate(recRep, reqRep)
	if recRep.Code != http.StatusOK || recRep.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected 200 replay, got %d", recRep.Code)
	}

	// Idempotency conflict 409
	conflictBody := `{"document_title":"Different Title","layers":[{"name":"Base","content":"Changed","default_visible":true}]}`
	reqConf := httptest.NewRequest(http.MethodPost, f66.EventSource, bytes.NewBufferString(conflictBody))
	reqConf.Header.Set("X-API-Key", opKey)
	reqConf.Header.Set("Idempotency-Key", "idem-f66-1")
	recConf := httptest.NewRecorder()
	h.ServeCreate(recConf, reqConf)
	if recConf.Code != http.StatusConflict {
		t.Fatalf("expected 409 idempotency conflict, got %d: %s", recConf.Code, recConf.Body.String())
	}

	// List 200
	reqList := httptest.NewRequest(http.MethodGet, f66.EventSource, nil)
	reqList.Header.Set("X-API-Key", viewerKey)
	recList := httptest.NewRecorder()
	h.ServeList(recList, reqList)
	if recList.Code != http.StatusOK {
		t.Fatalf("expected 200 list, got %d", recList.Code)
	}

	// Get 200
	reqGet := httptest.NewRequest(http.MethodGet, f66.EventSource+"/"+created.ID, nil)
	reqGet.Header.Set("X-API-Key", viewerKey)
	recGet := httptest.NewRecorder()
	h.ServeGet(recGet, reqGet, created.ID)
	if recGet.Code != http.StatusOK {
		t.Fatalf("expected 200 get, got %d", recGet.Code)
	}

	// Artifact download 200 with PDF (%PDF-) header and SHA-256
	reqDL := httptest.NewRequest(http.MethodGet, f66.EventSource+"?id="+created.ID+"&download=true", nil)
	reqDL.Header.Set("X-API-Key", viewerKey)
	recDL := httptest.NewRecorder()
	h.ServeGet(recDL, reqDL, created.ID)
	if recDL.Code != http.StatusOK || recDL.Header().Get("X-Artifact-SHA256") == "" || !bytes.HasPrefix(recDL.Body.Bytes(), []byte("%PDF-")) {
		t.Fatalf("expected 200 OCG PDF artifact with %%PDF- header and X-Artifact-SHA256, got status=%d sha=%q len=%d", recDL.Code, recDL.Header().Get("X-Artifact-SHA256"), recDL.Body.Len())
	}

	// Cross-tenant 404
	reqCross := httptest.NewRequest(http.MethodGet, f66.EventSource+"/"+created.ID, nil)
	reqCross.Header.Set("X-API-Key", otherKey)
	recCross := httptest.NewRecorder()
	h.ServeGet(recCross, reqCross, created.ID)
	if recCross.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant, got %d", recCross.Code)
	}

	// Update 200 + stale 409
	updBody := `{"expected_version":1,"document_title":"Revised Blueprint","layers":[{"name":"Base","content":"Updated floor","default_visible":true,"usage_mode":"both"},{"name":"Notes","content":"Hidden notes","default_visible":false,"usage_mode":"screen_only"}]}`
	reqUpd := httptest.NewRequest(http.MethodPut, f66.EventSource+"/"+created.ID, strings.NewReader(updBody))
	reqUpd.Header.Set("X-API-Key", opKey)
	recUpd := httptest.NewRecorder()
	h.ServeUpdate(recUpd, reqUpd, created.ID)
	if recUpd.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d: %s", recUpd.Code, recUpd.Body.String())
	}
	var updated f66.Record
	if err := json.Unmarshal(recUpd.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal update: %v", err)
	}
	if updated.Version != 2 || updated.LayerCount != 2 || updated.VisibleLayers != 1 || updated.HiddenLayers != 1 || !updated.QPDFVerified {
		t.Fatalf("unexpected updated record: %+v", updated)
	}

	reqStale := httptest.NewRequest(http.MethodPut, f66.EventSource+"/"+created.ID, strings.NewReader(`{"expected_version":1,"document_title":"Stale"}`))
	reqStale.Header.Set("X-API-Key", opKey)
	recStale := httptest.NewRecorder()
	h.ServeUpdate(recStale, reqStale, created.ID)
	if recStale.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale, got %d", recStale.Code)
	}

	// Delete 200 + immutable usage ledger
	before, _ := store.TotalUsage(context.Background(), "tenant-a", f66.FeatureID)
	reqDel := httptest.NewRequest(http.MethodDelete, f66.EventSource+"/"+created.ID, nil)
	reqDel.Header.Set("X-API-Key", opKey)
	recDel := httptest.NewRecorder()
	h.ServeDelete(recDel, reqDel, created.ID)
	if recDel.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", recDel.Code)
	}
	after, _ := store.TotalUsage(context.Background(), "tenant-a", f66.FeatureID)
	if after != before || after < 3 {
		t.Fatalf("usage ledger must remain immutable: before=%d after=%d", before, after)
	}
}
