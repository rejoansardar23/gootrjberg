package f38_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f38"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const testSigningSecretF38 = "f38-test-signing-secret-must-be-at-least-32-bytes"

type testEnvF38 struct {
	handler *f38.Handler
	store   *db.DurableStore
	res     *prodruntime.TenantResilience
	events  *prodruntime.EventRing
	keyA    string
	keyAVw  string
	keyB    string
}

func newTestEnvF38(t *testing.T) *testEnvF38 {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f38_state.json"), nil)
	if err != nil {
		t.Fatalf("OpenDurableStore: %v", err)
	}
	guard, err := auth.NewGuard(store, []byte(testSigningSecretF38))
	if err != nil {
		t.Fatalf("NewGuard: %v", err)
	}
	res := prodruntime.NewTenantResilience(50, 100)
	events := prodruntime.NewEventRing()

	ctx := context.Background()
	keyA := "f38-key-tenant-a-operator"
	keyAVw := "f38-key-tenant-a-viewer"
	keyB := "f38-key-tenant-b-operator"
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

	return &testEnvF38{
		handler: f38.NewHandler(store, guard, res, events),
		store:   store,
		res:     res,
		events:  events,
		keyA:    keyA,
		keyAVw:  keyAVw,
		keyB:    keyB,
	}
}

func doJSONF38(method, target, apiKey, idemKey string, body any) *http.Request {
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

func TestStandaloneWebConfigAndOptimisticLock(t *testing.T) {
	env := newTestEnvF38(t)

	createRec := httptest.NewRecorder()
	env.handler.ServeCreate(createRec, doJSONF38(http.MethodPost, "/api/v2/gootrjberg/standalone-web", env.keyA, "idem-web-1", map[string]any{
		"workspace_name": "Acme Document Studio",
		"enabled_routes": []string{"/templates", "/studio", "/studio"},
		"auth_modes":     []string{"passkeys", "oidc"},
		"theme_tokens":   map[string]string{"accent": "#112233", "  ": "ignored"},
	}))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}

	var rec f38.Record
	if err := json.Unmarshal(createRec.Body.Bytes(), &rec); err != nil {
		t.Fatalf("unmarshal record: %v", err)
	}
	if rec.WCAGProfile != "AA" {
		t.Fatalf("expected default wcag_profile AA, got %q", rec.WCAGProfile)
	}
	if strings.Join(rec.EnabledRoutes, ",") != "/studio,/templates" {
		t.Fatalf("expected deduplicated sorted routes, got %v", rec.EnabledRoutes)
	}
	if !rec.OptimisticMutations || rec.DegradedBanner || rec.DegradedMode {
		t.Fatalf("unexpected mutation/banner flags: opt=%v banner=%v deg=%v", rec.OptimisticMutations, rec.DegradedBanner, rec.DegradedMode)
	}
	if _, hasBlank := rec.ThemeTokens[""]; hasBlank || rec.ThemeTokens["accent"] != "#112233" {
		t.Fatalf("unexpected theme tokens: %v", rec.ThemeTokens)
	}
	if len(rec.ShellManifestSHA256) != 64 {
		t.Fatalf("expected 64-char shell_manifest_sha256, got %q", rec.ShellManifestSHA256)
	}

	// Idempotency replay returns 200 with header.
	replay := httptest.NewRecorder()
	env.handler.ServeCreate(replay, doJSONF38(http.MethodPost, "/api/v2/gootrjberg/standalone-web", env.keyA, "idem-web-1", map[string]any{
		"workspace_name": "Acme Document Studio",
		"enabled_routes": []string{"/templates", "/studio", "/studio"},
		"auth_modes":     []string{"passkeys", "oidc"},
		"theme_tokens":   map[string]string{"accent": "#112233", "  ": "ignored"},
	}))
	if replay.Code != http.StatusOK || replay.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected 200 idempotency replay, got %d hdr=%q", replay.Code, replay.Header().Get("X-Idempotency-Replayed"))
	}

	// Update routes and WCAG profile to AAA.
	updRec := httptest.NewRecorder()
	env.handler.ServeUpdate(updRec, doJSONF38(http.MethodPut, "/api/v2/gootrjberg/standalone-web/"+rec.ID, env.keyA, "", map[string]any{
		"expected_version": 1,
		"enabled_routes":   []string{"/studio", "/jobs", "/metrics"},
		"wcag_profile":     "AAA",
	}), rec.ID)
	if updRec.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d: %s", updRec.Code, updRec.Body.String())
	}
	var updated f38.Record
	if err := json.Unmarshal(updRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 || updated.WCAGProfile != "AAA" || updated.ShellManifestSHA256 == rec.ShellManifestSHA256 {
		t.Fatalf("unexpected updated record: ver=%d wcag=%s hashSame=%v", updated.Version, updated.WCAGProfile, updated.ShellManifestSHA256 == rec.ShellManifestSHA256)
	}

	// Stale expected_version returns 409 VERSION_CONFLICT.
	stale := httptest.NewRecorder()
	env.handler.ServeUpdate(stale, doJSONF38(http.MethodPut, "/api/v2/gootrjberg/standalone-web/"+rec.ID, env.keyA, "", map[string]any{
		"expected_version": 1,
		"workspace_name":   "Stale Edit",
	}), rec.ID)
	if stale.Code != http.StatusConflict {
		t.Fatalf("expected 409 optimistic lock conflict, got %d: %s", stale.Code, stale.Body.String())
	}
}

func TestStandaloneWebRouteValidationDegradedAndIsolation(t *testing.T) {
	env := newTestEnvF38(t)

	cases := []struct {
		name string
		body map[string]any
	}{
		{"empty workspace name", map[string]any{"workspace_name": " ", "enabled_routes": []string{"/studio"}, "auth_modes": []string{"oidc"}}},
		{"disallowed route", map[string]any{"workspace_name": "App", "enabled_routes": []string{"/admin"}, "auth_modes": []string{"oidc"}}},
		{"empty routes", map[string]any{"workspace_name": "App", "enabled_routes": []string{}, "auth_modes": []string{"oidc"}}},
		{"disallowed auth mode", map[string]any{"workspace_name": "App", "enabled_routes": []string{"/studio"}, "auth_modes": []string{"basic"}}},
		{"empty auth modes", map[string]any{"workspace_name": "App", "enabled_routes": []string{"/studio"}, "auth_modes": []string{}}},
		{"invalid wcag profile", map[string]any{"workspace_name": "App", "enabled_routes": []string{"/studio"}, "auth_modes": []string{"oidc"}, "wcag_profile": "A"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			env.handler.ServeCreate(rec, doJSONF38(http.MethodPost, "/api/v2/gootrjberg/standalone-web", env.keyA, "", tc.body))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s: expected 400, got %d: %s", tc.name, rec.Code, rec.Body.String())
			}
		})
	}

	// Degraded mode disables optimistic mutations and enables banner.
	env.res.SetDegraded("tenant-a", true)
	degRec := httptest.NewRecorder()
	env.handler.ServeCreate(degRec, doJSONF38(http.MethodPost, "/api/v2/gootrjberg/standalone-web", env.keyA, "", map[string]any{
		"workspace_name": "Degraded Studio",
		"enabled_routes": []string{"/webhooks"},
		"auth_modes":     []string{"api_key"},
	}))
	if degRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 degraded create, got %d", degRec.Code)
	}
	var deg f38.Record
	if err := json.Unmarshal(degRec.Body.Bytes(), &deg); err != nil {
		t.Fatalf("unmarshal degraded: %v", err)
	}
	if deg.OptimisticMutations || !deg.DegradedBanner || !deg.DegradedMode {
		t.Fatalf("expected degraded banner flags, got opt=%v banner=%v deg=%v", deg.OptimisticMutations, deg.DegradedBanner, deg.DegradedMode)
	}

	// Tenant isolation and auth.
	cross := httptest.NewRecorder()
	env.handler.ServeGet(cross, doJSONF38(http.MethodGet, "/api/v2/gootrjberg/standalone-web/"+deg.ID, env.keyB, "", nil), deg.ID)
	if cross.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant GET, got %d", cross.Code)
	}
	unauth := httptest.NewRecorder()
	env.handler.ServeList(unauth, doJSONF38(http.MethodGet, "/api/v2/gootrjberg/standalone-web", "", "", nil))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", unauth.Code)
	}
	viewer := httptest.NewRecorder()
	env.handler.ServeDelete(viewer, doJSONF38(http.MethodDelete, "/api/v2/gootrjberg/standalone-web/"+deg.ID, env.keyAVw, "", nil), deg.ID)
	if viewer.Code != http.StatusForbidden {
		t.Fatalf("expected 403 viewer delete, got %d", viewer.Code)
	}

	// Soft-delete removes record.
	delRec := httptest.NewRecorder()
	env.handler.ServeDelete(delRec, doJSONF38(http.MethodDelete, "/api/v2/gootrjberg/standalone-web/"+deg.ID, env.keyA, "", nil), deg.ID)
	if delRec.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", delRec.Code)
	}
	getAfter := httptest.NewRecorder()
	env.handler.ServeGet(getAfter, doJSONF38(http.MethodGet, "/api/v2/gootrjberg/standalone-web/"+deg.ID, env.keyA, "", nil), deg.ID)
	if getAfter.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", getAfter.Code)
	}
}
