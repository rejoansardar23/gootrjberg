package f23_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f23"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	f23TestSecret = "f23-test-signing-secret-must-be-at-least-32-bytes"
	f23KeyTenantA = "f23-key-tenant-a-operator"
	f23KeyTenantB = "f23-key-tenant-b-operator"
	f23KeyViewerA = "f23-key-tenant-a-viewer"
)

func newF23Fixture(t *testing.T) (*f23.Handler, *db.DurableStore) {
	t.Helper()
	t.Setenv(auth.SigningSecretEnvVar, f23TestSecret)

	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f23_state.json"), nil)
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
		{f23KeyTenantA, "k-a-op", "tenant-a", "actor-a", []string{"operator"}},
		{f23KeyTenantB, "k-b-op", "tenant-b", "actor-b", []string{"operator"}},
		{f23KeyViewerA, "k-a-vw", "tenant-a", "viewer-a", []string{"viewer"}},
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
	guard, err := auth.NewGuard(store, []byte(f23TestSecret))
	if err != nil {
		t.Fatalf("new auth guard: %v", err)
	}
	res := prodruntime.NewTenantResilience(1000, 1000)
	events := prodruntime.NewEventRing()
	return f23.NewHandler(store, guard, res, events), store
}

func doF23JSON(method, target, apiKey string, body any) *http.Request {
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
	return req
}

func TestAnalyticsEmbed_DashboardCreationAndTokenOnce(t *testing.T) {
	h, store := newF23Fixture(t)

	createRec := httptest.NewRecorder()
	h.ServeCreate(createRec, doF23JSON(
		http.MethodPost,
		"/api/v2/gootrjberg/analytics/schedules",
		f23KeyTenantA,
		map[string]any{
			"id":              "sched-exec-1",
			"dashboard_id":    "exec-kpi-q4",
			"cadence":         "weekly",
			"token_ttl_sec":   600,
			"allowed_widgets": []string{"mrr", "churn", "nps"},
		},
	))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 Created, got %d: %s", createRec.Code, createRec.Body.String())
	}

	var resp struct {
		f23.ReportSchedule
		EmbedTokenOnce string `json:"embed_token_once"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal create response: %v", err)
	}
	if resp.ID != "sched-exec-1" || resp.DashboardID != "exec-kpi-q4" || resp.Cadence != "weekly" || resp.TokenTTLSec != 600 {
		t.Fatalf("unexpected dashboard schedule: %+v", resp.ReportSchedule)
	}
	if parts := strings.Split(resp.EmbedTokenOnce, "."); len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		t.Fatalf("expected signed embed_token_once with payload.sig format, got %q", resp.EmbedTokenOnce)
	}

	getRec := httptest.NewRecorder()
	h.ServeGet(getRec, doF23JSON(http.MethodGet, "/api/v2/gootrjberg/analytics/schedules/sched-exec-1", f23KeyViewerA, nil), "sched-exec-1")
	if getRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on viewer GET, got %d: %s", getRec.Code, getRec.Body.String())
	}
	if strings.Contains(getRec.Body.String(), "embed_token_once") {
		t.Fatalf("embed token must not be persisted or returned on GET")
	}

	units, cost := store.TotalUsage(context.Background(), "tenant-a", f23.FeatureID)
	if units != 1 || cost != 25 {
		t.Fatalf("expected 1 unit / 25 micros, got %d / %d", units, cost)
	}
}

func TestAnalyticsEmbed_ValidationAndTenantIsolation(t *testing.T) {
	h, store := newF23Fixture(t)

	cases := []struct {
		name string
		body map[string]any
	}{
		{
			name: "traversal dashboard id",
			body: map[string]any{"dashboard_id": "../secret", "cadence": "daily", "allowed_widgets": []string{"mrr"}},
		},
		{
			name: "invalid cadence",
			body: map[string]any{"dashboard_id": "kpi-1", "cadence": "hourly", "allowed_widgets": []string{"mrr"}},
		},
		{
			name: "ttl too short",
			body: map[string]any{"dashboard_id": "kpi-1", "cadence": "daily", "token_ttl_sec": 30, "allowed_widgets": []string{"mrr"}},
		},
		{
			name: "empty allowed_widgets",
			body: map[string]any{"dashboard_id": "kpi-1", "cadence": "daily", "allowed_widgets": []string{}},
		},
		{
			name: "traversal widget",
			body: map[string]any{"dashboard_id": "kpi-1", "cadence": "daily", "allowed_widgets": []string{"ok", "bad..widget"}},
		},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		h.ServeCreate(rec, doF23JSON(http.MethodPost, "/api/v2/gootrjberg/analytics/schedules", f23KeyTenantA, tc.body))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: expected 400 Bad Request, got %d: %s", tc.name, rec.Code, rec.Body.String())
		}
	}

	createRec := httptest.NewRecorder()
	h.ServeCreate(createRec, doF23JSON(
		http.MethodPost,
		"/api/v2/gootrjberg/analytics/schedules",
		f23KeyTenantA,
		map[string]any{
			"id":              "sched-iso-1",
			"dashboard_id":    "exec-iso",
			"cadence":         "monthly",
			"allowed_widgets": []string{"revenue"},
		},
	))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}

	crossGet := httptest.NewRecorder()
	h.ServeGet(crossGet, doF23JSON(http.MethodGet, "/api/v2/gootrjberg/analytics/schedules/sched-iso-1", f23KeyTenantB, nil), "sched-iso-1")
	if crossGet.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on cross-tenant GET, got %d", crossGet.Code)
	}

	delRec := httptest.NewRecorder()
	h.ServeDelete(delRec, doF23JSON(http.MethodDelete, "/api/v2/gootrjberg/analytics/schedules/sched-iso-1", f23KeyTenantA, nil), "sched-iso-1")
	if delRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on soft-delete, got %d: %s", delRec.Code, delRec.Body.String())
	}

	units, cost := store.TotalUsage(context.Background(), "tenant-a", f23.FeatureID)
	if units != 1 || cost != 25 {
		t.Fatalf("expected immutable usage 1 unit / 25 micros after soft-delete, got %d / %d", units, cost)
	}
}
