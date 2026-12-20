package f52

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	testOpKey     = "f52-operator-secret-key-001"
	testViewerKey = "f52-viewer-secret-key-002"
	testOtherKey  = "f52-other-tenant-key-003"
)

func newTestHandler(t *testing.T) *Handler {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f52-state.json"), nil)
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

func TestSTEMTypesetter_VectorSVGAndArchivalPDF(t *testing.T) {
	h := newTestHandler(t)

	rec, req := doJSONRequest(t, http.MethodPost, EventSource, testOpKey, CreateRequest{
		NotationEngine:  "latex_svg",
		MathExpressions: []string{`\int_0^\infty e^{-x} dx = 1`},
		SmilesMolecules: []string{"CCO"},
	})
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d body=%s", rec.Code, rec.Body.String())
	}

	var created Record
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal record: %v", err)
	}
	if !strings.Contains(created.SVGMarkup, "<svg") || !strings.Contains(created.SVGMarkup, "</svg>") {
		t.Fatalf("expected valid SVG markup, got %q", created.SVGMarkup)
	}
	if !strings.Contains(created.SVGMarkup, "∫") || !strings.Contains(created.SVGMarkup, "∞") {
		t.Fatalf("expected normalized LaTeX math symbols in SVG, got %q", created.SVGMarkup)
	}
	if !strings.Contains(created.SVGMarkup, "<line") {
		t.Fatalf("expected SMILES bond line elements in SVG, got %q", created.SVGMarkup)
	}
	if created.SVGBytes != len(created.SVGMarkup) || created.SVGBytes <= 0 {
		t.Fatalf("expected svg_bytes=%d to match markup len=%d", created.SVGBytes, len(created.SVGMarkup))
	}
	if created.RenderedTokens <= 0 {
		t.Fatalf("expected rendered_tokens > 0, got %d", created.RenderedTokens)
	}
	if created.PDFBytesLen <= 0 {
		t.Fatalf("expected pdf_bytes_len > 0, got %d", created.PDFBytesLen)
	}
}

func TestSTEMTypesetter_AuthSecurityAndOptimisticLocking(t *testing.T) {
	h := newTestHandler(t)

	payload := CreateRequest{
		NotationEngine:  "mathml4",
		MathExpressions: []string{"E = mc^2"},
		SmilesMolecules: []string{"CC(=O)O"},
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

	// XSS rejection -> 400
	xssRec, xssReq := doJSONRequest(t, http.MethodPost, EventSource, testOpKey, CreateRequest{
		NotationEngine:  "mathml4",
		MathExpressions: []string{"<script>alert(1)</script>"},
	})
	h.ServeCreate(xssRec, xssReq)
	if xssRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for XSS expression, got %d", xssRec.Code)
	}

	// Valid create -> 201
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
		NotationEngine:  "typst_math",
		MathExpressions: []string{`\alpha + \beta = \gamma`},
	})
	h.ServeUpdate(updRec, updReq, created.ID)
	if updRec.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d body=%s", updRec.Code, updRec.Body.String())
	}
	var updated Record
	if err := json.Unmarshal(updRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 || updated.SVGBytes <= 0 || updated.PDFBytesLen <= 0 || !strings.Contains(updated.SVGMarkup, "α") {
		t.Fatalf("unexpected updated record: version=%d svg_bytes=%d pdf_len=%d", updated.Version, updated.SVGBytes, updated.PDFBytesLen)
	}

	// Stale version update -> 409
	staleRec, staleReq := doJSONRequest(t, http.MethodPut, EventSource+"/update/"+created.ID, testOpKey, UpdateRequest{
		ExpectedVersion: 1,
		NotationEngine:  "latex_svg",
	})
	h.ServeUpdate(staleRec, staleReq, created.ID)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale version, got %d", staleRec.Code)
	}
}
