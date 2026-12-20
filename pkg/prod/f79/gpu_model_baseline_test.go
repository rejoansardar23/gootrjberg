package f79_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f79"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF79(t *testing.T) (*f79.Handler, *db.DurableStore, string, string, string) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "state.json"), nil)
	if err != nil {
		t.Fatalf("open durable store: %v", err)
	}
	secret := []byte("test-gootrjberg-signing-secret-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	opKey := "f79-op-key-1"
	viewerKey := "f79-viewer-key-1"
	otherKey := "f79-other-tenant-key"
	ctx := context.Background()
	for _, rec := range []db.APIKeyRecord{
		{ID: "k1", TenantID: "tenant-a", ActorID: "act-op", LookupHash: db.HashAPIKey(opKey), Roles: []string{"operator"}},
		{ID: "k2", TenantID: "tenant-a", ActorID: "act-view", LookupHash: db.HashAPIKey(viewerKey), Roles: []string{"viewer"}},
		{ID: "k3", TenantID: "tenant-b", ActorID: "act-other", LookupHash: db.HashAPIKey(otherKey), Roles: []string{"operator"}},
	} {
		if err := store.UpsertAPIKey(ctx, rec); err != nil {
			t.Fatalf("upsert key: %v", err)
		}
	}
	h := f79.NewHandler(store, guard, prodruntime.NewTenantResilience(50, 100), prodruntime.NewEventRing())
	return h, store, opKey, viewerKey, otherKey
}

func TestF79GPUBaselineFullLifecycleAndRealPDFDownload(t *testing.T) {
	h, store, opKey, viewerKey, otherKey := setupF79(t)

	// 1. Unauthenticated -> 401
	req := httptest.NewRequest(http.MethodPost, f79.DedicatedPath, strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthenticated, got %d", rec.Code)
	}

	// 2. Viewer role on POST -> 403
	req = httptest.NewRequest(http.MethodPost, f79.DedicatedPath, strings.NewReader(`{"workload_name":"qa","model_id":"granite-docling-v2-500m"}`))
	req.Header.Set("X-API-Key", viewerKey)
	rec = httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for viewer role, got %d", rec.Code)
	}

	// 3. Blocked restricted license model (Marker/Surya/MinerU) -> 400
	req = httptest.NewRequest(http.MethodPost, f79.DedicatedPath, strings.NewReader(`{"workload_name":"bad","model_id":"marker-v2-surya"}`))
	req.Header.Set("X-API-Key", opKey)
	rec = httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for blocked OpenRAIL-M model, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. Create with Idempotency-Key -> 201 + real PDF artifact
	body := `{"workload_name":"invoice-qa","model_id":"granite-docling-v2-2b","training_method":"qlora","combination_tier":"balanced","monthly_pdfs":25000,"pages_per_pdf":5,"enterprise_price_per_1k_usd":10.0,"portfolio_budget_usd":25000}`
	req = httptest.NewRequest(http.MethodPost, f79.DedicatedPath, strings.NewReader(body))
	req.Header.Set("X-API-Key", opKey)
	req.Header.Set("Idempotency-Key", "idem-f79-1")
	rec = httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var created f79.GPUBaselineRecord
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if !created.PDFValid || created.ArtifactBytes <= 0 || created.GrossMarginPct <= 80 {
		t.Fatalf("unexpected created record: %+v", created)
	}

	// 5. Idempotency replay -> 200
	req = httptest.NewRequest(http.MethodPost, f79.DedicatedPath, strings.NewReader(body))
	req.Header.Set("X-API-Key", opKey)
	req.Header.Set("Idempotency-Key", "idem-f79-1")
	rec = httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected 200 idempotent replay, got %d", rec.Code)
	}

	// 6. Real binary PDF download via ?download=true
	req = httptest.NewRequest(http.MethodGet, f79.DedicatedPath+"?id="+created.ID+"&download=true", nil)
	req.Header.Set("X-API-Key", viewerKey)
	rec = httptest.NewRecorder()
	h.ServeGet(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "application/pdf") {
		t.Fatalf("expected 200 application/pdf download, got %d (%s)", rec.Code, rec.Header().Get("Content-Type"))
	}
	if !bytes.HasPrefix(rec.Body.Bytes(), []byte("%PDF-")) || rec.Header().Get("X-Artifact-SHA256") == "" {
		t.Fatalf("expected real %%PDF- bytes and SHA-256 header")
	}

	// 7. Cross-tenant isolation -> 404
	req = httptest.NewRequest(http.MethodGet, f79.DedicatedPath+"?id="+created.ID, nil)
	req.Header.Set("X-API-Key", otherKey)
	rec = httptest.NewRecorder()
	h.ServeGet(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for cross-tenant read, got %d", rec.Code)
	}

	// 8. Optimistic locking update & conflict
	upd := `{"id":"` + created.ID + `","expected_version":1,"combination_tier":"max_quality","monthly_pdfs":50000,"enterprise_price_per_1k_usd":12.0}`
	req = httptest.NewRequest(http.MethodPut, f79.DedicatedPath, strings.NewReader(upd))
	req.Header.Set("X-API-Key", opKey)
	rec = httptest.NewRecorder()
	h.ServeUpdate(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d: %s", rec.Code, rec.Body.String())
	}
	// Stale version -> 409
	req = httptest.NewRequest(http.MethodPut, f79.DedicatedPath, strings.NewReader(upd))
	req.Header.Set("X-API-Key", opKey)
	rec = httptest.NewRecorder()
	h.ServeUpdate(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on stale version, got %d", rec.Code)
	}

	// 9. SSE events
	req = httptest.NewRequest(http.MethodGet, f79.DedicatedPath+"/events", nil)
	req.Header.Set("X-API-Key", viewerKey)
	rec = httptest.NewRecorder()
	h.ServeEvents(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "io.gootrjberg.f79.gpu_baseline.created") {
		t.Fatalf("expected SSE CloudEvent, got %d: %s", rec.Code, rec.Body.String())
	}

	// 10. Soft delete must NOT refund usage ledger
	req = httptest.NewRequest(http.MethodDelete, f79.DedicatedPath+"?id="+created.ID, nil)
	req.Header.Set("X-API-Key", opKey)
	rec = httptest.NewRecorder()
	h.ServeDelete(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", rec.Code)
	}
	units, _ := store.TotalUsage(context.Background(), "tenant-a", f79.FeatureID)
	if units != 1 {
		t.Fatalf("expected immutable usage=1 after delete, got %d", units)
	}
}
