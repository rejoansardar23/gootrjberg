package f20_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f20"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	f20TestSecret = "f20-test-signing-secret-must-be-at-least-32-bytes"
	f20KeyTenantA = "f20-key-tenant-a-operator"
	f20KeyTenantB = "f20-key-tenant-b-operator"
)

func newF20Fixture(t *testing.T) (*f20.Handler, *db.DurableStore) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f20_state.json"), nil)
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
		{f20KeyTenantA, "k-a-op", "tenant-a", "actor-a", []string{"operator"}},
		{f20KeyTenantB, "k-b-op", "tenant-b", "actor-b", []string{"operator"}},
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
	guard, err := auth.NewGuard(store, []byte(f20TestSecret))
	if err != nil {
		t.Fatalf("new auth guard: %v", err)
	}
	res := prodruntime.NewTenantResilience(1000, 1000)
	events := prodruntime.NewEventRing()
	return f20.NewHandler(store, guard, res, events), store
}

func doF20JSON(method, target, apiKey string, body any) *http.Request {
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

func TestBilling_VerifyStripeSignature(t *testing.T) {
	secret := "whsec_test_secret"
	payload := []byte(`{"id":"evt_1","type":"invoice.paid"}`)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	sig := hex.EncodeToString(mac.Sum(nil))

	if !f20.VerifyStripeSignature(secret, payload, sig) {
		t.Fatalf("expected valid HMAC-SHA256 stripe signature to verify")
	}
	if f20.VerifyStripeSignature(secret, payload, "deadbeef") {
		t.Fatalf("expected invalid signature to fail")
	}
	if f20.VerifyStripeSignature("", payload, sig) {
		t.Fatalf("expected empty secret to fail")
	}
}

func TestBilling_UsageMeteringCalculations(t *testing.T) {
	h, store := newF20Fixture(t)

	if err := store.AppendUsage(context.Background(), db.UsageLedgerEntry{
		EntryID:    "seed-use-1",
		TenantID:   "tenant-a",
		FeatureID:  "R01-F17",
		ActorID:    "actor-a",
		Units:      1200,
		CostMicros: 50000,
		TraceID:    "trace-seed-1",
	}); err != nil {
		t.Fatalf("seed usage: %v", err)
	}

	createRec := httptest.NewRecorder()
	h.ServeCreate(createRec, doF20JSON(
		http.MethodPost,
		"/api/v2/gootrjberg/billing",
		f20KeyTenantA,
		map[string]any{
			"plan_tier":      "free",
			"billing_window": "2026-12",
		},
	))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 Created, got %d: %s", createRec.Code, createRec.Body.String())
	}

	var ent f20.Entitlement
	if err := json.Unmarshal(createRec.Body.Bytes(), &ent); err != nil {
		t.Fatalf("unmarshal entitlement: %v", err)
	}
	if ent.MonthlyQuota != 1000 || ent.ConsumedUnits != 1200 || ent.TotalCostMicros != 50000 {
		t.Fatalf("unexpected metering snapshot: %+v", ent)
	}
	if ent.RemainingUnits != 0 || !ent.QuotaExceeded {
		t.Fatalf("expected remaining=0 and quota_exceeded=true, got %+v", ent)
	}

	getRec := httptest.NewRecorder()
	h.ServeGet(getRec, doF20JSON(http.MethodGet, "/api/v2/gootrjberg/billing/"+ent.ID, f20KeyTenantA, nil), ent.ID)
	if getRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on GET, got %d: %s", getRec.Code, getRec.Body.String())
	}
	var fetched f20.Entitlement
	if err := json.Unmarshal(getRec.Body.Bytes(), &fetched); err != nil {
		t.Fatalf("unmarshal fetched: %v", err)
	}
	if fetched.ConsumedUnits != 1201 || fetched.TotalCostMicros != 50025 {
		t.Fatalf("expected live usage 1201 units / 50025 micros after create append, got %d / %d", fetched.ConsumedUnits, fetched.TotalCostMicros)
	}
}

func TestBilling_PlanTransitionsAndImmutableLedgerAfterDelete(t *testing.T) {
	h, store := newF20Fixture(t)

	createRec := httptest.NewRecorder()
	h.ServeCreate(createRec, doF20JSON(
		http.MethodPost,
		"/api/v2/gootrjberg/billing",
		f20KeyTenantA,
		map[string]any{
			"plan_tier":      "free",
			"billing_window": "2026-12",
		},
	))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}
	var ent f20.Entitlement
	if err := json.Unmarshal(createRec.Body.Bytes(), &ent); err != nil {
		t.Fatalf("unmarshal entitlement: %v", err)
	}
	if ent.MonthlyQuota != 1000 {
		t.Fatalf("expected free quota 1000, got %d", ent.MonthlyQuota)
	}

	toPro := httptest.NewRecorder()
	h.ServeUpdate(toPro, doF20JSON(
		http.MethodPut,
		"/api/v2/gootrjberg/billing/"+ent.ID,
		f20KeyTenantA,
		map[string]any{
			"expected_version": 1,
			"plan_tier":        "pro",
		},
	), ent.ID)
	if toPro.Code != http.StatusOK {
		t.Fatalf("expected 200 on transition to pro, got %d: %s", toPro.Code, toPro.Body.String())
	}
	var proEnt f20.Entitlement
	if err := json.Unmarshal(toPro.Body.Bytes(), &proEnt); err != nil {
		t.Fatalf("unmarshal pro entitlement: %v", err)
	}
	if proEnt.PlanTier != "pro" || proEnt.MonthlyQuota != 100000 || proEnt.Version != 2 {
		t.Fatalf("unexpected pro plan state: %+v", proEnt)
	}

	toEnt := httptest.NewRecorder()
	h.ServeUpdate(toEnt, doF20JSON(
		http.MethodPut,
		"/api/v2/gootrjberg/billing/"+ent.ID,
		f20KeyTenantA,
		map[string]any{
			"expected_version": 2,
			"plan_tier":        "enterprise",
			"status":           "paused",
		},
	), ent.ID)
	if toEnt.Code != http.StatusOK {
		t.Fatalf("expected 200 on transition to enterprise, got %d: %s", toEnt.Code, toEnt.Body.String())
	}
	var entPlan f20.Entitlement
	if err := json.Unmarshal(toEnt.Body.Bytes(), &entPlan); err != nil {
		t.Fatalf("unmarshal enterprise entitlement: %v", err)
	}
	if entPlan.PlanTier != "enterprise" || entPlan.MonthlyQuota != 10000000 || entPlan.Status != "paused" || entPlan.Version != 3 {
		t.Fatalf("unexpected enterprise plan state: %+v", entPlan)
	}

	badTier := httptest.NewRecorder()
	h.ServeUpdate(badTier, doF20JSON(
		http.MethodPut,
		"/api/v2/gootrjberg/billing/"+ent.ID,
		f20KeyTenantA,
		map[string]any{
			"expected_version": 3,
			"plan_tier":        "platinum",
		},
	), ent.ID)
	if badTier.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid plan_tier, got %d: %s", badTier.Code, badTier.Body.String())
	}

	crossTenant := httptest.NewRecorder()
	h.ServeGet(crossTenant, doF20JSON(http.MethodGet, "/api/v2/gootrjberg/billing/"+ent.ID, f20KeyTenantB, nil), ent.ID)
	if crossTenant.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on cross-tenant GET, got %d", crossTenant.Code)
	}

	delRec := httptest.NewRecorder()
	h.ServeDelete(delRec, doF20JSON(http.MethodDelete, "/api/v2/gootrjberg/billing/"+ent.ID, f20KeyTenantA, nil), ent.ID)
	if delRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on soft-delete, got %d: %s", delRec.Code, delRec.Body.String())
	}

	afterDel := httptest.NewRecorder()
	h.ServeGet(afterDel, doF20JSON(http.MethodGet, "/api/v2/gootrjberg/billing/"+ent.ID, f20KeyTenantA, nil), ent.ID)
	if afterDel.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", afterDel.Code)
	}

	units, cost := store.TotalUsage(context.Background(), "tenant-a", f20.FeatureID)
	if units != 1 || cost != 25 {
		t.Fatalf("expected immutable usage ledger 1 unit / 25 micros after delete, got %d / %d", units, cost)
	}
}
