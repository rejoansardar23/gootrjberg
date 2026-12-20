package f41_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/engine"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f41"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	testSecret   = "ci-gootrjberg-f41-signing-secret-32-bytes-minimum"
	alphaOpKey   = "f41-alpha-op-key"
	alphaViewKey = "f41-alpha-view-key"
	betaOpKey    = "f41-beta-op-key"
)

func setupHandler(t *testing.T) *f41.Handler {
	t.Helper()
	t.Setenv(auth.SigningSecretEnvVar, testSecret)
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f41-state.json"), nil)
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
	return f41.NewHandler(store, guard, prodruntime.NewTenantResilience(50, 100), prodruntime.NewEventRing())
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

func TestPDFX6Preflight_RealEngine_Auth_Isolation_Locking_SoftDelete(t *testing.T) {
	h := setupHandler(t)

	payload := f41.CreateRequest{
		DocumentRef:           "brochure-2026.pdf",
		OutputIntentICC:       "FOGRA51",
		MinDPI:                300,
		FontsEmbedded:         true,
		TransparencyFlattened: true,
		PageCount:             3,
	}

	// Unauthenticated request returns 401.
	unauthRec := httptest.NewRecorder()
	h.ServeCreate(unauthRec, doJSON(t, http.MethodPost, f41.EventSource, "", payload))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", unauthRec.Code)
	}

	// Viewer cannot create (403).
	forbidRec := httptest.NewRecorder()
	h.ServeCreate(forbidRec, doJSON(t, http.MethodPost, f41.EventSource, alphaViewKey, payload))
	if forbidRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", forbidRec.Code)
	}

	// Create synthesizes real PDF/X-6, checks with QPDF & Ghostscript inkcov.
	createRec := httptest.NewRecorder()
	h.ServeCreate(createRec, doJSON(t, http.MethodPost, f41.EventSource, alphaOpKey, payload))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d body=%s", createRec.Code, createRec.Body.String())
	}
	var created f41.Record
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if !created.QPDFVerified {
		t.Fatalf("expected qpdf_verified=true, got false")
	}
	if created.VerifiedPageCount != 3 {
		t.Fatalf("expected verified_page_count=3, got %d", created.VerifiedPageCount)
	}
	if created.EngineUsed == "" {
		t.Fatalf("expected non-empty engine_used")
	}
	if created.PDFBytesLen <= 0 {
		t.Fatalf("expected pdf_bytes_len > 0, got %d", created.PDFBytesLen)
	}
	if len(created.InkCoverage) == 0 {
		t.Fatalf("expected non-empty ink_coverage from Ghostscript or fallback")
	}
	if !created.Ghent2026Compliant {
		t.Fatalf("expected ghent_2026_compliant=true, violations=%v", created.Violations)
	}

	// Tenant isolation: beta cannot read alpha's record.
	crossRec := httptest.NewRecorder()
	h.ServeGet(crossRec, doJSON(t, http.MethodGet, f41.EventSource+"/item/"+created.ID, betaOpKey, nil), created.ID)
	if crossRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant get, got %d", crossRec.Code)
	}

	// Optimistic locking update succeeds on version 1 and conflicts on stale version 1.
	updBody := f41.UpdateRequest{ExpectedVersion: 1, OutputIntentICC: "GRACoL2013"}
	updRec := httptest.NewRecorder()
	h.ServeUpdate(updRec, doJSON(t, http.MethodPut, f41.EventSource+"/update/"+created.ID, alphaOpKey, updBody), created.ID)
	if updRec.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d body=%s", updRec.Code, updRec.Body.String())
	}
	var updated f41.Record
	if err := json.Unmarshal(updRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode updated: %v", err)
	}
	if updated.Version != 2 || !updated.QPDFVerified || updated.OutputIntentICC != "GRACoL2013" {
		t.Fatalf("unexpected updated record: version=%d qpdf=%t icc=%s", updated.Version, updated.QPDFVerified, updated.OutputIntentICC)
	}

	staleRec := httptest.NewRecorder()
	h.ServeUpdate(staleRec, doJSON(t, http.MethodPut, f41.EventSource+"/update/"+created.ID, alphaOpKey, updBody), created.ID)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale version conflict, got %d", staleRec.Code)
	}

	// Soft-delete hides record from subsequent reads.
	delRec := httptest.NewRecorder()
	h.ServeDelete(delRec, doJSON(t, http.MethodDelete, f41.EventSource+"/delete/"+created.ID, alphaOpKey, nil), created.ID)
	if delRec.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", delRec.Code)
	}
	afterDelRec := httptest.NewRecorder()
	h.ServeGet(afterDelRec, doJSON(t, http.MethodGet, f41.EventSource+"/item/"+created.ID, alphaOpKey, nil), created.ID)
	if afterDelRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", afterDelRec.Code)
	}
}

func TestPDFX6Preflight_CustomPDFBase64(t *testing.T) {
	h := setupHandler(t)

	rawPDF, err := engine.BuildPDF([][]string{
		{"Custom Uploaded Page 1"},
		{"Custom Uploaded Page 2"},
	}, engine.PDFOptions{Title: "Custom PDF/X-6", PDFXProfile: "PDF/X-6"})
	if err != nil {
		t.Fatalf("BuildPDF: %v", err)
	}

	createRec := httptest.NewRecorder()
	h.ServeCreate(createRec, doJSON(t, http.MethodPost, f41.EventSource, alphaOpKey, f41.CreateRequest{
		DocumentRef:           "uploaded.pdf",
		OutputIntentICC:       "FOGRA52",
		MinDPI:                300,
		FontsEmbedded:         true,
		TransparencyFlattened: true,
		PageCount:             2,
		PDFBase64:             base64.StdEncoding.EncodeToString(rawPDF),
	}))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d body=%s", createRec.Code, createRec.Body.String())
	}
	var rec f41.Record
	if err := json.Unmarshal(createRec.Body.Bytes(), &rec); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !rec.QPDFVerified || rec.VerifiedPageCount != 2 || rec.PDFBytesLen != len(rawPDF) {
		t.Fatalf("unexpected custom pdf result: qpdf=%t pages=%d bytes=%d want=%d", rec.QPDFVerified, rec.VerifiedPageCount, rec.PDFBytesLen, len(rawPDF))
	}

	// Corrupt non-PDF bytes fail QPDF preflight check cleanly.
	badRec := httptest.NewRecorder()
	h.ServeCreate(badRec, doJSON(t, http.MethodPost, f41.EventSource, alphaOpKey, f41.CreateRequest{
		DocumentRef:           "corrupt.pdf",
		OutputIntentICC:       "FOGRA51",
		MinDPI:                300,
		FontsEmbedded:         true,
		TransparencyFlattened: true,
		PageCount:             1,
		PDFBase64:             base64.StdEncoding.EncodeToString([]byte("not-a-pdf")),
	}))
	if badRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 with QPDF_CHECK_FAILED violation, got %d body=%s", badRec.Code, badRec.Body.String())
	}
	var bad f41.Record
	if err := json.Unmarshal(badRec.Body.Bytes(), &bad); err != nil {
		t.Fatalf("decode bad: %v", err)
	}
	if bad.QPDFVerified || bad.Ghent2026Compliant {
		t.Fatalf("expected corrupt PDF to fail preflight, got qpdf=%t compliant=%t", bad.QPDFVerified, bad.Ghent2026Compliant)
	}
}
