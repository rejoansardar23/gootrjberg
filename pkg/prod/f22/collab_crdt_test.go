package f22_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f22"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	f22TestSecret = "f22-test-signing-secret-must-be-at-least-32-bytes"
	f22KeyTenantA = "f22-key-tenant-a-operator"
	f22KeyTenantB = "f22-key-tenant-b-operator"
	f22KeyViewerA = "f22-key-tenant-a-viewer"
)

func newF22Fixture(t *testing.T) (*f22.Handler, *db.DurableStore) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f22_state.json"), nil)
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
		{f22KeyTenantA, "k-a-op", "tenant-a", "actor-a", []string{"operator"}},
		{f22KeyTenantB, "k-b-op", "tenant-b", "actor-b", []string{"operator"}},
		{f22KeyViewerA, "k-a-vw", "tenant-a", "viewer-a", []string{"viewer"}},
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
	guard, err := auth.NewGuard(store, []byte(f22TestSecret))
	if err != nil {
		t.Fatalf("new auth guard: %v", err)
	}
	res := prodruntime.NewTenantResilience(1000, 1000)
	events := prodruntime.NewEventRing()
	return f22.NewHandler(store, guard, res, events), store
}

func doF22JSON(method, target, apiKey string, body any, headers map[string]string) *http.Request {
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

func TestCollabCRDT_MergeAndVectorClockDeterminism(t *testing.T) {
	base := map[string]int64{"alice": 2, "bob": 5}
	delta := map[string]int64{"alice": 4, "bob": 3, "carol": 1, "  ": 9, "neg": -2}
	merged := f22.MergeStateVectors(base, delta)

	if merged["alice"] != 4 || merged["bob"] != 5 || merged["carol"] != 1 || len(merged) != 3 {
		t.Fatalf("unexpected merged state vector: %v", merged)
	}

	d1 := f22.DigestStateVector("doc-1", map[string]int64{"alice": 4, "bob": 5, "carol": 1})
	d2 := f22.DigestStateVector("doc-1", map[string]int64{"carol": 1, "alice": 4, "bob": 5})
	if d1 == "" || d1 != d2 {
		t.Fatalf("expected deterministic digest regardless of map iteration order: %q vs %q", d1, d2)
	}
}

func TestCollabCRDT_MergeProgressionOptimisticLockAndSSE(t *testing.T) {
	h, store := newF22Fixture(t)

	createRec := httptest.NewRecorder()
	h.ServeCreate(createRec, doF22JSON(
		http.MethodPost,
		"/api/v2/gootrjberg/collab-crdt",
		f22KeyTenantA,
		map[string]any{
			"doc_key":      "spec/architecture.md",
			"state_vector": map[string]int64{"alice": 1, "bob": 2},
		},
		nil,
	))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 Created, got %d: %s", createRec.Code, createRec.Body.String())
	}

	var snap f22.CRDTSnapshot
	if err := json.Unmarshal(createRec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("unmarshal snapshot: %v", err)
	}
	if snap.Version != 1 || snap.ActiveEditors != 2 {
		t.Fatalf("unexpected initial snapshot: %+v", snap)
	}

	updateRec := httptest.NewRecorder()
	h.ServeUpdate(updateRec, doF22JSON(
		http.MethodPut,
		"/api/v2/gootrjberg/collab-crdt/"+snap.ID,
		f22KeyTenantA,
		map[string]any{
			"expected_version": 1,
			"delta_vector":     map[string]int64{"alice": 3, "bob": 1, "carol": 4},
		},
		nil,
	), snap.ID)
	if updateRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on merge update, got %d: %s", updateRec.Code, updateRec.Body.String())
	}
	var merged f22.CRDTSnapshot
	if err := json.Unmarshal(updateRec.Body.Bytes(), &merged); err != nil {
		t.Fatalf("unmarshal merged snapshot: %v", err)
	}
	if merged.Version != 2 || merged.ActiveEditors != 3 {
		t.Fatalf("unexpected merged version/editors: %+v", merged)
	}
	if merged.StateVector["alice"] != 3 || merged.StateVector["bob"] != 2 || merged.StateVector["carol"] != 4 {
		t.Fatalf("unexpected merged vector clock: %v", merged.StateVector)
	}
	if merged.SnapshotSHA256 != f22.DigestStateVector(merged.DocKey, merged.StateVector) {
		t.Fatalf("snapshot digest mismatch after merge")
	}

	staleRec := httptest.NewRecorder()
	h.ServeUpdate(staleRec, doF22JSON(
		http.MethodPut,
		"/api/v2/gootrjberg/collab-crdt/"+snap.ID,
		f22KeyTenantA,
		map[string]any{
			"expected_version": 1,
			"delta_vector":     map[string]int64{"alice": 9},
		},
		nil,
	), snap.ID)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on stale version, got %d: %s", staleRec.Code, staleRec.Body.String())
	}

	sseRec := httptest.NewRecorder()
	h.ServeEvents(sseRec, doF22JSON(
		http.MethodGet,
		"/api/v2/gootrjberg/collab-crdt/"+snap.ID+"/events",
		f22KeyViewerA,
		nil,
		nil,
	), snap.ID)
	if sseRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on SSE stream, got %d: %s", sseRec.Code, sseRec.Body.String())
	}
	if ct := sseRec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("expected Content-Type text/event-stream, got %q", ct)
	}
	body := sseRec.Body.String()
	if !strings.Contains(body, "event: "+f22.EventType) || !strings.Contains(body, merged.SnapshotSHA256) {
		t.Fatalf("expected SSE body to contain CloudEvent type and merged digest, got: %s", body)
	}

	crossTenantSSE := httptest.NewRecorder()
	h.ServeEvents(crossTenantSSE, doF22JSON(
		http.MethodGet,
		"/api/v2/gootrjberg/collab-crdt/"+snap.ID+"/events",
		f22KeyTenantB,
		nil,
		nil,
	), snap.ID)
	if crossTenantSSE.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on cross-tenant SSE access, got %d", crossTenantSSE.Code)
	}

	units, cost := store.TotalUsage(context.Background(), "tenant-a", f22.FeatureID)
	if units != 1 || cost != 15 {
		t.Fatalf("expected 1 unit / 15 micros, got %d / %d", units, cost)
	}
}
