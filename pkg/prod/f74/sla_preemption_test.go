package f74_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f74"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF74Handler(t *testing.T) (*f74.Handler, *db.DurableStore, string, string, string) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f74.json"), nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	secret := []byte("f74-test-signing-secret-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	opKey, viewerKey, otherKey := "f74-op-a", "f74-view-a", "f74-op-b"
	for _, k := range []db.APIKeyRecord{
		{ID: "k1", TenantID: "tenant-a", ActorID: "op-a", LookupHash: db.HashAPIKey(opKey), Roles: []string{"operator"}},
		{ID: "k2", TenantID: "tenant-a", ActorID: "view-a", LookupHash: db.HashAPIKey(viewerKey), Roles: []string{"viewer"}},
		{ID: "k3", TenantID: "tenant-b", ActorID: "op-b", LookupHash: db.HashAPIKey(otherKey), Roles: []string{"operator"}},
	} {
		if err := store.UpsertAPIKey(context.Background(), k); err != nil {
			t.Fatalf("seed key: %v", err)
		}
	}
	h := f74.NewHandler(store, guard, prodruntime.NewTenantResilience(100, 200), prodruntime.NewEventRing())
	return h, store, opKey, viewerKey, otherKey
}

func TestSLAPreemptionTriggeredWhenApproachingSLA(t *testing.T) {
	h, _, opKey, _, _ := setupF74Handler(t)

	// SLA target 500ms -> 85% threshold is 425ms.
	// Samples [400, 440, 470, 500] with alpha=0.4:
	// e0 = 400
	// e1 = 0.4*440 + 0.6*400 = 416
	// e2 = 0.4*470 + 0.6*416 = 437.6
	// e3 = 0.4*500 + 0.6*437.6 = 462.56 (>= 425 -> congested)
	body := `{"pool_name":"render-pool-eu","sla_target_ms":500,"ewma_alpha":0.4,"recent_p99_samples_ms":[400,440,470,500],"active_batch_jobs":["batch-1","batch-2"]}`
	req := httptest.NewRequest(http.MethodPost, f74.EventSource, bytes.NewBufferString(body))
	req.Header.Set("X-API-Key", opKey)
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", rec.Header().Get("Cache-Control"))
	}
	var got f74.Record
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !got.CongestionDetected {
		t.Fatalf("expected congestion_detected=true, got %+v", got)
	}
	if got.PredictedP99MS != 462.56 {
		t.Fatalf("expected predicted_p99_ms=462.56, got %v", got.PredictedP99MS)
	}
	if len(got.CheckpointedJobs) != 2 || got.CheckpointedJobs[0] != "batch-1" || got.CheckpointedJobs[1] != "batch-2" {
		t.Fatalf("expected checkpointed_jobs=[batch-1 batch-2], got %v", got.CheckpointedJobs)
	}
	if got.DroppedJobs != 0 {
		t.Fatalf("expected dropped_jobs=0, got %d", got.DroppedJobs)
	}
	if got.BatchCgroupCPUWeight != 20 || got.InteractiveCPUWeight != 100 {
		t.Fatalf("expected batch=20 interactive=100, got batch=%d interactive=%d", got.BatchCgroupCPUWeight, got.InteractiveCPUWeight)
	}
}

func TestSLAPreemptionNominalNonCongestedPath(t *testing.T) {
	h, _, opKey, _, _ := setupF74Handler(t)

	// Defaults: sla_target_ms=500.0 (threshold 425.0), ewma_alpha=0.3.
	// Samples [180, 200, 210] -> e0=180, e1=186, e2=193.2 (< 425 -> nominal)
	body := `{"pool_name":"render-pool-us","recent_p99_samples_ms":[180,200,210],"active_batch_jobs":["batch-nightly"]}`
	req := httptest.NewRequest(http.MethodPost, f74.EventSource, bytes.NewBufferString(body))
	req.Header.Set("X-API-Key", opKey)
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var got f74.Record
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.SLATargetMS != 500 || got.EWMAAlpha != 0.3 {
		t.Fatalf("expected defaults sla_target_ms=500 ewma_alpha=0.3, got %+v", got)
	}
	if got.CongestionDetected {
		t.Fatalf("expected congestion_detected=false, got %+v", got)
	}
	if len(got.CheckpointedJobs) != 0 {
		t.Fatalf("expected empty checkpointed_jobs, got %v", got.CheckpointedJobs)
	}
	if got.DroppedJobs != 0 {
		t.Fatalf("expected dropped_jobs=0, got %d", got.DroppedJobs)
	}
	if got.BatchCgroupCPUWeight != 100 || got.InteractiveCPUWeight != 100 {
		t.Fatalf("expected batch=100 interactive=100, got batch=%d interactive=%d", got.BatchCgroupCPUWeight, got.InteractiveCPUWeight)
	}
}

func TestSLAPreemptionValidation(t *testing.T) {
	h, _, opKey, _, _ := setupF74Handler(t)

	invalidPayloads := []string{
		`{"pool_name":"","recent_p99_samples_ms":[100]}`,
		`{"pool_name":"p1","sla_target_ms":49,"recent_p99_samples_ms":[100]}`,
		`{"pool_name":"p1","sla_target_ms":10001,"recent_p99_samples_ms":[100]}`,
		`{"pool_name":"p1","ewma_alpha":0.01,"recent_p99_samples_ms":[100]}`,
		`{"pool_name":"p1","ewma_alpha":0.99,"recent_p99_samples_ms":[100]}`,
		`{"pool_name":"p1","recent_p99_samples_ms":[]}`,
		`{"pool_name":"p1","recent_p99_samples_ms":[100,-5]}`,
	}
	for _, payload := range invalidPayloads {
		req := httptest.NewRequest(http.MethodPost, f74.EventSource, strings.NewReader(payload))
		req.Header.Set("X-API-Key", opKey)
		rec := httptest.NewRecorder()
		h.ServeCreate(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for payload %s, got %d: %s", payload, rec.Code, rec.Body.String())
		}
	}
}

func TestSLAPreemptionCRUDLifecycle(t *testing.T) {
	h, store, opKey, viewerKey, otherKey := setupF74Handler(t)

	// Unauth 401
	rec401 := httptest.NewRecorder()
	h.ServeCreate(rec401, httptest.NewRequest(http.MethodPost, f74.EventSource, strings.NewReader(`{}`)))
	if rec401.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec401.Code)
	}

	// Viewer 403
	req403 := httptest.NewRequest(http.MethodPost, f74.EventSource, strings.NewReader(`{}`))
	req403.Header.Set("X-API-Key", viewerKey)
	rec403 := httptest.NewRecorder()
	h.ServeCreate(rec403, req403)
	if rec403.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec403.Code)
	}

	// Create 201 (congested)
	body := `{"pool_name":"interactive-in","sla_target_ms":400,"ewma_alpha":0.5,"recent_p99_samples_ms":[350,390,410],"active_batch_jobs":["job-a","job-b"]}`
	req := httptest.NewRequest(http.MethodPost, f74.EventSource, bytes.NewBufferString(body))
	req.Header.Set("X-API-Key", opKey)
	req.Header.Set("Idempotency-Key", "idem-f74-1")
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var created f74.Record
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if created.Version != 1 || !created.CongestionDetected || created.BatchCgroupCPUWeight != 20 || created.DroppedJobs != 0 {
		t.Fatalf("unexpected created record: %+v", created)
	}

	// Idempotency Replay 200
	reqRep := httptest.NewRequest(http.MethodPost, f74.EventSource, bytes.NewBufferString(body))
	reqRep.Header.Set("X-API-Key", opKey)
	reqRep.Header.Set("Idempotency-Key", "idem-f74-1")
	recRep := httptest.NewRecorder()
	h.ServeCreate(recRep, reqRep)
	if recRep.Code != http.StatusOK || recRep.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected 200 replay, got %d (header=%q)", recRep.Code, recRep.Header().Get("X-Idempotency-Replayed"))
	}

	// Idempotency Conflict 409 (same key, different payload)
	diffBody := `{"pool_name":"interactive-in-v2","sla_target_ms":400,"recent_p99_samples_ms":[100]}`
	reqIdemConflict := httptest.NewRequest(http.MethodPost, f74.EventSource, bytes.NewBufferString(diffBody))
	reqIdemConflict.Header.Set("X-API-Key", opKey)
	reqIdemConflict.Header.Set("Idempotency-Key", "idem-f74-1")
	recIdemConflict := httptest.NewRecorder()
	h.ServeCreate(recIdemConflict, reqIdemConflict)
	if recIdemConflict.Code != http.StatusConflict {
		t.Fatalf("expected 409 idempotency conflict, got %d", recIdemConflict.Code)
	}

	// List 200 (viewer allowed)
	reqList := httptest.NewRequest(http.MethodGet, f74.EventSource, nil)
	reqList.Header.Set("X-API-Key", viewerKey)
	recList := httptest.NewRecorder()
	h.ServeList(recList, reqList)
	if recList.Code != http.StatusOK || !strings.Contains(recList.Body.String(), created.ID) {
		t.Fatalf("expected 200 list containing %s, got %d: %s", created.ID, recList.Code, recList.Body.String())
	}

	// Get 200 (viewer allowed)
	reqGet := httptest.NewRequest(http.MethodGet, f74.EventSource+"/"+created.ID, nil)
	reqGet.Header.Set("X-API-Key", viewerKey)
	recGet := httptest.NewRecorder()
	h.ServeGet(recGet, reqGet, created.ID)
	if recGet.Code != http.StatusOK {
		t.Fatalf("expected 200 get, got %d", recGet.Code)
	}

	// Cross-tenant 404
	reqCross := httptest.NewRequest(http.MethodGet, f74.EventSource+"/"+created.ID, nil)
	reqCross.Header.Set("X-API-Key", otherKey)
	recCross := httptest.NewRecorder()
	h.ServeGet(recCross, reqCross, created.ID)
	if recCross.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant, got %d", recCross.Code)
	}

	// Update 200 (raise SLA target and lower samples -> no longer congested)
	reqUpd := httptest.NewRequest(http.MethodPut, f74.EventSource+"/"+created.ID, strings.NewReader(`{"expected_version":1,"sla_target_ms":800,"recent_p99_samples_ms":[120,140,150]}`))
	reqUpd.Header.Set("X-API-Key", opKey)
	recUpd := httptest.NewRecorder()
	h.ServeUpdate(recUpd, reqUpd, created.ID)
	if recUpd.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d: %s", recUpd.Code, recUpd.Body.String())
	}
	var updated f74.Record
	if err := json.Unmarshal(recUpd.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 || updated.SLATargetMS != 800 || updated.CongestionDetected || updated.BatchCgroupCPUWeight != 100 || len(updated.CheckpointedJobs) != 0 {
		t.Fatalf("unexpected updated record: %+v", updated)
	}

	// Stale Update 409
	reqStale := httptest.NewRequest(http.MethodPut, f74.EventSource+"/"+created.ID, strings.NewReader(`{"expected_version":1,"sla_target_ms":500}`))
	reqStale.Header.Set("X-API-Key", opKey)
	recStale := httptest.NewRecorder()
	h.ServeUpdate(recStale, reqStale, created.ID)
	if recStale.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale version conflict, got %d", recStale.Code)
	}

	// Delete 200 + immutable usage ledger
	before, _ := store.TotalUsage(context.Background(), "tenant-a", f74.FeatureID)
	reqDel := httptest.NewRequest(http.MethodDelete, f74.EventSource+"/"+created.ID, nil)
	reqDel.Header.Set("X-API-Key", opKey)
	recDel := httptest.NewRecorder()
	h.ServeDelete(recDel, reqDel, created.ID)
	if recDel.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", recDel.Code)
	}
	after, _ := store.TotalUsage(context.Background(), "tenant-a", f74.FeatureID)
	if after != before || after < 3 {
		t.Fatalf("usage ledger must remain immutable: before=%d after=%d", before, after)
	}

	// Deleted record returns 404
	reqAfterDel := httptest.NewRequest(http.MethodGet, f74.EventSource+"/"+created.ID, nil)
	reqAfterDel.Header.Set("X-API-Key", opKey)
	recAfterDel := httptest.NewRecorder()
	h.ServeGet(recAfterDel, reqAfterDel, created.ID)
	if recAfterDel.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", recAfterDel.Code)
	}
}
