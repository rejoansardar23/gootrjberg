package f46

import (
	"bytes"
	"context"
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
	testOperatorKey   = "f46-alpha-operator-key-01"
	testViewerKey     = "f46-alpha-viewer-key-02"
)

func setupTestHandler(t *testing.T) *Handler {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f46-state.json"), nil)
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

func TestSpotColor_RealPlates_Auth_OptimisticLock(t *testing.T) {
	h := setupTestHandler(t)

	payload := CreateRequest{
		DocumentRef: "packaging-carton-v3.pdf",
		PlateDPI:    300,
		SpotInks: []SpotInk{
			{
				Name:      "PANTONE 186 C",
				Library:   "PANTONE",
				C:         0.0,
				M:         0.95,
				Y:         0.85,
				K:         0.05,
				Overprint: true,
			},
			{
				Name:      "HKS 43 K",
				Library:   "HKS",
				C:         1.0,
				M:         0.72,
				Y:         0.0,
				K:         0.06,
				Overprint: false,
			},
		},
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

	// Operator create -> real PDF + Ghostscript separation plates
	createRec := httptest.NewRecorder()
	h.ServeCreate(createRec, doJSONReq(t, http.MethodPost, EventSource, testOperatorKey, payload))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 created, got %d body=%s", createRec.Code, createRec.Body.String())
	}
	var created Record
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal record: %v", err)
	}
	if created.GSEngine == "" {
		t.Fatalf("expected non-empty gs_engine")
	}
	if created.PlateCount == 0 || len(created.RenderedPlates) != created.PlateCount {
		t.Fatalf("expected non-empty rendered_plates matching plate_count: count=%d len=%d", created.PlateCount, len(created.RenderedPlates))
	}
	for i, plate := range created.RenderedPlates {
		if plate.Channel == "" || plate.Bytes <= 0 || len(plate.SHA256) != 64 {
			t.Fatalf("invalid rendered plate[%d]: %+v", i, plate)
		}
	}
	if created.OverprintInkCount != 1 {
		t.Fatalf("expected overprint_ink_count=1, got %d", created.OverprintInkCount)
	}

	// Optimistic lock update with expected_version=1 -> 200
	updRec := httptest.NewRecorder()
	h.ServeUpdate(updRec, doJSONReq(t, http.MethodPut, EventSource+"/update/"+created.ID, testOperatorKey, UpdateRequest{
		ExpectedVersion: 1,
		PlateDPI:        600,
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
	if updated.PlateCount == 0 || len(updated.RenderedPlates) != updated.PlateCount || updated.GSEngine == "" {
		t.Fatalf("expected valid rendered_plates after update: count=%d engine=%q", updated.PlateCount, updated.GSEngine)
	}

	// Stale version update -> 409
	staleRec := httptest.NewRecorder()
	h.ServeUpdate(staleRec, doJSONReq(t, http.MethodPut, EventSource+"/update/"+created.ID, testOperatorKey, UpdateRequest{
		ExpectedVersion: 1,
		PlateDPI:        300,
	}), created.ID)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 stale version conflict, got %d", staleRec.Code)
	}
}
