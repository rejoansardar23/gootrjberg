package f25_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f25"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	testSigningSecret = "test-signing-secret-f25-must-be-at-least-32-bytes"
	keyTenantAOp      = "key-f25-tenant-a-operator"
	keyTenantAViewer  = "key-f25-tenant-a-viewer"
	keyTenantBOp      = "key-f25-tenant-b-operator"
)

func newTestEnv(t *testing.T) (*f25.Handler, *db.DurableStore, *prodruntime.TenantResilience, *prodruntime.EventRing) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f25_state.json"), nil)
	if err != nil {
		t.Fatalf("open durable store: %v", err)
	}
	ctx := context.Background()
	keys := []struct {
		id     string
		tenant string
		actor  string
		raw    string
		roles  []string
	}{
		{id: "k1", tenant: "tenant-a", actor: "actor-a-op", raw: keyTenantAOp, roles: []string{"operator"}},
		{id: "k2", tenant: "tenant-a", actor: "actor-a-vw", raw: keyTenantAViewer, roles: []string{"viewer"}},
		{id: "k3", tenant: "tenant-b", actor: "actor-b-op", raw: keyTenantBOp, roles: []string{"operator"}},
	}
	for _, k := range keys {
		if err := store.UpsertAPIKey(ctx, db.APIKeyRecord{
			ID:         k.id,
			TenantID:   k.tenant,
			ActorID:    k.actor,
			LookupHash: db.HashAPIKey(k.raw),
			Roles:      k.roles,
		}); err != nil {
			t.Fatalf("upsert api key %s: %v", k.id, err)
		}
	}
	guard, err := auth.NewGuard(store, []byte(testSigningSecret))
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	res := prodruntime.NewTenantResilience(100, 200)
	events := prodruntime.NewEventRing()
	return f25.NewHandler(store, guard, res, events), store, res, events
}

func doJSONReq(method, target, apiKey, idemKey string, body any) *http.Request {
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

func TestEvaluateBucketDeterminism(t *testing.T) {
	b1 := f25.EvaluateBucket("tenant-a", "new-checkout", "user-42")
	b2 := f25.EvaluateBucket("tenant-a", "new-checkout", "user-42")
	if b1 != b2 {
		t.Fatalf("expected deterministic bucket, got %d and %d", b1, b2)
	}
	if b1 < 0 || b1 >= 100 {
		t.Fatalf("expected bucket in [0, 99], got %d", b1)
	}
}

func TestRolloutPercentageAndDegradedFallback(t *testing.T) {
	h, _, res, _ := newTestEnv(t)

	// 0% rollout must assign control (disabled).
	w := httptest.NewRecorder()
	h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/feature-flags", keyTenantAOp, "", f25.CreateAssignmentRequest{
		FlagKey:    "flag-zero",
		SubjectKey: "subject-1",
		RolloutPct: 0,
	}))
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201 for 0%% rollout, got %d: %s", w.Code, w.Body.String())
	}
	var zeroRec f25.ExperimentAssignment
	if err := json.Unmarshal(w.Body.Bytes(), &zeroRec); err != nil {
		t.Fatalf("decode zero rollout: %v", err)
	}
	if zeroRec.Enabled || zeroRec.Variant != "control" {
		t.Fatalf("expected disabled/control for 0%% rollout, got enabled=%v variant=%q", zeroRec.Enabled, zeroRec.Variant)
	}

	// 100% rollout must assign treatment (enabled).
	w = httptest.NewRecorder()
	h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/feature-flags", keyTenantAOp, "", f25.CreateAssignmentRequest{
		FlagKey:    "flag-full",
		SubjectKey: "subject-1",
		RolloutPct: 100,
	}))
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201 for 100%% rollout, got %d: %s", w.Code, w.Body.String())
	}
	var fullRec f25.ExperimentAssignment
	if err := json.Unmarshal(w.Body.Bytes(), &fullRec); err != nil {
		t.Fatalf("decode full rollout: %v", err)
	}
	if !fullRec.Enabled || fullRec.Variant != "treatment" {
		t.Fatalf("expected enabled/treatment for 100%% rollout, got enabled=%v variant=%q", fullRec.Enabled, fullRec.Variant)
	}
	if fullRec.Bucket != f25.EvaluateBucket("tenant-a", "flag-full", "subject-1") {
		t.Fatalf("bucket mismatch: got %d", fullRec.Bucket)
	}

	// Degraded mode must fail safe to control even at 100% rollout.
	res.SetDegraded("tenant-a", true)
	w = httptest.NewRecorder()
	h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/feature-flags", keyTenantAOp, "", f25.CreateAssignmentRequest{
		FlagKey:    "flag-degraded",
		SubjectKey: "subject-1",
		RolloutPct: 100,
	}))
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201 in degraded mode, got %d: %s", w.Code, w.Body.String())
	}
	var degRec f25.ExperimentAssignment
	if err := json.Unmarshal(w.Body.Bytes(), &degRec); err != nil {
		t.Fatalf("decode degraded rollout: %v", err)
	}
	if !degRec.DegradedMode || degRec.Enabled || degRec.Variant != "control" {
		t.Fatalf("expected degraded control fallback, got degraded=%v enabled=%v variant=%q", degRec.DegradedMode, degRec.Enabled, degRec.Variant)
	}
}

func TestValidationAndAuth(t *testing.T) {
	h, _, _, _ := newTestEnv(t)

	// Unauthenticated request rejected with 401.
	w := httptest.NewRecorder()
	h.ServeList(w, doJSONReq(http.MethodGet, "/api/v2/gootrjberg/feature-flags", "", "", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without api key, got %d", w.Code)
	}

	// Viewer cannot create.
	w = httptest.NewRecorder()
	h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/feature-flags", keyTenantAViewer, "", f25.CreateAssignmentRequest{
		FlagKey:    "flag-a",
		SubjectKey: "sub-1",
		RolloutPct: 50,
	}))
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for viewer create, got %d", w.Code)
	}

	cases := []struct {
		name string
		req  f25.CreateAssignmentRequest
	}{
		{name: "traversal flag key", req: f25.CreateAssignmentRequest{FlagKey: "../secret", SubjectKey: "s1", RolloutPct: 10}},
		{name: "empty subject", req: f25.CreateAssignmentRequest{FlagKey: "ok", SubjectKey: "   ", RolloutPct: 10}},
		{name: "rollout over 100", req: f25.CreateAssignmentRequest{FlagKey: "ok", SubjectKey: "s1", RolloutPct: 101}},
		{name: "rollout negative", req: f25.CreateAssignmentRequest{FlagKey: "ok", SubjectKey: "s1", RolloutPct: -1}},
		{name: "invalid status", req: f25.CreateAssignmentRequest{FlagKey: "ok", SubjectKey: "s1", RolloutPct: 10, Status: "unknown"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeCreate(rec, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/feature-flags", keyTenantAOp, "", tc.req))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s: expected 400, got %d: %s", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestOptimisticLockIdempotencyAndTenantIsolation(t *testing.T) {
	h, _, _, _ := newTestEnv(t)

	payload := f25.CreateAssignmentRequest{
		FlagKey:    "toggle-beta",
		SubjectKey: "org-99",
		RolloutPct: 0,
	}
	w := httptest.NewRecorder()
	h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/feature-flags", keyTenantAOp, "idem-f25-1", payload))
	if w.Code != http.StatusCreated {
		t.Fatalf("create failed: %d %s", w.Code, w.Body.String())
	}
	var created f25.ExperimentAssignment
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if created.Version != 1 {
		t.Fatalf("expected version 1, got %d", created.Version)
	}

	// Idempotency replay returns 200 and same ID.
	w = httptest.NewRecorder()
	h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/feature-flags", keyTenantAOp, "idem-f25-1", payload))
	if w.Code != http.StatusOK || w.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected idempotent 200 replay, got %d header=%q", w.Code, w.Header().Get("X-Idempotency-Replayed"))
	}

	// Idempotency key reused with different payload returns 409.
	conflictPayload := payload
	conflictPayload.RolloutPct = 50
	w = httptest.NewRecorder()
	h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/feature-flags", keyTenantAOp, "idem-f25-1", conflictPayload))
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 idempotency conflict, got %d", w.Code)
	}

	// Toggle rollout to 100% with version 1 -> succeeds at version 2.
	pct100 := 100
	w = httptest.NewRecorder()
	h.ServeUpdate(w, doJSONReq(http.MethodPut, "/api/v2/gootrjberg/feature-flags/"+created.ID, keyTenantAOp, "", f25.UpdateAssignmentRequest{
		ExpectedVersion: 1,
		RolloutPct:      &pct100,
		Status:          "paused",
	}), created.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("update v1 failed: %d %s", w.Code, w.Body.String())
	}
	var updated f25.ExperimentAssignment
	if err := json.Unmarshal(w.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode updated: %v", err)
	}
	if updated.Version != 2 || !updated.Enabled || updated.Variant != "treatment" || updated.Status != "paused" {
		t.Fatalf("unexpected updated record: %+v", updated)
	}

	// Stale expected_version=1 must fail with 409 VERSION_CONFLICT.
	pct0 := 0
	w = httptest.NewRecorder()
	h.ServeUpdate(w, doJSONReq(http.MethodPut, "/api/v2/gootrjberg/feature-flags/"+created.ID, keyTenantAOp, "", f25.UpdateAssignmentRequest{
		ExpectedVersion: 1,
		RolloutPct:      &pct0,
	}), created.ID)
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 optimistic lock conflict, got %d: %s", w.Code, w.Body.String())
	}

	// Tenant isolation: tenant-b cannot read, update, delete, or list tenant-a's flag.
	w = httptest.NewRecorder()
	h.ServeGet(w, doJSONReq(http.MethodGet, "/api/v2/gootrjberg/feature-flags/"+created.ID, keyTenantBOp, "", nil), created.ID)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for cross-tenant get, got %d", w.Code)
	}
	w = httptest.NewRecorder()
	h.ServeUpdate(w, doJSONReq(http.MethodPut, "/api/v2/gootrjberg/feature-flags/"+created.ID, keyTenantBOp, "", f25.UpdateAssignmentRequest{
		ExpectedVersion: 2,
		RolloutPct:      &pct0,
	}), created.ID)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for cross-tenant update, got %d", w.Code)
	}
	w = httptest.NewRecorder()
	h.ServeDelete(w, doJSONReq(http.MethodDelete, "/api/v2/gootrjberg/feature-flags/"+created.ID, keyTenantBOp, "", nil), created.ID)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for cross-tenant delete, got %d", w.Code)
	}
	w = httptest.NewRecorder()
	h.ServeList(w, doJSONReq(http.MethodGet, "/api/v2/gootrjberg/feature-flags", keyTenantBOp, "", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("tenant-b list failed: %d", w.Code)
	}
	var listResp struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if listResp.Count != 0 {
		t.Fatalf("expected 0 items for tenant-b, got %d", listResp.Count)
	}

	// Owner tenant soft-deletes successfully.
	w = httptest.NewRecorder()
	h.ServeDelete(w, doJSONReq(http.MethodDelete, "/api/v2/gootrjberg/feature-flags/"+created.ID, keyTenantAOp, "", nil), created.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("delete failed: %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	h.ServeGet(w, doJSONReq(http.MethodGet, "/api/v2/gootrjberg/feature-flags/"+created.ID, keyTenantAViewer, "", nil), created.ID)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after soft delete, got %d", w.Code)
	}
}
