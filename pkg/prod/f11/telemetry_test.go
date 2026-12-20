package f11_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f11"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

type f11Env struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
	h      *f11.Handler
}

func newF11Env(t *testing.T) f11Env {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f11.json"), nil)
	if err != nil {
		t.Fatalf("open durable store: %v", err)
	}
	secret := []byte("test-signing-secret-f11-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new auth guard: %v", err)
	}
	res := prodruntime.NewTenantResilience(100, 100)
	events := prodruntime.NewEventRing()
	return f11Env{
		store:  store,
		guard:  guard,
		res:    res,
		events: events,
		h:      f11.NewHandler(store, guard, res, events),
	}
}

func seedF11Key(t *testing.T, store *db.DurableStore, id, tenantID, actorID, rawKey string, roles ...string) {
	t.Helper()
	err := store.UpsertAPIKey(context.Background(), db.APIKeyRecord{
		ID:         id,
		TenantID:   tenantID,
		ActorID:    actorID,
		LookupHash: db.HashAPIKey(rawKey),
		Roles:      roles,
		CreatedAt:  time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("upsert api key: %v", err)
	}
}

func postF11Create(t *testing.T, h *f11.Handler, apiKey, idemKey string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/telemetry", bytes.NewReader(raw))
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	return rec
}

func TestTelemetryAdaptiveSamplingAndIngestion(t *testing.T) {
	errDecision := f11.EvaluateAdaptiveSampling("t-1", "trace-1", 1, 0.01, 50, 100, false, 0.1)
	if !errDecision.Sampled || errDecision.Reason != "tail_error" || errDecision.EffectiveRate != 1.0 {
		t.Fatalf("unexpected error sampling decision: %+v", errDecision)
	}

	latDecision := f11.EvaluateAdaptiveSampling("t-1", "trace-2", 0, 0, f11.HighLatencyThresholdMs, 100, false, 0.1)
	if !latDecision.Sampled || latDecision.Reason != "tail_high_latency" {
		t.Fatalf("unexpected high latency decision: %+v", latDecision)
	}

	costDecision := f11.EvaluateAdaptiveSampling("t-1", "trace-3", 0, 0, 50, f11.CostAnomalyThresholdMicros, false, 0.1)
	if !costDecision.Sampled || costDecision.Reason != "tail_cost_anomaly" {
		t.Fatalf("unexpected cost anomaly decision: %+v", costDecision)
	}

	dropDecision := f11.EvaluateAdaptiveSampling("t-1", "trace-4", 0, 0, 20, 10, false, 0.0)
	if dropDecision.Sampled || dropDecision.Reason != "dropped_base_rate" {
		t.Fatalf("unexpected zero base rate decision: %+v", dropDecision)
	}

	keepDecision := f11.EvaluateAdaptiveSampling("t-1", "trace-5", 0, 0, 20, 10, false, 1.0)
	if !keepDecision.Sampled || keepDecision.Reason != "head_base_rate" {
		t.Fatalf("unexpected full base rate decision: %+v", keepDecision)
	}

	env := newF11Env(t)
	seedF11Key(t, env.store, "k-op", "tenant-a", "actor-op", "raw-op-key-f11", "operator")

	baseRate := 0.2
	rec := postF11Create(t, env.h, "raw-op-key-f11", "f11-idem-1", f11.CreateRequest{
		ServiceName:    "pdf-renderer",
		TraceID:        "trc-high-lat",
		WindowSeconds:  60,
		RequestCount:   100,
		ErrorCount:     2,
		P50LatencyMs:   40,
		P95LatencyMs:   180,
		P99LatencyMs:   310,
		SLOTargetPct:   99.5,
		CostMicros:     2500,
		BaseSampleRate: &baseRate,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var got f11.RowResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if !got.Record.Sampled || !got.Record.SLOBreached || got.Record.SampleReason != "tail_error" {
		t.Fatalf("unexpected telemetry record: %+v", got.Record)
	}

	// Idempotent replay returns 200 with X-Idempotency-Replay: true.
	replay := postF11Create(t, env.h, "raw-op-key-f11", "f11-idem-1", f11.CreateRequest{
		ServiceName:    "pdf-renderer",
		TraceID:        "trc-high-lat",
		WindowSeconds:  60,
		RequestCount:   100,
		ErrorCount:     2,
		P50LatencyMs:   40,
		P95LatencyMs:   180,
		P99LatencyMs:   310,
		SLOTargetPct:   99.5,
		CostMicros:     2500,
		BaseSampleRate: &baseRate,
	})
	if replay.Code != http.StatusOK || replay.Header().Get("X-Idempotency-Replay") != "true" {
		t.Fatalf("expected 200 idempotency replay, got %d header=%q", replay.Code, replay.Header().Get("X-Idempotency-Replay"))
	}
}

func TestTelemetryValidationTenantIsolationAndImmutableUsage(t *testing.T) {
	env := newF11Env(t)
	seedF11Key(t, env.store, "k-a", "tenant-a", "actor-a", "raw-a-f11", "operator")
	seedF11Key(t, env.store, "k-b", "tenant-b", "actor-b", "raw-b-f11", "operator")

	invalidRate := 1.5
	invalidCases := []struct {
		name string
		req  f11.CreateRequest
	}{
		{"empty service name", f11.CreateRequest{ServiceName: "  "}},
		{"negative latency", f11.CreateRequest{ServiceName: "svc", P99LatencyMs: -1}},
		{"errors exceed requests", f11.CreateRequest{ServiceName: "svc", RequestCount: 10, ErrorCount: 11}},
		{"invalid slo target", f11.CreateRequest{ServiceName: "svc", SLOTargetPct: 101}},
		{"negative cost", f11.CreateRequest{ServiceName: "svc", CostMicros: -5}},
		{"base sample rate > 1", f11.CreateRequest{ServiceName: "svc", BaseSampleRate: &invalidRate}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			rec := postF11Create(t, env.h, "raw-a-f11", "", tc.req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d: %s", rec.Code, rec.Body.String())
			}
		})
	}

	createRec := postF11Create(t, env.h, "raw-a-f11", "", f11.CreateRequest{
		ServiceName: "billing-api",
		CostMicros:  4200,
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}
	var created f11.RowResponse
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created: %v", err)
	}

	// Tenant B cannot fetch tenant A's telemetry row.
	getB := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/telemetry/"+created.ID, nil)
	getB.Header.Set("X-API-Key", "raw-b-f11")
	getBRec := httptest.NewRecorder()
	env.h.ServeGet(getBRec, getB, created.ID)
	if getBRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant get, got %d", getBRec.Code)
	}

	// Delete row and verify immutable usage totals remain in ServeList.
	delReq := httptest.NewRequest(http.MethodDelete, "/api/v2/gootrjberg/telemetry/"+created.ID, nil)
	delReq.Header.Set("X-API-Key", "raw-a-f11")
	delRec := httptest.NewRecorder()
	env.h.ServeDelete(delRec, delReq, created.ID)
	if delRec.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d: %s", delRec.Code, delRec.Body.String())
	}

	listReq := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/telemetry", nil)
	listReq.Header.Set("X-API-Key", "raw-a-f11")
	listRec := httptest.NewRecorder()
	env.h.ServeList(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("expected 200 list, got %d", listRec.Code)
	}
	var listResp f11.ListResponse
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	if listResp.Count != 0 || listResp.TotalUsageUnits != 1 || listResp.TotalCostMicros != 4200 {
		t.Fatalf("expected count=0 units=1 cost=4200, got %+v", listResp)
	}
}
