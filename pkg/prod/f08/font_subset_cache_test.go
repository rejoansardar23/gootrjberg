package f08_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f08"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF08(t *testing.T) (*f08.Handler, *db.DurableStore, string, string) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f08.json"), nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	secret := []byte("0123456789abcdef0123456789abcdef")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	keyA := "f08-key-tenant-a"
	keyB := "f08-key-tenant-b"
	_ = store.UpsertAPIKey(context.Background(), db.APIKeyRecord{
		ID: "k-a", TenantID: "tenant-a", ActorID: "act-a", LookupHash: db.HashAPIKey(keyA), Roles: []string{"admin"},
	})
	_ = store.UpsertAPIKey(context.Background(), db.APIKeyRecord{
		ID: "k-b", TenantID: "tenant-b", ActorID: "act-b", LookupHash: db.HashAPIKey(keyB), Roles: []string{"admin"},
	})
	return f08.NewHandler(store, guard, prodruntime.NewTenantResilience(50, 100), prodruntime.NewEventRing()), store, keyA, keyB
}

func TestF08CRUDIsolationDownloadAndOptimisticLock(t *testing.T) {
	h, store, keyA, keyB := setupF08(t)

	// 1. Unauthenticated rejected (401)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/font-subset-cache", bytes.NewBufferString(`{}`))
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}

	// 2. Create with Idempotency-Key (201)
	payload := `{"font_family":"Inter","sample_text":"Hello Gootrjberg 2026","original_bytes":240000,"format":"WOFF2"}`
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/font-subset-cache", bytes.NewBufferString(payload))
	req.Header.Set("X-API-Key", keyA)
	req.Header.Set("Idempotency-Key", "idem-f08-1")
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var created f08.SubsetRecord
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if created.UniqueGlyphs == 0 || created.ArtifactSHA == "" || created.ReductionPct <= 0 {
		t.Fatalf("unexpected subset record: %+v", created)
	}

	// 3. Download PDF artifact (?download=true)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/font-subset-cache/item/"+created.ID+"?download=true", nil)
	req.Header.Set("X-API-Key", keyA)
	h.ServeGet(rec, req, created.ID)
	if rec.Code != http.StatusOK || !bytes.HasPrefix(rec.Body.Bytes(), []byte("%PDF-")) {
		t.Fatalf("expected PDF download, got status=%d len=%d", rec.Code, rec.Body.Len())
	}

	// 4. Tenant B cannot read Tenant A item (404)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/font-subset-cache/item/"+created.ID, nil)
	req.Header.Set("X-API-Key", keyB)
	h.ServeGet(rec, req, created.ID)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant, got %d", rec.Code)
	}

	// 5. Optimistic lock update (valid version 1 -> 2, stale version 1 -> 409)
	upPayload := `{"font_family":"Inter","sample_text":"Updated Glyphs","original_bytes":240000,"format":"TTF","expected_version":1}`
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/api/v2/gootrjberg/font-subset-cache/update/"+created.ID, bytes.NewBufferString(upPayload))
	req.Header.Set("X-API-Key", keyA)
	h.ServeUpdate(rec, req, created.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d: %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPut, "/api/v2/gootrjberg/font-subset-cache/update/"+created.ID, bytes.NewBufferString(upPayload))
	req.Header.Set("X-API-Key", keyA)
	h.ServeUpdate(rec, req, created.ID)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale version, got %d", rec.Code)
	}

	// 6. Soft delete preserves immutable usage ledger
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/api/v2/gootrjberg/font-subset-cache/delete/"+created.ID, nil)
	req.Header.Set("X-API-Key", keyA)
	h.ServeDelete(rec, req, created.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", rec.Code)
	}
	units, cost := store.TotalUsage(context.Background(), "tenant-a", f08.FeatureID)
	if units != 1 || cost != 150 {
		t.Fatalf("expected immutable usage 1/150, got %d/%d", units, cost)
	}
}
