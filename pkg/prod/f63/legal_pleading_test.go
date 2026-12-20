package f63_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f63"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF63Handler(t *testing.T) (*f63.Handler, *db.DurableStore, string, string, string) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f63.json"), nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	secret := []byte("f63-test-signing-secret-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	opKey := "f63-op-key-tenant-a"
	viewerKey := "f63-viewer-key-tenant-a"
	otherKey := "f63-op-key-tenant-b"
	for _, k := range []db.APIKeyRecord{
		{ID: "k1", TenantID: "tenant-a", ActorID: "op-a", LookupHash: db.HashAPIKey(opKey), Roles: []string{"operator"}},
		{ID: "k2", TenantID: "tenant-a", ActorID: "view-a", LookupHash: db.HashAPIKey(viewerKey), Roles: []string{"viewer"}},
		{ID: "k3", TenantID: "tenant-b", ActorID: "op-b", LookupHash: db.HashAPIKey(otherKey), Roles: []string{"operator"}},
	} {
		if err := store.UpsertAPIKey(context.Background(), k); err != nil {
			t.Fatalf("seed key: %v", err)
		}
	}
	h := f63.NewHandler(store, guard, prodruntime.NewTenantResilience(100, 200), prodruntime.NewEventRing())
	return h, store, opKey, viewerKey, otherKey
}

func TestJurisdictionLinesPerPage(t *testing.T) {
	h, _, opKey, _, _ := setupF63Handler(t)
	cases := []struct {
		jurisdiction string
		wantLines    int
	}{
		{"US_CALIFORNIA", 28},
		{"US_FEDERAL", 28},
		{"UK_HIGH_COURT", 32},
		{"INDIA_SUPREME_COURT", 30},
		{"EU_CJEU", 30},
	}

	for _, tc := range cases {
		body, _ := json.Marshal(map[string]any{
			"case_caption":        "Acme Corp. v. Widget Inc.",
			"jurisdiction":        tc.jurisdiction,
			"pleading_paragraphs": []string{"1. Plaintiff alleges breach of contract."},
		})
		req := httptest.NewRequest(http.MethodPost, f63.EventSource, bytes.NewReader(body))
		req.Header.Set("X-API-Key", opKey)
		rec := httptest.NewRecorder()
		h.ServeCreate(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("jurisdiction %s: expected 201, got %d: %s", tc.jurisdiction, rec.Code, rec.Body.String())
		}
		var out f63.Record
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("jurisdiction %s: unmarshal: %v", tc.jurisdiction, err)
		}
		if out.Jurisdiction != tc.jurisdiction || out.LinesPerPage != tc.wantLines {
			t.Fatalf("jurisdiction %s: got (%s, %d), want (%s, %d)", tc.jurisdiction, out.Jurisdiction, out.LinesPerPage, tc.jurisdiction, tc.wantLines)
		}
		if !out.QPDFVerified || out.PDFBytes == 0 || out.PDFSHA256 == "" {
			t.Fatalf("jurisdiction %s: expected QPDF-verified PDF, got %+v", tc.jurisdiction, out)
		}
	}
}

func TestLegalPleadingFullLifecycle(t *testing.T) {
	h, store, opKey, viewerKey, otherKey := setupF63Handler(t)

	// Unauthenticated 401
	req401 := httptest.NewRequest(http.MethodPost, f63.EventSource, strings.NewReader(`{}`))
	rec401 := httptest.NewRecorder()
	h.ServeCreate(rec401, req401)
	if rec401.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec401.Code)
	}

	// Viewer role 403
	req403 := httptest.NewRequest(http.MethodPost, f63.EventSource, strings.NewReader(`{}`))
	req403.Header.Set("X-API-Key", viewerKey)
	rec403 := httptest.NewRecorder()
	h.ServeCreate(rec403, req403)
	if rec403.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec403.Code)
	}

	// Validation error 400 (empty caption and paragraphs, bad jurisdiction, bad bates_start)
	for _, bad := range []string{
		`{"case_caption":"","pleading_paragraphs":["p1"]}`,
		`{"case_caption":"Test","pleading_paragraphs":[]}`,
		`{"case_caption":"Test","jurisdiction":"UNKNOWN","pleading_paragraphs":["p1"]}`,
		`{"case_caption":"Test","bates_start":-1,"pleading_paragraphs":["p1"]}`,
		`{"case_caption":"Test","pleading_paragraphs":["p1"],"exhibits":[{"label":"A","title":"Doc","pages":501}]}`,
	} {
		req400 := httptest.NewRequest(http.MethodPost, f63.EventSource, strings.NewReader(bad))
		req400.Header.Set("X-API-Key", opKey)
		rec400 := httptest.NewRecorder()
		h.ServeCreate(rec400, req400)
		if rec400.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d: %s", bad, rec400.Code, rec400.Body.String())
		}
	}

	// Create 201 with Bates exhibits, unsorted duplicate authorities, and Idempotency-Key
	createBody := `{
		"case_caption": "Smith v. Jones",
		"jurisdiction": "US_CALIFORNIA",
		"bates_prefix": "EXH",
		"bates_start": 1,
		"pleading_paragraphs": ["Paragraph one of the complaint.", "Paragraph two alleging damages."],
		"exhibits": [
			{"label": "A", "title": "Master Agreement", "pages": 3},
			{"label": "B", "title": "Demand Letter", "pages": 2}
		],
		"authorities": [
			"Marbury v. Madison, 5 U.S. 137 (1803)",
			"Brown v. Board of Education, 347 U.S. 483 (1954)",
			"brown v. board of education, 347 u.s. 483 (1954)"
		]
	}`
	reqCreate := httptest.NewRequest(http.MethodPost, f63.EventSource, bytes.NewBufferString(createBody))
	reqCreate.Header.Set("X-API-Key", opKey)
	reqCreate.Header.Set("Idempotency-Key", "idem-f63-1")
	recCreate := httptest.NewRecorder()
	h.ServeCreate(recCreate, reqCreate)
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", recCreate.Code, recCreate.Body.String())
	}
	if recCreate.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store")
	}

	var created f63.Record
	if err := json.Unmarshal(recCreate.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created: %v", err)
	}
	if created.LinesPerPage != 28 {
		t.Fatalf("expected 28 lines/page, got %d", created.LinesPerPage)
	}
	if created.BatesRange != "EXH-0001..EXH-0005" {
		t.Fatalf("expected BatesRange EXH-0001..EXH-0005, got %q", created.BatesRange)
	}
	if len(created.ExhibitTabs) != 2 ||
		created.ExhibitTabs[0].BatesStart != "EXH-0001" || created.ExhibitTabs[0].BatesEnd != "EXH-0003" ||
		created.ExhibitTabs[1].BatesStart != "EXH-0004" || created.ExhibitTabs[1].BatesEnd != "EXH-0005" {
		t.Fatalf("unexpected exhibit tabs: %+v", created.ExhibitTabs)
	}
	if created.AuthoritiesCount != 2 || len(created.Authorities) != 2 {
		t.Fatalf("expected 2 deduplicated authorities, got %+v", created.Authorities)
	}
	if !strings.HasPrefix(strings.ToLower(created.Authorities[0]), "brown") {
		t.Fatalf("expected sorted authorities starting with Brown, got %+v", created.Authorities)
	}
	// 1 pleading page + 1 Table of Authorities page + 2 exhibit divider tab pages = 4 pages
	if created.TotalPages != 4 {
		t.Fatalf("expected 4 total pages, got %d", created.TotalPages)
	}
	if !created.QPDFVerified || created.PDFBytes == 0 {
		t.Fatalf("expected QPDF-verified PDF output, got %+v", created)
	}

	// Idempotency replay 200
	reqReplay := httptest.NewRequest(http.MethodPost, f63.EventSource, bytes.NewBufferString(createBody))
	reqReplay.Header.Set("X-API-Key", opKey)
	reqReplay.Header.Set("Idempotency-Key", "idem-f63-1")
	recReplay := httptest.NewRecorder()
	h.ServeCreate(recReplay, reqReplay)
	if recReplay.Code != http.StatusOK || recReplay.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected 200 replay, got %d", recReplay.Code)
	}

	// Idempotency conflict 409
	reqConflict := httptest.NewRequest(http.MethodPost, f63.EventSource, strings.NewReader(`{"case_caption":"Different","pleading_paragraphs":["p1"]}`))
	reqConflict.Header.Set("X-API-Key", opKey)
	reqConflict.Header.Set("Idempotency-Key", "idem-f63-1")
	recConflict := httptest.NewRecorder()
	h.ServeCreate(recConflict, reqConflict)
	if recConflict.Code != http.StatusConflict {
		t.Fatalf("expected 409 conflict, got %d", recConflict.Code)
	}

	// List 200 (viewer allowed)
	reqList := httptest.NewRequest(http.MethodGet, f63.EventSource, nil)
	reqList.Header.Set("X-API-Key", viewerKey)
	recList := httptest.NewRecorder()
	h.ServeList(recList, reqList)
	if recList.Code != http.StatusOK || !strings.Contains(recList.Body.String(), created.ID) {
		t.Fatalf("expected 200 list containing %s, got %d: %s", created.ID, recList.Code, recList.Body.String())
	}

	// Get 200 (viewer allowed)
	reqGet := httptest.NewRequest(http.MethodGet, f63.EventSource+"/"+created.ID, nil)
	reqGet.Header.Set("X-API-Key", viewerKey)
	recGet := httptest.NewRecorder()
	h.ServeGet(recGet, reqGet, created.ID)
	if recGet.Code != http.StatusOK {
		t.Fatalf("expected 200 get, got %d", recGet.Code)
	}

	// Cross-tenant GET 404
	reqCross := httptest.NewRequest(http.MethodGet, f63.EventSource+"/"+created.ID, nil)
	reqCross.Header.Set("X-API-Key", otherKey)
	recCross := httptest.NewRecorder()
	h.ServeGet(recCross, reqCross, created.ID)
	if recCross.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant, got %d", recCross.Code)
	}

	// Update 200
	updBody := `{"expected_version":1,"jurisdiction":"UK_HIGH_COURT","authorities":["Young v. Bristol Aeroplane Co [1944] KB 718"]}`
	reqUpd := httptest.NewRequest(http.MethodPut, f63.EventSource+"/"+created.ID, strings.NewReader(updBody))
	reqUpd.Header.Set("X-API-Key", opKey)
	recUpd := httptest.NewRecorder()
	h.ServeUpdate(recUpd, reqUpd, created.ID)
	if recUpd.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d: %s", recUpd.Code, recUpd.Body.String())
	}
	var updated f63.Record
	if err := json.Unmarshal(recUpd.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 || updated.Jurisdiction != "UK_HIGH_COURT" || updated.LinesPerPage != 32 || updated.AuthoritiesCount != 1 {
		t.Fatalf("unexpected updated record: %+v", updated)
	}

	// Optimistic locking stale version 409
	reqStale := httptest.NewRequest(http.MethodPut, f63.EventSource+"/"+created.ID, strings.NewReader(`{"expected_version":1,"jurisdiction":"EU_CJEU"}`))
	reqStale.Header.Set("X-API-Key", opKey)
	recStale := httptest.NewRecorder()
	h.ServeUpdate(recStale, reqStale, created.ID)
	if recStale.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale version, got %d", recStale.Code)
	}

	// Delete 200 + immutable usage ledger check
	usageBefore, _ := store.TotalUsage(context.Background(), "tenant-a", f63.FeatureID)
	reqDel := httptest.NewRequest(http.MethodDelete, f63.EventSource+"/"+created.ID, nil)
	reqDel.Header.Set("X-API-Key", opKey)
	recDel := httptest.NewRecorder()
	h.ServeDelete(recDel, reqDel, created.ID)
	if recDel.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", recDel.Code)
	}
	usageAfter, _ := store.TotalUsage(context.Background(), "tenant-a", f63.FeatureID)
	if usageAfter != usageBefore || usageAfter < 4 {
		t.Fatalf("usage ledger must be immutable: before=%d after=%d", usageBefore, usageAfter)
	}

	// Get after soft-delete returns 404
	reqGetDeleted := httptest.NewRequest(http.MethodGet, f63.EventSource+"/"+created.ID, nil)
	reqGetDeleted.Header.Set("X-API-Key", viewerKey)
	recGetDeleted := httptest.NewRecorder()
	h.ServeGet(recGetDeleted, reqGetDeleted, created.ID)
	if recGetDeleted.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", recGetDeleted.Code)
	}
}
