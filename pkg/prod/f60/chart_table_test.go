package f60_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f60"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF60Handler(t *testing.T) (*f60.Handler, *db.DurableStore, string, string, string) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f60.json"), nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	secret := []byte("f60-test-signing-secret-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	opKey := "f60-op-key-tenant-a"
	viewerKey := "f60-viewer-key-tenant-a"
	otherKey := "f60-op-key-tenant-b"
	for _, k := range []db.APIKeyRecord{
		{ID: "k1", TenantID: "tenant-a", ActorID: "op-a", LookupHash: db.HashAPIKey(opKey), Roles: []string{"operator"}},
		{ID: "k2", TenantID: "tenant-a", ActorID: "view-a", LookupHash: db.HashAPIKey(viewerKey), Roles: []string{"viewer"}},
		{ID: "k3", TenantID: "tenant-b", ActorID: "op-b", LookupHash: db.HashAPIKey(otherKey), Roles: []string{"operator"}},
	} {
		if err := store.UpsertAPIKey(context.Background(), k); err != nil {
			t.Fatalf("seed key: %v", err)
		}
	}
	h := f60.NewHandler(store, guard, prodruntime.NewTenantResilience(100, 200), prodruntime.NewEventRing())
	return h, store, opKey, viewerKey, otherKey
}

func TestChartTableDualEmbeddingGenerators(t *testing.T) {
	headers := []string{"Quarter", "Revenue ($M)", "Notes"}
	rows := [][]string{
		{"Q1 <2026>", "12.5", "Alpha & Beta"},
		{"Q2", "18.0", "Growth"},
	}

	barSVG := f60.BuildChartSVG("Revenue <FY26>", "bar", headers, rows, "Bar summary & details")
	if !strings.Contains(barSVG, `role="img"`) || !strings.Contains(barSVG, `aria-label="Revenue &lt;FY26&gt;"`) {
		t.Fatalf("bar SVG missing ARIA attributes: %s", barSVG)
	}
	if !strings.Contains(barSVG, "<title>Revenue &lt;FY26&gt;</title>") || !strings.Contains(barSVG, "<desc>Bar summary &amp; details</desc>") {
		t.Fatalf("bar SVG missing escaped title/desc: %s", barSVG)
	}
	if !strings.Contains(barSVG, "<rect ") {
		t.Fatalf("bar SVG missing plotted rect bars: %s", barSVG)
	}

	lineSVG := f60.BuildChartSVG("Trend", "line", headers, rows, "Line summary")
	if !strings.Contains(lineSVG, "<polyline ") {
		t.Fatalf("line SVG missing polyline: %s", lineSVG)
	}

	tableHTML := f60.BuildAccessibleTableHTML("Revenue <FY26>", headers, rows)
	for _, want := range []string{
		"<table>",
		"<caption>Revenue &lt;FY26&gt;</caption>",
		"<thead><tr>",
		`<th scope="col">Quarter</th>`,
		`<th scope="col">Revenue ($M)</th>`,
		"<tbody>",
		"<td>Q1 &lt;2026&gt;</td>",
		"<td>Alpha &amp; Beta</td>",
	} {
		if !strings.Contains(tableHTML, want) {
			t.Fatalf("table HTML missing %q: %s", want, tableHTML)
		}
	}
}

func TestChartTableCRUDLifecycle(t *testing.T) {
	h, store, opKey, viewerKey, otherKey := setupF60Handler(t)

	// Unauthenticated 401
	req401 := httptest.NewRequest(http.MethodPost, f60.EventSource, strings.NewReader(`{}`))
	rec401 := httptest.NewRecorder()
	h.ServeCreate(rec401, req401)
	if rec401.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec401.Code)
	}

	// Viewer role 403
	req403 := httptest.NewRequest(http.MethodPost, f60.EventSource, strings.NewReader(`{}`))
	req403.Header.Set("X-API-Key", viewerKey)
	rec403 := httptest.NewRecorder()
	h.ServeCreate(rec403, req403)
	if rec403.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", rec403.Code)
	}

	// Validation error 400 (mismatched row length)
	badBody := `{"chart_title":"Bad Table","headers":["Label","Value","Unit"],"rows":[["A","10"]]}`
	req400 := httptest.NewRequest(http.MethodPost, f60.EventSource, strings.NewReader(badBody))
	req400.Header.Set("X-API-Key", opKey)
	rec400 := httptest.NewRecorder()
	h.ServeCreate(rec400, req400)
	if rec400.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for mismatched row length, got %d: %s", rec400.Code, rec400.Body.String())
	}

	// Create 201 with Idempotency-Key
	body := `{"chart_title":"Quarterly Sales","chart_type":"bar","headers":["Quarter","Sales"],"rows":[["Q1","100"],["Q2","150"],["Q3","210"]]}`
	reqCreate := httptest.NewRequest(http.MethodPost, f60.EventSource, bytes.NewBufferString(body))
	reqCreate.Header.Set("X-API-Key", opKey)
	reqCreate.Header.Set("Idempotency-Key", "idem-f60-1")
	recCreate := httptest.NewRecorder()
	h.ServeCreate(recCreate, reqCreate)
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", recCreate.Code, recCreate.Body.String())
	}
	if recCreate.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store")
	}
	var created f60.Record
	if err := json.Unmarshal(recCreate.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created: %v", err)
	}
	if created.Version != 1 || created.CellCount != 6 || !created.StructTreeTableTag || !created.QPDFVerified || created.PDFBytes == 0 || created.PDFSHA256 == "" {
		t.Fatalf("unexpected created record: %+v", created)
	}
	if !strings.Contains(created.ChartSVG, `<svg`) || !strings.Contains(created.AccessibleTableHTML, `<th scope="col">Quarter</th>`) {
		t.Fatalf("missing SVG or semantic HTML table in created record")
	}
	if created.AriaSummary == "" {
		t.Fatalf("expected auto-generated aria_summary")
	}

	// Idempotency replay 200
	reqReplay := httptest.NewRequest(http.MethodPost, f60.EventSource, bytes.NewBufferString(body))
	reqReplay.Header.Set("X-API-Key", opKey)
	reqReplay.Header.Set("Idempotency-Key", "idem-f60-1")
	recReplay := httptest.NewRecorder()
	h.ServeCreate(recReplay, reqReplay)
	if recReplay.Code != http.StatusOK || recReplay.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected 200 replay, got %d", recReplay.Code)
	}

	// Idempotency conflict 409
	reqConflict := httptest.NewRequest(http.MethodPost, f60.EventSource, strings.NewReader(`{"chart_title":"Different","headers":["A","B"],"rows":[["x","1"]]}`))
	reqConflict.Header.Set("X-API-Key", opKey)
	reqConflict.Header.Set("Idempotency-Key", "idem-f60-1")
	recConflict := httptest.NewRecorder()
	h.ServeCreate(recConflict, reqConflict)
	if recConflict.Code != http.StatusConflict {
		t.Fatalf("expected 409 idempotency conflict, got %d", recConflict.Code)
	}

	// List 200 (viewer allowed)
	reqList := httptest.NewRequest(http.MethodGet, f60.EventSource, nil)
	reqList.Header.Set("X-API-Key", viewerKey)
	recList := httptest.NewRecorder()
	h.ServeList(recList, reqList)
	if recList.Code != http.StatusOK {
		t.Fatalf("expected 200 list, got %d", recList.Code)
	}

	// Get 200 (viewer allowed)
	reqGet := httptest.NewRequest(http.MethodGet, f60.EventSource+"/"+created.ID, nil)
	reqGet.Header.Set("X-API-Key", viewerKey)
	recGet := httptest.NewRecorder()
	h.ServeGet(recGet, reqGet, created.ID)
	if recGet.Code != http.StatusOK {
		t.Fatalf("expected 200 get, got %d", recGet.Code)
	}

	// Download artifact 200 with real /StructTreeRoot and /MarkInfo
	reqDL := httptest.NewRequest(http.MethodGet, f60.EventSource+"/"+created.ID+"?download=true", nil)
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
	if !bytes.Contains(dlBytes, []byte("/StructTreeRoot")) || !bytes.Contains(dlBytes, []byte("/MarkInfo")) {
		t.Fatalf("expected downloaded PDF to contain /StructTreeRoot and /MarkInfo")
	}

	// Cross-tenant GET 404
	reqCross := httptest.NewRequest(http.MethodGet, f60.EventSource+"/"+created.ID, nil)
	reqCross.Header.Set("X-API-Key", otherKey)
	recCross := httptest.NewRecorder()
	h.ServeGet(recCross, reqCross, created.ID)
	if recCross.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant, got %d", recCross.Code)
	}

	// Update 200 + Optimistic Locking 409
	reqUpd := httptest.NewRequest(http.MethodPut, f60.EventSource+"/"+created.ID, strings.NewReader(`{"expected_version":1,"chart_type":"line","chart_title":"Quarterly Sales Trend"}`))
	reqUpd.Header.Set("X-API-Key", opKey)
	recUpd := httptest.NewRecorder()
	h.ServeUpdate(recUpd, reqUpd, created.ID)
	if recUpd.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d: %s", recUpd.Code, recUpd.Body.String())
	}
	var updated f60.Record
	if err := json.Unmarshal(recUpd.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 || updated.ChartType != "line" || !strings.Contains(updated.ChartSVG, "<polyline ") {
		t.Fatalf("unexpected updated record: %+v", updated)
	}

	reqStale := httptest.NewRequest(http.MethodPut, f60.EventSource+"/"+created.ID, strings.NewReader(`{"expected_version":1,"chart_type":"area"}`))
	reqStale.Header.Set("X-API-Key", opKey)
	recStale := httptest.NewRecorder()
	h.ServeUpdate(recStale, reqStale, created.ID)
	if recStale.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale version, got %d", recStale.Code)
	}

	// Delete 200 + immutable usage ledger check
	usageBefore, _ := store.TotalUsage(context.Background(), "tenant-a", f60.FeatureID)
	reqDel := httptest.NewRequest(http.MethodDelete, f60.EventSource+"/"+created.ID, nil)
	reqDel.Header.Set("X-API-Key", opKey)
	recDel := httptest.NewRecorder()
	h.ServeDelete(recDel, reqDel, created.ID)
	if recDel.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", recDel.Code)
	}
	usageAfter, _ := store.TotalUsage(context.Background(), "tenant-a", f60.FeatureID)
	if usageAfter != usageBefore || usageAfter < 6 {
		t.Fatalf("usage ledger must be immutable: before=%d after=%d", usageBefore, usageAfter)
	}
}
