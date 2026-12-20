package f68_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f68"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF68Handler(t *testing.T) (*f68.Handler, *db.DurableStore, string, string, string) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f68.json"), nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	guard, err := auth.NewGuard(store, []byte("f68-test-signing-secret-at-least-32-bytes"))
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	opKey, viewerKey, otherKey := "f68-op-a", "f68-view-a", "f68-op-b"
	for _, k := range []db.APIKeyRecord{
		{ID: "k1", TenantID: "tenant-a", ActorID: "op-a", LookupHash: db.HashAPIKey(opKey), Roles: []string{"operator"}},
		{ID: "k2", TenantID: "tenant-a", ActorID: "view-a", LookupHash: db.HashAPIKey(viewerKey), Roles: []string{"viewer"}},
		{ID: "k3", TenantID: "tenant-b", ActorID: "op-b", LookupHash: db.HashAPIKey(otherKey), Roles: []string{"operator"}},
	} {
		if err := store.UpsertAPIKey(context.Background(), k); err != nil {
			t.Fatalf("seed key: %v", err)
		}
	}
	return f68.NewHandler(store, guard, prodruntime.NewTenantResilience(100, 200), prodruntime.NewEventRing()), store, opKey, viewerKey, otherKey
}

func TestCanaryShadowDiffAutoHaltAndSSE(t *testing.T) {
	h, store, opKey, viewerKey, otherKey := setupF68Handler(t)

	// Clean match -> PromoteEligible=true
	body := `{"engine_name":"chromium","baseline_version":"131.0","canary_version":"132.0","mirror_percent":1.0,"max_drift_pct":0.2,"baseline_lines":["Invoice #1","Total 100"],"canary_lines":["Invoice #1","Total 100"]}`
	req := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/canary-shadow-diff", bytes.NewBufferString(body))
	req.Header.Set("X-API-Key", opKey)
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var created f68.Record
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !created.PromoteEligible || created.AutoHalted || created.SSIMScore != 1.0 {
		t.Fatalf("expected clean canary promotion: %+v", created)
	}

	// Update introduces regression -> AutoHalted=true
	reqUpd := httptest.NewRequest(http.MethodPut, "/api/v2/gootrjberg/canary-shadow-diff/update/"+created.ID, strings.NewReader(`{"expected_version":1,"canary_lines":["Invoice #1","Total 999"]}`))
	reqUpd.Header.Set("X-API-Key", opKey)
	recUpd := httptest.NewRecorder()
	h.ServeUpdate(recUpd, reqUpd, created.ID)
	if recUpd.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d", recUpd.Code)
	}
	var updated f68.Record
	_ = json.Unmarshal(recUpd.Body.Bytes(), &updated)
	if !updated.AutoHalted || updated.PromoteEligible || updated.MismatchLines != 1 {
		t.Fatalf("expected auto-halt on visual drift: %+v", updated)
	}

	// SSE 200
	reqSSE := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/canary-shadow-diff/events/"+created.ID, nil)
	reqSSE.Header.Set("X-API-Key", viewerKey)
	recSSE := httptest.NewRecorder()
	h.ServeEvents(recSSE, reqSSE, created.ID)
	if recSSE.Code != http.StatusOK || !strings.Contains(recSSE.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("expected 200 SSE, got %d", recSSE.Code)
	}

	// Cross-tenant 404
	reqCross := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/canary-shadow-diff/item/"+created.ID, nil)
	reqCross.Header.Set("X-API-Key", otherKey)
	recCross := httptest.NewRecorder()
	h.ServeGet(recCross, reqCross, created.ID)
	if recCross.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", recCross.Code)
	}

	// Delete 200 + immutable ledger
	before, _ := store.TotalUsage(context.Background(), "tenant-a", f68.FeatureID)
	reqDel := httptest.NewRequest(http.MethodDelete, "/api/v2/gootrjberg/canary-shadow-diff/delete/"+created.ID, nil)
	reqDel.Header.Set("X-API-Key", opKey)
	recDel := httptest.NewRecorder()
	h.ServeDelete(recDel, reqDel, created.ID)
	if recDel.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", recDel.Code)
	}
	after, _ := store.TotalUsage(context.Background(), "tenant-a", f68.FeatureID)
	if after != before || after < 1 {
		t.Fatalf("usage ledger must remain immutable: before=%d after=%d", before, after)
	}
}
