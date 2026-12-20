package f67_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f67"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF67Handler(t *testing.T) (*f67.Handler, *db.DurableStore, string, string, string) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f67.json"), nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	secret := []byte("f67-test-signing-secret-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	opKey, viewerKey, otherKey := "f67-op-a", "f67-view-a", "f67-op-b"
	for _, k := range []db.APIKeyRecord{
		{ID: "k1", TenantID: "tenant-a", ActorID: "op-a", LookupHash: db.HashAPIKey(opKey), Roles: []string{"operator"}},
		{ID: "k2", TenantID: "tenant-a", ActorID: "view-a", LookupHash: db.HashAPIKey(viewerKey), Roles: []string{"viewer"}},
		{ID: "k3", TenantID: "tenant-b", ActorID: "op-b", LookupHash: db.HashAPIKey(otherKey), Roles: []string{"operator"}},
	} {
		if err := store.UpsertAPIKey(context.Background(), k); err != nil {
			t.Fatalf("seed key: %v", err)
		}
	}
	h := f67.NewHandler(store, guard, prodruntime.NewTenantResilience(100, 200), prodruntime.NewEventRing())
	return h, store, opKey, viewerKey, otherKey
}

func TestGlyphAuditorLifecycle(t *testing.T) {
	h, store, opKey, viewerKey, otherKey := setupF67Handler(t)

	// Unauth 401
	rec401 := httptest.NewRecorder()
	h.ServeCreate(rec401, httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/glyph-auditor", strings.NewReader(`{}`)))
	if rec401.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec401.Code)
	}

	// Viewer 403
	req403 := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/glyph-auditor", strings.NewReader(`{}`))
	req403.Header.Set("X-API-Key", viewerKey)
	rec403 := httptest.NewRecorder()
	h.ServeCreate(rec403, req403)
	if rec403.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec403.Code)
	}

	// Validation 400: missing document_ref, empty requested_fonts, empty sample_text
	for _, bad := range []string{
		`{"document_ref":"","requested_fonts":["Inter"],"sample_text":"Hello"}`,
		`{"document_ref":"doc-1","requested_fonts":[],"sample_text":"Hello"}`,
		`{"document_ref":"doc-1","requested_fonts":["Inter"],"sample_text":"   "}`,
	} {
		reqBad := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/glyph-auditor", strings.NewReader(bad))
		reqBad.Header.Set("X-API-Key", opKey)
		recBad := httptest.NewRecorder()
		h.ServeCreate(recBad, reqBad)
		if recBad.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d: %s", bad, recBad.Code, recBad.Body.String())
		}
	}

	// Create 201: clean ASCII passes
	cleanBody := `{"document_ref":"invoice-2026-01","requested_fonts":["Inter"],"sample_text":"Total Due: $1,250.00"}`
	reqClean := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/glyph-auditor", bytes.NewBufferString(cleanBody))
	reqClean.Header.Set("X-API-Key", opKey)
	reqClean.Header.Set("Idempotency-Key", "idem-f67-clean")
	recClean := httptest.NewRecorder()
	h.ServeCreate(recClean, reqClean)
	if recClean.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", recClean.Code, recClean.Body.String())
	}
	if recClean.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", recClean.Header().Get("Cache-Control"))
	}
	var created f67.Record
	if err := json.Unmarshal(recClean.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !created.Passed || created.MissingGlyphCount != 0 || len(created.FallbackWarnings) != 0 || len(created.OffendingSelectors) != 0 || created.Selector != "body" || created.AuditSHA256 == "" {
		t.Fatalf("unexpected clean audit result: %+v", created)
	}

	// Idempotency replay 200
	reqRep := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/glyph-auditor", bytes.NewBufferString(cleanBody))
	reqRep.Header.Set("X-API-Key", opKey)
	reqRep.Header.Set("Idempotency-Key", "idem-f67-clean")
	recRep := httptest.NewRecorder()
	h.ServeCreate(recRep, reqRep)
	if recRep.Code != http.StatusOK || recRep.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected 200 replay, got %d", recRep.Code)
	}

	// Idempotency conflict 409 (same key, different payload)
	conflictBody := `{"document_ref":"invoice-2026-02","requested_fonts":["Inter"],"sample_text":"Different text"}`
	reqConf := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/glyph-auditor", bytes.NewBufferString(conflictBody))
	reqConf.Header.Set("X-API-Key", opKey)
	reqConf.Header.Set("Idempotency-Key", "idem-f67-clean")
	recConf := httptest.NewRecorder()
	h.ServeCreate(recConf, reqConf)
	if recConf.Code != http.StatusConflict {
		t.Fatalf("expected 409 idempotency conflict, got %d: %s", recConf.Code, recConf.Body.String())
	}

	// List 200 (viewer allowed)
	reqList := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/glyph-auditor", nil)
	reqList.Header.Set("X-API-Key", viewerKey)
	recList := httptest.NewRecorder()
	h.ServeList(recList, reqList)
	if recList.Code != http.StatusOK {
		t.Fatalf("expected 200 list, got %d", recList.Code)
	}

	// Get 200 (viewer allowed)
	reqGet := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/glyph-auditor/item/"+created.ID, nil)
	reqGet.Header.Set("X-API-Key", viewerKey)
	recGet := httptest.NewRecorder()
	h.ServeGet(recGet, reqGet, created.ID)
	if recGet.Code != http.StatusOK {
		t.Fatalf("expected 200 get, got %d", recGet.Code)
	}

	// Cross-tenant 404
	reqCross := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/glyph-auditor/item/"+created.ID, nil)
	reqCross.Header.Set("X-API-Key", otherKey)
	recCross := httptest.NewRecorder()
	h.ServeGet(recCross, reqCross, created.ID)
	if recCross.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant, got %d", recCross.Code)
	}

	// Update 200: inject \uFFFD and verify failure
	reqUpd := httptest.NewRequest(http.MethodPut, "/api/v2/gootrjberg/glyph-auditor/update/"+created.ID, strings.NewReader("{\"expected_version\":1,\"sample_text\":\"Bad \\uFFFD glyph\",\"strict_glyphs\":true}"))
	reqUpd.Header.Set("X-API-Key", opKey)
	recUpd := httptest.NewRecorder()
	h.ServeUpdate(recUpd, reqUpd, created.ID)
	if recUpd.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d: %s", recUpd.Code, recUpd.Body.String())
	}
	var updated f67.Record
	if err := json.Unmarshal(recUpd.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal update: %v", err)
	}
	if updated.Version != 2 || updated.Passed || updated.MissingGlyphCount != 1 || len(updated.MissingCodepoints) != 1 || updated.MissingCodepoints[0] != "U+FFFD" {
		t.Fatalf("unexpected updated audit: %+v", updated)
	}

	// Optimistic locking stale 409
	reqStale := httptest.NewRequest(http.MethodPut, "/api/v2/gootrjberg/glyph-auditor/update/"+created.ID, strings.NewReader(`{"expected_version":1,"sample_text":"Stale"}`))
	reqStale.Header.Set("X-API-Key", opKey)
	recStale := httptest.NewRecorder()
	h.ServeUpdate(recStale, reqStale, created.ID)
	if recStale.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale version, got %d", recStale.Code)
	}

	// Delete 200 + immutable usage ledger
	before, _ := store.TotalUsage(context.Background(), "tenant-a", f67.FeatureID)
	reqDel := httptest.NewRequest(http.MethodDelete, "/api/v2/gootrjberg/glyph-auditor/delete/"+created.ID, nil)
	reqDel.Header.Set("X-API-Key", opKey)
	recDel := httptest.NewRecorder()
	h.ServeDelete(recDel, reqDel, created.ID)
	if recDel.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", recDel.Code)
	}
	after, _ := store.TotalUsage(context.Background(), "tenant-a", f67.FeatureID)
	if after != before || after < 1 {
		t.Fatalf("usage ledger must remain immutable: before=%d after=%d", before, after)
	}
}

func TestGlyphAuditorDetectionCases(t *testing.T) {
	h, _, opKey, _, _ := setupF67Handler(t)

	// Replacement character U+FFFD + Tofu U+25A1 + PUA U+E001
	t.Run("missing_and_notdef_codepoints", func(t *testing.T) {
		body := `{"document_ref":"doc-notdef","requested_fonts":["Inter"],"selector":".summary","sample_text":"A\uFFFDB\u25A1C\uE001"}`
		req := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/glyph-auditor", strings.NewReader(body))
		req.Header.Set("X-API-Key", opKey)
		rec := httptest.NewRecorder()
		h.ServeCreate(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
		}
		var out f67.Record
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if out.Passed {
			t.Fatalf("expected audit to fail on U+FFFD/U+25A1/U+E001")
		}
		if out.MissingGlyphCount != 3 || strings.Join(out.MissingCodepoints, ",") != "U+25A1,U+E001,U+FFFD" {
			t.Fatalf("unexpected missing codepoints: count=%d list=%v", out.MissingGlyphCount, out.MissingCodepoints)
		}
		if len(out.OffendingSelectors) != 1 || out.OffendingSelectors[0] != ".summary" {
			t.Fatalf("unexpected offending_selectors: %v", out.OffendingSelectors)
		}
	})

	// Arabic fallback trap without Arabic font
	t.Run("arabic_fallback_trap", func(t *testing.T) {
		body := `{"document_ref":"doc-ar","requested_fonts":["Helvetica"],"selector":"#title","sample_text":"مرحبا Hello","strict_glyphs":true}`
		req := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/glyph-auditor", strings.NewReader(body))
		req.Header.Set("X-API-Key", opKey)
		rec := httptest.NewRecorder()
		h.ServeCreate(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
		}
		var out f67.Record
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if out.Passed || len(out.FallbackWarnings) == 0 || !strings.Contains(out.FallbackWarnings[0], "arabic") {
			t.Fatalf("expected arabic fallback warning and failure, got %+v", out)
		}
	})

	// CJK fallback trap without CJK font, and passing with Noto Sans SC
	t.Run("cjk_fallback_trap_and_covered_pass", func(t *testing.T) {
		trapBody := `{"document_ref":"doc-cjk-trap","requested_fonts":["Arial"],"sample_text":"中文测试","strict_glyphs":true}`
		reqTrap := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/glyph-auditor", strings.NewReader(trapBody))
		reqTrap.Header.Set("X-API-Key", opKey)
		recTrap := httptest.NewRecorder()
		h.ServeCreate(recTrap, reqTrap)
		if recTrap.Code != http.StatusCreated {
			t.Fatalf("expected 201, got %d: %s", recTrap.Code, recTrap.Body.String())
		}
		var trap f67.Record
		if err := json.Unmarshal(recTrap.Body.Bytes(), &trap); err != nil {
			t.Fatalf("unmarshal trap: %v", err)
		}
		if trap.Passed || len(trap.FallbackWarnings) == 0 || !strings.Contains(trap.FallbackWarnings[0], "cjk") {
			t.Fatalf("expected cjk fallback trap, got %+v", trap)
		}

		okBody := `{"document_ref":"doc-cjk-ok","requested_fonts":["Inter","Noto Sans SC"],"sample_text":"中文测试","strict_glyphs":true}`
		reqOK := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/glyph-auditor", strings.NewReader(okBody))
		reqOK.Header.Set("X-API-Key", opKey)
		recOK := httptest.NewRecorder()
		h.ServeCreate(recOK, reqOK)
		if recOK.Code != http.StatusCreated {
			t.Fatalf("expected 201, got %d: %s", recOK.Code, recOK.Body.String())
		}
		var okRec f67.Record
		if err := json.Unmarshal(recOK.Body.Bytes(), &okRec); err != nil {
			t.Fatalf("unmarshal ok: %v", err)
		}
		if !okRec.Passed || len(okRec.FallbackWarnings) != 0 {
			t.Fatalf("expected covered CJK audit to pass, got %+v", okRec)
		}
	})
}
