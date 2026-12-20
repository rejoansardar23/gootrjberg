package f51

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	testOpKey     = "f51-operator-secret-key-001"
	testViewerKey = "f51-viewer-secret-key-002"
	testOtherKey  = "f51-other-tenant-key-003"
)

func newTestHandler(t *testing.T) *Handler {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f51-state.json"), nil)
	if err != nil {
		t.Fatalf("OpenDurableStore: %v", err)
	}
	keys := []db.APIKeyRecord{
		{ID: "k1", TenantID: "tenant-a", ActorID: "op-a", LookupHash: db.HashAPIKey(testOpKey), Roles: []string{"operator"}},
		{ID: "k2", TenantID: "tenant-a", ActorID: "view-a", LookupHash: db.HashAPIKey(testViewerKey), Roles: []string{"viewer"}},
		{ID: "k3", TenantID: "tenant-b", ActorID: "op-b", LookupHash: db.HashAPIKey(testOtherKey), Roles: []string{"operator"}},
	}
	for _, k := range keys {
		if err := store.UpsertAPIKey(t.Context(), k); err != nil {
			t.Fatalf("UpsertAPIKey: %v", err)
		}
	}
	guard, err := auth.NewGuard(store, []byte("test-signing-secret-must-be-at-least-32-bytes-long"))
	if err != nil {
		t.Fatalf("NewGuard: %v", err)
	}
	return NewHandler(store, guard, prodruntime.NewTenantResilience(50, 100), prodruntime.NewEventRing())
}

func doJSONRequest(t *testing.T, method, path, apiKey string, body any) (*httptest.ResponseRecorder, *http.Request) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	return httptest.NewRecorder(), req
}

func TestPageBudgetSolver_IterativePDFVerification(t *testing.T) {
	h := newTestHandler(t)

	rec, req := doJSONRequest(t, http.MethodPost, EventSource, testOpKey, CreateRequest{
		DocumentRef:    "resume-v2.html",
		TargetPages:    1,
		EstimatedPages: 1.12,
		TolerancePct:   8.0,
		MaxPasses:      4,
	})
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d body=%s", rec.Code, rec.Body.String())
	}

	var created Record
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal record: %v", err)
	}
	if !created.Solved {
		t.Fatalf("expected solved=true, got false (scale=%.4f pages=%d)", created.SolvedFontScale, created.RenderedPageCount)
	}
	if !created.QPDFVerified {
		t.Fatalf("expected qpdf_verified=true")
	}
	if created.RenderedPageCount != created.TargetPages {
		t.Fatalf("expected rendered_page_count=%d, got %d", created.TargetPages, created.RenderedPageCount)
	}
	if created.PDFBytesLen <= 0 {
		t.Fatalf("expected pdf_bytes_len > 0, got %d", created.PDFBytesLen)
	}
	if created.CopyTrimHintNeeded {
		t.Fatalf("expected copy_trim_hint_needed=false when solved")
	}

	// Overflow case must flag copy_trim_hint_needed while still producing a verified PDF.
	ovRec, ovReq := doJSONRequest(t, http.MethodPost, EventSource, testOpKey, CreateRequest{
		DocumentRef:    "long-report.html",
		TargetPages:    1,
		EstimatedPages: 2.5,
		TolerancePct:   8.0,
		MaxPasses:      4,
	})
	h.ServeCreate(ovRec, ovReq)
	if ovRec.Code != http.StatusCreated {
		t.Fatalf("overflow create failed: %d body=%s", ovRec.Code, ovRec.Body.String())
	}
	var overflow Record
	if err := json.Unmarshal(ovRec.Body.Bytes(), &overflow); err != nil {
		t.Fatalf("unmarshal overflow: %v", err)
	}
	if overflow.Solved || !overflow.CopyTrimHintNeeded {
		t.Fatalf("expected unsolved overflow with copy_trim_hint_needed=true, got solved=%t hint=%t", overflow.Solved, overflow.CopyTrimHintNeeded)
	}
	if !overflow.QPDFVerified || overflow.PDFBytesLen <= 0 || overflow.RenderedPageCount <= overflow.TargetPages {
		t.Fatalf("unexpected overflow PDF result: verified=%t len=%d pages=%d target=%d",
			overflow.QPDFVerified, overflow.PDFBytesLen, overflow.RenderedPageCount, overflow.TargetPages)
	}
}

func TestPageBudgetSolver_AuthAndOptimisticLocking(t *testing.T) {
	h := newTestHandler(t)

	payload := CreateRequest{
		DocumentRef:    "brief.html",
		TargetPages:    2,
		EstimatedPages: 2.1,
		TolerancePct:   8.0,
		MaxPasses:      4,
	}

	// Unauthenticated create -> 401
	unauthRec, unauthReq := doJSONRequest(t, http.MethodPost, EventSource, "", payload)
	h.ServeCreate(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", unauthRec.Code)
	}

	// Viewer write -> 403
	forbRec, forbReq := doJSONRequest(t, http.MethodPost, EventSource, testViewerKey, payload)
	h.ServeCreate(forbRec, forbReq)
	if forbRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", forbRec.Code)
	}

	// Operator create -> 201
	createRec, createReq := doJSONRequest(t, http.MethodPost, EventSource, testOpKey, payload)
	h.ServeCreate(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d body=%s", createRec.Code, createRec.Body.String())
	}
	var created Record
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created: %v", err)
	}

	// Cross-tenant read -> 404
	crossRec, crossReq := doJSONRequest(t, http.MethodGet, EventSource+"/item/"+created.ID, testOtherKey, nil)
	h.ServeGet(crossRec, crossReq, created.ID)
	if crossRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant get, got %d", crossRec.Code)
	}

	// Optimistic lock update -> 200 (version 2)
	updRec, updReq := doJSONRequest(t, http.MethodPut, EventSource+"/update/"+created.ID, testOpKey, UpdateRequest{
		ExpectedVersion: 1,
		TargetPages:     3,
	})
	h.ServeUpdate(updRec, updReq, created.ID)
	if updRec.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d body=%s", updRec.Code, updRec.Body.String())
	}
	var updated Record
	if err := json.Unmarshal(updRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 || !updated.QPDFVerified || updated.PDFBytesLen <= 0 {
		t.Fatalf("unexpected updated record: version=%d verified=%t pdf_len=%d", updated.Version, updated.QPDFVerified, updated.PDFBytesLen)
	}

	// Stale version update -> 409
	staleRec, staleReq := doJSONRequest(t, http.MethodPut, EventSource+"/update/"+created.ID, testOpKey, UpdateRequest{
		ExpectedVersion: 1,
		TargetPages:     4,
	})
	h.ServeUpdate(staleRec, staleReq, created.ID)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale version, got %d", staleRec.Code)
	}
}
