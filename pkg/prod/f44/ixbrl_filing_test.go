package f44_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f44"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	testSecret   = "ci-gootrjberg-f44-signing-secret-32-bytes-minimum"
	alphaOpKey   = "f44-alpha-op-key"
	alphaViewKey = "f44-alpha-view-key"
	betaOpKey    = "f44-beta-op-key"
)

func setupHandler(t *testing.T) *f44.Handler {
	t.Helper()
	t.Setenv(auth.SigningSecretEnvVar, testSecret)
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f44-state.json"), nil)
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
	return f44.NewHandler(store, guard, prodruntime.NewTenantResilience(50, 100), prodruntime.NewEventRing())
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

func TestIXBRLFiling_SynthesizedAndExplicitXHTML_Auth_Isolation_Locking_SoftDelete(t *testing.T) {
	h := setupHandler(t)

	payload := f44.CreateRequest{
		FilingAuthority:   "SEC_EDGAR",
		TaxonomyVersion:   "us-gaap-2026",
		PDFArchiveProfile: "PDF/A-4",
		InlineFacts:       map[string]string{"Revenue": "14500000", "EntityName": "Acme Corp"},
		VisibleFacts:      map[string]string{"Revenue": "14500000", "EntityName": "Acme Corp"},
	}

	// Auth checks.
	unauthRec := httptest.NewRecorder()
	h.ServeCreate(unauthRec, doJSON(t, http.MethodPost, f44.EventSource, "", payload))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", unauthRec.Code)
	}
	forbidRec := httptest.NewRecorder()
	h.ServeCreate(forbidRec, doJSON(t, http.MethodPost, f44.EventSource, alphaViewKey, payload))
	if forbidRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", forbidRec.Code)
	}

	// Create synthesizes valid Inline XBRL XHTML, parses facts, renders & QPDF-verifies archival PDF.
	createRec := httptest.NewRecorder()
	h.ServeCreate(createRec, doJSON(t, http.MethodPost, f44.EventSource, alphaOpKey, payload))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d body=%s", createRec.Code, createRec.Body.String())
	}
	var created f44.Record
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if !created.QPDFVerified {
		t.Fatalf("expected qpdf_verified=true")
	}
	if created.PDFBytesLen <= 0 {
		t.Fatalf("expected pdf_bytes_len > 0, got %d", created.PDFBytesLen)
	}
	if len(created.ParsedFacts) != 2 {
		t.Fatalf("expected 2 parsed_facts from synthesized iXBRL XHTML, got %d (%+v)", len(created.ParsedFacts), created.ParsedFacts)
	}
	if !created.TagParityVerified {
		t.Fatalf("expected tag_parity_verified=true, mismatches=%v", created.ParityMismatches)
	}

	// Tenant isolation.
	crossRec := httptest.NewRecorder()
	h.ServeGet(crossRec, doJSON(t, http.MethodGet, f44.EventSource+"/item/"+created.ID, betaOpKey, nil), created.ID)
	if crossRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant get, got %d", crossRec.Code)
	}

	// Explicit xhtml_source update parses real XML facts and checks optimistic lock.
	customXHTML := `<?xml version="1.0" encoding="UTF-8"?><html xmlns="http://www.w3.org/1999/xhtml" xmlns:ix="http://www.xbrl.org/2013/inlineXBRL"><body><ix:nonFraction name="us-gaap:Revenues" contextRef="FY2026" unitRef="USD">18900000</ix:nonFraction></body></html>`
	updBody := f44.UpdateRequest{
		ExpectedVersion: 1,
		TaxonomyVersion: "us-gaap-2026.1",
		XHTMLSource:     customXHTML,
	}
	updRec := httptest.NewRecorder()
	h.ServeUpdate(updRec, doJSON(t, http.MethodPut, f44.EventSource+"/update/"+created.ID, alphaOpKey, updBody), created.ID)
	if updRec.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d body=%s", updRec.Code, updRec.Body.String())
	}
	var updated f44.Record
	if err := json.Unmarshal(updRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode updated: %v", err)
	}
	if updated.Version != 2 || len(updated.ParsedFacts) != 1 || updated.ParsedFacts[0].Name != "us-gaap:Revenues" || updated.ParsedFacts[0].Value != "18900000" {
		t.Fatalf("unexpected updated parsed facts: version=%d facts=%+v", updated.Version, updated.ParsedFacts)
	}

	staleRec := httptest.NewRecorder()
	h.ServeUpdate(staleRec, doJSON(t, http.MethodPut, f44.EventSource+"/update/"+created.ID, alphaOpKey, updBody), created.ID)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale version conflict, got %d", staleRec.Code)
	}

	// Soft-delete.
	delRec := httptest.NewRecorder()
	h.ServeDelete(delRec, doJSON(t, http.MethodDelete, f44.EventSource+"/delete/"+created.ID, alphaOpKey, nil), created.ID)
	if delRec.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", delRec.Code)
	}
	afterDelRec := httptest.NewRecorder()
	h.ServeGet(afterDelRec, doJSON(t, http.MethodGet, f44.EventSource+"/item/"+created.ID, alphaOpKey, nil), created.ID)
	if afterDelRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", afterDelRec.Code)
	}
}
