package f45

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	testOperatorKey   = "f45-alpha-operator-key-01"
	testViewerKey     = "f45-alpha-viewer-key-02"
)

func setupTestHandler(t *testing.T) *Handler {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f45-state.json"), nil)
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

func TestVectorBarcode_RealSVG_Auth_OptimisticLock(t *testing.T) {
	h := setupTestHandler(t)

	qrPayload := CreateRequest{
		Symbology:   "GS1_DIGITAL_LINK",
		PayloadData: "https://id.gs1.org/01/09506000134352",
		XMM:         12.5,
		YMM:         24.0,
		WidthMM:     22.0,
		HeightMM:    22.0,
		TargetPage:  1,
	}

	// Unauthenticated create -> 401
	unauthRec := httptest.NewRecorder()
	h.ServeCreate(unauthRec, doJSONReq(t, http.MethodPost, EventSource, "", qrPayload))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauth, got %d", unauthRec.Code)
	}

	// Viewer role write -> 403
	forbidRec := httptest.NewRecorder()
	h.ServeCreate(forbidRec, doJSONReq(t, http.MethodPost, EventSource, testViewerKey, qrPayload))
	if forbidRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 forbidden, got %d", forbidRec.Code)
	}

	// Operator create GS1 Digital Link -> real QR SVG
	createRec := httptest.NewRecorder()
	h.ServeCreate(createRec, doJSONReq(t, http.MethodPost, EventSource, testOperatorKey, qrPayload))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 created, got %d body=%s", createRec.Code, createRec.Body.String())
	}
	var created Record
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal record: %v", err)
	}
	if !strings.HasPrefix(created.SVGMarkup, "<svg ") || !strings.HasSuffix(created.SVGMarkup, "</svg>") {
		t.Fatalf("expected valid SVG markup, got prefix=%q", created.SVGMarkup[:minLen(len(created.SVGMarkup), 40)])
	}
	if created.SVGBytes != len(created.SVGMarkup) || created.SVGBytes == 0 {
		t.Fatalf("svg_bytes mismatch: got %d want %d", created.SVGBytes, len(created.SVGMarkup))
	}
	if created.VectorEngine != "engine.GenerateQRSVG" {
		t.Fatalf("unexpected vector_engine: %q", created.VectorEngine)
	}
	expectedSum := sha256.Sum256([]byte(created.SVGMarkup))
	if created.SVGPathSHA256 != hex.EncodeToString(expectedSum[:]) {
		t.Fatalf("svg_path_sha256 does not match SHA-256 of actual SVG bytes")
	}

	// Code128 symbology -> real Code128 SVG
	c128Rec := httptest.NewRecorder()
	h.ServeCreate(c128Rec, doJSONReq(t, http.MethodPost, EventSource, testOperatorKey, CreateRequest{
		Symbology:   "CODE128",
		PayloadData: "GOOTRJBERG-12345",
		XMM:         10.0,
		YMM:         10.0,
		WidthMM:     40.0,
		HeightMM:    15.0,
		TargetPage:  1,
	}))
	if c128Rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 for CODE128, got %d body=%s", c128Rec.Code, c128Rec.Body.String())
	}
	var c128 CreatedRecordAlias
	if err := json.Unmarshal(c128Rec.Body.Bytes(), &c128); err != nil {
		t.Fatalf("unmarshal c128: %v", err)
	}
	if c128.VectorEngine != "engine.GenerateCode128SVG" {
		t.Fatalf("expected engine.GenerateCode128SVG, got %q", c128.VectorEngine)
	}
	c128Sum := sha256.Sum256([]byte(c128.SVGMarkup))
	if c128.SVGPathSHA256 != hex.EncodeToString(c128Sum[:]) {
		t.Fatalf("CODE128 svg_path_sha256 mismatch")
	}

	// Optimistic lock update with expected_version=1 -> 200
	newPayload := "https://id.gs1.org/01/09506000134999"
	updRec := httptest.NewRecorder()
	h.ServeUpdate(updRec, doJSONReq(t, http.MethodPut, EventSource+"/update/"+created.ID, testOperatorKey, UpdateRequest{
		ExpectedVersion: 1,
		PayloadData:     newPayload,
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
	if updated.SVGPathSHA256 == created.SVGPathSHA256 {
		t.Fatalf("expected SVG SHA-256 to change after payload update")
	}
	updSum := sha256.Sum256([]byte(updated.SVGMarkup))
	if updated.SVGPathSHA256 != hex.EncodeToString(updSum[:]) {
		t.Fatalf("updated svg_path_sha256 does not match updated SVG bytes")
	}

	// Stale version update -> 409
	staleRec := httptest.NewRecorder()
	h.ServeUpdate(staleRec, doJSONReq(t, http.MethodPut, EventSource+"/update/"+created.ID, testOperatorKey, UpdateRequest{
		ExpectedVersion: 1,
		PayloadData:     newPayload,
	}), created.ID)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale version conflict, got %d", staleRec.Code)
	}
}

type CreatedRecordAlias = Record

func minLen(a, b int) int {
	if a < b {
		return a
	}
	return b
}
