package f48_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f48"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF48(t *testing.T) *f48.Handler {
	t.Helper()
	t.Setenv("GOOTRJBERG_PROD_SIGNING_SECRET", "ci-f48-verification-signing-secret-32-bytes-min")
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f48-state.json"), nil)
	if err != nil {
		t.Fatalf("OpenDurableStore: %v", err)
	}
	guard, err := auth.NewGuard(store, []byte("ci-f48-verification-signing-secret-32-bytes-min"))
	if err != nil {
		t.Fatalf("NewGuard: %v", err)
	}
	ctx := context.Background()
	if err := store.UpsertAPIKey(ctx, db.APIKeyRecord{
		ID:         "k-op",
		TenantID:   "tenant-alpha",
		ActorID:    "op-1",
		LookupHash: db.HashAPIKey("alpha-op-key"),
		Roles:      []string{"operator"},
	}); err != nil {
		t.Fatalf("UpsertAPIKey op: %v", err)
	}
	if err := store.UpsertAPIKey(ctx, db.APIKeyRecord{
		ID:         "k-view",
		TenantID:   "tenant-alpha",
		ActorID:    "view-1",
		LookupHash: db.HashAPIKey("alpha-view-key"),
		Roles:      []string{"viewer"},
	}); err != nil {
		t.Fatalf("UpsertAPIKey view: %v", err)
	}
	res := prodruntime.NewTenantResilience(50, 100)
	events := prodruntime.NewEventRing()
	return f48.NewHandler(store, guard, res, events)
}

func doJSON(t *testing.T, method, path, apiKey string, body any) *http.Request {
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
	return req
}

func TestBrailleRealBRFPEFTactileAndOptimisticLock(t *testing.T) {
	h := setupF48(t)

	payload := f48.CreateRequest{
		SourceText:        "The patient intake form 42",
		BrailleTable:      "en-ueb-g2",
		OutputFormat:      "DUAL_BRF_PEF",
		CellsPerLine:      40,
		LinesPerPage:      25,
		TactileSVGEnabled: true,
	}

	// Unauthenticated create -> 401
	unauthRec := httptest.NewRecorder()
	h.ServeCreate(unauthRec, doJSON(t, http.MethodPost, "/api/v2/gootrjberg/braille-exporter", "", payload))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauth, got %d", unauthRec.Code)
	}

	// Viewer write -> 403
	viewerRec := httptest.NewRecorder()
	h.ServeCreate(viewerRec, doJSON(t, http.MethodPost, "/api/v2/gootrjberg/braille-exporter", "alpha-view-key", payload))
	if viewerRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 viewer write, got %d", viewerRec.Code)
	}

	// Operator create -> 201 with real BRF, Unicode Braille, PEF XML, Tactile SVG, and cell count
	createRec := httptest.NewRecorder()
	h.ServeCreate(createRec, doJSON(t, http.MethodPost, "/api/v2/gootrjberg/braille-exporter", "alpha-op-key", payload))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 created, got %d body=%s", createRec.Code, createRec.Body.String())
	}

	var rec f48.Record
	if err := json.Unmarshal(createRec.Body.Bytes(), &rec); err != nil {
		t.Fatalf("unmarshal record: %v", err)
	}
	if rec.ActualCellCount <= 0 {
		t.Fatalf("expected actual_cell_count > 0, got %d", rec.ActualCellCount)
	}
	if rec.BRFContent == "" {
		t.Fatalf("expected non-empty brf_content")
	}
	if rec.UnicodeBraille == "" {
		t.Fatalf("expected non-empty unicode_braille")
	}
	if !strings.Contains(rec.PEFXML, "<pef") || !strings.Contains(rec.PEFXML, "<row>") {
		t.Fatalf("expected valid PEF XML, got %q", rec.PEFXML)
	}
	if !strings.Contains(rec.TactileSVG, "<svg") || !strings.Contains(rec.TactileSVG, "<circle") {
		t.Fatalf("expected valid tactile SVG with circles, got %q", rec.TactileSVG)
	}
	if rec.Version != 1 {
		t.Fatalf("expected version 1, got %d", rec.Version)
	}

	// Update to BRF-only with tactile disabled -> 200 v2, clears pef_xml and tactile_svg
	tactileOff := false
	updPayload := f48.UpdateRequest{
		ExpectedVersion:   1,
		OutputFormat:      "BRF",
		TactileSVGEnabled: &tactileOff,
	}
	updRec := httptest.NewRecorder()
	h.ServeUpdate(updRec, doJSON(t, http.MethodPut, "/api/v2/gootrjberg/braille-exporter/update/"+rec.ID, "alpha-op-key", updPayload), rec.ID)
	if updRec.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d body=%s", updRec.Code, updRec.Body.String())
	}
	var updated f48.Record
	if err := json.Unmarshal(updRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 {
		t.Fatalf("expected version 2, got %d", updated.Version)
	}
	if updated.PEFXML != "" {
		t.Fatalf("expected empty pef_xml for BRF-only update, got %q", updated.PEFXML)
	}
	if updated.TactileSVG != "" {
		t.Fatalf("expected empty tactile_svg when disabled, got %q", updated.TactileSVG)
	}
	if updated.BRFContent == "" || updated.ActualCellCount <= 0 {
		t.Fatalf("expected BRF content and cell count preserved after update")
	}

	// Stale version update -> 409
	staleRec := httptest.NewRecorder()
	h.ServeUpdate(staleRec, doJSON(t, http.MethodPut, "/api/v2/gootrjberg/braille-exporter/update/"+rec.ID, "alpha-op-key", updPayload), rec.ID)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 optimistic lock conflict, got %d", staleRec.Code)
	}
}
