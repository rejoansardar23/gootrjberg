package f35_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f35"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const testSigningSecretF35 = "f35-test-signing-secret-must-be-at-least-32-bytes"

type testEnvF35 struct {
	handler *f35.Handler
	store   *db.DurableStore
	res     *prodruntime.TenantResilience
	events  *prodruntime.EventRing
	keyA    string
	keyAVw  string
	keyB    string
}

func newTestEnvF35(t *testing.T) *testEnvF35 {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f35_state.json"), nil)
	if err != nil {
		t.Fatalf("OpenDurableStore: %v", err)
	}
	guard, err := auth.NewGuard(store, []byte(testSigningSecretF35))
	if err != nil {
		t.Fatalf("NewGuard: %v", err)
	}
	res := prodruntime.NewTenantResilience(50, 100)
	events := prodruntime.NewEventRing()

	ctx := context.Background()
	keyA := "f35-key-tenant-a-operator"
	keyAVw := "f35-key-tenant-a-viewer"
	keyB := "f35-key-tenant-b-operator"
	now := time.Now().UTC()

	for _, k := range []db.APIKeyRecord{
		{ID: "k-a-op", TenantID: "tenant-a", ActorID: "actor-a", LookupHash: db.HashAPIKey(keyA), Roles: []string{"operator"}, CreatedAt: now},
		{ID: "k-a-vw", TenantID: "tenant-a", ActorID: "viewer-a", LookupHash: db.HashAPIKey(keyAVw), Roles: []string{"viewer"}, CreatedAt: now},
		{ID: "k-b-op", TenantID: "tenant-b", ActorID: "actor-b", LookupHash: db.HashAPIKey(keyB), Roles: []string{"operator"}, CreatedAt: now},
	} {
		if err := store.UpsertAPIKey(ctx, k); err != nil {
			t.Fatalf("UpsertAPIKey %s: %v", k.ID, err)
		}
	}

	return &testEnvF35{
		handler: f35.NewHandler(store, guard, res, events),
		store:   store,
		res:     res,
		events:  events,
		keyA:    keyA,
		keyAVw:  keyAVw,
		keyB:    keyB,
	}
}

func doJSONF35(method, target, apiKey, idemKey string, body any) *http.Request {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, target, &buf)
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	return req
}

func TestAutonomousAgentDAGValidationAndCycleRejection(t *testing.T) {
	env := newTestEnvF35(t)

	// Valid acyclic DAG.
	createRec := httptest.NewRecorder()
	env.handler.ServeCreate(createRec, doJSONF35(http.MethodPost, "/api/v2/gootrjberg/autonomous-agent", env.keyA, "idem-dag-1", map[string]any{
		"objective":     "Extract, index, and verify compliance PDF",
		"max_steps":     5,
		"budget_micros": 10000,
		"allowed_tools": []string{"audit.verify", "ocr.extract", "search.hybrid"},
		"plan_dag": map[string][]string{
			"extract": {},
			"index":   {"extract"},
			"verify":  {"index"},
		},
	}))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}

	var rec f35.Record
	if err := json.Unmarshal(createRec.Body.Bytes(), &rec); err != nil {
		t.Fatalf("unmarshal record: %v", err)
	}
	if rec.Status != "planned" || rec.EffectiveMaxSteps != 5 || rec.DegradedMode {
		t.Fatalf("unexpected agent status: status=%s steps=%d degraded=%v", rec.Status, rec.EffectiveMaxSteps, rec.DegradedMode)
	}
	if strings.Join(rec.ExecutionOrder, "->") != "extract->index->verify" {
		t.Fatalf("unexpected execution order: %v", rec.ExecutionOrder)
	}
	if len(rec.PlanSHA256) != 64 {
		t.Fatalf("expected 64-char plan_sha256, got %q", rec.PlanSHA256)
	}

	// Cycle on create is rejected with 400 DAG_CYCLE_DETECTED.
	cycleRec := httptest.NewRecorder()
	env.handler.ServeCreate(cycleRec, doJSONF35(http.MethodPost, "/api/v2/gootrjberg/autonomous-agent", env.keyA, "", map[string]any{
		"objective":     "Cyclic plan",
		"max_steps":     3,
		"budget_micros": 5000,
		"allowed_tools": []string{"pdf.render"},
		"plan_dag": map[string][]string{
			"a": {"b"},
			"b": {"c"},
			"c": {"a"},
		},
	}))
	if cycleRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for cyclic DAG, got %d: %s", cycleRec.Code, cycleRec.Body.String())
	}
	if !strings.Contains(cycleRec.Body.String(), "DAG_CYCLE_DETECTED") {
		t.Fatalf("expected DAG_CYCLE_DETECTED error code, got %s", cycleRec.Body.String())
	}

	// Cycle on update is rejected with 400 DAG_CYCLE_DETECTED.
	updCycle := httptest.NewRecorder()
	env.handler.ServeUpdate(updCycle, doJSONF35(http.MethodPut, "/api/v2/gootrjberg/autonomous-agent/"+rec.ID, env.keyA, "", map[string]any{
		"expected_version": 1,
		"plan_dag": map[string][]string{
			"x": {"y"},
			"y": {"x"},
		},
	}), rec.ID)
	if updCycle.Code != http.StatusBadRequest || !strings.Contains(updCycle.Body.String(), "DAG_CYCLE_DETECTED") {
		t.Fatalf("expected 400 DAG_CYCLE_DETECTED on update, got %d: %s", updCycle.Code, updCycle.Body.String())
	}
}

func TestAutonomousAgentDegradedModeUsageLedgerAndSoftDelete(t *testing.T) {
	env := newTestEnvF35(t)

	// Enable degraded mode for tenant-a only.
	env.res.SetDegraded("tenant-a", true)
	degRec := httptest.NewRecorder()
	env.handler.ServeCreate(degRec, doJSONF35(http.MethodPost, "/api/v2/gootrjberg/autonomous-agent", env.keyA, "", map[string]any{
		"objective":     "Degraded single-step run",
		"max_steps":     8,
		"budget_micros": 25000,
		"allowed_tools": []string{"pdf.render"},
	}))
	if degRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", degRec.Code, degRec.Body.String())
	}
	var deg f35.Record
	if err := json.Unmarshal(degRec.Body.Bytes(), &deg); err != nil {
		t.Fatalf("unmarshal degraded: %v", err)
	}
	if !deg.DegradedMode || deg.EffectiveMaxSteps != 1 || deg.Status != "degraded_single_step" {
		t.Fatalf("expected degraded single step, got degraded=%v steps=%d status=%s", deg.DegradedMode, deg.EffectiveMaxSteps, deg.Status)
	}

	// Verify immutable usage ledger recorded effSteps=1, cost=1800.
	units, cost := env.store.TotalUsage(context.Background(), "tenant-a", f35.FeatureID)
	if units != 1 || cost != 1800 {
		t.Fatalf("expected usage (1, 1800), got (%d, %d)", units, cost)
	}

	// Tenant B is unaffected by Tenant A's degraded mode.
	bRec := httptest.NewRecorder()
	env.handler.ServeCreate(bRec, doJSONF35(http.MethodPost, "/api/v2/gootrjberg/autonomous-agent", env.keyB, "", map[string]any{
		"objective":     "Normal tenant-b run",
		"max_steps":     4,
		"budget_micros": 12000,
		"allowed_tools": []string{"search.hybrid"},
	}))
	if bRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 tenant-b, got %d", bRec.Code)
	}
	var b f35.Record
	if err := json.Unmarshal(bRec.Body.Bytes(), &b); err != nil {
		t.Fatalf("unmarshal b: %v", err)
	}
	if b.DegradedMode || b.EffectiveMaxSteps != 4 {
		t.Fatalf("expected tenant-b unaffected, got degraded=%v steps=%d", b.DegradedMode, b.EffectiveMaxSteps)
	}

	// Soft-deleting Tenant A's run does NOT refund the immutable usage ledger.
	delRec := httptest.NewRecorder()
	env.handler.ServeDelete(delRec, doJSONF35(http.MethodDelete, "/api/v2/gootrjberg/autonomous-agent/"+deg.ID, env.keyA, "", nil), deg.ID)
	if delRec.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", delRec.Code)
	}
	unitsAfter, costAfter := env.store.TotalUsage(context.Background(), "tenant-a", f35.FeatureID)
	if unitsAfter != 1 || costAfter != 1800 {
		t.Fatalf("expected usage ledger immutable after delete (1, 1800), got (%d, %d)", unitsAfter, costAfter)
	}

	// Cross-tenant GET returns 404.
	crossGet := httptest.NewRecorder()
	env.handler.ServeGet(crossGet, doJSONF35(http.MethodGet, "/api/v2/gootrjberg/autonomous-agent/"+b.ID, env.keyA, "", nil), b.ID)
	if crossGet.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant GET, got %d", crossGet.Code)
	}
}

func TestAutonomousAgentInputValidationAndAuth(t *testing.T) {
	env := newTestEnvF35(t)

	cases := []struct {
		name string
		body map[string]any
	}{
		{"empty objective", map[string]any{"objective": " ", "max_steps": 1, "budget_micros": 100, "allowed_tools": []string{"pdf.render"}}},
		{"max_steps zero", map[string]any{"objective": "ok", "max_steps": 0, "budget_micros": 100, "allowed_tools": []string{"pdf.render"}}},
		{"max_steps > 20", map[string]any{"objective": "ok", "max_steps": 21, "budget_micros": 100, "allowed_tools": []string{"pdf.render"}}},
		{"budget zero", map[string]any{"objective": "ok", "max_steps": 1, "budget_micros": 0, "allowed_tools": []string{"pdf.render"}}},
		{"disallowed tool", map[string]any{"objective": "ok", "max_steps": 1, "budget_micros": 100, "allowed_tools": []string{"shell.exec"}}},
		{"empty tools", map[string]any{"objective": "ok", "max_steps": 1, "budget_micros": 100, "allowed_tools": []string{}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			env.handler.ServeCreate(rec, doJSONF35(http.MethodPost, "/api/v2/gootrjberg/autonomous-agent", env.keyA, "", tc.body))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s: expected 400, got %d: %s", tc.name, rec.Code, rec.Body.String())
			}
		})
	}

	unauth := httptest.NewRecorder()
	env.handler.ServeCreate(unauth, doJSONF35(http.MethodPost, "/api/v2/gootrjberg/autonomous-agent", "", "", map[string]any{}))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthenticated, got %d", unauth.Code)
	}

	viewer := httptest.NewRecorder()
	env.handler.ServeCreate(viewer, doJSONF35(http.MethodPost, "/api/v2/gootrjberg/autonomous-agent", env.keyAVw, "", map[string]any{}))
	if viewer.Code != http.StatusForbidden {
		t.Fatalf("expected 403 viewer create, got %d", viewer.Code)
	}
}
