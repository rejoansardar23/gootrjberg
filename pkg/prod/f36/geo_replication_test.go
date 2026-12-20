package f36_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f36"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const testSigningSecretF36 = "f36-test-signing-secret-must-be-at-least-32-bytes"

type testEnvF36 struct {
	handler *f36.Handler
	store   *db.DurableStore
	res     *prodruntime.TenantResilience
	events  *prodruntime.EventRing
	keyA    string
	keyAVw  string
	keyB    string
}

func newTestEnvF36(t *testing.T) *testEnvF36 {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f36_state.json"), nil)
	if err != nil {
		t.Fatalf("OpenDurableStore: %v", err)
	}
	guard, err := auth.NewGuard(store, []byte(testSigningSecretF36))
	if err != nil {
		t.Fatalf("NewGuard: %v", err)
	}
	res := prodruntime.NewTenantResilience(50, 100)
	events := prodruntime.NewEventRing()

	ctx := context.Background()
	keyA := "f36-key-tenant-a-operator"
	keyAVw := "f36-key-tenant-a-viewer"
	keyB := "f36-key-tenant-b-operator"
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

	return &testEnvF36{
		handler: f36.NewHandler(store, guard, res, events),
		store:   store,
		res:     res,
		events:  events,
		keyA:    keyA,
		keyAVw:  keyAVw,
		keyB:    keyB,
	}
}

func doJSONF36(method, target, apiKey, idemKey string, body any) *http.Request {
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

func TestGeoReplicationTopologyAndConflictResolution(t *testing.T) {
	env := newTestEnvF36(t)

	createRec := httptest.NewRecorder()
	env.handler.ServeCreate(createRec, doJSONF36(http.MethodPost, "/api/v2/gootrjberg/geo-replication", env.keyA, "idem-geo-1", map[string]any{
		"home_region":       "eu-central-1",
		"replica_regions":   []string{"us-east-1", "ap-south-1", "us-east-1"},
		"residency_policy":  "active_active_global",
		"conflict_strategy": "lww_hlc",
	}))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}

	var rec f36.Record
	if err := json.Unmarshal(createRec.Body.Bytes(), &rec); err != nil {
		t.Fatalf("unmarshal record: %v", err)
	}
	if strings.Join(rec.ReplicaRegions, ",") != "ap-south-1,us-east-1" {
		t.Fatalf("expected deduplicated sorted replicas, got %v", rec.ReplicaRegions)
	}
	if rec.WriteMode != "active_active" || rec.DegradedMode {
		t.Fatalf("expected active_active write mode, got mode=%s degraded=%v", rec.WriteMode, rec.DegradedMode)
	}
	if len(rec.RoutingSHA256) != 64 || len(rec.GeoDNSHMAC) != 64 {
		t.Fatalf("expected 64-char digest and HMAC, got %d / %d", len(rec.RoutingSHA256), len(rec.GeoDNSHMAC))
	}

	// Switch conflict strategy to crdt_merge and restrict to eu_only residency.
	updRec := httptest.NewRecorder()
	env.handler.ServeUpdate(updRec, doJSONF36(http.MethodPut, "/api/v2/gootrjberg/geo-replication/"+rec.ID, env.keyA, "", map[string]any{
		"expected_version":  1,
		"replica_regions":   []string{"eu-west-1"},
		"residency_policy":  "eu_only",
		"conflict_strategy": "crdt_merge",
	}), rec.ID)
	if updRec.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d: %s", updRec.Code, updRec.Body.String())
	}
	var updated f36.Record
	if err := json.Unmarshal(updRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 || updated.ConflictStrategy != "crdt_merge" || updated.ResidencyPolicy != "eu_only" {
		t.Fatalf("unexpected updated geo record: ver=%d strat=%s pol=%s", updated.Version, updated.ConflictStrategy, updated.ResidencyPolicy)
	}
	if updated.RoutingSHA256 == rec.RoutingSHA256 {
		t.Fatalf("expected routing_sha256 to change on topology update")
	}

	// Optimistic lock conflict on stale version.
	staleRec := httptest.NewRecorder()
	env.handler.ServeUpdate(staleRec, doJSONF36(http.MethodPut, "/api/v2/gootrjberg/geo-replication/"+rec.ID, env.keyA, "", map[string]any{
		"expected_version":  1,
		"conflict_strategy": "primary_wins",
	}), rec.ID)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 conflict, got %d: %s", staleRec.Code, staleRec.Body.String())
	}
}

func TestGeoReplicationValidationErrors(t *testing.T) {
	env := newTestEnvF36(t)

	cases := []struct {
		name string
		body map[string]any
	}{
		{"unsupported home region", map[string]any{"home_region": "mars-1", "replica_regions": []string{"us-east-1"}, "residency_policy": "active_active_global", "conflict_strategy": "lww_hlc"}},
		{"unsupported replica region", map[string]any{"home_region": "us-east-1", "replica_regions": []string{"moon-1"}, "residency_policy": "active_active_global", "conflict_strategy": "lww_hlc"}},
		{"replica duplicates home", map[string]any{"home_region": "us-east-1", "replica_regions": []string{"us-east-1"}, "residency_policy": "active_active_global", "conflict_strategy": "lww_hlc"}},
		{"empty replicas", map[string]any{"home_region": "us-east-1", "replica_regions": []string{}, "residency_policy": "active_active_global", "conflict_strategy": "lww_hlc"}},
		{"invalid residency policy", map[string]any{"home_region": "us-east-1", "replica_regions": []string{"eu-west-1"}, "residency_policy": "global_free", "conflict_strategy": "lww_hlc"}},
		{"invalid conflict strategy", map[string]any{"home_region": "us-east-1", "replica_regions": []string{"eu-west-1"}, "residency_policy": "active_active_global", "conflict_strategy": "random"}},
		{"eu_only with non-eu home", map[string]any{"home_region": "us-east-1", "replica_regions": []string{"eu-west-1"}, "residency_policy": "eu_only", "conflict_strategy": "lww_hlc"}},
		{"eu_only with non-eu replica", map[string]any{"home_region": "eu-central-1", "replica_regions": []string{"ap-south-1"}, "residency_policy": "eu_only", "conflict_strategy": "lww_hlc"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			env.handler.ServeCreate(rec, doJSONF36(http.MethodPost, "/api/v2/gootrjberg/geo-replication", env.keyA, "", tc.body))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s: expected 400, got %d: %s", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestGeoReplicationTenantIsolationDegradedAndDelete(t *testing.T) {
	env := newTestEnvF36(t)

	env.res.SetDegraded("tenant-a", true)
	createRec := httptest.NewRecorder()
	env.handler.ServeCreate(createRec, doJSONF36(http.MethodPost, "/api/v2/gootrjberg/geo-replication", env.keyA, "", map[string]any{
		"home_region":       "eu-west-1",
		"replica_regions":   []string{"eu-central-1"},
		"residency_policy":  "strict_sovereign",
		"conflict_strategy": "primary_wins",
	}))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}
	var rec f36.Record
	if err := json.Unmarshal(createRec.Body.Bytes(), &rec); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !rec.DegradedMode || rec.WriteMode != "home_region_readonly_fallback" {
		t.Fatalf("expected degraded readonly fallback, got degraded=%v mode=%s", rec.DegradedMode, rec.WriteMode)
	}

	// Tenant B cannot see or mutate Tenant A's record.
	getB := httptest.NewRecorder()
	env.handler.ServeGet(getB, doJSONF36(http.MethodGet, "/api/v2/gootrjberg/geo-replication/"+rec.ID, env.keyB, "", nil), rec.ID)
	if getB.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant GET, got %d", getB.Code)
	}
	listB := httptest.NewRecorder()
	env.handler.ServeList(listB, doJSONF36(http.MethodGet, "/api/v2/gootrjberg/geo-replication", env.keyB, "", nil))
	var listResp struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal(listB.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal listB: %v", err)
	}
	if listResp.Count != 0 {
		t.Fatalf("expected 0 items for tenant-b, got %d", listResp.Count)
	}

	// Viewer cannot delete; unauthenticated returns 401.
	unauth := httptest.NewRecorder()
	env.handler.ServeList(unauth, doJSONF36(http.MethodGet, "/api/v2/gootrjberg/geo-replication", "", "", nil))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", unauth.Code)
	}
	viewerDel := httptest.NewRecorder()
	env.handler.ServeDelete(viewerDel, doJSONF36(http.MethodDelete, "/api/v2/gootrjberg/geo-replication/"+rec.ID, env.keyAVw, "", nil), rec.ID)
	if viewerDel.Code != http.StatusForbidden {
		t.Fatalf("expected 403 viewer delete, got %d", viewerDel.Code)
	}

	// Operator soft-delete succeeds and hides the record.
	delRec := httptest.NewRecorder()
	env.handler.ServeDelete(delRec, doJSONF36(http.MethodDelete, "/api/v2/gootrjberg/geo-replication/"+rec.ID, env.keyA, "", nil), rec.ID)
	if delRec.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", delRec.Code)
	}
	getAfter := httptest.NewRecorder()
	env.handler.ServeGet(getAfter, doJSONF36(http.MethodGet, "/api/v2/gootrjberg/geo-replication/"+rec.ID, env.keyA, "", nil), rec.ID)
	if getAfter.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", getAfter.Code)
	}
}
