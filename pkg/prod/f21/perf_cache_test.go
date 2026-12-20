package f21_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f21"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	f21TestSecret = "f21-test-signing-secret-must-be-at-least-32-bytes"
	f21KeyTenantA = "f21-key-tenant-a-operator"
	f21KeyTenantB = "f21-key-tenant-b-operator"
)

func newF21Fixture(t *testing.T) (*f21.Handler, *db.DurableStore, *prodruntime.TenantResilience) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f21_state.json"), nil)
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
		{f21KeyTenantA, "k-a-op", "tenant-a", "actor-a", []string{"operator"}},
		{f21KeyTenantB, "k-b-op", "tenant-b", "actor-b", []string{"operator"}},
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
	guard, err := auth.NewGuard(store, []byte(f21TestSecret))
	if err != nil {
		t.Fatalf("new auth guard: %v", err)
	}
	res := prodruntime.NewTenantResilience(1000, 1000)
	events := prodruntime.NewEventRing()
	return f21.NewHandler(store, guard, res, events), store, res
}

func doF21JSON(method, target, apiKey string, body any, headers map[string]string) *http.Request {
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

func TestPerfCache_CreatePolicyAndDigestDeterminism(t *testing.T) {
	h, store, _ := newF21Fixture(t)

	body := map[string]any{
		"route_key":        "/api/v2/reports/render",
		"baseline_p95_ms":  200.0,
		"optimized_p95_ms": 100.0,
		"cache_hit_rate":   0.92,
	}
	headers := map[string]string{"Idempotency-Key": "idem-f21-policy-1"}

	first := httptest.NewRecorder()
	h.ServeCreate(first, doF21JSON(http.MethodPost, "/api/v2/gootrjberg/perf-cache", f21KeyTenantA, body, headers))
	if first.Code != http.StatusCreated {
		t.Fatalf("expected 201 Created, got %d: %s", first.Code, first.Body.String())
	}

	var rec f21.BenchmarkRecord
	if err := json.Unmarshal(first.Body.Bytes(), &rec); err != nil {
		t.Fatalf("unmarshal benchmark record: %v", err)
	}
	if rec.ReductionPct != 50.0 || !rec.MeetsSLA {
		t.Fatalf("expected reduction_pct=50.0 and meets_sla=true, got %+v", rec)
	}
	if rec.DegradedMode {
		t.Fatalf("expected degraded_mode=false for healthy tenant")
	}

	replay := httptest.NewRecorder()
	h.ServeCreate(replay, doF21JSON(http.MethodPost, "/api/v2/gootrjberg/perf-cache", f21KeyTenantA, body, headers))
	if replay.Code != http.StatusOK || replay.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected replayed 200 OK with X-Idempotency-Replayed=true, got %d", replay.Code)
	}
	if strings.TrimSpace(replay.Body.String()) != strings.TrimSpace(first.Body.String()) {
		t.Fatalf("expected deterministic replayed payload digest")
	}

	rawA, _ := json.Marshal(body)
	hash1 := prodruntime.ComputeRequestHash(rawA)
	hash2 := prodruntime.ComputeRequestHash(rawA)
	if hash1 == "" || hash1 != hash2 {
		t.Fatalf("expected deterministic request hash, got %q vs %q", hash1, hash2)
	}

	conflict := httptest.NewRecorder()
	h.ServeCreate(conflict, doF21JSON(
		http.MethodPost,
		"/api/v2/gootrjberg/perf-cache",
		f21KeyTenantA,
		map[string]any{
			"route_key":        "/api/v2/reports/render",
			"baseline_p95_ms":  200.0,
			"optimized_p95_ms": 150.0,
			"cache_hit_rate":   0.5,
		},
		headers,
	))
	if conflict.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for mismatched idempotency digest, got %d: %s", conflict.Code, conflict.Body.String())
	}

	units, cost := store.TotalUsage(context.Background(), "tenant-a", f21.FeatureID)
	if units != 1 || cost != 30 {
		t.Fatalf("expected 1 unit / 30 micros, got %d / %d", units, cost)
	}
}

func TestPerfCache_DegradedModeFallbackAndValidation(t *testing.T) {
	h, _, res := newF21Fixture(t)

	res.SetDegraded("tenant-a", true)
	degRec := httptest.NewRecorder()
	h.ServeCreate(degRec, doF21JSON(
		http.MethodPost,
		"/api/v2/gootrjberg/perf-cache",
		f21KeyTenantA,
		map[string]any{
			"route_key":        "/api/v2/edge/cache",
			"baseline_p95_ms":  100.0,
			"optimized_p95_ms": 80.0,
			"cache_hit_rate":   0.25,
		},
		nil,
	))
	if degRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 in degraded mode, got %d: %s", degRec.Code, degRec.Body.String())
	}
	var rec f21.BenchmarkRecord
	if err := json.Unmarshal(degRec.Body.Bytes(), &rec); err != nil {
		t.Fatalf("unmarshal degraded record: %v", err)
	}
	if !rec.DegradedMode || rec.MeetsSLA || rec.ReductionPct != 20.0 {
		t.Fatalf("unexpected degraded record: %+v", rec)
	}

	healthyB := httptest.NewRecorder()
	h.ServeCreate(healthyB, doF21JSON(
		http.MethodPost,
		"/api/v2/gootrjberg/perf-cache",
		f21KeyTenantB,
		map[string]any{
			"route_key":        "/api/v2/edge/cache",
			"baseline_p95_ms":  100.0,
			"optimized_p95_ms": 50.0,
			"cache_hit_rate":   0.95,
		},
		nil,
	))
	if healthyB.Code != http.StatusCreated {
		t.Fatalf("expected 201 for tenant-b, got %d: %s", healthyB.Code, healthyB.Body.String())
	}
	var recB f21.BenchmarkRecord
	if err := json.Unmarshal(healthyB.Body.Bytes(), &recB); err != nil {
		t.Fatalf("unmarshal tenant-b record: %v", err)
	}
	if recB.DegradedMode {
		t.Fatalf("expected tenant-b to stay healthy (degraded isolation)")
	}

	badRoute := httptest.NewRecorder()
	h.ServeCreate(badRoute, doF21JSON(
		http.MethodPost,
		"/api/v2/gootrjberg/perf-cache",
		f21KeyTenantA,
		map[string]any{
			"route_key":        "relative/../bad",
			"baseline_p95_ms":  100.0,
			"optimized_p95_ms": 50.0,
		},
		nil,
	))
	if badRoute.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid route_key, got %d", badRoute.Code)
	}

	badHitRate := httptest.NewRecorder()
	h.ServeCreate(badHitRate, doF21JSON(
		http.MethodPost,
		"/api/v2/gootrjberg/perf-cache",
		f21KeyTenantA,
		map[string]any{
			"route_key":        "/api/v2/ok",
			"baseline_p95_ms":  100.0,
			"optimized_p95_ms": 50.0,
			"cache_hit_rate":   1.5,
		},
		nil,
	))
	if badHitRate.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for out-of-range cache_hit_rate, got %d", badHitRate.Code)
	}
}
