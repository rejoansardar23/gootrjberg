package f31_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f31"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	testSigningSecret = "test-signing-secret-f31-must-be-at-least-32-bytes"
	keyTenantAOp      = "key-f31-tenant-a-operator"
	keyTenantAViewer  = "key-f31-tenant-a-viewer"
	keyTenantBOp      = "key-f31-tenant-b-operator"
)

func newTestEnv(t *testing.T) (*f31.Handler, *prodruntime.TenantResilience) {
	t.Helper()
	t.Setenv(auth.SigningSecretEnvVar, testSigningSecret)

	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f31_state.json"), nil)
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
	return f31.NewHandler(store, guard, res, prodruntime.NewEventRing()), res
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

func TestSovereignBundleValidationAndCycleRejection(t *testing.T) {
	h, _ := newTestEnv(t)

	cases := []struct {
		name string
		req  f31.CreateRequest
	}{
		{name: "empty version", req: f31.CreateRequest{ReleaseVersion: "", ClusterProfile: "airgapped-k8s", Images: []string{"reg/app:v1.0.0"}}},
		{name: "invalid profile", req: f31.CreateRequest{ReleaseVersion: "v1.0.0", ClusterProfile: "cloud-saas", Images: []string{"reg/app:v1.0.0"}}},
		{name: "empty images", req: f31.CreateRequest{ReleaseVersion: "v1.0.0", ClusterProfile: "sovereign-helm", Images: []string{}}},
		{name: "mutable latest tag", req: f31.CreateRequest{ReleaseVersion: "v1.0.0", ClusterProfile: "docker-compose-offline", Images: []string{"reg/app:latest"}}},
		{name: "cyclic helm dag", req: f31.CreateRequest{
			ReleaseVersion:   "v1.0.0",
			ClusterProfile:   "sovereign-helm",
			Images:           []string{"reg/app:v1.0.0"},
			HelmDependencies: map[string][]string{"api": {"db"}, "db": {"api"}},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/sovereign-bundle", keyTenantAOp, "", tc.req))
			if w.Code != http.StatusBadRequest {
				t.Fatalf("%s: expected 400, got %d: %s", tc.name, w.Code, w.Body.String())
			}
		})
	}
}

func TestChecksumDeterminismOptimisticLockAndDegraded(t *testing.T) {
	h, res := newTestEnv(t)

	w1 := httptest.NewRecorder()
	h.ServeCreate(w1, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/sovereign-bundle", keyTenantAOp, "", f31.CreateRequest{
		ReleaseVersion:   "v2.4.0",
		ClusterProfile:   "airgapped-k8s",
		Images:           []string{"reg/worker:v2.4.0", "reg/api:v2.4.0"},
		HelmDependencies: map[string][]string{"api": {"db"}, "worker": {"api"}},
	}))
	if w1.Code != http.StatusCreated {
		t.Fatalf("create 1 failed: %d %s", w1.Code, w1.Body.String())
	}
	var b1 f31.Record
	if err := json.Unmarshal(w1.Body.Bytes(), &b1); err != nil {
		t.Fatalf("decode b1: %v", err)
	}
	if len(b1.ManifestSHA256) != 64 || len(b1.AttestationHMAC) != 64 || !b1.SidecarsEnabled {
		t.Fatalf("unexpected bundle metadata: %+v", b1)
	}

	// Same inputs with reversed image order must produce identical ManifestSHA256.
	w2 := httptest.NewRecorder()
	h.ServeCreate(w2, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/sovereign-bundle", keyTenantAOp, "", f31.CreateRequest{
		ReleaseVersion:   "v2.4.0",
		ClusterProfile:   "airgapped-k8s",
		Images:           []string{"reg/api:v2.4.0", "reg/worker:v2.4.0"},
		HelmDependencies: map[string][]string{"api": {"db"}, "worker": {"api"}},
	}))
	if w2.Code != http.StatusCreated {
		t.Fatalf("create 2 failed: %d %s", w2.Code, w2.Body.String())
	}
	var b2 f31.Record
	if err := json.Unmarshal(w2.Body.Bytes(), &b2); err != nil {
		t.Fatalf("decode b2: %v", err)
	}
	if b1.ManifestSHA256 != b2.ManifestSHA256 || b1.AttestationHMAC != b2.AttestationHMAC {
		t.Fatalf("expected deterministic digest/hmac across image order: %s vs %s", b1.ManifestSHA256, b2.ManifestSHA256)
	}

	// Degraded mode disables sidecars.
	res.SetDegraded("tenant-a", true)
	wDeg := httptest.NewRecorder()
	h.ServeCreate(wDeg, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/sovereign-bundle", keyTenantAOp, "", f31.CreateRequest{
		ReleaseVersion: "v2.4.1",
		ClusterProfile: "docker-compose-offline",
		Images:         []string{"reg/api:v2.4.1"},
	}))
	if wDeg.Code != http.StatusCreated {
		t.Fatalf("degraded create failed: %d %s", wDeg.Code, wDeg.Body.String())
	}
	var bDeg f31.Record
	if err := json.Unmarshal(wDeg.Body.Bytes(), &bDeg); err != nil {
		t.Fatalf("decode bDeg: %v", err)
	}
	if !bDeg.DegradedMode || bDeg.SidecarsEnabled {
		t.Fatalf("expected sidecars disabled in degraded mode, got %+v", bDeg)
	}

	// Optimistic lock: update v1 -> v2 succeeds; stale v1 returns 409.
	wUp := httptest.NewRecorder()
	h.ServeUpdate(wUp, doJSONReq(http.MethodPut, "/api/v2/gootrjberg/sovereign-bundle/"+b1.ID, keyTenantAOp, "", f31.UpdateRequest{
		ExpectedVersion: 1,
		ReleaseVersion:  "v2.5.0",
	}), b1.ID)
	if wUp.Code != http.StatusOK {
		t.Fatalf("update failed: %d %s", wUp.Code, wUp.Body.String())
	}
	var updated f31.Record
	if err := json.Unmarshal(wUp.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode updated: %v", err)
	}
	if updated.Version != 2 || updated.ManifestSHA256 == b1.ManifestSHA256 {
		t.Fatalf("expected version 2 with new manifest digest, got %+v", updated)
	}
	wStale := httptest.NewRecorder()
	h.ServeUpdate(wStale, doJSONReq(http.MethodPut, "/api/v2/gootrjberg/sovereign-bundle/"+b1.ID, keyTenantAOp, "", f31.UpdateRequest{
		ExpectedVersion: 1,
		ReleaseVersion:  "v2.6.0",
	}), b1.ID)
	if wStale.Code != http.StatusConflict {
		t.Fatalf("expected 409 optimistic lock conflict, got %d", wStale.Code)
	}

	// SSE events and cross-tenant isolation.
	wEv := httptest.NewRecorder()
	h.ServeEvents(wEv, doJSONReq(http.MethodGet, "/api/v2/gootrjberg/sovereign-bundle/"+b1.ID+"/events", keyTenantAViewer, "", nil), b1.ID)
	if wEv.Code != http.StatusOK || !strings.Contains(wEv.Body.String(), f31.EventType) {
		t.Fatalf("expected SSE stream with event type, got %d: %s", wEv.Code, wEv.Body.String())
	}
	wCross := httptest.NewRecorder()
	h.ServeGet(wCross, doJSONReq(http.MethodGet, "/api/v2/gootrjberg/sovereign-bundle/"+b1.ID, keyTenantBOp, "", nil), b1.ID)
	if wCross.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant get, got %d", wCross.Code)
	}

	// Soft-delete.
	wDel := httptest.NewRecorder()
	h.ServeDelete(wDel, doJSONReq(http.MethodDelete, "/api/v2/gootrjberg/sovereign-bundle/"+b1.ID, keyTenantAOp, "", nil), b1.ID)
	if wDel.Code != http.StatusOK {
		t.Fatalf("delete failed: %d %s", wDel.Code, wDel.Body.String())
	}
	wGet := httptest.NewRecorder()
	h.ServeGet(wGet, doJSONReq(http.MethodGet, "/api/v2/gootrjberg/sovereign-bundle/"+b1.ID, keyTenantAViewer, "", nil), b1.ID)
	if wGet.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", wGet.Code)
	}
}
