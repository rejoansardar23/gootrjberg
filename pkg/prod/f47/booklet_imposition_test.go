package f47

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	testSigningSecret = "ci-gootrjberg-verification-signing-secret-32-bytes-min"
	testOperatorKey   = "f47-alpha-operator-key-01"
	testViewerKey     = "f47-alpha-viewer-key-02"
)

func setupTestHandler(t *testing.T) *Handler {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f47-state.json"), nil)
	if err != nil {
		t.Fatalf("OpenDurableStore: %v", err)
	}
	now := time.Now().UTC()
	keys := []db.APIKeyRecord{
		{
			ID:         "key-op",
			TenantID:   "tenant-alpha",
			ActorID:    "op-1",
			LookupHash: db.HashAPIKey(testOperatorKey),
			Roles:      []string{"operator"},
			CreatedAt:  now,
		},
		{
			ID:         "key-view",
			TenantID:   "tenant-alpha",
			ActorID:    "view-1",
			LookupHash: db.HashAPIKey(testViewerKey),
			Roles:      []string{"viewer"},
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
	return NewHandler(store, guard, prodruntime.NewTenantResilience(50, 100), prodruntime.NewEventRing())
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

func TestBookletImposition_RealQPDF_Auth_OptimisticLock(t *testing.T) {
	h := setupTestHandler(t)

	payload := CreateRequest{
		DocumentRef:    "manual-v4.pdf",
		LayoutMode:     "saddle_stitch",
		SignaturePages: 8,
		SheetSize:      "SRA3",
		BindingEdge:    "left",
		GutterMM:       6.0,
		CreepMM:        0.5,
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

	// Operator create -> real 8-page PDF imposed & verified via QPDF
	createRec := httptest.NewRecorder()
	h.ServeCreate(createRec, doJSONReq(t, http.MethodPost, EventSource, testOperatorKey, payload))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 created, got %d body=%s", createRec.Code, createRec.Body.String())
	}
	var created Record
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal record: %v", err)
	}
	if !created.QPDFVerified {
		t.Fatalf("expected qpdf_verified=true, got false (engine=%q)", created.QPDFEngine)
	}
	if created.QPDFEngine == "" {
		t.Fatalf("expected non-empty qpdf_engine")
	}
	if created.ImposedPDFBytes <= 0 || created.ImposedPDFBase64 == "" {
		t.Fatalf("expected non-empty imposed PDF bytes and base64")
	}
	decodedPDF, err := base64.StdEncoding.DecodeString(created.ImposedPDFBase64)
	if err != nil {
		t.Fatalf("decode imposed_pdf_base64: %v", err)
	}
	if len(decodedPDF) != created.ImposedPDFBytes {
		t.Fatalf("imposed_pdf_bytes mismatch: got %d want %d", created.ImposedPDFBytes, len(decodedPDF))
	}
	if !bytes.HasPrefix(decodedPDF, []byte("%PDF-")) {
		t.Fatalf("expected valid PDF header %%PDF-, got %q", string(decodedPDF[:minLen(len(decodedPDF), 8)]))
	}
	if len(created.SheetOrder) != 2 {
		t.Fatalf("expected 2 sheet sides for 8 pages, got %d", len(created.SheetOrder))
	}
	if created.SheetOrder[0].FrontPair != [2]int{8, 1} || created.SheetOrder[0].BackPair != [2]int{2, 7} {
		t.Fatalf("unexpected sheet 1 pairs: %+v", created.SheetOrder[0])
	}
	if created.SheetOrder[1].FrontPair != [2]int{6, 3} || created.SheetOrder[1].BackPair != [2]int{4, 5} {
		t.Fatalf("unexpected sheet 2 pairs: %+v", created.SheetOrder[1])
	}

	// Optimistic lock update with expected_version=1 -> 200
	updRec := httptest.NewRecorder()
	h.ServeUpdate(updRec, doJSONReq(t, http.MethodPut, EventSource+"/update/"+created.ID, testOperatorKey, UpdateRequest{
		ExpectedVersion: 1,
		SignaturePages:  16,
	}), created.ID)
	if updRec.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d body=%s", updRec.Code, updRec.Body.String())
	}
	var updated Record
	if err := json.Unmarshal(updRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 {
		t.Fatalf("expected version 2, got %d", updated.Version)
	}
	if !updated.QPDFVerified || updated.ImposedPDFBytes <= 0 || updated.ImposedPDFBase64 == "" {
		t.Fatalf("expected valid imposed PDF after update: verified=%t bytes=%d", updated.QPDFVerified, updated.ImposedPDFBytes)
	}
	if len(updated.SheetOrder) != 4 {
		t.Fatalf("expected 4 sheets for 16 pages, got %d", len(updated.SheetOrder))
	}

	// Stale version update -> 409
	staleRec := httptest.NewRecorder()
	h.ServeUpdate(staleRec, doJSONReq(t, http.MethodPut, EventSource+"/update/"+created.ID, testOperatorKey, UpdateRequest{
		ExpectedVersion: 1,
		SignaturePages:  12,
	}), created.ID)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale version conflict, got %d", staleRec.Code)
	}
}

func minLen(a, b int) int {
	if a < b {
		return a
	}
	return b
}
