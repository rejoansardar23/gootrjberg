package f73_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f73"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF73Handler(t *testing.T) (*f73.Handler, *db.DurableStore, string, string, string) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f73.json"), nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	secret := []byte("f73-test-signing-secret-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	opKey, viewerKey, otherKey := "f73-op-a", "f73-view-a", "f73-op-b"
	for _, k := range []db.APIKeyRecord{
		{ID: "k1", TenantID: "tenant-a", ActorID: "op-a", LookupHash: db.HashAPIKey(opKey), Roles: []string{"operator"}},
		{ID: "k2", TenantID: "tenant-a", ActorID: "view-a", LookupHash: db.HashAPIKey(viewerKey), Roles: []string{"viewer"}},
		{ID: "k3", TenantID: "tenant-b", ActorID: "op-b", LookupHash: db.HashAPIKey(otherKey), Roles: []string{"operator"}},
	} {
		if err := store.UpsertAPIKey(context.Background(), k); err != nil {
			t.Fatalf("seed key: %v", err)
		}
	}
	h := f73.NewHandler(store, guard, prodruntime.NewTenantResilience(100, 200), prodruntime.NewEventRing())
	return h, store, opKey, viewerKey, otherKey
}

func TestPDF3DEmbedLifecycle(t *testing.T) {
	h, store, opKey, viewerKey, otherKey := setupF73Handler(t)

	// Unauth 401
	rec401 := httptest.NewRecorder()
	h.ServeCreate(rec401, httptest.NewRequest(http.MethodPost, f73.EventSource, strings.NewReader(`{}`)))
	if rec401.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec401.Code)
	}

	// Viewer 403
	req403 := httptest.NewRequest(http.MethodPost, f73.EventSource, strings.NewReader(`{}`))
	req403.Header.Set("X-API-Key", viewerKey)
	rec403 := httptest.NewRecorder()
	h.ServeCreate(rec403, req403)
	if rec403.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec403.Code)
	}

	// Invalid source_format 400
	reqBad := httptest.NewRequest(http.MethodPost, f73.EventSource, strings.NewReader(`{"manual_title":"Pump Manual","model_name":"Turbine-X1","source_format":"OBJ"}`))
	reqBad.Header.Set("X-API-Key", opKey)
	recBad := httptest.NewRecorder()
	h.ServeCreate(recBad, reqBad)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid source_format, got %d: %s", recBad.Code, recBad.Body.String())
	}

	// Create 201
	body := `{"manual_title":"Turbine Assembly Manual","model_name":"Turbine-X1","source_format":"STEP","target_stream_format":"PRC","camera_preset":"ISOMETRIC","lighting_preset":"CAD_OPTIMIZED","mesh_triangles":24000}`
	req := httptest.NewRequest(http.MethodPost, f73.EventSource, bytes.NewBufferString(body))
	req.Header.Set("X-API-Key", opKey)
	req.Header.Set("Idempotency-Key", "idem-f73-1")
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", rec.Header().Get("Cache-Control"))
	}
	var created f73.Record
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !created.QPDFVerified {
		t.Fatalf("expected qpdf_verified=true, got %+v", created)
	}
	if len(created.CameraMatrix) != 12 {
		t.Fatalf("expected 12-float camera_matrix, got %d", len(created.CameraMatrix))
	}
	if !strings.Contains(created.FallbackSVG, "<svg") || !strings.Contains(created.FallbackSVG, "Turbine-X1") {
		t.Fatalf("unexpected fallback_svg: %s", created.FallbackSVG)
	}
	if created.PDFBytes <= 0 || created.PDFSHA256 == "" {
		t.Fatalf("expected non-empty PDF output, got bytes=%d sha=%q", created.PDFBytes, created.PDFSHA256)
	}

	// Idempotency replay 200
	reqRep := httptest.NewRequest(http.MethodPost, f73.EventSource, bytes.NewBufferString(body))
	reqRep.Header.Set("X-API-Key", opKey)
	reqRep.Header.Set("Idempotency-Key", "idem-f73-1")
	recRep := httptest.NewRecorder()
	h.ServeCreate(recRep, reqRep)
	if recRep.Code != http.StatusOK || recRep.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected 200 idempotency replay, got %d", recRep.Code)
	}

	// Idempotency conflict 409
	conflictBody := `{"manual_title":"Different Manual","model_name":"Turbine-X2","source_format":"GLB"}`
	reqConf := httptest.NewRequest(http.MethodPost, f73.EventSource, bytes.NewBufferString(conflictBody))
	reqConf.Header.Set("X-API-Key", opKey)
	reqConf.Header.Set("Idempotency-Key", "idem-f73-1")
	recConf := httptest.NewRecorder()
	h.ServeCreate(recConf, reqConf)
	if recConf.Code != http.StatusConflict {
		t.Fatalf("expected 409 idempotency conflict, got %d", recConf.Code)
	}

	// List 200
	reqList := httptest.NewRequest(http.MethodGet, f73.EventSource, nil)
	reqList.Header.Set("X-API-Key", viewerKey)
	recList := httptest.NewRecorder()
	h.ServeList(recList, reqList)
	if recList.Code != http.StatusOK {
		t.Fatalf("expected 200 list, got %d", recList.Code)
	}

	// Get 200
	reqGet := httptest.NewRequest(http.MethodGet, f73.EventSource+"/"+created.ID, nil)
	reqGet.Header.Set("X-API-Key", viewerKey)
	recGet := httptest.NewRecorder()
	h.ServeGet(recGet, reqGet, created.ID)
	if recGet.Code != http.StatusOK {
		t.Fatalf("expected 200 get, got %d", recGet.Code)
	}

	// Download 200 (real 3D PDF artifact with /Subtype /3D and /3DD)
	reqDL := httptest.NewRequest(http.MethodGet, f73.EventSource+"/"+created.ID+"?download=true", nil)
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
		t.Fatalf("expected %%PDF- header in downloaded 3D PDF")
	}
	dlStr := string(dlBytes)
	if !strings.Contains(dlStr, "/Subtype /3D") || !strings.Contains(dlStr, "/3DD") {
		t.Fatalf("expected /Subtype /3D and /3DD markers in downloaded 3D PDF")
	}

	// Cross-tenant 404 (JSON and download)
	reqCross := httptest.NewRequest(http.MethodGet, f73.EventSource+"/"+created.ID, nil)
	reqCross.Header.Set("X-API-Key", otherKey)
	recCross := httptest.NewRecorder()
	h.ServeGet(recCross, reqCross, created.ID)
	if recCross.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant get, got %d", recCross.Code)
	}

	reqCrossDL := httptest.NewRequest(http.MethodGet, f73.EventSource+"/"+created.ID+"?download=true", nil)
	reqCrossDL.Header.Set("X-API-Key", otherKey)
	recCrossDL := httptest.NewRecorder()
	h.ServeGet(recCrossDL, reqCrossDL, created.ID)
	if recCrossDL.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant download, got %d", recCrossDL.Code)
	}

	// Update 200
	reqUpd := httptest.NewRequest(http.MethodPut, f73.EventSource+"/"+created.ID, strings.NewReader(`{"expected_version":1,"camera_preset":"EXPLODED","lighting_preset":"STUDIO","target_stream_format":"U3D"}`))
	reqUpd.Header.Set("X-API-Key", opKey)
	recUpd := httptest.NewRecorder()
	h.ServeUpdate(recUpd, reqUpd, created.ID)
	if recUpd.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d: %s", recUpd.Code, recUpd.Body.String())
	}
	var updated f73.Record
	if err := json.Unmarshal(recUpd.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal update: %v", err)
	}
	if updated.Version != 2 || updated.CameraPreset != "EXPLODED" || updated.LightingPreset != "STUDIO" || updated.TargetStreamFormat != "U3D" || len(updated.CameraMatrix) != 12 {
		t.Fatalf("unexpected updated record: %+v", updated)
	}

	// Optimistic locking stale 409
	reqStale := httptest.NewRequest(http.MethodPut, f73.EventSource+"/"+created.ID, strings.NewReader(`{"expected_version":1,"camera_preset":"FRONT"}`))
	reqStale.Header.Set("X-API-Key", opKey)
	recStale := httptest.NewRecorder()
	h.ServeUpdate(recStale, reqStale, created.ID)
	if recStale.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale version, got %d", recStale.Code)
	}

	// Delete 200 + artifact removed + immutable usage ledger
	before, _ := store.TotalUsage(context.Background(), "tenant-a", f73.FeatureID)
	reqDel := httptest.NewRequest(http.MethodDelete, f73.EventSource+"/"+created.ID, nil)
	reqDel.Header.Set("X-API-Key", opKey)
	recDel := httptest.NewRecorder()
	h.ServeDelete(recDel, reqDel, created.ID)
	if recDel.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", recDel.Code)
	}
	reqPostDelDL := httptest.NewRequest(http.MethodGet, f73.EventSource+"/"+created.ID+"?download=true", nil)
	reqPostDelDL.Header.Set("X-API-Key", viewerKey)
	recPostDelDL := httptest.NewRecorder()
	h.ServeGet(recPostDelDL, reqPostDelDL, created.ID)
	if recPostDelDL.Code != http.StatusNotFound {
		t.Fatalf("expected 404 download after delete, got %d", recPostDelDL.Code)
	}
	after, _ := store.TotalUsage(context.Background(), "tenant-a", f73.FeatureID)
	if after != before || after < 24 {
		t.Fatalf("usage ledger must remain immutable: before=%d after=%d", before, after)
	}
}
