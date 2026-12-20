package f32_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f32"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	testSigningSecret = "test-signing-secret-f32-must-be-at-least-32-bytes"
	keyTenantAOp      = "key-f32-tenant-a-operator"
	keyTenantAViewer  = "key-f32-tenant-a-viewer"
	keyTenantBOp      = "key-f32-tenant-b-operator"
)

func newTestEnv(t *testing.T) (*f32.Handler, *prodruntime.TenantResilience) {
	t.Helper()
	t.Setenv(auth.SigningSecretEnvVar, testSigningSecret)

	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f32_state.json"), nil)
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
	return f32.NewHandler(store, guard, res, prodruntime.NewEventRing()), res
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

func TestCapabilityBoundaryAndValidation(t *testing.T) {
	h, _ := newTestEnv(t)

	cases := []struct {
		name string
		req  f32.CreateRequest
	}{
		{name: "missing plugin id", req: f32.CreateRequest{PluginID: "", PluginVer: "1.0.0", HookStage: "pre_render", Capabilities: []string{"read:doc"}}},
		{name: "invalid hook stage", req: f32.CreateRequest{PluginID: "p1", PluginVer: "1.0.0", HookStage: "kernel_init", Capabilities: []string{"read:doc"}}},
		{name: "empty capabilities", req: f32.CreateRequest{PluginID: "p1", PluginVer: "1.0.0", HookStage: "pre_render", Capabilities: []string{}}},
		{name: "forbidden capability", req: f32.CreateRequest{PluginID: "p1", PluginVer: "1.0.0", HookStage: "pre_render", Capabilities: []string{"read:doc", "exec:shell"}}},
		{name: "cyclic hook dag", req: f32.CreateRequest{
			PluginID:     "p1",
			PluginVer:    "1.0.0",
			HookStage:    "post_render",
			Capabilities: []string{"emit:event"},
			HookDAG:      map[string][]string{"h1": {"h2"}, "h2": {"h1"}},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/plugin-runtime", keyTenantAOp, "", tc.req))
			if w.Code != http.StatusBadRequest {
				t.Fatalf("%s: expected 400, got %d: %s", tc.name, w.Code, w.Body.String())
			}
		})
	}
}

func TestPluginRegistrationDegradedLockAndSoftDelete(t *testing.T) {
	h, res := newTestEnv(t)

	payload := f32.CreateRequest{
		PluginID:     "watermark-ext",
		PluginVer:    "1.2.0",
		HookStage:    "post_render",
		Capabilities: []string{"transform:html", "read:doc", "read:doc"},
		HookDAG:      map[string][]string{"watermark": {"sanitize"}},
	}
	w := httptest.NewRecorder()
	h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/plugin-runtime", keyTenantAOp, "idem-f32-1", payload))
	if w.Code != http.StatusCreated {
		t.Fatalf("create failed: %d %s", w.Code, w.Body.String())
	}
	var rec f32.Record
	if err := json.Unmarshal(w.Body.Bytes(), &rec); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if rec.SandboxMode != "isolated_wasm_enforced" || rec.DegradedMode || rec.Version != 1 {
		t.Fatalf("unexpected sandbox metadata: %+v", rec)
	}
	if !reflect.DeepEqual(rec.Capabilities, []string{"read:doc", "transform:html"}) {
		t.Fatalf("expected sorted deduplicated capabilities, got %v", rec.Capabilities)
	}
	if !reflect.DeepEqual(rec.ExecutionOrder, []string{"sanitize", "watermark"}) {
		t.Fatalf("unexpected execution order: %v", rec.ExecutionOrder)
	}

	// Idempotent replay returns 200.
	w = httptest.NewRecorder()
	h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/plugin-runtime", keyTenantAOp, "idem-f32-1", payload))
	if w.Code != http.StatusOK || w.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected idempotent replay 200, got %d", w.Code)
	}

	// Degraded mode runs in read-only dry-run sandbox mode.
	res.SetDegraded("tenant-a", true)
	w = httptest.NewRecorder()
	h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/plugin-runtime", keyTenantAOp, "", f32.CreateRequest{
		PluginID:     "audit-ext",
		PluginVer:    "0.9.0",
		HookStage:    "audit_sink",
		Capabilities: []string{"emit:event"},
	}))
	if w.Code != http.StatusCreated {
		t.Fatalf("degraded create failed: %d %s", w.Code, w.Body.String())
	}
	var deg f32.Record
	if err := json.Unmarshal(w.Body.Bytes(), &deg); err != nil {
		t.Fatalf("decode degraded: %v", err)
	}
	if !deg.DegradedMode || deg.SandboxMode != "degraded_readonly_dryrun" {
		t.Fatalf("expected degraded_readonly_dryrun mode, got %+v", deg)
	}

	// Optimistic lock update.
	w = httptest.NewRecorder()
	h.ServeUpdate(w, doJSONReq(http.MethodPut, "/api/v2/gootrjberg/plugin-runtime/"+rec.ID, keyTenantAOp, "", f32.UpdateRequest{
		ExpectedVersion: 1,
		PluginVer:       "1.3.0",
		Capabilities:    []string{"read:doc", "write:metadata"},
	}), rec.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("update failed: %d %s", w.Code, w.Body.String())
	}
	var updated f32.Record
	if err := json.Unmarshal(w.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode updated: %v", err)
	}
	if updated.Version != 2 || updated.ManifestSHA256 == rec.ManifestSHA256 {
		t.Fatalf("expected version 2 and updated digest, got %+v", updated)
	}
	w = httptest.NewRecorder()
	h.ServeUpdate(w, doJSONReq(http.MethodPut, "/api/v2/gootrjberg/plugin-runtime/"+rec.ID, keyTenantAOp, "", f32.UpdateRequest{
		ExpectedVersion: 1,
		PluginVer:       "1.4.0",
	}), rec.ID)
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 optimistic lock conflict, got %d", w.Code)
	}

	// Tenant isolation.
	w = httptest.NewRecorder()
	h.ServeGet(w, doJSONReq(http.MethodGet, "/api/v2/gootrjberg/plugin-runtime/"+rec.ID, keyTenantBOp, "", nil), rec.ID)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant get, got %d", w.Code)
	}

	// Soft-delete removes plugin from GET and LIST.
	w = httptest.NewRecorder()
	h.ServeDelete(w, doJSONReq(http.MethodDelete, "/api/v2/gootrjberg/plugin-runtime/"+rec.ID, keyTenantAOp, "", nil), rec.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("delete failed: %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	h.ServeGet(w, doJSONReq(http.MethodGet, "/api/v2/gootrjberg/plugin-runtime/"+rec.ID, keyTenantAViewer, "", nil), rec.ID)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after soft delete, got %d", w.Code)
	}
	w = httptest.NewRecorder()
	h.ServeList(w, doJSONReq(http.MethodGet, "/api/v2/gootrjberg/plugin-runtime", keyTenantAViewer, "", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("list failed: %d %s", w.Code, w.Body.String())
	}
	var listResp struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if listResp.Count != 1 {
		t.Fatalf("expected 1 remaining plugin for tenant-a after soft delete, got %d", listResp.Count)
	}
}
