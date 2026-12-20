package f28_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f28"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	testSigningSecret = "test-signing-secret-f28-must-be-at-least-32-bytes"
	keyTenantAOp      = "key-f28-tenant-a-operator"
	keyTenantAViewer  = "key-f28-tenant-a-viewer"
	keyTenantBOp      = "key-f28-tenant-b-operator"
)

func newTestEnv(t *testing.T) (*f28.Handler, *prodruntime.TenantResilience) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f28_state.json"), nil)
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
	return f28.NewHandler(store, guard, res, prodruntime.NewEventRing()), res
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

func TestTraverseMultiHop(t *testing.T) {
	edges := map[string][]string{
		"a": {"b", "c"},
		"b": {"d"},
		"d": {"e"},
	}
	hop1 := f28.TraverseMultiHop(edges, "a", 1)
	if !reflect.DeepEqual(hop1, []string{"a", "b", "c"}) {
		t.Fatalf("expected 1-hop [a b c], got %v", hop1)
	}
	hop2 := f28.TraverseMultiHop(edges, "a", 2)
	if !reflect.DeepEqual(hop2, []string{"a", "b", "c", "d"}) {
		t.Fatalf("expected 2-hop [a b c d], got %v", hop2)
	}
}

func TestDAGCycleRejectionAndDegradedHopCap(t *testing.T) {
	h, res := newTestEnv(t)

	// Cyclic graph rejected when enforce_dag is true.
	w := httptest.NewRecorder()
	h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/lightrag-graph", keyTenantAOp, "", f28.CreateGraphRequest{
		GraphName:  "cyclic-kg",
		SeedEntity: "a",
		MaxHops:    2,
		EnforceDAG: true,
		Edges: map[string][]string{
			"a": {"b"},
			"b": {"a"},
		},
	}))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for cyclic DAG, got %d: %s", w.Code, w.Body.String())
	}

	// max_hops > 3 rejected with 400.
	w = httptest.NewRecorder()
	h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/lightrag-graph", keyTenantAOp, "", f28.CreateGraphRequest{
		GraphName:  "too-deep",
		SeedEntity: "a",
		MaxHops:    4,
		Edges:      map[string][]string{"a": {"b"}},
	}))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for max_hops=4, got %d", w.Code)
	}

	// Degraded mode caps EffectiveHops at 1.
	res.SetDegraded("tenant-a", true)
	w = httptest.NewRecorder()
	h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/lightrag-graph", keyTenantAOp, "", f28.CreateGraphRequest{
		GraphName:  "degraded-kg",
		SeedEntity: "a",
		MaxHops:    3,
		Edges: map[string][]string{
			"a": {"b"},
			"b": {"c"},
			"c": {"d"},
		},
	}))
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201 in degraded mode, got %d: %s", w.Code, w.Body.String())
	}
	var deg f28.GraphEnrichmentRecord
	if err := json.Unmarshal(w.Body.Bytes(), &deg); err != nil {
		t.Fatalf("decode degraded: %v", err)
	}
	if !deg.DegradedMode || deg.EffectiveHops != 1 || !reflect.DeepEqual(deg.ReachedEntities, []string{"a", "b"}) {
		t.Fatalf("expected degraded 1-hop cap, got %+v", deg)
	}
}

func TestGraphOptimisticLockAndTenantIsolation(t *testing.T) {
	h, _ := newTestEnv(t)

	w := httptest.NewRecorder()
	h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/lightrag-graph", keyTenantAOp, "idem-f28-1", f28.CreateGraphRequest{
		GraphName:  "doc-kg",
		SeedEntity: "doc",
		MaxHops:    2,
		EnforceDAG: true,
		Edges: map[string][]string{
			"doc":    {"clause"},
			"clause": {"term"},
		},
	}))
	if w.Code != http.StatusCreated {
		t.Fatalf("create failed: %d %s", w.Code, w.Body.String())
	}
	var created f28.GraphEnrichmentRecord
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if created.Version != 1 || len(created.TopologicalOrder) != 3 {
		t.Fatalf("unexpected created record: %+v", created)
	}

	// Update introducing a cycle with enforce_dag=true is rejected.
	w = httptest.NewRecorder()
	h.ServeUpdate(w, doJSONReq(http.MethodPut, "/api/v2/gootrjberg/lightrag-graph/"+created.ID, keyTenantAOp, "", f28.UpdateGraphRequest{
		ExpectedVersion: 1,
		EnforceDAG:      true,
		Edges: map[string][]string{
			"doc":    {"clause"},
			"clause": {"doc"},
		},
	}), created.ID)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on cyclic update, got %d: %s", w.Code, w.Body.String())
	}

	// Valid update increments version to 2 and recomputes digest.
	w = httptest.NewRecorder()
	h.ServeUpdate(w, doJSONReq(http.MethodPut, "/api/v2/gootrjberg/lightrag-graph/"+created.ID, keyTenantAOp, "", f28.UpdateGraphRequest{
		ExpectedVersion: 1,
		MaxHops:         1,
	}), created.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("update failed: %d %s", w.Code, w.Body.String())
	}
	var updated f28.GraphEnrichmentRecord
	if err := json.Unmarshal(w.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode updated: %v", err)
	}
	if updated.Version != 2 || !reflect.DeepEqual(updated.ReachedEntities, []string{"clause", "doc"}) || updated.GraphSHA256 == created.GraphSHA256 {
		t.Fatalf("unexpected updated record: %+v", updated)
	}

	// Stale expected_version=1 returns 409.
	w = httptest.NewRecorder()
	h.ServeUpdate(w, doJSONReq(http.MethodPut, "/api/v2/gootrjberg/lightrag-graph/"+created.ID, keyTenantAOp, "", f28.UpdateGraphRequest{
		ExpectedVersion: 1,
		MaxHops:         3,
	}), created.ID)
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 optimistic lock conflict, got %d", w.Code)
	}

	// Cross-tenant isolation.
	w = httptest.NewRecorder()
	h.ServeGet(w, doJSONReq(http.MethodGet, "/api/v2/gootrjberg/lightrag-graph/"+created.ID, keyTenantBOp, "", nil), created.ID)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant get, got %d", w.Code)
	}

	// Soft delete succeeds and hides record.
	w = httptest.NewRecorder()
	h.ServeDelete(w, doJSONReq(http.MethodDelete, "/api/v2/gootrjberg/lightrag-graph/"+created.ID, keyTenantAOp, "", nil), created.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("delete failed: %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	h.ServeGet(w, doJSONReq(http.MethodGet, "/api/v2/gootrjberg/lightrag-graph/"+created.ID, keyTenantAViewer, "", nil), created.ID)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", w.Code)
	}
}
