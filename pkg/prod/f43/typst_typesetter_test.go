package f43_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f43"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	testSecret   = "ci-gootrjberg-f43-signing-secret-32-bytes-minimum"
	alphaOpKey   = "f43-alpha-op-key"
	alphaViewKey = "f43-alpha-view-key"
	betaOpKey    = "f43-beta-op-key"
)

func setupHandler(t *testing.T) *f43.Handler {
	t.Helper()
	t.Setenv(auth.SigningSecretEnvVar, testSecret)
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f43-state.json"), nil)
	if err != nil {
		t.Fatalf("OpenDurableStore: %v", err)
	}
	ctx := context.Background()
	keys := []db.APIKeyRecord{
		{ID: "k1", TenantID: "tenant-alpha", ActorID: "op-1", LookupHash: db.HashAPIKey(alphaOpKey), Roles: []string{"operator"}},
		{ID: "k2", TenantID: "tenant-alpha", ActorID: "view-1", LookupHash: db.HashAPIKey(alphaViewKey), Roles: []string{"viewer"}},
		{ID: "k3", TenantID: "tenant-beta", ActorID: "op-2", LookupHash: db.HashAPIKey(betaOpKey), Roles: []string{"operator"}},
	}
	for _, k := range keys {
		if err := store.UpsertAPIKey(ctx, k); err != nil {
			t.Fatalf("UpsertAPIKey: %v", err)
		}
	}
	guard, err := auth.NewGuard(store, []byte(testSecret))
	if err != nil {
		t.Fatalf("NewGuard: %v", err)
	}
	return f43.NewHandler(store, guard, prodruntime.NewTenantResilience(50, 100), prodruntime.NewEventRing())
}

func doJSON(t *testing.T, method, target, apiKey string, body any) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode request: %v", err)
		}
	}
	req := httptest.NewRequest(method, target, &buf)
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	return req
}

func TestTypstTypesetter_RealCompile_Auth_Isolation_Locking_SoftDelete(t *testing.T) {
	h := setupHandler(t)

	payload := f43.CreateRequest{
		SourceTypst: "= Annual Quantitative Report\n== Executive Summary\n$ E = m c^2 $\n- Growth: 14.2%\n#pagebreak()\n== Appendix\nDetailed calculations follow.",
		PDFStandard: "PDF/UA-2",
		MaxMemoryMB: 64,
		DataBundle:  map[string]any{"year": 2026, "quarter": "Q4"},
	}

	// Auth checks.
	unauthRec := httptest.NewRecorder()
	h.ServeCreate(unauthRec, doJSON(t, http.MethodPost, f43.EventSource, "", payload))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", unauthRec.Code)
	}
	forbidRec := httptest.NewRecorder()
	h.ServeCreate(forbidRec, doJSON(t, http.MethodPost, f43.EventSource, alphaViewKey, payload))
	if forbidRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", forbidRec.Code)
	}

	// Sandbox path traversal rejected.
	escapeRec := httptest.NewRecorder()
	h.ServeCreate(escapeRec, doJSON(t, http.MethodPost, f43.EventSource, alphaOpKey, f43.CreateRequest{
		SourceTypst: `#read("/etc/passwd")`,
	}))
	if escapeRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 sandbox rejection, got %d", escapeRec.Code)
	}

	// Create compiles multi-page PDF and verifies with QPDF.
	createRec := httptest.NewRecorder()
	h.ServeCreate(createRec, doJSON(t, http.MethodPost, f43.EventSource, alphaOpKey, payload))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d body=%s", createRec.Code, createRec.Body.String())
	}
	var created f43.Record
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if !created.QPDFVerified {
		t.Fatalf("expected qpdf_verified=true")
	}
	if created.VerifiedPageCount != 2 {
		t.Fatalf("expected verified_page_count=2, got %d", created.VerifiedPageCount)
	}
	rawPDF, err := base64.StdEncoding.DecodeString(created.PDFBase64)
	if err != nil {
		t.Fatalf("decode pdf_base64: %v", err)
	}
	if !bytes.HasPrefix(rawPDF, []byte("%PDF-")) {
		t.Fatalf("expected %%PDF- header in compiled Typst PDF")
	}
	if created.CompiledPDFBytes != len(rawPDF) {
		t.Fatalf("expected compiled_pdf_bytes=%d, got %d", len(rawPDF), created.CompiledPDFBytes)
	}
	if !bytes.Contains(rawPDF, []byte("[H1] Annual Quantitative Report")) || !bytes.Contains(rawPDF, []byte("[EQ] E = m c^2")) {
		t.Fatalf("expected parsed heading and equation markers inside compiled PDF stream")
	}

	// Tenant isolation.
	crossRec := httptest.NewRecorder()
	h.ServeGet(crossRec, doJSON(t, http.MethodGet, f43.EventSource+"/item/"+created.ID, betaOpKey, nil), created.ID)
	if crossRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant get, got %d", crossRec.Code)
	}

	// Optimistic locking update & conflict.
	updBody := f43.UpdateRequest{
		ExpectedVersion: 1,
		PDFStandard:     "PDF/A-2b",
		SourceTypst:     "= Single Page Revision\nRevised text.",
	}
	updRec := httptest.NewRecorder()
	h.ServeUpdate(updRec, doJSON(t, http.MethodPut, f43.EventSource+"/update/"+created.ID, alphaOpKey, updBody), created.ID)
	if updRec.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d body=%s", updRec.Code, updRec.Body.String())
	}
	var updated f43.Record
	if err := json.Unmarshal(updRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode updated: %v", err)
	}
	if updated.Version != 2 || !updated.QPDFVerified || updated.VerifiedPageCount != 1 {
		t.Fatalf("unexpected updated record: version=%d qpdf=%t pages=%d", updated.Version, updated.QPDFVerified, updated.VerifiedPageCount)
	}

	staleRec := httptest.NewRecorder()
	h.ServeUpdate(staleRec, doJSON(t, http.MethodPut, f43.EventSource+"/update/"+created.ID, alphaOpKey, updBody), created.ID)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale version conflict, got %d", staleRec.Code)
	}

	// Soft-delete.
	delRec := httptest.NewRecorder()
	h.ServeDelete(delRec, doJSON(t, http.MethodDelete, f43.EventSource+"/delete/"+created.ID, alphaOpKey, nil), created.ID)
	if delRec.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", delRec.Code)
	}
	afterDelRec := httptest.NewRecorder()
	h.ServeGet(afterDelRec, doJSON(t, http.MethodGet, f43.EventSource+"/item/"+created.ID, alphaOpKey, nil), created.ID)
	if afterDelRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", afterDelRec.Code)
	}
}
