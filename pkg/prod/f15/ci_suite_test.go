package f15_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f15"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

type f15Env struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
	h      *f15.Handler
}

func newF15Env(t *testing.T) f15Env {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f15.json"), nil)
	if err != nil {
		t.Fatalf("open durable store: %v", err)
	}
	secret := []byte("test-signing-secret-f15-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new auth guard: %v", err)
	}
	res := prodruntime.NewTenantResilience(100, 100)
	events := prodruntime.NewEventRing()
	return f15Env{
		store:  store,
		guard:  guard,
		res:    res,
		events: events,
		h:      f15.NewHandler(store, guard, res, events),
	}
}

func seedF15Key(t *testing.T, store *db.DurableStore, id, tenantID, actorID, rawKey string, roles ...string) {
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

func postF15Create(t *testing.T, h *f15.Handler, apiKey string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/ci-suite", bytes.NewReader(raw))
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	return rec
}

func TestCISuiteSnapshotCreationAndGateScoring(t *testing.T) {
	passDrift := f15.ComputeSchemaDrift(
		[]string{"/v1/health", "/v1/render"},
		[]string{"/v1/render", "/v1/health"},
		0,
		0,
	)
	if passDrift.Verdict != "pass" || passDrift.DriftCount != 0 {
		t.Fatalf("expected pass with 0 drift, got %+v", passDrift)
	}

	failDrift := f15.ComputeSchemaDrift(
		[]string{"/v1/health", "/v1/render"},
		[]string{"/v1/health", "/v1/debug"},
		0,
		0,
	)
	if failDrift.Verdict != "fail" || failDrift.DriftCount != 2 {
		t.Fatalf("expected fail with drift 2, got %+v", failDrift)
	}

	skipFail := f15.ComputeSchemaDrift([]string{"/v1/health"}, []string{"/v1/health"}, 0, 1)
	if skipFail.Verdict != "fail" {
		t.Fatalf("expected fail when skippedTests > 0, got %+v", skipFail)
	}

	env := newF15Env(t)
	seedF15Key(t, env.store, "k-op", "tenant-a", "actor-op", "raw-op-key-f15", "operator")

	rec := postF15Create(t, env.h, "raw-op-key-f15", f15.CreateSnapshotRequest{
		SuiteName:      "contract-regression",
		CommitSHA:      "abc1234",
		Branch:         "main",
		Environment:    "staging",
		ExpectedRoutes: []string{"/api/v2/rebac", "/api/v2/mcp"},
		ObservedRoutes: []string{"/api/v2/rebac"},
		PassedTests:    42,
		FailedTests:    0,
		SkippedTests:   0,
		P95LatencyMS:   28.5,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var snap f15.Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("unmarshal snapshot: %v", err)
	}
	if snap.Verdict != "fail" || snap.DriftCount != 1 || len(snap.MissingRoutes) != 1 || snap.MissingRoutes[0] != "/api/v2/mcp" {
		t.Fatalf("unexpected snapshot drift report: %+v", snap)
	}
}

func TestCISuiteOptimisticLockTenantIsolationAndDelete(t *testing.T) {
	env := newF15Env(t)
	seedF15Key(t, env.store, "k-a", "tenant-a", "actor-a", "raw-a-f15", "operator")
	seedF15Key(t, env.store, "k-b", "tenant-b", "actor-b", "raw-b-f15", "operator")

	createRec := postF15Create(t, env.h, "raw-a-f15", f15.CreateSnapshotRequest{
		SuiteName:      "nightly-gate",
		ExpectedRoutes: []string{"/v2/a"},
		ObservedRoutes: []string{"/v2/a"},
		PassedTests:    10,
		FailedTests:    1,
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}
	var created f15.Snapshot
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created: %v", err)
	}
	if created.Verdict != "fail" {
		t.Fatalf("expected fail verdict for failed_tests=1, got %s", created.Verdict)
	}

	// Tenant B cannot GET tenant A's snapshot.
	getB := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/ci-suite/"+created.ID, nil)
	getB.SetPathValue("id", created.ID)
	getB.Header.Set("X-API-Key", "raw-b-f15")
	getBRec := httptest.NewRecorder()
	env.h.ServeGet(getBRec, getB)
	if getBRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant get, got %d", getBRec.Code)
	}

	// Optimistic lock mismatch returns 409.
	zero := 0
	staleBody, _ := json.Marshal(f15.UpdateSnapshotRequest{
		ExpectedVersion: 5,
		FailedTests:     &zero,
	})
	staleReq := httptest.NewRequest(http.MethodPatch, "/api/v2/gootrjberg/ci-suite/"+created.ID, bytes.NewReader(staleBody))
	staleReq.SetPathValue("id", created.ID)
	staleReq.Header.Set("X-API-Key", "raw-a-f15")
	staleRec := httptest.NewRecorder()
	env.h.ServeUpdate(staleRec, staleReq)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 version conflict, got %d: %s", staleRec.Code, staleRec.Body.String())
	}

	// Valid update fixing failed_tests to 0 flips verdict to pass.
	okBody, _ := json.Marshal(f15.UpdateSnapshotRequest{
		ExpectedVersion: 1,
		FailedTests:     &zero,
	})
	okReq := httptest.NewRequest(http.MethodPatch, "/api/v2/gootrjberg/ci-suite/"+created.ID, bytes.NewReader(okBody))
	okReq.SetPathValue("id", created.ID)
	okReq.Header.Set("X-API-Key", "raw-a-f15")
	okRec := httptest.NewRecorder()
	env.h.ServeUpdate(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d: %s", okRec.Code, okRec.Body.String())
	}
	var updated f15.Snapshot
	if err := json.Unmarshal(okRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 || updated.Verdict != "pass" {
		t.Fatalf("expected version=2 verdict=pass, got version=%d verdict=%s", updated.Version, updated.Verdict)
	}

	// Soft-delete removes snapshot from subsequent GET.
	delReq := httptest.NewRequest(http.MethodDelete, "/api/v2/gootrjberg/ci-suite/"+created.ID, nil)
	delReq.SetPathValue("id", created.ID)
	delReq.Header.Set("X-API-Key", "raw-a-f15")
	delRec := httptest.NewRecorder()
	env.h.ServeDelete(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d: %s", delRec.Code, delRec.Body.String())
	}

	getAfter := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/ci-suite/"+created.ID, nil)
	getAfter.SetPathValue("id", created.ID)
	getAfter.Header.Set("X-API-Key", "raw-a-f15")
	getAfterRec := httptest.NewRecorder()
	env.h.ServeGet(getAfterRec, getAfter)
	if getAfterRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", getAfterRec.Code)
	}
}
