package f76_test

import (
	"bytes"
	"context"
	"encoding/json"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f76"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF76Handler(t *testing.T) (*f76.Handler, *db.DurableStore, string, string, string) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f76.json"), nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	secret := []byte("f76-test-signing-secret-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	opKey, viewerKey, otherKey := "f76-op-a", "f76-view-a", "f76-op-b"
	for _, k := range []db.APIKeyRecord{
		{ID: "k1", TenantID: "tenant-a", ActorID: "op-a", LookupHash: db.HashAPIKey(opKey), Roles: []string{"operator"}},
		{ID: "k2", TenantID: "tenant-a", ActorID: "view-a", LookupHash: db.HashAPIKey(viewerKey), Roles: []string{"viewer"}},
		{ID: "k3", TenantID: "tenant-b", ActorID: "op-b", LookupHash: db.HashAPIKey(otherKey), Roles: []string{"operator"}},
	} {
		if err := store.UpsertAPIKey(context.Background(), k); err != nil {
			t.Fatalf("seed key: %v", err)
		}
	}
	h := f76.NewHandler(store, guard, prodruntime.NewTenantResilience(100, 200), prodruntime.NewEventRing())
	return h, store, opKey, viewerKey, otherKey
}

func TestImageUpscaleLowResAndMoireFilter(t *testing.T) {
	h, _, opKey, _, _ := setupF76Handler(t)

	// <150 DPI upscaled to >=300 DPI with moire filter enabled
	bodyWithMoire := `{"asset_name":"brochure-hero.png","source_width_px":800,"source_height_px":600,"source_dpi":100,"target_dpi":300,"enable_moire_filter":true}`
	req1 := httptest.NewRequest(http.MethodPost, f76.EventSource, bytes.NewBufferString(bodyWithMoire))
	req1.Header.Set("X-API-Key", opKey)
	rec1 := httptest.NewRecorder()
	h.ServeCreate(rec1, req1)
	if rec1.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec1.Code, rec1.Body.String())
	}
	if rec1.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", rec1.Header().Get("Cache-Control"))
	}
	var gotMoire f76.Record
	if err := json.Unmarshal(rec1.Body.Bytes(), &gotMoire); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !gotMoire.LowResDetected || gotMoire.ScaleFactor != 3 || gotMoire.OutputDPI != 300 {
		t.Fatalf("unexpected upscale math: %+v", gotMoire)
	}
	if gotMoire.OutputWidthPX != 2400 || gotMoire.OutputHeightPX != 1800 {
		t.Fatalf("unexpected output dimensions: %dx%d", gotMoire.OutputWidthPX, gotMoire.OutputHeightPX)
	}
	if gotMoire.PipelineProfile != "bilinear_x3+moire_3x3" {
		t.Fatalf("unexpected pipeline_profile: %q", gotMoire.PipelineProfile)
	}
	if gotMoire.SamplePNGBytes <= 0 || len(gotMoire.SamplePNGSHA256) != 64 {
		t.Fatalf("expected real PNG output and sha256, got bytes=%d sha256=%q", gotMoire.SamplePNGBytes, gotMoire.SamplePNGSHA256)
	}

	// Same input without moire filter should yield a distinct PNG SHA-256
	bodyNoMoire := `{"asset_name":"brochure-hero.png","source_width_px":800,"source_height_px":600,"source_dpi":100,"target_dpi":300,"enable_moire_filter":false}`
	req2 := httptest.NewRequest(http.MethodPost, f76.EventSource, bytes.NewBufferString(bodyNoMoire))
	req2.Header.Set("X-API-Key", opKey)
	rec2 := httptest.NewRecorder()
	h.ServeCreate(rec2, req2)
	if rec2.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec2.Code, rec2.Body.String())
	}
	var gotNoMoire f76.Record
	if err := json.Unmarshal(rec2.Body.Bytes(), &gotNoMoire); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if gotNoMoire.SamplePNGSHA256 == gotMoire.SamplePNGSHA256 {
		t.Fatalf("expected moire filter to change sample_png_sha256")
	}

	// Scale factor capped at 4x (72 -> 300 needs ceil(4.16)=5, capped at 4 -> 288 DPI)
	bodyCapped := `{"asset_name":"thumb-72.png","source_width_px":320,"source_height_px":240,"source_dpi":72}`
	req3 := httptest.NewRequest(http.MethodPost, f76.EventSource, bytes.NewBufferString(bodyCapped))
	req3.Header.Set("X-API-Key", opKey)
	rec3 := httptest.NewRecorder()
	h.ServeCreate(rec3, req3)
	if rec3.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec3.Code, rec3.Body.String())
	}
	var gotCapped f76.Record
	if err := json.Unmarshal(rec3.Body.Bytes(), &gotCapped); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !gotCapped.LowResDetected || gotCapped.ScaleFactor != 4 || gotCapped.OutputDPI != 288 || gotCapped.TargetDPI != 300 {
		t.Fatalf("expected capped 4x upscale with default target_dpi 300, got %+v", gotCapped)
	}
}

func TestImageUpscalePassthroughAndValidation(t *testing.T) {
	h, _, opKey, _, _ := setupF76Handler(t)

	// >=300 DPI pass-through (scale_factor == 1)
	body := `{"asset_name":"print-ready.tiff","source_width_px":1200,"source_height_px":900,"source_dpi":300,"target_dpi":300}`
	req := httptest.NewRequest(http.MethodPost, f76.EventSource, bytes.NewBufferString(body))
	req.Header.Set("X-API-Key", opKey)
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var got f76.Record
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.LowResDetected || got.ScaleFactor != 1 || got.OutputDPI != 300 || got.OutputWidthPX != 1200 || got.OutputHeightPX != 900 {
		t.Fatalf("expected pass-through record, got %+v", got)
	}
	if got.PipelineProfile != "passthrough" {
		t.Fatalf("expected passthrough profile, got %q", got.PipelineProfile)
	}

	// Validation failures -> 400
	badPayloads := []string{
		`{"asset_name":"  ","source_width_px":800,"source_height_px":600,"source_dpi":100}`,
		`{"asset_name":"bad.png","source_width_px":8,"source_height_px":600,"source_dpi":100}`,
		`{"asset_name":"bad.png","source_width_px":800,"source_height_px":25000,"source_dpi":100}`,
		`{"asset_name":"bad.png","source_width_px":800,"source_height_px":600,"source_dpi":20}`,
		`{"asset_name":"bad.png","source_width_px":800,"source_height_px":600,"source_dpi":100,"target_dpi":100}`,
	}
	for _, p := range badPayloads {
		r := httptest.NewRequest(http.MethodPost, f76.EventSource, strings.NewReader(p))
		r.Header.Set("X-API-Key", opKey)
		w := httptest.NewRecorder()
		h.ServeCreate(w, r)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d: %s", p, w.Code, w.Body.String())
		}
	}
}

func TestImageUpscaleCRUDLifecycle(t *testing.T) {
	h, store, opKey, viewerKey, otherKey := setupF76Handler(t)

	// Unauth 401
	rec401 := httptest.NewRecorder()
	h.ServeCreate(rec401, httptest.NewRequest(http.MethodPost, f76.EventSource, strings.NewReader(`{}`)))
	if rec401.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec401.Code)
	}

	// Viewer 403
	req403 := httptest.NewRequest(http.MethodPost, f76.EventSource, strings.NewReader(`{}`))
	req403.Header.Set("X-API-Key", viewerKey)
	rec403 := httptest.NewRecorder()
	h.ServeCreate(rec403, req403)
	if rec403.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec403.Code)
	}

	// Create 201
	body := `{"asset_name":"catalog-cover.png","source_width_px":640,"source_height_px":480,"source_dpi":120,"target_dpi":300,"enable_moire_filter":true}`
	req := httptest.NewRequest(http.MethodPost, f76.EventSource, bytes.NewBufferString(body))
	req.Header.Set("X-API-Key", opKey)
	req.Header.Set("Idempotency-Key", "idem-f76-1")
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var created f76.Record
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if created.Version != 1 || !created.LowResDetected || created.ScaleFactor != 3 || created.OutputDPI != 360 {
		t.Fatalf("unexpected created record: %+v", created)
	}

	// Idempotency Replay 200
	reqRep := httptest.NewRequest(http.MethodPost, f76.EventSource, bytes.NewBufferString(body))
	reqRep.Header.Set("X-API-Key", opKey)
	reqRep.Header.Set("Idempotency-Key", "idem-f76-1")
	recRep := httptest.NewRecorder()
	h.ServeCreate(recRep, reqRep)
	if recRep.Code != http.StatusOK || recRep.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected 200 replay, got %d (header=%q)", recRep.Code, recRep.Header().Get("X-Idempotency-Replayed"))
	}

	// Idempotency Conflict 409
	diffBody := `{"asset_name":"catalog-cover-v2.png","source_width_px":640,"source_height_px":480,"source_dpi":120,"target_dpi":300}`
	reqIdemConflict := httptest.NewRequest(http.MethodPost, f76.EventSource, bytes.NewBufferString(diffBody))
	reqIdemConflict.Header.Set("X-API-Key", opKey)
	reqIdemConflict.Header.Set("Idempotency-Key", "idem-f76-1")
	recIdemConflict := httptest.NewRecorder()
	h.ServeCreate(recIdemConflict, reqIdemConflict)
	if recIdemConflict.Code != http.StatusConflict {
		t.Fatalf("expected 409 idempotency conflict, got %d", recIdemConflict.Code)
	}

	// List 200 (viewer allowed)
	reqList := httptest.NewRequest(http.MethodGet, f76.EventSource, nil)
	reqList.Header.Set("X-API-Key", viewerKey)
	recList := httptest.NewRecorder()
	h.ServeList(recList, reqList)
	if recList.Code != http.StatusOK || !strings.Contains(recList.Body.String(), created.ID) {
		t.Fatalf("expected 200 list containing %s, got %d: %s", created.ID, recList.Code, recList.Body.String())
	}

	// Get 200 (viewer allowed)
	reqGet := httptest.NewRequest(http.MethodGet, f76.EventSource+"/"+created.ID, nil)
	reqGet.Header.Set("X-API-Key", viewerKey)
	recGet := httptest.NewRecorder()
	h.ServeGet(recGet, reqGet, created.ID)
	if recGet.Code != http.StatusOK {
		t.Fatalf("expected 200 get, got %d", recGet.Code)
	}

	// Download real upscaled PNG artifact
	reqDL := httptest.NewRequest(http.MethodGet, f76.EventSource+"/"+created.ID+"?download=true", nil)
	reqDL.Header.Set("X-API-Key", viewerKey)
	recDL := httptest.NewRecorder()
	h.ServeGet(recDL, reqDL, created.ID)
	if recDL.Code != http.StatusOK {
		t.Fatalf("expected 200 download, got %d: %s", recDL.Code, recDL.Body.String())
	}
	if ct := recDL.Header().Get("Content-Type"); ct != "image/png" {
		t.Fatalf("expected Content-Type image/png, got %q", ct)
	}
	img, err := png.Decode(bytes.NewReader(recDL.Body.Bytes()))
	if err != nil {
		t.Fatalf("downloaded artifact is not a valid PNG: %v", err)
	}
	if img.Bounds().Dx() <= 0 || img.Bounds().Dy() <= 0 {
		t.Fatalf("decoded PNG has invalid bounds: %v", img.Bounds())
	}

	// Cross-tenant 404
	reqCross := httptest.NewRequest(http.MethodGet, f76.EventSource+"/"+created.ID, nil)
	reqCross.Header.Set("X-API-Key", otherKey)
	recCross := httptest.NewRecorder()
	h.ServeGet(recCross, reqCross, created.ID)
	if recCross.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant, got %d", recCross.Code)
	}

	// Update 200
	reqUpd := httptest.NewRequest(http.MethodPut, f76.EventSource+"/"+created.ID, strings.NewReader(`{"expected_version":1,"target_dpi":450,"enable_moire_filter":false}`))
	reqUpd.Header.Set("X-API-Key", opKey)
	recUpd := httptest.NewRecorder()
	h.ServeUpdate(recUpd, reqUpd, created.ID)
	if recUpd.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d: %s", recUpd.Code, recUpd.Body.String())
	}
	var updated f76.Record
	if err := json.Unmarshal(recUpd.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 || updated.TargetDPI != 450 || updated.EnableMoireFilter || updated.ScaleFactor != 4 || updated.OutputDPI != 480 {
		t.Fatalf("unexpected updated record: %+v", updated)
	}
	if updated.SamplePNGSHA256 == created.SamplePNGSHA256 {
		t.Fatalf("expected updated PNG SHA-256 to change")
	}

	// Stale Update 409
	reqStale := httptest.NewRequest(http.MethodPut, f76.EventSource+"/"+created.ID, strings.NewReader(`{"expected_version":1,"target_dpi":300}`))
	reqStale.Header.Set("X-API-Key", opKey)
	recStale := httptest.NewRecorder()
	h.ServeUpdate(recStale, reqStale, created.ID)
	if recStale.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale version conflict, got %d", recStale.Code)
	}

	// Delete 200 + immutable usage ledger
	before, _ := store.TotalUsage(context.Background(), "tenant-a", f76.FeatureID)
	reqDel := httptest.NewRequest(http.MethodDelete, f76.EventSource+"/"+created.ID, nil)
	reqDel.Header.Set("X-API-Key", opKey)
	recDel := httptest.NewRecorder()
	h.ServeDelete(recDel, reqDel, created.ID)
	if recDel.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", recDel.Code)
	}
	after, _ := store.TotalUsage(context.Background(), "tenant-a", f76.FeatureID)
	if after != before || after < 1 {
		t.Fatalf("usage ledger must remain immutable: before=%d after=%d", before, after)
	}

	// Deleted record returns 404
	reqAfterDel := httptest.NewRequest(http.MethodGet, f76.EventSource+"/"+created.ID, nil)
	reqAfterDel.Header.Set("X-API-Key", opKey)
	recAfterDel := httptest.NewRecorder()
	h.ServeGet(recAfterDel, reqAfterDel, created.ID)
	if recAfterDel.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", recAfterDel.Code)
	}
}
