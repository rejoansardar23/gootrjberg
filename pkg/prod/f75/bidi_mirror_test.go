package f75_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f75"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF75Handler(t *testing.T) (*f75.Handler, *db.DurableStore, string, string, string) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f75.json"), nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	secret := []byte("f75-test-signing-secret-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	opKey, viewerKey, otherKey := "f75-op-a", "f75-view-a", "f75-op-b"
	for _, k := range []db.APIKeyRecord{
		{ID: "k1", TenantID: "tenant-a", ActorID: "op-a", LookupHash: db.HashAPIKey(opKey), Roles: []string{"operator"}},
		{ID: "k2", TenantID: "tenant-a", ActorID: "view-a", LookupHash: db.HashAPIKey(viewerKey), Roles: []string{"viewer"}},
		{ID: "k3", TenantID: "tenant-b", ActorID: "op-b", LookupHash: db.HashAPIKey(otherKey), Roles: []string{"operator"}},
	} {
		if err := store.UpsertAPIKey(context.Background(), k); err != nil {
			t.Fatalf("seed key: %v", err)
		}
	}
	h := f75.NewHandler(store, guard, prodruntime.NewTenantResilience(100, 200), prodruntime.NewEventRing())
	return h, store, opKey, viewerKey, otherKey
}

func TestBiDiMirrorArabicRTL(t *testing.T) {
	h, _, opKey, _, _ := setupF75Handler(t)

	sourceCSS := ".invoice { margin-left: 12px; padding-right: 8px; border-left: 2px solid #000; text-align: left; float: right; }"
	reqBody, _ := json.Marshal(map[string]any{
		"template_name": "invoice-classic",
		"target_locale": "ar-SA",
		"source_css":    sourceCSS,
		"table_columns": []string{"Item", "Qty", "Price", "Total"},
	})

	req := httptest.NewRequest(http.MethodPost, f75.EventSource, bytes.NewReader(reqBody))
	req.Header.Set("X-API-Key", opKey)
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", rec.Header().Get("Cache-Control"))
	}

	var got f75.Record
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Direction != "rtl" {
		t.Fatalf("expected direction rtl, got %q", got.Direction)
	}
	if !got.AutoMirrorRTL {
		t.Fatalf("expected auto_mirror_rtl to default true for ar-SA")
	}
	if got.FlippedPropertiesCount != 5 {
		t.Fatalf("expected flipped_properties_count 5, got %d", got.FlippedPropertiesCount)
	}
	if !strings.HasPrefix(got.MirroredCSS, `[dir="rtl"]`) {
		t.Fatalf("expected [dir=\"rtl\"] prefix, got %q", got.MirroredCSS)
	}
	for _, want := range []string{
		"margin-right: 12px;",
		"padding-left: 8px;",
		"border-right: 2px solid #000;",
		"text-align: right;",
		"float: left;",
	} {
		if !strings.Contains(got.MirroredCSS, want) {
			t.Fatalf("expected mirrored_css to contain %q, got %q", want, got.MirroredCSS)
		}
	}
	wantCols := []string{"Total", "Price", "Qty", "Item"}
	if !reflect.DeepEqual(got.MirroredColumns, wantCols) {
		t.Fatalf("expected mirrored_columns %v, got %v", wantCols, got.MirroredColumns)
	}
	sum := sha256.Sum256([]byte(got.MirroredCSS))
	if got.MirroredCSSSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("mirrored_css_sha256 mismatch: got %q", got.MirroredCSSSHA256)
	}
}

func TestBiDiMirrorEnglishLTRPreserved(t *testing.T) {
	h, _, opKey, _, _ := setupF75Handler(t)

	sourceCSS := ".card { margin-left: 10px; padding-right: 6px; text-align: left; float: left; }"
	reqBody, _ := json.Marshal(map[string]any{
		"template_name": "statement-en",
		"target_locale": "en-US",
		"source_css":    sourceCSS,
		"table_columns": []string{"Date", "Description", "Amount"},
	})

	req := httptest.NewRequest(http.MethodPost, f75.EventSource, bytes.NewReader(reqBody))
	req.Header.Set("X-API-Key", opKey)
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)

	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var got f75.Record
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.Direction != "ltr" {
		t.Fatalf("expected direction ltr, got %q", got.Direction)
	}
	if got.AutoMirrorRTL {
		t.Fatalf("expected auto_mirror_rtl false for en-US")
	}
	if got.FlippedPropertiesCount != 0 {
		t.Fatalf("expected flipped_properties_count 0, got %d", got.FlippedPropertiesCount)
	}
	if got.MirroredCSS != sourceCSS {
		t.Fatalf("expected LTR css preserved, got %q", got.MirroredCSS)
	}
	wantCols := []string{"Date", "Description", "Amount"}
	if !reflect.DeepEqual(got.MirroredColumns, wantCols) {
		t.Fatalf("expected columns preserved %v, got %v", wantCols, got.MirroredColumns)
	}
}

func TestBiDiMirrorCRUDLifecycle(t *testing.T) {
	h, store, opKey, viewerKey, otherKey := setupF75Handler(t)

	// Unauth 401
	rec401 := httptest.NewRecorder()
	h.ServeCreate(rec401, httptest.NewRequest(http.MethodPost, f75.EventSource, strings.NewReader(`{}`)))
	if rec401.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec401.Code)
	}

	// Viewer 403
	req403 := httptest.NewRequest(http.MethodPost, f75.EventSource, strings.NewReader(`{}`))
	req403.Header.Set("X-API-Key", viewerKey)
	rec403 := httptest.NewRecorder()
	h.ServeCreate(rec403, req403)
	if rec403.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec403.Code)
	}

	// Create 201
	body := `{"template_name":"ledger-v1","target_locale":"he-IL","source_css":".row { margin-left: 4px; padding-left: 8px; }","table_columns":["A","B","C"]}`
	req := httptest.NewRequest(http.MethodPost, f75.EventSource, bytes.NewBufferString(body))
	req.Header.Set("X-API-Key", opKey)
	req.Header.Set("Idempotency-Key", "idem-f75-1")
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var created f75.Record
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if created.Version != 1 || created.Direction != "rtl" || created.FlippedPropertiesCount != 2 {
		t.Fatalf("unexpected created record: %+v", created)
	}

	// Idempotency Replay 200
	reqRep := httptest.NewRequest(http.MethodPost, f75.EventSource, bytes.NewBufferString(body))
	reqRep.Header.Set("X-API-Key", opKey)
	reqRep.Header.Set("Idempotency-Key", "idem-f75-1")
	recRep := httptest.NewRecorder()
	h.ServeCreate(recRep, reqRep)
	if recRep.Code != http.StatusOK || recRep.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected 200 replay, got %d (header=%q)", recRep.Code, recRep.Header().Get("X-Idempotency-Replayed"))
	}

	// Idempotency Conflict 409
	diffBody := `{"template_name":"ledger-v2","target_locale":"en-US","source_css":".row { margin-left: 4px; }"}`
	reqIdemConflict := httptest.NewRequest(http.MethodPost, f75.EventSource, bytes.NewBufferString(diffBody))
	reqIdemConflict.Header.Set("X-API-Key", opKey)
	reqIdemConflict.Header.Set("Idempotency-Key", "idem-f75-1")
	recIdemConflict := httptest.NewRecorder()
	h.ServeCreate(recIdemConflict, reqIdemConflict)
	if recIdemConflict.Code != http.StatusConflict {
		t.Fatalf("expected 409 idempotency conflict, got %d", recIdemConflict.Code)
	}

	// List 200 (viewer allowed)
	reqList := httptest.NewRequest(http.MethodGet, f75.EventSource, nil)
	reqList.Header.Set("X-API-Key", viewerKey)
	recList := httptest.NewRecorder()
	h.ServeList(recList, reqList)
	if recList.Code != http.StatusOK || !strings.Contains(recList.Body.String(), created.ID) {
		t.Fatalf("expected 200 list containing %s, got %d: %s", created.ID, recList.Code, recList.Body.String())
	}

	// Get 200 (viewer allowed)
	reqGet := httptest.NewRequest(http.MethodGet, f75.EventSource+"/"+created.ID, nil)
	reqGet.Header.Set("X-API-Key", viewerKey)
	recGet := httptest.NewRecorder()
	h.ServeGet(recGet, reqGet, created.ID)
	if recGet.Code != http.StatusOK {
		t.Fatalf("expected 200 get, got %d", recGet.Code)
	}

	// Cross-tenant 404
	reqCross := httptest.NewRequest(http.MethodGet, f75.EventSource+"/"+created.ID, nil)
	reqCross.Header.Set("X-API-Key", otherKey)
	recCross := httptest.NewRecorder()
	h.ServeGet(recCross, reqCross, created.ID)
	if recCross.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant, got %d", recCross.Code)
	}

	// Update 200 (switch to LTR, verify un-flipped CSS and original column order)
	reqUpd := httptest.NewRequest(http.MethodPut, f75.EventSource+"/"+created.ID, strings.NewReader(`{"expected_version":1,"target_locale":"en-US","table_columns":["X","Y"]}`))
	reqUpd.Header.Set("X-API-Key", opKey)
	recUpd := httptest.NewRecorder()
	h.ServeUpdate(recUpd, reqUpd, created.ID)
	if recUpd.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d: %s", recUpd.Code, recUpd.Body.String())
	}
	var updated f75.Record
	if err := json.Unmarshal(recUpd.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 || updated.Direction != "ltr" || updated.FlippedPropertiesCount != 0 {
		t.Fatalf("unexpected updated record: %+v", updated)
	}
	if updated.MirroredCSS != ".row { margin-left: 4px; padding-left: 8px; }" {
		t.Fatalf("expected recovered source css on switch to LTR, got %q", updated.MirroredCSS)
	}
	if !reflect.DeepEqual(updated.MirroredColumns, []string{"X", "Y"}) {
		t.Fatalf("expected updated columns [X Y], got %v", updated.MirroredColumns)
	}
	if updated.MirroredCSSSHA256 == created.MirroredCSSSHA256 {
		t.Fatalf("expected updated mirrored_css_sha256 to change")
	}

	// Stale Update 409
	reqStale := httptest.NewRequest(http.MethodPut, f75.EventSource+"/"+created.ID, strings.NewReader(`{"expected_version":1,"target_locale":"ar"}`))
	reqStale.Header.Set("X-API-Key", opKey)
	recStale := httptest.NewRecorder()
	h.ServeUpdate(recStale, reqStale, created.ID)
	if recStale.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale version conflict, got %d", recStale.Code)
	}

	// Delete 200 + immutable usage ledger
	before, _ := store.TotalUsage(context.Background(), "tenant-a", f75.FeatureID)
	reqDel := httptest.NewRequest(http.MethodDelete, f75.EventSource+"/"+created.ID, nil)
	reqDel.Header.Set("X-API-Key", opKey)
	recDel := httptest.NewRecorder()
	h.ServeDelete(recDel, reqDel, created.ID)
	if recDel.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", recDel.Code)
	}
	after, _ := store.TotalUsage(context.Background(), "tenant-a", f75.FeatureID)
	if after != before || after < 2 {
		t.Fatalf("usage ledger must remain immutable: before=%d after=%d", before, after)
	}

	// Deleted record returns 404
	reqAfterDel := httptest.NewRequest(http.MethodGet, f75.EventSource+"/"+created.ID, nil)
	reqAfterDel.Header.Set("X-API-Key", opKey)
	recAfterDel := httptest.NewRecorder()
	h.ServeGet(recAfterDel, reqAfterDel, created.ID)
	if recAfterDel.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", recAfterDel.Code)
	}
}
