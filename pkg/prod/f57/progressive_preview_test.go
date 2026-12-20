package f57

import (
	"bytes"
	"context"
	"encoding/base64"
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
	testSigningSecret = "ci-gootrjberg-verification-signing-secret-32-bytes-min"
	testAlphaOpKey    = "f57-alpha-operator-key-01"
	testAlphaViewKey  = "f57-alpha-viewer-key-02"
	testBetaOpKey     = "f57-beta-operator-key-03"
)

func setupTestHandler(t *testing.T) (*Handler, *db.DurableStore, *prodruntime.TenantResilience) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f57-state.json"), nil)
	if err != nil {
		t.Fatalf("OpenDurableStore: %v", err)
	}
	now := time.Now().UTC()
	keys := []db.APIKeyRecord{
		{
			ID:         "key-alpha-op",
			TenantID:   "tenant-alpha",
			ActorID:    "op-alpha",
			LookupHash: db.HashAPIKey(testAlphaOpKey),
			Roles:      []string{"operator"},
			CreatedAt:  now,
		},
		{
			ID:         "key-alpha-view",
			TenantID:   "tenant-alpha",
			ActorID:    "view-alpha",
			LookupHash: db.HashAPIKey(testAlphaViewKey),
			Roles:      []string{"viewer"},
			CreatedAt:  now,
		},
		{
			ID:         "key-beta-op",
			TenantID:   "tenant-beta",
			ActorID:    "op-beta",
			LookupHash: db.HashAPIKey(testBetaOpKey),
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
	return NewHandler(store, guard, res, prodruntime.NewEventRing()), store, res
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

func TestProgressivePreview_CRUD_SSE_Idempotency_Lock_Isolation(t *testing.T) {
	h, store, res := setupTestHandler(t)

	payload := CreateRequest{
		DocumentTitle: "Q4 Architecture & <Design> Review",
		Pages: []string{
			"<h1>Executive Summary</h1><p>Progressive rendering emits frame 1 first.</p>",
			"Page two details PDF generation and QPDF verification steps.",
			"Page three closes with latency budgets and SHA-256 integrity digests.",
		},
		PreviewFormat:    "svg",
		ThumbnailWidthPX: 480,
	}

	// 401 unauthenticated
	unauthRec := httptest.NewRecorder()
	h.ServeCreate(unauthRec, doJSONReq(t, http.MethodPost, EventSource, "", payload))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", unauthRec.Code)
	}

	// 403 viewer write forbidden
	forbidRec := httptest.NewRecorder()
	h.ServeCreate(forbidRec, doJSONReq(t, http.MethodPost, EventSource, testAlphaViewKey, payload))
	if forbidRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", forbidRec.Code)
	}

	// Create with Idempotency-Key -> 201
	createReq := doJSONReq(t, http.MethodPost, EventSource, testAlphaOpKey, payload)
	createReq.Header.Set("Idempotency-Key", "idem-f57-1")
	createRec := httptest.NewRecorder()
	h.ServeCreate(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d body=%s", createRec.Code, createRec.Body.String())
	}
	if createRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", createRec.Header().Get("Cache-Control"))
	}

	var created Record
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created: %v", err)
	}
	if !created.QPDFVerified {
		t.Fatalf("expected qpdf_verified=true")
	}
	if created.PDFBytes <= 0 || created.PDFSHA256 == "" || created.StreamSHA256 == "" {
		t.Fatalf("expected valid pdf bytes and sha256 digests: %+v", created)
	}
	if created.PageCount != 3 || len(created.Frames) != 3 {
		t.Fatalf("expected 3 frames, got page_count=%d frames=%d", created.PageCount, len(created.Frames))
	}
	if created.Frames[0].PageNumber != 1 || created.Frames[0].WidthPX != 480 {
		t.Fatalf("unexpected first frame: %+v", created.Frames[0])
	}
	if !strings.HasPrefix(created.Frames[0].PreviewDataURI, "data:image/svg+xml;base64,") {
		t.Fatalf("expected svg data URI, got %q", created.Frames[0].PreviewDataURI)
	}
	rawSVG, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(created.Frames[0].PreviewDataURI, "data:image/svg+xml;base64,"))
	if err != nil {
		t.Fatalf("decode svg base64: %v", err)
	}
	svgText := string(rawSVG)
	if !strings.Contains(svgText, "<svg ") || !strings.Contains(svgText, "&lt;Design&gt;") || !strings.Contains(svgText, "&amp;") {
		t.Fatalf("expected XML-escaped SVG thumbnail, got %s", svgText)
	}

	// Idempotency replay -> 200 + header
	replayReq := doJSONReq(t, http.MethodPost, EventSource, testAlphaOpKey, payload)
	replayReq.Header.Set("Idempotency-Key", "idem-f57-1")
	replayRec := httptest.NewRecorder()
	h.ServeCreate(replayRec, replayReq)
	if replayRec.Code != http.StatusOK || replayRec.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected idempotency replay 200, got code=%d hdr=%q", replayRec.Code, replayRec.Header().Get("X-Idempotency-Replayed"))
	}

	// Idempotency conflict -> 409
	diffPayload := payload
	diffPayload.DocumentTitle = "Different Title"
	conflictReq := doJSONReq(t, http.MethodPost, EventSource, testAlphaOpKey, diffPayload)
	conflictReq.Header.Set("Idempotency-Key", "idem-f57-1")
	conflictRec := httptest.NewRecorder()
	h.ServeCreate(conflictRec, conflictReq)
	if conflictRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 idempotency conflict, got %d", conflictRec.Code)
	}

	// List & Get
	listRec := httptest.NewRecorder()
	h.ServeList(listRec, doJSONReq(t, http.MethodGet, EventSource, testAlphaViewKey, nil))
	if listRec.Code != http.StatusOK || !strings.Contains(listRec.Body.String(), created.ID) {
		t.Fatalf("expected 200 list containing %s, got %d body=%s", created.ID, listRec.Code, listRec.Body.String())
	}
	getRec := httptest.NewRecorder()
	h.ServeGet(getRec, doJSONReq(t, http.MethodGet, EventSource+"/"+created.ID, testAlphaViewKey, nil), created.ID)
	if getRec.Code != http.StatusOK {
		t.Fatalf("expected 200 get, got %d", getRec.Code)
	}

	// SSE ServeEvents -> text/event-stream containing page frame data
	evRec := httptest.NewRecorder()
	h.ServeEvents(evRec, doJSONReq(t, http.MethodGet, EventSource+"/"+created.ID+"/events", testAlphaViewKey, nil), created.ID)
	if evRec.Code != http.StatusOK {
		t.Fatalf("expected 200 sse, got %d", evRec.Code)
	}
	if ct := evRec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("expected text/event-stream, got %q", ct)
	}
	if evRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store on SSE")
	}
	sseBody := evRec.Body.String()
	if !strings.Contains(sseBody, `"phase":"page_frame"`) || !strings.Contains(sseBody, `"page_number":1`) || !strings.Contains(sseBody, `"phase":"stream_complete"`) {
		t.Fatalf("unexpected SSE body: %s", sseBody)
	}

	// Cross-tenant isolation -> 404
	xGet := httptest.NewRecorder()
	h.ServeGet(xGet, doJSONReq(t, http.MethodGet, EventSource+"/"+created.ID, testBetaOpKey, nil), created.ID)
	if xGet.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant get, got %d", xGet.Code)
	}
	xEvents := httptest.NewRecorder()
	h.ServeEvents(xEvents, doJSONReq(t, http.MethodGet, EventSource+"/"+created.ID+"/events", testBetaOpKey, nil), created.ID)
	if xEvents.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant events, got %d", xEvents.Code)
	}

	// Update with optimistic lock -> 200, degraded mode caps thumbnail_width_px to 320
	res.SetDegraded("tenant-alpha", true)
	updRec := httptest.NewRecorder()
	h.ServeUpdate(updRec, doJSONReq(t, http.MethodPut, EventSource+"/"+created.ID, testAlphaOpKey, UpdateRequest{
		ExpectedVersion:  1,
		ThumbnailWidthPX: 800,
		PreviewFormat:    "webp-meta",
	}), created.ID)
	if updRec.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d body=%s", updRec.Code, updRec.Body.String())
	}
	var updated Record
	if err := json.Unmarshal(updRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 || !updated.DegradedMode || updated.ThumbnailWidthPX != 320 {
		t.Fatalf("unexpected updated record: version=%d degraded=%t width=%d", updated.Version, updated.DegradedMode, updated.ThumbnailWidthPX)
	}

	// Stale optimistic lock -> 409
	staleRec := httptest.NewRecorder()
	h.ServeUpdate(staleRec, doJSONReq(t, http.MethodPut, EventSource+"/"+created.ID, testAlphaOpKey, UpdateRequest{
		ExpectedVersion: 1,
		DocumentTitle:   "Stale",
	}), created.ID)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale version conflict, got %d", staleRec.Code)
	}

	// Immutable usage ledger after soft-delete
	unitsBefore, costBefore := store.TotalUsage(context.Background(), "tenant-alpha", FeatureID)
	if unitsBefore != 3 || costBefore != 360 {
		t.Fatalf("expected usage (3, 360), got (%d, %d)", unitsBefore, costBefore)
	}
	delRec := httptest.NewRecorder()
	h.ServeDelete(delRec, doJSONReq(t, http.MethodDelete, EventSource+"/"+created.ID, testAlphaOpKey, nil), created.ID)
	if delRec.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", delRec.Code)
	}
	afterDelGet := httptest.NewRecorder()
	h.ServeGet(afterDelGet, doJSONReq(t, http.MethodGet, EventSource+"/"+created.ID, testAlphaOpKey, nil), created.ID)
	if afterDelGet.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", afterDelGet.Code)
	}
	unitsAfter, costAfter := store.TotalUsage(context.Background(), "tenant-alpha", FeatureID)
	if unitsAfter != unitsBefore || costAfter != costBefore {
		t.Fatalf("usage ledger must be immutable after delete: before=(%d,%d) after=(%d,%d)", unitsBefore, costBefore, unitsAfter, costAfter)
	}
}
