package f53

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
	testOpKey     = "f53-operator-secret-key-001"
	testViewerKey = "f53-viewer-secret-key-002"
	testOtherKey  = "f53-other-tenant-key-003"
)

const sampleDXF = `0
SECTION
2
ENTITIES
0
LINE
8
WALLS
10
0
20
0
11
100
21
0
0
CIRCLE
8
ELECTRICAL
10
50
20
50
40
12
0
ENDSEC
0
EOF
`

func newTestHandler(t *testing.T) *Handler {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f53-state.json"), nil)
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

func TestCADBlueprint_RealDXFParsingAndPDFVerification(t *testing.T) {
	h := newTestHandler(t)

	// Explicit DXF source
	rec, req := doJSONRequest(t, http.MethodPost, EventSource, testOpKey, CreateRequest{
		CADSourceRef: "floorplan-a1.dxf",
		DXFSource:    sampleDXF,
		SheetFormat:  "ISO_A1",
		ScaleRatio:   "1:100",
		Layers:       []string{"WALLS", "ELECTRICAL"},
		PlotStyleCTB: "monochrome.ctb",
	})
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d body=%s", rec.Code, rec.Body.String())
	}

	var created Record
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal record: %v", err)
	}
	if created.ParsedEntityCount != 2 {
		t.Fatalf("expected parsed_entity_count=2, got %d", created.ParsedEntityCount)
	}
	if len(created.RenderedLayers) != 2 {
		t.Fatalf("expected 2 rendered_layers, got %v", created.RenderedLayers)
	}
	if !strings.Contains(created.SVGMarkup, `data-layer="WALLS"`) || !strings.Contains(created.SVGMarkup, `data-layer="ELECTRICAL"`) {
		t.Fatalf("expected layered DXF entities in SVG, got %q", created.SVGMarkup)
	}
	if !created.QPDFVerified {
		t.Fatalf("expected qpdf_verified=true")
	}
	if created.PDFBytesLen <= 0 {
		t.Fatalf("expected pdf_bytes_len > 0, got %d", created.PDFBytesLen)
	}

	// Synthesized DXF fallback when dxf_source is omitted
	synthRec, synthReq := doJSONRequest(t, http.MethodPost, EventSource, testOpKey, CreateRequest{
		CADSourceRef: "plumbing-a2.dxf",
		SheetFormat:  "ISO_A2",
		ScaleRatio:   "1:50",
		Layers:       []string{"WALLS", "PLUMBING", "HVAC"},
	})
	h.ServeCreate(synthRec, synthReq)
	if synthRec.Code != http.StatusCreated {
		t.Fatalf("synth create failed: %d body=%s", synthRec.Code, synthRec.Body.String())
	}
	var synth Record
	if err := json.Unmarshal(synthRec.Body.Bytes(), &synth); err != nil {
		t.Fatalf("unmarshal synth: %v", err)
	}
	if synth.ParsedEntityCount != 6 || len(synth.RenderedLayers) != 3 || !synth.QPDFVerified || synth.PDFBytesLen <= 0 {
		t.Fatalf("unexpected synth result: entities=%d layers=%v verified=%t pdf_len=%d",
			synth.ParsedEntityCount, synth.RenderedLayers, synth.QPDFVerified, synth.PDFBytesLen)
	}
}

func TestCADBlueprint_AuthSecurityAndOptimisticLocking(t *testing.T) {
	h := newTestHandler(t)

	payload := CreateRequest{
		CADSourceRef: "site-plan.dxf",
		SheetFormat:  "ARCH_D",
		ScaleRatio:   "1:200",
		Layers:       []string{"SITE", "GRADING"},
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

	// Path traversal rejection -> 400
	travRec, travReq := doJSONRequest(t, http.MethodPost, EventSource, testOpKey, CreateRequest{
		CADSourceRef: "../../etc/passwd.dxf",
		SheetFormat:  "ISO_A1",
		ScaleRatio:   "1:100",
		Layers:       []string{"WALLS"},
	})
	h.ServeCreate(travRec, travReq)
	if travRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for path traversal, got %d", travRec.Code)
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
		DXFSource:       sampleDXF,
		ScaleRatio:      "1:50",
	})
	h.ServeUpdate(updRec, updReq, created.ID)
	if updRec.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d body=%s", updRec.Code, updRec.Body.String())
	}
	var updated Record
	if err := json.Unmarshal(updRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 || updated.ParsedEntityCount != 2 || !updated.QPDFVerified || updated.PDFBytesLen <= 0 {
		t.Fatalf("unexpected updated record: version=%d entities=%d verified=%t pdf_len=%d",
			updated.Version, updated.ParsedEntityCount, updated.QPDFVerified, updated.PDFBytesLen)
	}

	// Stale version update -> 409
	staleRec, staleReq := doJSONRequest(t, http.MethodPut, EventSource+"/update/"+created.ID, testOpKey, UpdateRequest{
		ExpectedVersion: 1,
		ScaleRatio:      "1:500",
	})
	h.ServeUpdate(staleRec, staleReq, created.ID)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale version, got %d", staleRec.Code)
	}
}
