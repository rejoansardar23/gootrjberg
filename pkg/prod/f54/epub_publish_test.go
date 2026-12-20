package f54_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f54"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF54Handler(t *testing.T) (*f54.Handler, *db.DurableStore, string, string, string) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f54.json"), nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	secret := []byte("f54-test-signing-secret-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	opKey := "f54-op-key-tenant-a"
	viewerKey := "f54-viewer-key-tenant-a"
	otherKey := "f54-op-key-tenant-b"
	for _, k := range []db.APIKeyRecord{
		{ID: "k1", TenantID: "tenant-a", ActorID: "op-a", LookupHash: db.HashAPIKey(opKey), Roles: []string{"operator"}},
		{ID: "k2", TenantID: "tenant-a", ActorID: "view-a", LookupHash: db.HashAPIKey(viewerKey), Roles: []string{"viewer"}},
		{ID: "k3", TenantID: "tenant-b", ActorID: "op-b", LookupHash: db.HashAPIKey(otherKey), Roles: []string{"operator"}},
	} {
		if err := store.UpsertAPIKey(context.Background(), k); err != nil {
			t.Fatalf("seed key: %v", err)
		}
	}
	h := f54.NewHandler(store, guard, prodruntime.NewTenantResilience(100, 200), prodruntime.NewEventRing())
	return h, store, opKey, viewerKey, otherKey
}

func TestBuildEPUB3StructureAndDualOutputLifecycle(t *testing.T) {
	// Direct EPUB 3 ZIP structure verification
	epubBytes, entries, err := f54.BuildEPUB3("book-1", "Signet Manual", "Signet Press", "en", "reflowable", []f54.Chapter{
		{Title: "Intro", Body: "Dual output content."},
	}, time.Now().UTC())
	if err != nil {
		t.Fatalf("BuildEPUB3: %v", err)
	}
	if !f54.VerifyEPUB3Structure(epubBytes) {
		t.Fatalf("expected valid EPUB 3 ZIP structure, entries=%v", entries)
	}

	h, store, opKey, viewerKey, otherKey := setupF54Handler(t)

	// Unauthenticated 401
	req401 := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/epub-dual-publish", strings.NewReader(`{}`))
	rec401 := httptest.NewRecorder()
	h.ServeCreate(rec401, req401)
	if rec401.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec401.Code)
	}

	// Viewer role 403
	req403 := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/epub-dual-publish", strings.NewReader(`{}`))
	req403.Header.Set("X-API-Key", viewerKey)
	rec403 := httptest.NewRecorder()
	h.ServeCreate(rec403, req403)
	if rec403.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec403.Code)
	}

	// Validation error 400
	req400 := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/epub-dual-publish", strings.NewReader(`{"title":"","chapters":[]}`))
	req400.Header.Set("X-API-Key", opKey)
	rec400 := httptest.NewRecorder()
	h.ServeCreate(rec400, req400)
	if rec400.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rec400.Code)
	}

	// Create 201 with Idempotency-Key
	body := `{"title":"Quarterly Handbook","author":"Signet Press","language":"en","layout_mode":"reflowable","chapters":[{"title":"Chapter 1","body":"First chapter text."},{"title":"Chapter 2","body":"Second chapter text."}]}`
	reqCreate := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/epub-dual-publish", bytes.NewBufferString(body))
	reqCreate.Header.Set("X-API-Key", opKey)
	reqCreate.Header.Set("Idempotency-Key", "idem-f54-1")
	recCreate := httptest.NewRecorder()
	h.ServeCreate(recCreate, reqCreate)
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", recCreate.Code, recCreate.Body.String())
	}
	if recCreate.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store")
	}
	var created f54.Record
	if err := json.Unmarshal(recCreate.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created: %v", err)
	}
	if !created.EPUBValidStructure || !created.QPDFVerified || created.EPUBBytes == 0 || created.PDFBytes == 0 || created.ChapterCount != 2 {
		t.Fatalf("unexpected dual output record: %+v", created)
	}

	// Idempotency replay 200
	reqReplay := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/epub-dual-publish", bytes.NewBufferString(body))
	reqReplay.Header.Set("X-API-Key", opKey)
	reqReplay.Header.Set("Idempotency-Key", "idem-f54-1")
	recReplay := httptest.NewRecorder()
	h.ServeCreate(recReplay, reqReplay)
	if recReplay.Code != http.StatusOK || recReplay.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected 200 replay, got %d", recReplay.Code)
	}

	// Idempotency conflict 409
	reqConflict := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/epub-dual-publish", strings.NewReader(`{"title":"Different","chapters":[{"title":"Ch","body":"Body"}]}`))
	reqConflict.Header.Set("X-API-Key", opKey)
	reqConflict.Header.Set("Idempotency-Key", "idem-f54-1")
	recConflict := httptest.NewRecorder()
	h.ServeCreate(recConflict, reqConflict)
	if recConflict.Code != http.StatusConflict {
		t.Fatalf("expected 409 conflict, got %d", recConflict.Code)
	}

	// Cross-tenant GET 404
	reqCross := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/epub-dual-publish/item/"+created.ID, nil)
	reqCross.Header.Set("X-API-Key", otherKey)
	recCross := httptest.NewRecorder()
	h.ServeGet(recCross, reqCross, created.ID)
	if recCross.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant, got %d", recCross.Code)
	}

	// Artifact download 200 with EPUB ZIP (PK) header and SHA-256
	reqDL := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/epub-dual-publish?id="+created.ID+"&download=true", nil)
	reqDL.Header.Set("X-API-Key", viewerKey)
	recDL := httptest.NewRecorder()
	h.ServeGet(recDL, reqDL, created.ID)
	if recDL.Code != http.StatusOK || recDL.Header().Get("X-Artifact-SHA256") == "" || !bytes.HasPrefix(recDL.Body.Bytes(), []byte("PK")) {
		t.Fatalf("expected 200 EPUB artifact with PK header and X-Artifact-SHA256, got status=%d sha=%q len=%d", recDL.Code, recDL.Header().Get("X-Artifact-SHA256"), recDL.Body.Len())
	}

	// SSE Events 200
	reqSSE := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/epub-dual-publish/events/"+created.ID, nil)
	reqSSE.Header.Set("X-API-Key", viewerKey)
	recSSE := httptest.NewRecorder()
	h.ServeEvents(recSSE, reqSSE, created.ID)
	if recSSE.Code != http.StatusOK || !strings.Contains(recSSE.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("expected 200 SSE, got %d ct=%q", recSSE.Code, recSSE.Header().Get("Content-Type"))
	}

	// Update 200 + Stale Version 409
	reqUpd := httptest.NewRequest(http.MethodPut, "/api/v2/gootrjberg/epub-dual-publish/update/"+created.ID, strings.NewReader(`{"expected_version":1,"layout_mode":"fixed"}`))
	reqUpd.Header.Set("X-API-Key", opKey)
	recUpd := httptest.NewRecorder()
	h.ServeUpdate(recUpd, reqUpd, created.ID)
	if recUpd.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d: %s", recUpd.Code, recUpd.Body.String())
	}
	reqStale := httptest.NewRequest(http.MethodPut, "/api/v2/gootrjberg/epub-dual-publish/update/"+created.ID, strings.NewReader(`{"expected_version":1,"layout_mode":"reflowable"}`))
	reqStale.Header.Set("X-API-Key", opKey)
	recStale := httptest.NewRecorder()
	h.ServeUpdate(recStale, reqStale, created.ID)
	if recStale.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale version, got %d", recStale.Code)
	}

	// Delete 200 + immutable usage ledger check
	usageBefore, _ := store.TotalUsage(context.Background(), "tenant-a", f54.FeatureID)
	reqDel := httptest.NewRequest(http.MethodDelete, "/api/v2/gootrjberg/epub-dual-publish/delete/"+created.ID, nil)
	reqDel.Header.Set("X-API-Key", opKey)
	recDel := httptest.NewRecorder()
	h.ServeDelete(recDel, reqDel, created.ID)
	if recDel.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", recDel.Code)
	}
	usageAfter, _ := store.TotalUsage(context.Background(), "tenant-a", f54.FeatureID)
	if usageAfter != usageBefore || usageAfter < 2 {
		t.Fatalf("usage ledger must be immutable: before=%d after=%d", usageBefore, usageAfter)
	}
}
