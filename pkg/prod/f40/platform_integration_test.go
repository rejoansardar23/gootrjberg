package f40_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f40"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const testSigningSecretF40 = "f40-test-signing-secret-must-be-at-least-32-bytes"

type testEnvF40 struct {
	handler *f40.Handler
	store   *db.DurableStore
	res     *prodruntime.TenantResilience
	events  *prodruntime.EventRing
	keyA    string
	keyAVw  string
	keyB    string
}

func newTestEnvF40(t *testing.T) *testEnvF40 {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f40_state.json"), nil)
	if err != nil {
		t.Fatalf("OpenDurableStore: %v", err)
	}
	guard, err := auth.NewGuard(store, []byte(testSigningSecretF40))
	if err != nil {
		t.Fatalf("NewGuard: %v", err)
	}
	res := prodruntime.NewTenantResilience(50, 100)
	events := prodruntime.NewEventRing()

	ctx := context.Background()
	keyA := "f40-key-tenant-a-operator"
	keyAVw := "f40-key-tenant-a-viewer"
	keyB := "f40-key-tenant-b-operator"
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

	return &testEnvF40{
		handler: f40.NewHandler(store, guard, res, events),
		store:   store,
		res:     res,
		events:  events,
		keyA:    keyA,
		keyAVw:  keyAVw,
		keyB:    keyB,
	}
}

func doJSONF40(method, target, apiKey, idemKey string, body any) *http.Request {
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

func TestPlatformIntegrationContractIdempotencyAndEvents(t *testing.T) {
	env := newTestEnvF40(t)

	payload := map[string]any{
		"platform_id":              "P2-Signet-Document-Cloud",
		"sdk_version":              "2.4.0",
		"sibling_repos":            []string{"r35", "R01", "R24", "R01"},
		"standalone_mode_verified": true,
		"pipeline_dag": map[string][]string{
			"bootstrap": {},
			"bind_sdk":  {"bootstrap"},
			"webhooks":  {"bind_sdk"},
		},
	}

	createRec := httptest.NewRecorder()
	env.handler.ServeCreate(createRec, doJSONF40(http.MethodPost, "/api/v2/gootrjberg/platform-integration", env.keyA, "idem-p2-1", payload))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}

	var rec f40.Record
	if err := json.Unmarshal(createRec.Body.Bytes(), &rec); err != nil {
		t.Fatalf("unmarshal record: %v", err)
	}
	if strings.Join(rec.SiblingRepos, ",") != "R01,R24,R35" {
		t.Fatalf("expected normalized sorted sibling_repos, got %v", rec.SiblingRepos)
	}
	if strings.Join(rec.ExecutionOrder, "->") != "bootstrap->bind_sdk->webhooks" {
		t.Fatalf("unexpected execution_order: %v", rec.ExecutionOrder)
	}
	if len(rec.ContractSHA256) != 64 || len(rec.BootstrapHMAC) != 64 {
		t.Fatalf("expected 64-char contract digest and bootstrap HMAC, got %d / %d", len(rec.ContractSHA256), len(rec.BootstrapHMAC))
	}
	if rec.StandaloneR01Only || rec.DegradedMode {
		t.Fatalf("expected normal mode, got standalone_r01_only=%v degraded=%v", rec.StandaloneR01Only, rec.DegradedMode)
	}

	// Idempotency replay returns 200 with exact same contract ID.
	replay := httptest.NewRecorder()
	env.handler.ServeCreate(replay, doJSONF40(http.MethodPost, "/api/v2/gootrjberg/platform-integration", env.keyA, "idem-p2-1", payload))
	if replay.Code != http.StatusOK || replay.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected 200 idempotency replay, got %d hdr=%q", replay.Code, replay.Header().Get("X-Idempotency-Replayed"))
	}
	var replayed f40.Record
	if err := json.Unmarshal(replay.Body.Bytes(), &replayed); err != nil {
		t.Fatalf("unmarshal replay: %v", err)
	}
	if replayed.ID != rec.ID {
		t.Fatalf("expected replayed id %q, got %q", rec.ID, replayed.ID)
	}

	// Idempotency conflict on different payload returns 409.
	conflictPayload := map[string]any{
		"platform_id":              "P2-Signet-Document-Cloud",
		"sdk_version":              "3.0.0",
		"sibling_repos":            []string{"R01"},
		"standalone_mode_verified": true,
	}
	conflict := httptest.NewRecorder()
	env.handler.ServeCreate(conflict, doJSONF40(http.MethodPost, "/api/v2/gootrjberg/platform-integration", env.keyA, "idem-p2-1", conflictPayload))
	if conflict.Code != http.StatusConflict {
		t.Fatalf("expected 409 idempotency conflict, got %d: %s", conflict.Code, conflict.Body.String())
	}

	// Update SDK version and verify optimistic lock conflict on stale version.
	updRec := httptest.NewRecorder()
	env.handler.ServeUpdate(updRec, doJSONF40(http.MethodPut, "/api/v2/gootrjberg/platform-integration/"+rec.ID, env.keyA, "", map[string]any{
		"expected_version": 1,
		"sdk_version":      "2.5.0",
	}), rec.ID)
	if updRec.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d: %s", updRec.Code, updRec.Body.String())
	}

	stale := httptest.NewRecorder()
	env.handler.ServeUpdate(stale, doJSONF40(http.MethodPut, "/api/v2/gootrjberg/platform-integration/"+rec.ID, env.keyA, "", map[string]any{
		"expected_version": 1,
		"sdk_version":      "2.6.0",
	}), rec.ID)
	if stale.Code != http.StatusConflict {
		t.Fatalf("expected 409 optimistic lock conflict, got %d", stale.Code)
	}

	// SSE endpoint streams both create and update events.
	sseRec := httptest.NewRecorder()
	env.handler.ServeEvents(sseRec, doJSONF40(http.MethodGet, "/api/v2/gootrjberg/platform-integration/"+rec.ID+"/events", env.keyAVw, "", nil), rec.ID)
	if sseRec.Code != http.StatusOK || sseRec.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatalf("expected 200 text/event-stream, got %d %q", sseRec.Code, sseRec.Header().Get("Content-Type"))
	}
	if strings.Count(sseRec.Body.String(), "id: ") != 2 {
		t.Fatalf("expected 2 SSE events, got body: %s", sseRec.Body.String())
	}
}

func TestPlatformIntegrationValidationDegradedAndIsolation(t *testing.T) {
	env := newTestEnvF40(t)

	cases := []struct {
		name string
		body map[string]any
		want string
	}{
		{"wrong platform_id", map[string]any{"platform_id": "Other-Platform", "sdk_version": "1.0", "sibling_repos": []string{"R01"}, "standalone_mode_verified": true}, "VALIDATION_ERROR"},
		{"empty sdk_version", map[string]any{"platform_id": "P2-Signet-Document-Cloud", "sdk_version": " ", "sibling_repos": []string{"R01"}, "standalone_mode_verified": true}, "VALIDATION_ERROR"},
		{"standalone not verified", map[string]any{"platform_id": "P2-Signet-Document-Cloud", "sdk_version": "1.0", "sibling_repos": []string{"R01"}, "standalone_mode_verified": false}, "VALIDATION_ERROR"},
		{"empty sibling_repos", map[string]any{"platform_id": "P2-Signet-Document-Cloud", "sdk_version": "1.0", "sibling_repos": []string{}, "standalone_mode_verified": true}, "VALIDATION_ERROR"},
		{"disallowed sibling repo", map[string]any{"platform_id": "P2-Signet-Document-Cloud", "sdk_version": "1.0", "sibling_repos": []string{"R99"}, "standalone_mode_verified": true}, "VALIDATION_ERROR"},
		{"cyclic pipeline_dag", map[string]any{"platform_id": "P2-Signet-Document-Cloud", "sdk_version": "1.0", "sibling_repos": []string{"R01"}, "standalone_mode_verified": true, "pipeline_dag": map[string][]string{"a": {"b"}, "b": {"a"}}}, "DAG_CYCLE_DETECTED"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			env.handler.ServeCreate(rec, doJSONF40(http.MethodPost, "/api/v2/gootrjberg/platform-integration", env.keyA, "", tc.body))
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.want) {
				t.Fatalf("%s: expected 400 %s, got %d: %s", tc.name, tc.want, rec.Code, rec.Body.String())
			}
		})
	}

	// Degraded mode sets standalone_r01_only=true.
	env.res.SetDegraded("tenant-a", true)
	degRec := httptest.NewRecorder()
	env.handler.ServeCreate(degRec, doJSONF40(http.MethodPost, "/api/v2/gootrjberg/platform-integration", env.keyA, "", map[string]any{
		"platform_id":              "P2-Signet-Document-Cloud",
		"sdk_version":              "2.4.0",
		"sibling_repos":            []string{"R01", "R33"},
		"standalone_mode_verified": true,
	}))
	if degRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 degraded create, got %d", degRec.Code)
	}
	var deg f40.Record
	if err := json.Unmarshal(degRec.Body.Bytes(), &deg); err != nil {
		t.Fatalf("unmarshal degraded: %v", err)
	}
	if !deg.DegradedMode || !deg.StandaloneR01Only {
		t.Fatalf("expected standalone_r01_only=true in degraded mode, got deg=%v standalone=%v", deg.DegradedMode, deg.StandaloneR01Only)
	}

	// Usage ledger persists across soft-delete.
	units, cost := env.store.TotalUsage(context.Background(), "tenant-a", f40.FeatureID)
	if units != 2 || cost != 4000 {
		t.Fatalf("expected usage (2, 4000), got (%d, %d)", units, cost)
	}
	delRec := httptest.NewRecorder()
	env.handler.ServeDelete(delRec, doJSONF40(http.MethodDelete, "/api/v2/gootrjberg/platform-integration/"+deg.ID, env.keyA, "", nil), deg.ID)
	if delRec.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", delRec.Code)
	}
	unitsAfter, costAfter := env.store.TotalUsage(context.Background(), "tenant-a", f40.FeatureID)
	if unitsAfter != 2 || costAfter != 4000 {
		t.Fatalf("expected immutable usage after delete (2, 4000), got (%d, %d)", unitsAfter, costAfter)
	}

	// Tenant isolation and auth.
	cross := httptest.NewRecorder()
	env.handler.ServeEvents(cross, doJSONF40(http.MethodGet, "/api/v2/gootrjberg/platform-integration/"+deg.ID+"/events", env.keyB, "", nil), deg.ID)
	if cross.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant SSE, got %d", cross.Code)
	}
	unauth := httptest.NewRecorder()
	env.handler.ServeList(unauth, doJSONF40(http.MethodGet, "/api/v2/gootrjberg/platform-integration", "", "", nil))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", unauth.Code)
	}
	viewer := httptest.NewRecorder()
	env.handler.ServeCreate(viewer, doJSONF40(http.MethodPost, "/api/v2/gootrjberg/platform-integration", env.keyAVw, "", map[string]any{}))
	if viewer.Code != http.StatusForbidden {
		t.Fatalf("expected 403 viewer create, got %d", viewer.Code)
	}
}
