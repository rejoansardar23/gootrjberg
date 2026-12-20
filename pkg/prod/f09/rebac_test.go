package f09_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f09"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

type f09Env struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
	h      *f09.Handler
}

func newF09Env(t *testing.T) f09Env {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f09.json"), nil)
	if err != nil {
		t.Fatalf("open durable store: %v", err)
	}
	secret := []byte("test-signing-secret-f09-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new auth guard: %v", err)
	}
	res := prodruntime.NewTenantResilience(100, 100)
	events := prodruntime.NewEventRing()
	return f09Env{
		store:  store,
		guard:  guard,
		res:    res,
		events: events,
		h:      f09.NewHandler(store, guard, res, events),
	}
}

func seedF09Key(t *testing.T, store *db.DurableStore, id, tenantID, actorID, rawKey string, roles ...string) {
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

func postF09Create(t *testing.T, h *f09.Handler, apiKey, idemKey string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/rebac", bytes.NewReader(raw))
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

func TestReBACRelationEvaluationAndAuth(t *testing.T) {
	env := newF09Env(t)
	seedF09Key(t, env.store, "k-op", "tenant-a", "actor-op", "raw-op-key-f09", "operator")
	seedF09Key(t, env.store, "k-vw", "tenant-a", "actor-vw", "raw-vw-key-f09", "viewer")

	// Unauthenticated request fails closed with 401.
	unauthRec := postF09Create(t, env.h, "", "", f09.CreateTupleRequest{
		Subject:   "user:alice",
		Relation:  "owner",
		ObjectRef: "doc:1",
		Action:    "delete_tenant",
	})
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthenticated, got %d: %s", unauthRec.Code, unauthRec.Body.String())
	}

	// Viewer cannot create ReBAC records (403).
	viewerRec := postF09Create(t, env.h, "raw-vw-key-f09", "", f09.CreateTupleRequest{
		Subject:   "user:alice",
		Relation:  "viewer",
		ObjectRef: "doc:1",
		Action:    "read",
	})
	if viewerRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for viewer create, got %d: %s", viewerRec.Code, viewerRec.Body.String())
	}

	cases := []struct {
		name     string
		relation string
		action   string
		want     string
	}{
		{"owner delete_tenant", "owner", "delete_tenant", "allow"},
		{"admin delete_tenant", "admin", "delete_tenant", "allow"},
		{"editor read", "editor", "read", "allow"},
		{"editor delete_tenant denied", "editor", "delete_tenant", "deny"},
		{"operator write", "operator", "write", "allow"},
		{"operator delete_tenant denied", "operator", "delete_tenant", "deny"},
		{"viewer read", "viewer", "read", "allow"},
		{"viewer list", "viewer", "list", "allow"},
		{"viewer write denied", "viewer", "write", "deny"},
		{"unknown relation denied", "guest", "read", "deny"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := postF09Create(t, env.h, "raw-op-key-f09", "", f09.CreateTupleRequest{
				Subject:   "user:alice",
				Relation:  tc.relation,
				ObjectRef: "doc:eval",
				Action:    tc.action,
			})
			if rec.Code != http.StatusCreated {
				t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
			}
			var got f09.ReBACRecord
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("unmarshal response: %v", err)
			}
			if got.Decision != tc.want {
				t.Fatalf("relation=%s action=%s: want decision %q, got %q", tc.relation, tc.action, tc.want, got.Decision)
			}
		})
	}
}

func TestReBACTenantIsolationOptimisticLockAndSoftDelete(t *testing.T) {
	env := newF09Env(t)
	seedF09Key(t, env.store, "k-a", "tenant-a", "actor-a", "raw-a-f09", "operator")
	seedF09Key(t, env.store, "k-b", "tenant-b", "actor-b", "raw-b-f09", "operator")

	createRec := postF09Create(t, env.h, "raw-a-f09", "", f09.CreateTupleRequest{
		Subject:   "user:alice",
		Relation:  "viewer",
		ObjectRef: "doc:secret",
		Action:    "read",
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}
	var created f09.ReBACRecord
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created: %v", err)
	}

	// Tenant B cannot GET tenant A's record.
	getB := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/rebac/"+created.ID, nil)
	getB.Header.Set("X-API-Key", "raw-b-f09")
	getBRec := httptest.NewRecorder()
	env.h.ServeGet(getBRec, getB, created.ID)
	if getBRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant get, got %d", getBRec.Code)
	}

	// Tenant B list must not contain tenant A's record.
	listB := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/rebac", nil)
	listB.Header.Set("X-API-Key", "raw-b-f09")
	listBRec := httptest.NewRecorder()
	env.h.ServeList(listBRec, listB)
	if listBRec.Code != http.StatusOK {
		t.Fatalf("expected 200 listB, got %d", listBRec.Code)
	}
	var listResp struct {
		Items []f09.ReBACRecord `json:"items"`
	}
	if err := json.Unmarshal(listBRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal listB: %v", err)
	}
	if len(listResp.Items) != 0 {
		t.Fatalf("expected 0 items for tenant-b, got %d", len(listResp.Items))
	}

	// Optimistic lock conflict (expected_version 99 != 1).
	badUpdBody, _ := json.Marshal(f09.UpdateTupleRequest{
		ExpectedVersion: 99,
		Relation:        "editor",
		Decision:        "allow",
	})
	badUpd := httptest.NewRequest(http.MethodPatch, "/api/v2/gootrjberg/rebac/"+created.ID, bytes.NewReader(badUpdBody))
	badUpd.Header.Set("X-API-Key", "raw-a-f09")
	badUpdRec := httptest.NewRecorder()
	env.h.ServeUpdate(badUpdRec, badUpd, created.ID)
	if badUpdRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 version conflict, got %d: %s", badUpdRec.Code, badUpdRec.Body.String())
	}

	// Valid optimistic update increments version to 2.
	okUpdBody, _ := json.Marshal(f09.UpdateTupleRequest{
		ExpectedVersion: created.Version,
		Relation:        "editor",
		Decision:        "allow",
	})
	okUpd := httptest.NewRequest(http.MethodPatch, "/api/v2/gootrjberg/rebac/"+created.ID, bytes.NewReader(okUpdBody))
	okUpd.Header.Set("X-API-Key", "raw-a-f09")
	okUpdRec := httptest.NewRecorder()
	env.h.ServeUpdate(okUpdRec, okUpd, created.ID)
	if okUpdRec.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d: %s", okUpdRec.Code, okUpdRec.Body.String())
	}
	var updated f09.ReBACRecord
	if err := json.Unmarshal(okUpdRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 || updated.Relation != "editor" {
		t.Fatalf("unexpected updated record: version=%d relation=%s", updated.Version, updated.Relation)
	}

	// Soft delete removes record and prevents resurrection via update/delete.
	delReq := httptest.NewRequest(http.MethodDelete, "/api/v2/gootrjberg/rebac/"+created.ID, nil)
	delReq.Header.Set("X-API-Key", "raw-a-f09")
	delRec := httptest.NewRecorder()
	env.h.ServeDelete(delRec, delReq, created.ID)
	if delRec.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d: %s", delRec.Code, delRec.Body.String())
	}

	// GET after soft-delete returns 404.
	getAfter := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/rebac/"+created.ID, nil)
	getAfter.Header.Set("X-API-Key", "raw-a-f09")
	getAfterRec := httptest.NewRecorder()
	env.h.ServeGet(getAfterRec, getAfter, created.ID)
	if getAfterRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", getAfterRec.Code)
	}

	// Update after soft-delete cannot resurrect (404).
	resurrectBody, _ := json.Marshal(f09.UpdateTupleRequest{
		ExpectedVersion: 2,
		Relation:        "owner",
		Decision:        "allow",
	})
	resurrectReq := httptest.NewRequest(http.MethodPatch, "/api/v2/gootrjberg/rebac/"+created.ID, bytes.NewReader(resurrectBody))
	resurrectReq.Header.Set("X-API-Key", "raw-a-f09")
	resurrectRec := httptest.NewRecorder()
	env.h.ServeUpdate(resurrectRec, resurrectReq, created.ID)
	if resurrectRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on update after soft-delete, got %d", resurrectRec.Code)
	}

	// Usage ledger entry is preserved after delete.
	units, _ := env.store.TotalUsage(context.Background(), "tenant-a", f09.FeatureID)
	if units != 1 {
		t.Fatalf("expected immutable usage units=1 after delete, got %d", units)
	}
}

func TestReBACIdempotencyReplayConflictAndSSEReplay(t *testing.T) {
	env := newF09Env(t)
	seedF09Key(t, env.store, "k-a", "tenant-a", "actor-a", "raw-a-f09-idem", "operator")

	payload := f09.CreateTupleRequest{
		Subject:   "user:bob",
		Relation:  "owner",
		ObjectRef: "doc:idem",
		Action:    "read",
	}
	first := postF09Create(t, env.h, "raw-a-f09-idem", "idem-1", payload)
	if first.Code != http.StatusCreated {
		t.Fatalf("expected 201 first create, got %d: %s", first.Code, first.Body.String())
	}
	var created f09.ReBACRecord
	if err := json.Unmarshal(first.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created: %v", err)
	}

	// Replay with identical key and body returns 200 and X-Idempotency-Replayed: true.
	replay := postF09Create(t, env.h, "raw-a-f09-idem", "idem-1", payload)
	if replay.Code != http.StatusOK {
		t.Fatalf("expected 200 idempotency replay, got %d: %s", replay.Code, replay.Body.String())
	}
	if replay.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected X-Idempotency-Replayed=true header")
	}

	// Conflict with same key and different payload returns 409.
	conflictPayload := f09.CreateTupleRequest{
		Subject:   "user:eve",
		Relation:  "viewer",
		ObjectRef: "doc:other",
		Action:    "read",
	}
	conflict := postF09Create(t, env.h, "raw-a-f09-idem", "idem-1", conflictPayload)
	if conflict.Code != http.StatusConflict {
		t.Fatalf("expected 409 idempotency conflict, got %d: %s", conflict.Code, conflict.Body.String())
	}

	// Publish a second CloudEvent and verify SSE replay with Last-Event-ID.
	initial := env.events.List("tenant-a", created.ID, "")
	if len(initial) != 1 {
		t.Fatalf("expected 1 initial event, got %d", len(initial))
	}
	secondEv := prodruntime.NewCloudEvent("ev-second", "/api/v2/gootrjberg/rebac", f09.EventType, created.ID, "tenant-a", map[string]any{
		"decision": "allow",
	})
	env.events.Publish("tenant-a", created.ID, secondEv)

	sseReq := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/rebac/"+created.ID+"/events", nil)
	sseReq.Header.Set("X-API-Key", "raw-a-f09-idem")
	sseReq.Header.Set("Last-Event-ID", initial[0].ID)
	sseRec := httptest.NewRecorder()
	env.h.ServeEvents(sseRec, sseReq, created.ID)
	if sseRec.Code != http.StatusOK {
		t.Fatalf("expected 200 sse, got %d", sseRec.Code)
	}
	body := sseRec.Body.String()
	if !strings.Contains(body, "id: ev-second") || strings.Contains(body, "id: "+initial[0].ID) {
		t.Fatalf("unexpected SSE replay body: %s", body)
	}
}
