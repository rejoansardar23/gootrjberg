package f62_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f62"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF62Handler(t *testing.T) (*f62.Handler, *db.DurableStore, string, string, string) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f62.json"), nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	secret := []byte("f62-test-signing-secret-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	opKey := "f62-op-key-tenant-a"
	viewerKey := "f62-viewer-key-tenant-a"
	otherKey := "f62-op-key-tenant-b"
	for _, k := range []db.APIKeyRecord{
		{ID: "k1", TenantID: "tenant-a", ActorID: "op-a", LookupHash: db.HashAPIKey(opKey), Roles: []string{"operator"}},
		{ID: "k2", TenantID: "tenant-a", ActorID: "view-a", LookupHash: db.HashAPIKey(viewerKey), Roles: []string{"viewer"}},
		{ID: "k3", TenantID: "tenant-b", ActorID: "op-b", LookupHash: db.HashAPIKey(otherKey), Roles: []string{"operator"}},
	} {
		if err := store.UpsertAPIKey(context.Background(), k); err != nil {
			t.Fatalf("seed key: %v", err)
		}
	}
	h := f62.NewHandler(store, guard, prodruntime.NewTenantResilience(100, 200), prodruntime.NewEventRing())
	return h, store, opKey, viewerKey, otherKey
}

func TestHexToCMYKAndVariableSubstitution(t *testing.T) {
	red, ok := f62.HexToCMYK("#FF0000")
	if !ok || red.C != 0 || red.M != 1 || red.Y != 1 || red.K != 0 {
		t.Fatalf("unexpected red CMYK: ok=%v %+v", ok, red)
	}
	black, ok := f62.HexToCMYK("#000000")
	if !ok || black.C != 0 || black.M != 0 || black.Y != 0 || black.K != 1 {
		t.Fatalf("unexpected black CMYK: ok=%v %+v", ok, black)
	}
	white, ok := f62.HexToCMYK("#ffffff")
	if !ok || white.Hex != "#FFFFFF" || white.C != 0 || white.M != 0 || white.Y != 0 || white.K != 0 {
		t.Fatalf("unexpected white CMYK: ok=%v %+v", ok, white)
	}
	if _, ok := f62.HexToCMYK("invalid"); ok {
		t.Fatalf("expected invalid hex to return false")
	}

	nodes := []f62.FrameNode{
		{ID: "t1", Type: "TEXT", Text: "Hello {{name}} & <{{tier}}>", X: 10, Y: 20, Width: 100, Height: 20, FillHex: "#FF0000"},
		{ID: "r1", Type: "RECTANGLE", X: 0, Y: 0, Width: 50, Height: 50, FillHex: "#000000"},
	}
	resolved, count := f62.SubstituteVariables(nodes, map[string]string{"name": "Signet", "tier": "Enterprise"})
	if count != 2 {
		t.Fatalf("expected 2 substitutions, got %d", count)
	}
	if resolved[0].Text != "Hello Signet & <Enterprise>" {
		t.Fatalf("unexpected substituted text: %q", resolved[0].Text)
	}
	svg := f62.CompileLayeredSVG("Poster <A4>", 210, 297, 3.0, resolved)
	if !strings.Contains(svg, `id="layer-bleed-guides"`) || !strings.Contains(svg, `id="layer-nodes"`) {
		t.Fatalf("expected layered SVG guides and nodes: %s", svg)
	}
	if !strings.Contains(svg, "Hello Signet &amp; &lt;Enterprise&gt;") || !strings.Contains(svg, "Poster &lt;A4&gt;") {
		t.Fatalf("expected XML-escaped SVG content: %s", svg)
	}
}

func TestDesignFrameLifecycle(t *testing.T) {
	h, store, opKey, viewerKey, otherKey := setupF62Handler(t)

	// Unauthenticated 401
	req401 := httptest.NewRequest(http.MethodPost, f62.EventSource, strings.NewReader(`{}`))
	rec401 := httptest.NewRecorder()
	h.ServeCreate(rec401, req401)
	if rec401.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec401.Code)
	}

	// Viewer role 403
	req403 := httptest.NewRequest(http.MethodPost, f62.EventSource, strings.NewReader(`{}`))
	req403.Header.Set("X-API-Key", viewerKey)
	rec403 := httptest.NewRecorder()
	h.ServeCreate(rec403, req403)
	if rec403.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec403.Code)
	}

	// Validation error 400 (missing frame_name, invalid design_tool, empty nodes, bad fill_hex)
	for _, badBody := range []string{
		`{"frame_name":"","nodes":[{"id":"n1","type":"TEXT","text":"hi"}]}`,
		`{"design_tool":"sketch","frame_name":"F","nodes":[{"id":"n1","type":"TEXT","text":"hi"}]}`,
		`{"frame_name":"F","nodes":[]}`,
		`{"frame_name":"F","width_mm":10,"nodes":[{"id":"n1","type":"RECTANGLE","width":5,"height":5}]}`,
		`{"frame_name":"F","nodes":[{"id":"n1","type":"RECTANGLE","fill_hex":"red"}]}`,
	} {
		req400 := httptest.NewRequest(http.MethodPost, f62.EventSource, strings.NewReader(badBody))
		req400.Header.Set("X-API-Key", opKey)
		rec400 := httptest.NewRecorder()
		h.ServeCreate(rec400, req400)
		if rec400.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d", badBody, rec400.Code)
		}
	}

	// Create 201 with Idempotency-Key
	body := `{"design_tool":"penpot","frame_name":"Launch Flyer","width_mm":210,"height_mm":297,"bleed_mm":3,"variables":{"headline":"Spring Release","edition":"2026"},"nodes":[{"id":"bg","type":"FRAME","x":0,"y":0,"width":210,"height":297,"fill_hex":"#FFFFFF"},{"id":"hdr","type":"TEXT","text":"{{headline}} ({{edition}})","x":20,"y":30,"width":170,"height":20,"fill_hex":"#FF0000"},{"id":"accent","type":"RECTANGLE","x":20,"y":60,"width":80,"height":10,"fill_hex":"#000000"},{"id":"vec","type":"VECTOR","x":20,"y":90,"width":40,"height":40,"fill_hex":"#FF0000"}]}`
	reqCreate := httptest.NewRequest(http.MethodPost, f62.EventSource, bytes.NewBufferString(body))
	reqCreate.Header.Set("X-API-Key", opKey)
	reqCreate.Header.Set("Idempotency-Key", "idem-f62-1")
	recCreate := httptest.NewRecorder()
	h.ServeCreate(recCreate, reqCreate)
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", recCreate.Code, recCreate.Body.String())
	}
	if recCreate.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store")
	}
	var created f62.Record
	if err := json.Unmarshal(recCreate.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created: %v", err)
	}
	if created.DesignTool != "penpot" || created.SubstitutedCount != 2 || len(created.CMYKPalette) != 3 {
		t.Fatalf("unexpected compiled record fields: tool=%s sub=%d palette=%+v", created.DesignTool, created.SubstitutedCount, created.CMYKPalette)
	}
	if !created.QPDFVerified || created.PDFBytes == 0 || created.PDFSHA256 == "" || !strings.Contains(created.CompiledSVG, "Spring Release (2026)") {
		t.Fatalf("expected verified PDF and compiled SVG: %+v", created)
	}

	// Idempotency replay 200
	reqReplay := httptest.NewRequest(http.MethodPost, f62.EventSource, bytes.NewBufferString(body))
	reqReplay.Header.Set("X-API-Key", opKey)
	reqReplay.Header.Set("Idempotency-Key", "idem-f62-1")
	recReplay := httptest.NewRecorder()
	h.ServeCreate(recReplay, reqReplay)
	if recReplay.Code != http.StatusOK || recReplay.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected 200 replay, got %d", recReplay.Code)
	}

	// Idempotency conflict 409
	reqConflict := httptest.NewRequest(http.MethodPost, f62.EventSource, strings.NewReader(`{"frame_name":"Different","nodes":[{"id":"n1","type":"TEXT","text":"X"}]}`))
	reqConflict.Header.Set("X-API-Key", opKey)
	reqConflict.Header.Set("Idempotency-Key", "idem-f62-1")
	recConflict := httptest.NewRecorder()
	h.ServeCreate(recConflict, reqConflict)
	if recConflict.Code != http.StatusConflict {
		t.Fatalf("expected 409 conflict, got %d", recConflict.Code)
	}

	// List 200 (viewer allowed)
	reqList := httptest.NewRequest(http.MethodGet, f62.EventSource, nil)
	reqList.Header.Set("X-API-Key", viewerKey)
	recList := httptest.NewRecorder()
	h.ServeList(recList, reqList)
	if recList.Code != http.StatusOK || !strings.Contains(recList.Body.String(), created.ID) {
		t.Fatalf("expected 200 list containing created ID, got %d: %s", recList.Code, recList.Body.String())
	}

	// Get 200 (same tenant)
	reqGet := httptest.NewRequest(http.MethodGet, f62.EventSource+"/item/"+created.ID, nil)
	reqGet.Header.Set("X-API-Key", viewerKey)
	recGet := httptest.NewRecorder()
	h.ServeGet(recGet, reqGet, created.ID)
	if recGet.Code != http.StatusOK {
		t.Fatalf("expected 200 get, got %d", recGet.Code)
	}

	// Cross-tenant GET 404
	reqCross := httptest.NewRequest(http.MethodGet, f62.EventSource+"/item/"+created.ID, nil)
	reqCross.Header.Set("X-API-Key", otherKey)
	recCross := httptest.NewRecorder()
	h.ServeGet(recCross, reqCross, created.ID)
	if recCross.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant, got %d", recCross.Code)
	}

	// Update 200 + Stale Version 409
	reqUpd := httptest.NewRequest(http.MethodPut, f62.EventSource+"/update/"+created.ID, strings.NewReader(`{"expected_version":1,"frame_name":"Launch Flyer v2","bleed_mm":5}`))
	reqUpd.Header.Set("X-API-Key", opKey)
	recUpd := httptest.NewRecorder()
	h.ServeUpdate(recUpd, reqUpd, created.ID)
	if recUpd.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d: %s", recUpd.Code, recUpd.Body.String())
	}
	var updated f62.Record
	if err := json.Unmarshal(recUpd.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 || updated.FrameName != "Launch Flyer v2" || updated.BleedMM != 5 || !updated.QPDFVerified {
		t.Fatalf("unexpected updated record: %+v", updated)
	}

	reqStale := httptest.NewRequest(http.MethodPut, f62.EventSource+"/update/"+created.ID, strings.NewReader(`{"expected_version":1,"frame_name":"Stale"}`))
	reqStale.Header.Set("X-API-Key", opKey)
	recStale := httptest.NewRecorder()
	h.ServeUpdate(recStale, reqStale, created.ID)
	if recStale.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale version, got %d", recStale.Code)
	}

	// Delete 200 + immutable usage ledger check
	usageBefore, _ := store.TotalUsage(context.Background(), "tenant-a", f62.FeatureID)
	reqDel := httptest.NewRequest(http.MethodDelete, f62.EventSource+"/delete/"+created.ID, nil)
	reqDel.Header.Set("X-API-Key", opKey)
	recDel := httptest.NewRecorder()
	h.ServeDelete(recDel, reqDel, created.ID)
	if recDel.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", recDel.Code)
	}
	usageAfter, _ := store.TotalUsage(context.Background(), "tenant-a", f62.FeatureID)
	if usageAfter != usageBefore || usageAfter < 4 {
		t.Fatalf("usage ledger must be immutable: before=%d after=%d", usageBefore, usageAfter)
	}
}
