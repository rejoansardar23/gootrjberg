package f58_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f58"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF58Handler(t *testing.T) (*f58.Handler, *db.DurableStore, string, string, string) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f58.json"), nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	secret := []byte("f58-test-signing-secret-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	opKey := "f58-op-key-tenant-a"
	viewerKey := "f58-viewer-key-tenant-a"
	otherKey := "f58-op-key-tenant-b"
	for _, k := range []db.APIKeyRecord{
		{ID: "k1", TenantID: "tenant-a", ActorID: "op-a", LookupHash: db.HashAPIKey(opKey), Roles: []string{"operator"}},
		{ID: "k2", TenantID: "tenant-a", ActorID: "view-a", LookupHash: db.HashAPIKey(viewerKey), Roles: []string{"viewer"}},
		{ID: "k3", TenantID: "tenant-b", ActorID: "op-b", LookupHash: db.HashAPIKey(otherKey), Roles: []string{"operator"}},
	} {
		if err := store.UpsertAPIKey(context.Background(), k); err != nil {
			t.Fatalf("seed key: %v", err)
		}
	}
	h := f58.NewHandler(store, guard, prodruntime.NewTenantResilience(100, 200), prodruntime.NewEventRing())
	return h, store, opKey, viewerKey, otherKey
}

func TestInkOptimizerLifecycleAndGhostscriptMeasurement(t *testing.T) {
	h, store, opKey, viewerKey, otherKey := setupF58Handler(t)

	// Unauthenticated 401
	req401 := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/ink-optimizer", strings.NewReader(`{}`))
	rec401 := httptest.NewRecorder()
	h.ServeCreate(rec401, req401)
	if rec401.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec401.Code)
	}

	// Viewer 403
	req403 := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/ink-optimizer", strings.NewReader(`{}`))
	req403.Header.Set("X-API-Key", viewerKey)
	rec403 := httptest.NewRecorder()
	h.ServeCreate(rec403, req403)
	if rec403.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec403.Code)
	}

	// Invalid eco_mode 400
	req400 := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/ink-optimizer", strings.NewReader(`{"document_ref":"doc-1","pages":["p1"],"eco_mode":"invalid"}`))
	req400.Header.Set("X-API-Key", opKey)
	rec400 := httptest.NewRecorder()
	h.ServeCreate(rec400, req400)
	if rec400.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec400.Code)
	}

	// Create 201 with real Ghostscript inkcov
	body := `{"document_ref":"brochure-2026","pages":["Dense brochure text line 1","Dense brochure text line 2"],"max_tac_percent":300,"eco_mode":"standard"}`
	reqCreate := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/ink-optimizer", bytes.NewBufferString(body))
	reqCreate.Header.Set("X-API-Key", opKey)
	reqCreate.Header.Set("Idempotency-Key", "idem-f58-1")
	recCreate := httptest.NewRecorder()
	h.ServeCreate(recCreate, reqCreate)
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", recCreate.Code, recCreate.Body.String())
	}
	var created f58.Record
	if err := json.Unmarshal(recCreate.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !created.QPDFVerified || created.OptimizedPDFBytes == 0 || len(created.PageCoverage) != 2 || created.EstimatedSavingsPct <= 0 {
		t.Fatalf("unexpected ink optimization record: %+v", created)
	}

	// Idempotency replay 200
	reqReplay := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/ink-optimizer", bytes.NewBufferString(body))
	reqReplay.Header.Set("X-API-Key", opKey)
	reqReplay.Header.Set("Idempotency-Key", "idem-f58-1")
	recReplay := httptest.NewRecorder()
	h.ServeCreate(recReplay, reqReplay)
	if recReplay.Code != http.StatusOK || recReplay.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected 200 replay, got %d", recReplay.Code)
	}

	// Download artifact 200
	reqDL := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/ink-optimizer/item/"+created.ID+"?download=true", nil)
	reqDL.Header.Set("X-API-Key", viewerKey)
	recDL := httptest.NewRecorder()
	h.ServeGet(recDL, reqDL, created.ID)
	if recDL.Code != http.StatusOK {
		t.Fatalf("expected 200 download, got %d: %s", recDL.Code, recDL.Body.String())
	}
	if ct := recDL.Header().Get("Content-Type"); ct != "application/pdf" {
		t.Fatalf("expected Content-Type application/pdf, got %q", ct)
	}
	if recDL.Header().Get("X-Artifact-SHA256") == "" {
		t.Fatalf("expected X-Artifact-SHA256 header")
	}
	if !bytes.HasPrefix(recDL.Body.Bytes(), []byte("%PDF-")) {
		t.Fatalf("expected downloaded artifact to start with %%PDF-")
	}

	// Cross-tenant isolation 404
	reqCross := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/ink-optimizer/item/"+created.ID, nil)
	reqCross.Header.Set("X-API-Key", otherKey)
	recCross := httptest.NewRecorder()
	h.ServeGet(recCross, reqCross, created.ID)
	if recCross.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant, got %d", recCross.Code)
	}

	// Update 200 + Stale Version 409
	reqUpd := httptest.NewRequest(http.MethodPut, "/api/v2/gootrjberg/ink-optimizer/update/"+created.ID, strings.NewReader(`{"expected_version":1,"eco_mode":"aggressive"}`))
	reqUpd.Header.Set("X-API-Key", opKey)
	recUpd := httptest.NewRecorder()
	h.ServeUpdate(recUpd, reqUpd, created.ID)
	if recUpd.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d: %s", recUpd.Code, recUpd.Body.String())
	}
	var updated f58.Record
	_ = json.Unmarshal(recUpd.Body.Bytes(), &updated)
	if updated.EcoMode != "aggressive" || updated.EstimatedSavingsPct < created.EstimatedSavingsPct {
		t.Fatalf("expected aggressive mode higher savings: before=%.2f after=%.2f", created.EstimatedSavingsPct, updated.EstimatedSavingsPct)
	}

	reqStale := httptest.NewRequest(http.MethodPut, "/api/v2/gootrjberg/ink-optimizer/update/"+created.ID, strings.NewReader(`{"expected_version":1,"eco_mode":"off"}`))
	reqStale.Header.Set("X-API-Key", opKey)
	recStale := httptest.NewRecorder()
	h.ServeUpdate(recStale, reqStale, created.ID)
	if recStale.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale version, got %d", recStale.Code)
	}

	// Delete 200 + immutable usage ledger
	usageBefore, _ := store.TotalUsage(context.Background(), "tenant-a", f58.FeatureID)
	reqDel := httptest.NewRequest(http.MethodDelete, "/api/v2/gootrjberg/ink-optimizer/delete/"+created.ID, nil)
	reqDel.Header.Set("X-API-Key", opKey)
	recDel := httptest.NewRecorder()
	h.ServeDelete(recDel, reqDel, created.ID)
	if recDel.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", recDel.Code)
	}
	usageAfter, _ := store.TotalUsage(context.Background(), "tenant-a", f58.FeatureID)
	if usageAfter != usageBefore || usageAfter < 2 {
		t.Fatalf("usage ledger must remain immutable: before=%d after=%d", usageBefore, usageAfter)
	}
}
