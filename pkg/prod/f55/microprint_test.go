package f55

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	testSigningSecret  = "ci-gootrjberg-verification-signing-secret-32-bytes-min"
	testOperatorKey    = "f55-alpha-operator-key-01"
	testViewerKey      = "f55-alpha-viewer-key-02"
	testBetaOperatorKy = "f55-beta-operator-key-03"
)

func setupTestHandler(t *testing.T) (*Handler, *db.DurableStore, *prodruntime.TenantResilience, *prodruntime.EventRing) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f55-state.json"), nil)
	if err != nil {
		t.Fatalf("OpenDurableStore: %v", err)
	}
	now := time.Now().UTC()
	keys := []db.APIKeyRecord{
		{
			ID:         "key-alpha-op",
			TenantID:   "tenant-alpha",
			ActorID:    "op-alpha-1",
			LookupHash: db.HashAPIKey(testOperatorKey),
			Roles:      []string{"operator"},
			CreatedAt:  now,
		},
		{
			ID:         "key-alpha-view",
			TenantID:   "tenant-alpha",
			ActorID:    "view-alpha-1",
			LookupHash: db.HashAPIKey(testViewerKey),
			Roles:      []string{"viewer"},
			CreatedAt:  now,
		},
		{
			ID:         "key-beta-op",
			TenantID:   "tenant-beta",
			ActorID:    "op-beta-1",
			LookupHash: db.HashAPIKey(testBetaOperatorKy),
			Roles:      []string{"operator"},
			CreatedAt:  now,
		},
	}
	for _, k := range keys {
		if err := store.UpsertAPIKey(context.Background(), k); err != nil {
			t.Fatalf("UpsertAPIKey: %v", err)
		}
	}
	guard, err := auth.NewGuard(store, []byte(testSigningSecret))
	if err != nil {
		t.Fatalf("NewGuard: %v", err)
	}
	res := prodruntime.NewTenantResilience(50, 100)
	events := prodruntime.NewEventRing()
	return NewHandler(store, guard, res, events), store, res, events
}

func doJSONReq(t *testing.T, method, target, apiKey string, body any) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, target, &buf)
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	return req
}

func TestMicroprint_CRUD_SVG_PDF_Idempotency_Lock_Isolation(t *testing.T) {
	h, store, _, _ := setupTestHandler(t)

	payload := CreateRequest{
		DocumentID:     "cert-degree-2026-001",
		DocumentTitle:  "Diploma Certificate 2026",
		PointSizePt:    0.5,
		PatternStyle:   "rosette",
		VoidPantograph: true,
		StrokeColor:    "#1B365D",
	}

	// Unauthenticated create -> 401
	unauthRec := httptest.NewRecorder()
	h.ServeCreate(unauthRec, doJSONReq(t, http.MethodPost, EventSource, "", payload))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauth, got %d", unauthRec.Code)
	}

	// Viewer role write -> 403
	forbidRec := httptest.NewRecorder()
	h.ServeCreate(forbidRec, doJSONReq(t, http.MethodPost, EventSource, testViewerKey, payload))
	if forbidRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 forbidden, got %d", forbidRec.Code)
	}

	// Operator create with Idempotency-Key -> 201 Created
	createReq := doJSONReq(t, http.MethodPost, EventSource, testOperatorKey, payload)
	createReq.Header.Set("Idempotency-Key", "idem-f55-001")
	createRec := httptest.NewRecorder()
	h.ServeCreate(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 created, got %d body=%s", createRec.Code, createRec.Body.String())
	}
	if cc := createRec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", cc)
	}

	var created Record
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created: %v", err)
	}
	if created.Version != 1 {
		t.Fatalf("expected version 1, got %d", created.Version)
	}
	if created.StrokeColor != "#1b365d" {
		t.Fatalf("expected normalized stroke_color #1b365d, got %q", created.StrokeColor)
	}
	expectedPrefix := "SIGNET-VERIFIED:cert-degree-2026-001:"
	if !strings.HasPrefix(created.MicroprintToken, expectedPrefix) || len(created.MicroprintToken) != len(expectedPrefix)+24 {
		t.Fatalf("unexpected microprint_token: %q", created.MicroprintToken)
	}
	if !strings.Contains(created.GuillocheSVG, "<svg") || !strings.Contains(created.GuillocheSVG, "void-pantograph") || !strings.Contains(created.GuillocheSVG, created.MicroprintToken) {
		t.Fatalf("expected valid SVG with void-pantograph and embedded token")
	}
	if created.VectorPathCount <= 0 {
		t.Fatalf("expected vector_path_count > 0, got %d", created.VectorPathCount)
	}
	if created.PDFBytes <= 0 || len(created.PDFSHA256) != 64 || !created.QPDFVerified || created.QPDFEngine == "" {
		t.Fatalf("expected valid QPDF-verified PDF output: bytes=%d sha=%q verified=%t engine=%q",
			created.PDFBytes, created.PDFSHA256, created.QPDFVerified, created.QPDFEngine)
	}

	// Idempotency replay with same key & payload -> 200 OK
	replayReq := doJSONReq(t, http.MethodPost, EventSource, testOperatorKey, payload)
	replayReq.Header.Set("Idempotency-Key", "idem-f55-001")
	replayRec := httptest.NewRecorder()
	h.ServeCreate(replayRec, replayReq)
	if replayRec.Code != http.StatusOK {
		t.Fatalf("expected 200 idempotency replay, got %d body=%s", replayRec.Code, replayRec.Body.String())
	}
	if replayRec.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected X-Idempotency-Replayed: true")
	}

	// Idempotency conflict with same key & different payload -> 409 Conflict
	diffPayload := payload
	diffPayload.PatternStyle = "wave"
	conflictReq := doJSONReq(t, http.MethodPost, EventSource, testOperatorKey, diffPayload)
	conflictReq.Header.Set("Idempotency-Key", "idem-f55-001")
	conflictRec := httptest.NewRecorder()
	h.ServeCreate(conflictRec, conflictReq)
	if conflictRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 idempotency conflict, got %d", conflictRec.Code)
	}

	// Viewer can list & get within tenant
	listRec := httptest.NewRecorder()
	h.ServeList(listRec, doJSONReq(t, http.MethodGet, EventSource, testViewerKey, nil))
	if listRec.Code != http.StatusOK {
		t.Fatalf("expected 200 list, got %d", listRec.Code)
	}
	getRec := httptest.NewRecorder()
	h.ServeGet(getRec, doJSONReq(t, http.MethodGet, EventSource+"/"+created.ID, testViewerKey, nil), created.ID)
	if getRec.Code != http.StatusOK {
		t.Fatalf("expected 200 get, got %d", getRec.Code)
	}
	dlRec := httptest.NewRecorder()
	h.ServeGet(dlRec, doJSONReq(t, http.MethodGet, EventSource+"?id="+created.ID+"&download=true", testViewerKey, nil), created.ID)
	if dlRec.Code != http.StatusOK || dlRec.Header().Get("X-Artifact-SHA256") == "" || !bytes.HasPrefix(dlRec.Body.Bytes(), []byte("%PDF-")) {
		t.Fatalf("expected 200 PDF artifact with %%PDF- header and X-Artifact-SHA256, got status=%d sha=%q len=%d", dlRec.Code, dlRec.Header().Get("X-Artifact-SHA256"), dlRec.Body.Len())
	}

	// Cross-tenant isolation -> 404
	crossGet := httptest.NewRecorder()
	h.ServeGet(crossGet, doJSONReq(t, http.MethodGet, EventSource+"/"+created.ID, testBetaOperatorKy, nil), created.ID)
	if crossGet.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant get, got %d", crossGet.Code)
	}
	crossDel := httptest.NewRecorder()
	h.ServeDelete(crossDel, doJSONReq(t, http.MethodDelete, EventSource+"/"+created.ID, testBetaOperatorKy, nil), created.ID)
	if crossDel.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant delete, got %d", crossDel.Code)
	}

	// Optimistic lock update -> 200 OK
	newPattern := "lattice"
	newPoint := 0.8
	newVoid := false
	newColor := "#0a2540"
	updRec := httptest.NewRecorder()
	h.ServeUpdate(updRec, doJSONReq(t, http.MethodPut, EventSource+"/"+created.ID, testOperatorKey, UpdateRequest{
		ExpectedVersion: 1,
		PatternStyle:    &newPattern,
		PointSizePt:     &newPoint,
		VoidPantograph:  &newVoid,
		StrokeColor:     &newColor,
	}), created.ID)
	if updRec.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d body=%s", updRec.Code, updRec.Body.String())
	}
	var updated Record
	if err := json.Unmarshal(updRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 || updated.PatternStyle != "lattice" || updated.VoidPantograph || updated.PointSizePt != 0.8 || updated.StrokeColor != "#0a2540" {
		t.Fatalf("unexpected updated fields: %+v", updated)
	}
	if updated.PDFSHA256 == created.PDFSHA256 {
		t.Fatalf("expected PDF SHA-256 to change after regenerating layer")
	}

	// Stale optimistic lock update -> 409 Conflict
	staleRec := httptest.NewRecorder()
	h.ServeUpdate(staleRec, doJSONReq(t, http.MethodPut, EventSource+"/"+created.ID, testOperatorKey, UpdateRequest{
		ExpectedVersion: 1,
		PatternStyle:    &newPattern,
	}), created.ID)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale version conflict, got %d", staleRec.Code)
	}

	// Record immutable usage before DELETE
	unitsBefore, costBefore := store.TotalUsage(context.Background(), "tenant-alpha", FeatureID)
	if unitsBefore != 2 || costBefore != 500 {
		t.Fatalf("expected usage units=2 cost=500 before delete, got units=%d cost=%d", unitsBefore, costBefore)
	}

	// Soft-delete -> 200 OK, subsequent GET -> 404, usage ledger preserved
	delRec := httptest.NewRecorder()
	h.ServeDelete(delRec, doJSONReq(t, http.MethodDelete, EventSource+"/"+created.ID, testOperatorKey, nil), created.ID)
	if delRec.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", delRec.Code)
	}
	afterDelGet := httptest.NewRecorder()
	h.ServeGet(afterDelGet, doJSONReq(t, http.MethodGet, EventSource+"/"+created.ID, testOperatorKey, nil), created.ID)
	if afterDelGet.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", afterDelGet.Code)
	}
	unitsAfter, costAfter := store.TotalUsage(context.Background(), "tenant-alpha", FeatureID)
	if unitsAfter != unitsBefore || costAfter != costBefore {
		t.Fatalf("usage ledger must be immutable after delete: before=(%d,%d) after=(%d,%d)",
			unitsBefore, costBefore, unitsAfter, costAfter)
	}
}

func TestMicroprint_ValidationErrors(t *testing.T) {
	h, _, _, _ := setupTestHandler(t)

	cases := []struct {
		name string
		body CreateRequest
	}{
		{
			name: "missing document_id",
			body: CreateRequest{DocumentID: "   "},
		},
		{
			name: "document_id too long",
			body: CreateRequest{DocumentID: strings.Repeat("a", 129)},
		},
		{
			name: "document_id path traversal",
			body: CreateRequest{DocumentID: "../secret"},
		},
		{
			name: "point_size_pt below min",
			body: CreateRequest{DocumentID: "doc-1", PointSizePt: 0.3},
		},
		{
			name: "point_size_pt above max",
			body: CreateRequest{DocumentID: "doc-1", PointSizePt: 1.2},
		},
		{
			name: "invalid pattern_style",
			body: CreateRequest{DocumentID: "doc-1", PatternStyle: "spiral"},
		},
		{
			name: "invalid stroke_color",
			body: CreateRequest{DocumentID: "doc-1", StrokeColor: "blue"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeCreate(rec, doJSONReq(t, http.MethodPost, EventSource, testOperatorKey, tc.body))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("expected 400 for %s, got %d body=%s", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestMicroprint_DefaultValuesAndDegradedMode(t *testing.T) {
	h, _, _, _ := setupTestHandler(t)

	// Minimal request applies defaults cleanly.
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, doJSONReq(t, http.MethodPost, EventSource, testOperatorKey, CreateRequest{
		DocumentID: "doc-defaults-01",
	}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 created, got %d body=%s", rec.Code, rec.Body.String())
	}
	var created Record
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if created.DocumentTitle != "doc-defaults-01" || created.PointSizePt != 0.5 || created.PatternStyle != "rosette" || created.StrokeColor != "#1b365d" {
		t.Fatalf("unexpected defaults: %+v", created)
	}

	// Degraded SVG reduces path count while remaining valid SVG.
	normalSVG, normalCount := generateGuillocheSVG("doc-1", "Doc 1", "SIGNET-VERIFIED:doc-1:0123456789abcdef01234567", "wave", "#1b365d", 0.5, false, false)
	degradedSVG, degradedCount := generateGuillocheSVG("doc-1", "Doc 1", "SIGNET-VERIFIED:doc-1:0123456789abcdef01234567", "wave", "#1b365d", 0.5, false, true)
	if !strings.Contains(normalSVG, "<svg") || !strings.Contains(degradedSVG, "<svg") {
		t.Fatalf("expected valid SVG in both normal and degraded modes")
	}
	if degradedCount >= normalCount || degradedCount <= 0 {
		t.Fatalf("expected degraded path count (%d) to be positive and lower than normal (%d)", degradedCount, normalCount)
	}
}
