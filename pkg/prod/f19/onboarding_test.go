package f19_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f19"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	f19TestSecret = "f19-test-signing-secret-must-be-at-least-32-bytes"
	f19KeyTenantA = "f19-key-tenant-a-operator"
	f19KeyTenantB = "f19-key-tenant-b-operator"
	f19KeyViewerA = "f19-key-tenant-a-viewer"
)

func newF19Fixture(t *testing.T) (*f19.Handler, *db.DurableStore, *prodruntime.TenantResilience) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f19_state.json"), nil)
	if err != nil {
		t.Fatalf("open durable store: %v", err)
	}
	ctx := context.Background()
	keys := []struct {
		raw      string
		id       string
		tenantID string
		actorID  string
		roles    []string
	}{
		{f19KeyTenantA, "k-a-op", "tenant-a", "actor-a", []string{"operator"}},
		{f19KeyTenantB, "k-b-op", "tenant-b", "actor-b", []string{"operator"}},
		{f19KeyViewerA, "k-a-vw", "tenant-a", "viewer-a", []string{"viewer"}},
	}
	for _, k := range keys {
		if err := store.UpsertAPIKey(ctx, db.APIKeyRecord{
			ID:         k.id,
			TenantID:   k.tenantID,
			ActorID:    k.actorID,
			LookupHash: db.HashAPIKey(k.raw),
			Roles:      k.roles,
		}); err != nil {
			t.Fatalf("upsert api key %s: %v", k.id, err)
		}
	}
	guard, err := auth.NewGuard(store, []byte(f19TestSecret))
	if err != nil {
		t.Fatalf("new auth guard: %v", err)
	}
	res := prodruntime.NewTenantResilience(1000, 1000)
	events := prodruntime.NewEventRing()
	return f19.NewHandler(store, guard, res, events), store, res
}

func doF19JSON(method, target, apiKey string, body any, headers map[string]string) *http.Request {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, target, &buf)
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return req
}

func TestOnboarding_TemplateImportAndStateProgression(t *testing.T) {
	h, store, _ := newF19Fixture(t)

	createRec := httptest.NewRecorder()
	h.ServeCreate(createRec, doF19JSON(
		http.MethodPost,
		"/api/v2/gootrjberg/onboarding",
		f19KeyTenantA,
		map[string]any{
			"template_id":     "invoice",
			"stage":           "imported",
			"completed_steps": []string{"Import", "import", "  Upload  "},
		},
		nil,
	))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 Created, got %d: %s", createRec.Code, createRec.Body.String())
	}

	var rec f19.OnboardingRecord
	if err := json.Unmarshal(createRec.Body.Bytes(), &rec); err != nil {
		t.Fatalf("unmarshal onboarding record: %v", err)
	}
	if rec.TemplateID != "invoice" || rec.Stage != "imported" {
		t.Fatalf("unexpected template/stage: %+v", rec)
	}
	if len(rec.CompletedSteps) != 2 || rec.CompletedSteps[0] != "import" || rec.CompletedSteps[1] != "upload" {
		t.Fatalf("expected normalized deduplicated steps [import upload], got %v", rec.CompletedSteps)
	}
	if rec.ProgressPct != 40 {
		t.Fatalf("expected progress_pct 40, got %d", rec.ProgressPct)
	}

	updateRec := httptest.NewRecorder()
	h.ServeUpdate(updateRec, doF19JSON(
		http.MethodPut,
		"/api/v2/gootrjberg/onboarding/"+rec.ID,
		f19KeyTenantA,
		map[string]any{
			"expected_version": 1,
			"stage":            "live",
			"completed_steps":  []string{"import", "upload", "configure", "verify", "publish"},
		},
		nil,
	), rec.ID)
	if updateRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on progression, got %d: %s", updateRec.Code, updateRec.Body.String())
	}
	var updated f19.OnboardingRecord
	if err := json.Unmarshal(updateRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated record: %v", err)
	}
	if updated.Version != 2 || updated.Stage != "live" || updated.ProgressPct != 100 {
		t.Fatalf("unexpected progressed state: %+v", updated)
	}

	staleRec := httptest.NewRecorder()
	h.ServeUpdate(staleRec, doF19JSON(
		http.MethodPut,
		"/api/v2/gootrjberg/onboarding/"+rec.ID,
		f19KeyTenantA,
		map[string]any{
			"expected_version": 1,
			"stage":            "draft",
		},
		nil,
	), rec.ID)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on stale version, got %d: %s", staleRec.Code, staleRec.Body.String())
	}

	units, cost := store.TotalUsage(context.Background(), "tenant-a", f19.FeatureID)
	if units != 1 || cost != 50 {
		t.Fatalf("expected 1 unit / 50 micros, got %d / %d", units, cost)
	}
}

func TestOnboarding_ValidationErrorsAndAuth(t *testing.T) {
	h, _, _ := newF19Fixture(t)

	badTpl := httptest.NewRecorder()
	h.ServeCreate(badTpl, doF19JSON(
		http.MethodPost,
		"/api/v2/gootrjberg/onboarding",
		f19KeyTenantA,
		map[string]any{"template_id": "unknown-template"},
		nil,
	))
	if badTpl.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid template, got %d: %s", badTpl.Code, badTpl.Body.String())
	}

	badStage := httptest.NewRecorder()
	h.ServeCreate(badStage, doF19JSON(
		http.MethodPost,
		"/api/v2/gootrjberg/onboarding",
		f19KeyTenantA,
		map[string]any{"template_id": "starter", "stage": "invalid"},
		nil,
	))
	if badStage.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid stage, got %d: %s", badStage.Code, badStage.Body.String())
	}

	badVersion := httptest.NewRecorder()
	h.ServeUpdate(badVersion, doF19JSON(
		http.MethodPut,
		"/api/v2/gootrjberg/onboarding/nonexistent",
		f19KeyTenantA,
		map[string]any{"expected_version": 0},
		nil,
	), "nonexistent")
	if badVersion.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for expected_version < 1, got %d: %s", badVersion.Code, badVersion.Body.String())
	}

	viewerWrite := httptest.NewRecorder()
	h.ServeCreate(viewerWrite, doF19JSON(
		http.MethodPost,
		"/api/v2/gootrjberg/onboarding",
		f19KeyViewerA,
		map[string]any{"template_id": "starter"},
		nil,
	))
	if viewerWrite.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for viewer create, got %d", viewerWrite.Code)
	}
}

func TestOnboarding_IdempotencyAndDegradedFallback(t *testing.T) {
	h, store, res := newF19Fixture(t)

	payload := map[string]any{
		"template_id":     "compliance",
		"stage":           "draft",
		"completed_steps": []string{"upload"},
	}
	headers := map[string]string{"Idempotency-Key": "idem-f19-1"}

	first := httptest.NewRecorder()
	h.ServeCreate(first, doF19JSON(http.MethodPost, "/api/v2/gootrjberg/onboarding", f19KeyTenantA, payload, headers))
	if first.Code != http.StatusCreated {
		t.Fatalf("expected 201 on first create, got %d: %s", first.Code, first.Body.String())
	}

	replay := httptest.NewRecorder()
	h.ServeCreate(replay, doF19JSON(http.MethodPost, "/api/v2/gootrjberg/onboarding", f19KeyTenantA, payload, headers))
	if replay.Code != http.StatusOK {
		t.Fatalf("expected 200 on idempotent replay, got %d: %s", replay.Code, replay.Body.String())
	}
	if replay.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected X-Idempotency-Replayed=true header")
	}

	conflict := httptest.NewRecorder()
	h.ServeCreate(conflict, doF19JSON(
		http.MethodPost,
		"/api/v2/gootrjberg/onboarding",
		f19KeyTenantA,
		map[string]any{"template_id": "contract", "stage": "draft"},
		headers,
	))
	if conflict.Code != http.StatusConflict {
		t.Fatalf("expected 409 on idempotency key mismatch, got %d: %s", conflict.Code, conflict.Body.String())
	}

	res.SetDegraded("tenant-b", true)
	degraded := httptest.NewRecorder()
	h.ServeCreate(degraded, doF19JSON(
		http.MethodPost,
		"/api/v2/gootrjberg/onboarding",
		f19KeyTenantB,
		map[string]any{"template_id": "compliance", "stage": "draft"},
		nil,
	))
	if degraded.Code != http.StatusCreated {
		t.Fatalf("expected 201 in degraded mode, got %d: %s", degraded.Code, degraded.Body.String())
	}
	var degRec f19.OnboardingRecord
	if err := json.Unmarshal(degraded.Body.Bytes(), &degRec); err != nil {
		t.Fatalf("unmarshal degraded record: %v", err)
	}
	if !degRec.DegradedMode || degRec.TemplateID != "starter" {
		t.Fatalf("expected degraded_mode=true and template_id=starter fallback, got %+v", degRec)
	}

	unitsA, _ := store.TotalUsage(context.Background(), "tenant-a", f19.FeatureID)
	if unitsA != 1 {
		t.Fatalf("expected tenant-a to have 1 usage unit after replay/conflict, got %d", unitsA)
	}
}
