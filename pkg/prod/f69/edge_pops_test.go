package f69_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f69"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF69Handler(t *testing.T) (*f69.Handler, *db.DurableStore, string, string, string) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f69.json"), nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	secret := []byte("f69-test-signing-secret-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	opKey, viewerKey, otherKey := "f69-op-a", "f69-view-a", "f69-op-b"
	for _, k := range []db.APIKeyRecord{
		{ID: "k1", TenantID: "tenant-a", ActorID: "op-a", LookupHash: db.HashAPIKey(opKey), Roles: []string{"operator"}},
		{ID: "k2", TenantID: "tenant-a", ActorID: "view-a", LookupHash: db.HashAPIKey(viewerKey), Roles: []string{"viewer"}},
		{ID: "k3", TenantID: "tenant-b", ActorID: "op-b", LookupHash: db.HashAPIKey(otherKey), Roles: []string{"operator"}},
	} {
		if err := store.UpsertAPIKey(context.Background(), k); err != nil {
			t.Fatalf("seed key: %v", err)
		}
	}
	h := f69.NewHandler(store, guard, prodruntime.NewTenantResilience(100, 200), prodruntime.NewEventRing())
	return h, store, opKey, viewerKey, otherKey
}

func TestEdgePoPsRegionRouting(t *testing.T) {
	h, _, opKey, _, _ := setupF69Handler(t)

	cases := []struct {
		name          string
		body          string
		headerRegion  string
		wantRegion    string
		wantCluster   string
		wantPop       string
		wantBucket    string
		wantBaseRTTMS float64
	}{
		{
			name:          "IN explicit",
			body:          `{"service_name":"pdf-render","data_region":"IN","residency_strict":true,"cached_assets":["logo.png","font.woff2"],"client_lat":19.07,"client_lon":72.87}`,
			wantRegion:    "IN",
			wantCluster:   "ap-south-1",
			wantPop:       "pop-bom-01",
			wantBucket:    "s3://gootrjberg-edge-in/cache",
			wantBaseRTTMS: 15,
		},
		{
			name:          "EU explicit",
			body:          `{"service_name":"pdf-render","data_region":"EU","cached_assets":["font.woff2","logo.png"]}`,
			wantRegion:    "EU",
			wantCluster:   "eu-central-1",
			wantPop:       "pop-fra-01",
			wantBucket:    "s3://gootrjberg-edge-eu/cache",
			wantBaseRTTMS: 18,
		},
		{
			name:          "US default",
			body:          `{"service_name":"pdf-render","cached_assets":["brand.svg"]}`,
			wantRegion:    "US",
			wantCluster:   "us-east-1",
			wantPop:       "pop-iad-01",
			wantBucket:    "s3://gootrjberg-edge-us/cache",
			wantBaseRTTMS: 22,
		},
		{
			name:          "APAC via header",
			body:          `{"service_name":"pdf-render","cached_assets":["brand.svg"]}`,
			headerRegion:  "APAC",
			wantRegion:    "APAC",
			wantCluster:   "ap-southeast-1",
			wantPop:       "pop-sin-01",
			wantBucket:    "s3://gootrjberg-edge-apac/cache",
			wantBaseRTTMS: 24,
		},
	}

	digests := map[string]string{}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, f69.EventSource, bytes.NewBufferString(tc.body))
			req.Header.Set("X-API-Key", opKey)
			if tc.headerRegion != "" {
				req.Header.Set("X-Data-Region", tc.headerRegion)
			}
			rec := httptest.NewRecorder()
			h.ServeCreate(rec, req)
			if rec.Code != http.StatusCreated {
				t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
			}
			if rec.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("expected Cache-Control: no-store, got %q", rec.Header().Get("Cache-Control"))
			}
			var got f69.Record
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if got.DataRegion != tc.wantRegion || got.ClusterRegion != tc.wantCluster || got.AssignedPoP != tc.wantPop || got.CacheBucket != tc.wantBucket {
				t.Fatalf("unexpected routing: %+v", got)
			}
			if got.CrossRegionLeaks != 0 {
				t.Fatalf("expected 0 cross_region_leaks, got %d", got.CrossRegionLeaks)
			}
			if got.EstimatedRTTMS >= 60 || got.EstimatedRTTMS < tc.wantBaseRTTMS {
				t.Fatalf("unexpected estimated_rtt_ms: %v (base %v)", got.EstimatedRTTMS, tc.wantBaseRTTMS)
			}
			if got.CacheDigestSHA256 == "" {
				t.Fatalf("expected non-empty cache_digest_sha256")
			}
			digests[tc.name] = got.CacheDigestSHA256
		})
	}

	if digests["IN explicit"] != digests["EU explicit"] {
		t.Fatalf("expected deterministic cache digest independent of asset order: IN=%s EU=%s", digests["IN explicit"], digests["EU explicit"])
	}
}

func TestEdgePoPsResidencyConflictAndValidation(t *testing.T) {
	h, _, opKey, _, _ := setupF69Handler(t)

	// Header vs body conflict -> 400 RESIDENCY_CONFLICT
	reqConflict := httptest.NewRequest(http.MethodPost, f69.EventSource, strings.NewReader(`{"service_name":"pdf-render","data_region":"IN"}`))
	reqConflict.Header.Set("X-API-Key", opKey)
	reqConflict.Header.Set("X-Data-Region", "EU")
	recConflict := httptest.NewRecorder()
	h.ServeCreate(recConflict, reqConflict)
	if recConflict.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 conflict, got %d: %s", recConflict.Code, recConflict.Body.String())
	}
	if !strings.Contains(recConflict.Body.String(), "RESIDENCY_CONFLICT") {
		t.Fatalf("expected RESIDENCY_CONFLICT code, got %s", recConflict.Body.String())
	}

	// Unsupported region -> 400
	reqInvalid := httptest.NewRequest(http.MethodPost, f69.EventSource, strings.NewReader(`{"service_name":"pdf-render","data_region":"MARS"}`))
	reqInvalid.Header.Set("X-API-Key", opKey)
	recInvalid := httptest.NewRecorder()
	h.ServeCreate(recInvalid, reqInvalid)
	if recInvalid.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid region, got %d", recInvalid.Code)
	}
}

func TestEdgePoPsCRUDLifecycle(t *testing.T) {
	h, store, opKey, viewerKey, otherKey := setupF69Handler(t)

	// Unauth 401
	rec401 := httptest.NewRecorder()
	h.ServeCreate(rec401, httptest.NewRequest(http.MethodPost, f69.EventSource, strings.NewReader(`{}`)))
	if rec401.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec401.Code)
	}

	// Viewer 403
	req403 := httptest.NewRequest(http.MethodPost, f69.EventSource, strings.NewReader(`{}`))
	req403.Header.Set("X-API-Key", viewerKey)
	rec403 := httptest.NewRecorder()
	h.ServeCreate(rec403, req403)
	if rec403.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec403.Code)
	}

	// Create 201
	body := `{"service_name":"invoice-edge","data_region":"IN","residency_strict":true,"cached_assets":["fonts/inter.woff2","logos/acme.svg"],"client_lat":28.6139,"client_lon":77.2090}`
	req := httptest.NewRequest(http.MethodPost, f69.EventSource, bytes.NewBufferString(body))
	req.Header.Set("X-API-Key", opKey)
	req.Header.Set("X-Data-Region", "IN")
	req.Header.Set("Idempotency-Key", "idem-f69-1")
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var created f69.Record
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if created.Version != 1 || created.AssignedPoP != "pop-bom-01" || created.CrossRegionLeaks != 0 || created.EstimatedRTTMS >= 60 {
		t.Fatalf("unexpected created record: %+v", created)
	}

	// Idempotency Replay 200
	reqRep := httptest.NewRequest(http.MethodPost, f69.EventSource, bytes.NewBufferString(body))
	reqRep.Header.Set("X-API-Key", opKey)
	reqRep.Header.Set("X-Data-Region", "IN")
	reqRep.Header.Set("Idempotency-Key", "idem-f69-1")
	recRep := httptest.NewRecorder()
	h.ServeCreate(recRep, reqRep)
	if recRep.Code != http.StatusOK || recRep.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected 200 replay, got %d (header=%q)", recRep.Code, recRep.Header().Get("X-Idempotency-Replayed"))
	}

	// Idempotency Conflict 409 (same key, different payload)
	diffBody := `{"service_name":"invoice-edge-v2","data_region":"IN","cached_assets":["logos/acme.svg"]}`
	reqIdemConflict := httptest.NewRequest(http.MethodPost, f69.EventSource, bytes.NewBufferString(diffBody))
	reqIdemConflict.Header.Set("X-API-Key", opKey)
	reqIdemConflict.Header.Set("Idempotency-Key", "idem-f69-1")
	recIdemConflict := httptest.NewRecorder()
	h.ServeCreate(recIdemConflict, reqIdemConflict)
	if recIdemConflict.Code != http.StatusConflict {
		t.Fatalf("expected 409 idempotency conflict, got %d", recIdemConflict.Code)
	}

	// List 200 (viewer allowed)
	reqList := httptest.NewRequest(http.MethodGet, f69.EventSource, nil)
	reqList.Header.Set("X-API-Key", viewerKey)
	recList := httptest.NewRecorder()
	h.ServeList(recList, reqList)
	if recList.Code != http.StatusOK || !strings.Contains(recList.Body.String(), created.ID) {
		t.Fatalf("expected 200 list containing %s, got %d: %s", created.ID, recList.Code, recList.Body.String())
	}

	// Get 200 (viewer allowed)
	reqGet := httptest.NewRequest(http.MethodGet, f69.EventSource+"/"+created.ID, nil)
	reqGet.Header.Set("X-API-Key", viewerKey)
	recGet := httptest.NewRecorder()
	h.ServeGet(recGet, reqGet, created.ID)
	if recGet.Code != http.StatusOK {
		t.Fatalf("expected 200 get, got %d", recGet.Code)
	}

	// Cross-tenant 404
	reqCross := httptest.NewRequest(http.MethodGet, f69.EventSource+"/"+created.ID, nil)
	reqCross.Header.Set("X-API-Key", otherKey)
	recCross := httptest.NewRecorder()
	h.ServeGet(recCross, reqCross, created.ID)
	if recCross.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant, got %d", recCross.Code)
	}

	// Update 200
	reqUpd := httptest.NewRequest(http.MethodPut, f69.EventSource+"/"+created.ID, strings.NewReader(`{"expected_version":1,"residency_strict":false,"cached_assets":["fonts/inter.woff2","logos/acme.svg","themes/dark.css"]}`))
	reqUpd.Header.Set("X-API-Key", opKey)
	recUpd := httptest.NewRecorder()
	h.ServeUpdate(recUpd, reqUpd, created.ID)
	if recUpd.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d: %s", recUpd.Code, recUpd.Body.String())
	}
	var updated f69.Record
	if err := json.Unmarshal(recUpd.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 || updated.ResidencyStrict || updated.CacheDigestSHA256 == created.CacheDigestSHA256 {
		t.Fatalf("unexpected updated record: %+v", updated)
	}

	// Stale Update 409
	reqStale := httptest.NewRequest(http.MethodPut, f69.EventSource+"/"+created.ID, strings.NewReader(`{"expected_version":1,"residency_strict":true}`))
	reqStale.Header.Set("X-API-Key", opKey)
	recStale := httptest.NewRecorder()
	h.ServeUpdate(recStale, reqStale, created.ID)
	if recStale.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale version conflict, got %d", recStale.Code)
	}

	// Delete 200 + immutable usage ledger
	before, _ := store.TotalUsage(context.Background(), "tenant-a", f69.FeatureID)
	reqDel := httptest.NewRequest(http.MethodDelete, f69.EventSource+"/"+created.ID, nil)
	reqDel.Header.Set("X-API-Key", opKey)
	recDel := httptest.NewRecorder()
	h.ServeDelete(recDel, reqDel, created.ID)
	if recDel.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", recDel.Code)
	}
	after, _ := store.TotalUsage(context.Background(), "tenant-a", f69.FeatureID)
	if after != before || after < 2 {
		t.Fatalf("usage ledger must remain immutable: before=%d after=%d", before, after)
	}

	// Deleted record returns 404
	reqAfterDel := httptest.NewRequest(http.MethodGet, f69.EventSource+"/"+created.ID, nil)
	reqAfterDel.Header.Set("X-API-Key", opKey)
	recAfterDel := httptest.NewRecorder()
	h.ServeGet(recAfterDel, reqAfterDel, created.ID)
	if recAfterDel.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", recAfterDel.Code)
	}
}
