package f42_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f42"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	testSecret   = "ci-gootrjberg-f42-signing-secret-32-bytes-minimum"
	alphaOpKey   = "f42-alpha-op-key"
	alphaViewKey = "f42-alpha-view-key"
	betaOpKey    = "f42-beta-op-key"
)

func setupHandler(t *testing.T) *f42.Handler {
	t.Helper()
	t.Setenv(auth.SigningSecretEnvVar, testSecret)
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f42-state.json"), nil)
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
	return f42.NewHandler(store, guard, prodruntime.NewTenantResilience(50, 100), prodruntime.NewEventRing())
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

func TestPDFVT3Streaming_RealPDF_Auth_Isolation_Locking_SoftDelete(t *testing.T) {
	h := setupHandler(t)

	payload := f42.CreateRequest{
		TemplateRef:    "monthly-statement-v3",
		DataFormat:     "jsonl",
		RecordCount:    2500,
		SharedXObjects: []string{"logo_hdr", "legal_ftr"},
		DedupEnabled:   true,
	}

	// Auth checks.
	unauthRec := httptest.NewRecorder()
	h.ServeCreate(unauthRec, doJSON(t, http.MethodPost, f42.EventSource, "", payload))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", unauthRec.Code)
	}
	forbidRec := httptest.NewRecorder()
	h.ServeCreate(forbidRec, doJSON(t, http.MethodPost, f42.EventSource, alphaViewKey, payload))
	if forbidRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", forbidRec.Code)
	}

	// Create generates real PDF/VT-3 capped to 10 sample pages while recording full record_count.
	createRec := httptest.NewRecorder()
	h.ServeCreate(createRec, doJSON(t, http.MethodPost, f42.EventSource, alphaOpKey, payload))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d body=%s", createRec.Code, createRec.Body.String())
	}
	var created f42.Record
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if !created.PDFVTVerified {
		t.Fatalf("expected pdf_vt_verified=true")
	}
	if created.RecordCount != 2500 {
		t.Fatalf("expected full record_count=2500, got %d", created.RecordCount)
	}
	if created.RenderedSamplePages != 10 {
		t.Fatalf("expected rendered_sample_pages=10 (capped), got %d", created.RenderedSamplePages)
	}
	rawPDF, err := base64.StdEncoding.DecodeString(created.PDFBase64)
	if err != nil {
		t.Fatalf("decode pdf_base64: %v", err)
	}
	if !bytes.HasPrefix(rawPDF, []byte("%PDF-")) {
		t.Fatalf("expected %%PDF- header in generated PDF/VT-3 bytes")
	}
	if created.PDFBytesLen != len(rawPDF) {
		t.Fatalf("expected pdf_bytes_len=%d, got %d", len(rawPDF), created.PDFBytesLen)
	}

	// Tenant isolation.
	crossRec := httptest.NewRecorder()
	h.ServeGet(crossRec, doJSON(t, http.MethodGet, f42.EventSource+"/item/"+created.ID, betaOpKey, nil), created.ID)
	if crossRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant get, got %d", crossRec.Code)
	}

	// Optimistic locking update & conflict.
	updBody := f42.UpdateRequest{ExpectedVersion: 1, RecordCount: 4}
	updRec := httptest.NewRecorder()
	h.ServeUpdate(updRec, doJSON(t, http.MethodPut, f42.EventSource+"/update/"+created.ID, alphaOpKey, updBody), created.ID)
	if updRec.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d body=%s", updRec.Code, updRec.Body.String())
	}
	var updated f42.Record
	if err := json.Unmarshal(updRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode updated: %v", err)
	}
	if updated.Version != 2 || updated.RenderedSamplePages != 4 || !updated.PDFVTVerified {
		t.Fatalf("unexpected updated record: version=%d samplePages=%d verified=%t", updated.Version, updated.RenderedSamplePages, updated.PDFVTVerified)
	}

	staleRec := httptest.NewRecorder()
	h.ServeUpdate(staleRec, doJSON(t, http.MethodPut, f42.EventSource+"/update/"+created.ID, alphaOpKey, updBody), created.ID)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale version conflict, got %d", staleRec.Code)
	}

	// Soft-delete.
	delRec := httptest.NewRecorder()
	h.ServeDelete(delRec, doJSON(t, http.MethodDelete, f42.EventSource+"/delete/"+created.ID, alphaOpKey, nil), created.ID)
	if delRec.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", delRec.Code)
	}
	afterDelRec := httptest.NewRecorder()
	h.ServeGet(afterDelRec, doJSON(t, http.MethodGet, f42.EventSource+"/item/"+created.ID, alphaOpKey, nil), created.ID)
	if afterDelRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", afterDelRec.Code)
	}
}
