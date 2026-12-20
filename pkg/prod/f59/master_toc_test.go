package f59_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f59"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF59Handler(t *testing.T) (*f59.Handler, *db.DurableStore, string, string, string) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f59.json"), nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	secret := []byte("f59-test-signing-secret-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	opKey, viewerKey, otherKey := "f59-op-a", "f59-view-a", "f59-op-b"
	for _, k := range []db.APIKeyRecord{
		{ID: "k1", TenantID: "tenant-a", ActorID: "op-a", LookupHash: db.HashAPIKey(opKey), Roles: []string{"operator"}},
		{ID: "k2", TenantID: "tenant-a", ActorID: "view-a", LookupHash: db.HashAPIKey(viewerKey), Roles: []string{"viewer"}},
		{ID: "k3", TenantID: "tenant-b", ActorID: "op-b", LookupHash: db.HashAPIKey(otherKey), Roles: []string{"operator"}},
	} {
		if err := store.UpsertAPIKey(context.Background(), k); err != nil {
			t.Fatalf("seed key: %v", err)
		}
	}
	h := f59.NewHandler(store, guard, prodruntime.NewTenantResilience(100, 200), prodruntime.NewEventRing())
	return h, store, opKey, viewerKey, otherKey
}

func TestMasterTOCBinderLifecycle(t *testing.T) {
	h, store, opKey, viewerKey, otherKey := setupF59Handler(t)

	// Unauth 401
	rec401 := httptest.NewRecorder()
	h.ServeCreate(rec401, httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/master-toc", strings.NewReader(`{}`)))
	if rec401.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec401.Code)
	}

	// Viewer 403
	req403 := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/master-toc", strings.NewReader(`{}`))
	req403.Header.Set("X-API-Key", viewerKey)
	rec403 := httptest.NewRecorder()
	h.ServeCreate(rec403, req403)
	if rec403.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec403.Code)
	}

	// Create 201
	body := `{"binder_title":"M&A Board Packet","documents":[{"title":"Executive Memo","source_format":"html","pages":2,"content":"Board summary"},{"title":"Financial Model","source_format":"xlsx","pages":3,"content":"Forecast"}]}`
	req := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/master-toc", bytes.NewBufferString(body))
	req.Header.Set("X-API-Key", opKey)
	req.Header.Set("Idempotency-Key", "idem-f59-1")
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var created f59.Record
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !created.QPDFVerified || created.TotalPages != 6 || len(created.TOCEntries) != 2 || created.TOCEntries[0].StartPage != 2 || created.TOCEntries[1].StartPage != 4 {
		t.Fatalf("unexpected binder TOC: %+v", created)
	}

	// Replay 200
	reqRep := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/master-toc", bytes.NewBufferString(body))
	reqRep.Header.Set("X-API-Key", opKey)
	reqRep.Header.Set("Idempotency-Key", "idem-f59-1")
	recRep := httptest.NewRecorder()
	h.ServeCreate(recRep, reqRep)
	if recRep.Code != http.StatusOK || recRep.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected 200 replay, got %d", recRep.Code)
	}

	// Download artifact 200 with real /Subtype /Link and /Type /Outlines
	reqDL := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/master-toc/item/"+created.ID+"?download=true", nil)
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
	dlBytes := recDL.Body.Bytes()
	if !bytes.HasPrefix(dlBytes, []byte("%PDF-")) {
		t.Fatalf("expected downloaded artifact to start with %%PDF-")
	}
	if !bytes.Contains(dlBytes, []byte("/Subtype /Link")) || !bytes.Contains(dlBytes, []byte("/Type /Outlines")) {
		t.Fatalf("expected downloaded PDF to contain /Subtype /Link and /Type /Outlines")
	}

	// Cross-tenant 404
	reqCross := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/master-toc/item/"+created.ID, nil)
	reqCross.Header.Set("X-API-Key", otherKey)
	recCross := httptest.NewRecorder()
	h.ServeGet(recCross, reqCross, created.ID)
	if recCross.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", recCross.Code)
	}

	// SSE 200
	reqSSE := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/master-toc/events/"+created.ID, nil)
	reqSSE.Header.Set("X-API-Key", viewerKey)
	recSSE := httptest.NewRecorder()
	h.ServeEvents(recSSE, reqSSE, created.ID)
	if recSSE.Code != http.StatusOK || !strings.Contains(recSSE.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("expected 200 SSE, got %d", recSSE.Code)
	}

	// Update 200 + stale 409
	reqUpd := httptest.NewRequest(http.MethodPut, "/api/v2/gootrjberg/master-toc/update/"+created.ID, strings.NewReader(`{"expected_version":1,"binder_title":"Final Board Packet"}`))
	reqUpd.Header.Set("X-API-Key", opKey)
	recUpd := httptest.NewRecorder()
	h.ServeUpdate(recUpd, reqUpd, created.ID)
	if recUpd.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d", recUpd.Code)
	}
	reqStale := httptest.NewRequest(http.MethodPut, "/api/v2/gootrjberg/master-toc/update/"+created.ID, strings.NewReader(`{"expected_version":1,"binder_title":"Stale"}`))
	reqStale.Header.Set("X-API-Key", opKey)
	recStale := httptest.NewRecorder()
	h.ServeUpdate(recStale, reqStale, created.ID)
	if recStale.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale, got %d", recStale.Code)
	}

	// Delete 200 + immutable usage ledger
	before, _ := store.TotalUsage(context.Background(), "tenant-a", f59.FeatureID)
	reqDel := httptest.NewRequest(http.MethodDelete, "/api/v2/gootrjberg/master-toc/delete/"+created.ID, nil)
	reqDel.Header.Set("X-API-Key", opKey)
	recDel := httptest.NewRecorder()
	h.ServeDelete(recDel, reqDel, created.ID)
	if recDel.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", recDel.Code)
	}
	after, _ := store.TotalUsage(context.Background(), "tenant-a", f59.FeatureID)
	if after != before || after < 6 {
		t.Fatalf("usage ledger must remain immutable: before=%d after=%d", before, after)
	}
}
