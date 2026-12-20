package f80_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f80"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF80(t *testing.T) (*f80.Handler, *db.DurableStore, string, string, string) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "state.json"), nil)
	if err != nil {
		t.Fatalf("open durable store: %v", err)
	}
	secret := []byte("test-gootrjberg-signing-secret-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	opKey := "f80-op-key-1"
	viewerKey := "f80-viewer-key-1"
	otherKey := "f80-other-tenant-key"
	ctx := context.Background()
	for _, rec := range []db.APIKeyRecord{
		{ID: "k1", TenantID: "tenant-a", ActorID: "act-op", LookupHash: db.HashAPIKey(opKey), Roles: []string{"operator"}},
		{ID: "k2", TenantID: "tenant-a", ActorID: "act-view", LookupHash: db.HashAPIKey(viewerKey), Roles: []string{"viewer"}},
		{ID: "k3", TenantID: "tenant-b", ActorID: "act-other", LookupHash: db.HashAPIKey(otherKey), Roles: []string{"operator"}},
	} {
		if err := store.UpsertAPIKey(ctx, rec); err != nil {
			t.Fatalf("upsert key: %v", err)
		}
	}
	h := f80.NewHandler(store, guard, prodruntime.NewTenantResilience(50, 100), prodruntime.NewEventRing())
	return h, store, opKey, viewerKey, otherKey
}

func TestF80NLExecutionFullLifecycleAndRealPDFDownload(t *testing.T) {
	h, store, opKey, viewerKey, otherKey := setupF80(t)

	// 1. Unauthenticated request -> 401
	req := httptest.NewRequest(http.MethodPost, f80.DedicatedPath, strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthenticated, got %d", rec.Code)
	}

	// 2. Viewer role on POST -> 403
	req = httptest.NewRequest(http.MethodPost, f80.DedicatedPath, strings.NewReader(`{"brief_title":"t","natural_language_brief":"b"}`))
	req.Header.Set("X-API-Key", viewerKey)
	rec = httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for viewer role, got %d", rec.Code)
	}

	// 3. Cyclic plan_dag -> 400 (Kahn's DAG cycle rejection)
	cyclicBody := `{"brief_title":"cyclic","natural_language_brief":"run cyclic dag","plan_dag":{"a":["b"],"b":["a"]}}`
	req = httptest.NewRequest(http.MethodPost, f80.DedicatedPath, strings.NewReader(cyclicBody))
	req.Header.Set("X-API-Key", opKey)
	rec = httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for cyclic plan_dag, got %d: %s", rec.Code, rec.Body.String())
	}

	// 4. max_repair_iterations > 3 -> 400 (hard ceiling enforcement)
	ceilingBody := `{"brief_title":"over-repair","natural_language_brief":"exceed repair ceiling","max_repair_iterations":4}`
	req = httptest.NewRequest(http.MethodPost, f80.DedicatedPath, strings.NewReader(ceilingBody))
	req.Header.Set("X-API-Key", opKey)
	rec = httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for max_repair_iterations > 3, got %d: %s", rec.Code, rec.Body.String())
	}

	// 5. Create with require_hitl_approval: true + Idempotency-Key -> 201
	body := `{"brief_title":"board-report","natural_language_brief":"Generate accessible PDF/UA-2 board summary","tools":["render_html_to_pdf","validate_pdfa_pdfua"],"plan_dag":{"render_html_to_pdf":["validate_pdfa_pdfua"],"validate_pdfa_pdfua":[]},"pdf_standard":"PDF/UA-2","max_pages":10,"max_repair_iterations":2,"max_cost_usd":5.0,"require_hitl_approval":true}`
	req = httptest.NewRequest(http.MethodPost, f80.DedicatedPath, strings.NewReader(body))
	req.Header.Set("X-API-Key", opKey)
	req.Header.Set("Idempotency-Key", "idem-f80-1")
	rec = httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var created f80.NLExecutionRecord
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if created.ExecutionStatus != "awaiting_hitl_approval" || created.HITLApproved {
		t.Fatalf("expected awaiting_hitl_approval with hitl_approved=false, got status=%q hitl_approved=%t", created.ExecutionStatus, created.HITLApproved)
	}
	if !created.PDFValid || created.ArtifactBytes <= 0 {
		t.Fatalf("expected valid PDF artifact with bytes > 0, got %+v", created)
	}

	// 6. Idempotency replay -> 200 with X-Idempotency-Replayed: true
	req = httptest.NewRequest(http.MethodPost, f80.DedicatedPath, strings.NewReader(body))
	req.Header.Set("X-API-Key", opKey)
	req.Header.Set("Idempotency-Key", "idem-f80-1")
	rec = httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected 200 idempotent replay with header, got %d (X-Idempotency-Replayed=%q)", rec.Code, rec.Header().Get("X-Idempotency-Replayed"))
	}

	// 7. Real binary PDF download via ?download=true
	req = httptest.NewRequest(http.MethodGet, f80.DedicatedPath+"?id="+created.ID+"&download=true", nil)
	req.Header.Set("X-API-Key", viewerKey)
	rec = httptest.NewRecorder()
	h.ServeGet(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "application/pdf") {
		t.Fatalf("expected 200 application/pdf download, got %d (%s)", rec.Code, rec.Header().Get("Content-Type"))
	}
	if rec.Header().Get("X-Artifact-SHA256") == "" {
		t.Fatalf("expected non-empty X-Artifact-SHA256 header")
	}
	pdfBytes := rec.Body.Bytes()
	if !bytes.HasPrefix(pdfBytes, []byte("%PDF-")) || !bytes.Contains(pdfBytes, []byte("/StructTreeRoot")) {
		t.Fatalf("expected real %%PDF- bytes containing /StructTreeRoot")
	}

	// 8. Cross-tenant isolation -> 404
	req = httptest.NewRequest(http.MethodGet, f80.DedicatedPath+"?id="+created.ID, nil)
	req.Header.Set("X-API-Key", otherKey)
	rec = httptest.NewRecorder()
	h.ServeGet(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for cross-tenant read, got %d", rec.Code)
	}

	// 9. Optimistic locking PUT with approve_hitl: true -> completed; stale version -> 409
	upd := `{"id":"` + created.ID + `","expected_version":1,"approve_hitl":true}`
	req = httptest.NewRequest(http.MethodPut, f80.DedicatedPath, strings.NewReader(upd))
	req.Header.Set("X-API-Key", opKey)
	rec = httptest.NewRecorder()
	h.ServeUpdate(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d: %s", rec.Code, rec.Body.String())
	}
	var updated f80.NLExecutionRecord
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode updated: %v", err)
	}
	if updated.ExecutionStatus != "completed" || !updated.HITLApproved || updated.Version != 2 {
		t.Fatalf("expected completed with hitl_approved=true and version=2, got status=%q hitl_approved=%t version=%d", updated.ExecutionStatus, updated.HITLApproved, updated.Version)
	}
	req = httptest.NewRequest(http.MethodPut, f80.DedicatedPath, strings.NewReader(upd))
	req.Header.Set("X-API-Key", opKey)
	rec = httptest.NewRecorder()
	h.ServeUpdate(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on stale expected_version, got %d", rec.Code)
	}

	// 10. SSE GET .../events returns text/event-stream CloudEvent
	req = httptest.NewRequest(http.MethodGet, f80.DedicatedPath+"/events", nil)
	req.Header.Set("X-API-Key", viewerKey)
	rec = httptest.NewRecorder()
	h.ServeEvents(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("expected 200 text/event-stream, got %d (%s)", rec.Code, rec.Header().Get("Content-Type"))
	}
	if !strings.Contains(rec.Body.String(), "io.gootrjberg.f80.nl_execution.created") {
		t.Fatalf("expected SSE CloudEvent, got: %s", rec.Body.String())
	}

	// 11. Soft delete does NOT refund immutable usage ledger (store.TotalUsage stays 1)
	req = httptest.NewRequest(http.MethodDelete, f80.DedicatedPath+"?id="+created.ID, nil)
	req.Header.Set("X-API-Key", opKey)
	rec = httptest.NewRecorder()
	h.ServeDelete(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", rec.Code)
	}
	units, _ := store.TotalUsage(context.Background(), "tenant-a", f80.FeatureID)
	if units != 1 {
		t.Fatalf("expected immutable usage=1 after delete, got %d", units)
	}
}
