package f13_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f13"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

type f13Env struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
	h      *f13.Handler
}

func newF13Env(t *testing.T) f13Env {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f13.json"), nil)
	if err != nil {
		t.Fatalf("open durable store: %v", err)
	}
	secret := []byte("test-signing-secret-f13-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new auth guard: %v", err)
	}
	res := prodruntime.NewTenantResilience(100, 100)
	events := prodruntime.NewEventRing()
	return f13Env{
		store:  store,
		guard:  guard,
		res:    res,
		events: events,
		h:      f13.NewHandler(store, guard, res, events),
	}
}

func seedF13Key(t *testing.T, store *db.DurableStore, id, tenantID, actorID, rawKey string, roles ...string) {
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

func postF13Create(t *testing.T, h *f13.Handler, apiKey, idemKey string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/cloudevents", bytes.NewReader(raw))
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

func TestCloudEventsEnvelopeAndDAGValidation(t *testing.T) {
	env := newF13Env(t)
	seedF13Key(t, env.store, "k-op", "tenant-a", "actor-op", "raw-op-key-f13", "operator")

	// Cyclic DAG must be rejected with 400.
	cycleRec := postF13Create(t, env.h, "raw-op-key-f13", "", f13.CreateOutboxRequest{
		EventType:      "com.signet.workflow.started",
		TargetWorkflow: "render-pipeline",
		DAGEdges: map[string][]string{
			"a": {"b"},
			"b": {"a"},
		},
	})
	if cycleRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for cyclic DAG, got %d: %s", cycleRec.Code, cycleRec.Body.String())
	}

	// Valid acyclic DAG creates a CloudEvents 1.0 envelope.
	rec := postF13Create(t, env.h, "raw-op-key-f13", "f13-idem-1", f13.CreateOutboxRequest{
		EventType:      "com.signet.workflow.started",
		TargetWorkflow: "render-pipeline",
		Subject:        "job-123",
		CorrelationID:  "corr-999",
		DAGEdges: map[string][]string{
			"parse":   {},
			"render":  {"parse"},
			"archive": {"render"},
		},
		Data: map[string]any{"priority": "high"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var got f13.OutboxResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if got.CloudEvent.SpecVersion != "1.0" {
		t.Fatalf("expected CloudEvents specversion 1.0, got %q", got.CloudEvent.SpecVersion)
	}
	if got.CloudEvent.TenantID != "tenant-a" || got.CloudEvent.Subject != "job-123" {
		t.Fatalf("unexpected CloudEvent envelope: %+v", got.CloudEvent)
	}
	if got.DeliveryStatus != f13.DeliveryStatusPending || got.DeliveryAttempts != 0 {
		t.Fatalf("expected pending with 0 attempts, got status=%s attempts=%d", got.DeliveryStatus, got.DeliveryAttempts)
	}
	if len(got.TopologicalOrder) != 3 || got.TopologicalOrder[0] != "parse" || got.TopologicalOrder[2] != "archive" {
		t.Fatalf("unexpected topological order: %v", got.TopologicalOrder)
	}

	// Idempotent replay returns 200 with X-Idempotent-Replay: true.
	replay := postF13Create(t, env.h, "raw-op-key-f13", "f13-idem-1", f13.CreateOutboxRequest{
		EventType:      "com.signet.workflow.started",
		TargetWorkflow: "render-pipeline",
		Subject:        "job-123",
		CorrelationID:  "corr-999",
		DAGEdges: map[string][]string{
			"parse":   {},
			"render":  {"parse"},
			"archive": {"render"},
		},
		Data: map[string]any{"priority": "high"},
	})
	if replay.Code != http.StatusOK || replay.Header().Get("X-Idempotent-Replay") != "true" {
		t.Fatalf("expected 200 idempotent replay, got %d header=%q", replay.Code, replay.Header().Get("X-Idempotent-Replay"))
	}
}

func TestCloudEventsDeliveryTransitionsAndSSEReplay(t *testing.T) {
	env := newF13Env(t)
	seedF13Key(t, env.store, "k-a", "tenant-a", "actor-a", "raw-a-f13", "operator")
	seedF13Key(t, env.store, "k-b", "tenant-b", "actor-b", "raw-b-f13", "operator")

	createRec := postF13Create(t, env.h, "raw-a-f13", "", f13.CreateOutboxRequest{
		EventType:      "com.signet.workflow.dispatch",
		TargetWorkflow: "notify-wf",
		Subject:        "wf-42",
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}
	var created f13.OutboxResponse
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created: %v", err)
	}
	firstEventID := created.CloudEvent.ID

	// Cross-tenant GET and SSE return 404.
	getB := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/cloudevents/"+created.ID, nil)
	getB.Header.Set("X-API-Key", "raw-b-f13")
	getBRec := httptest.NewRecorder()
	env.h.ServeGet(getBRec, getB, created.ID)
	if getBRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant get, got %d", getBRec.Code)
	}

	// Invalid status rejected with 400.
	badStatusBody, _ := json.Marshal(f13.UpdateOutboxRequest{
		ExpectedVersion: 1,
		DeliveryStatus:  "pending",
	})
	badStatusReq := httptest.NewRequest(http.MethodPatch, "/api/v2/gootrjberg/cloudevents/"+created.ID, bytes.NewReader(badStatusBody))
	badStatusReq.Header.Set("X-API-Key", "raw-a-f13")
	badStatusRec := httptest.NewRecorder()
	env.h.ServeUpdate(badStatusRec, badStatusReq, created.ID)
	if badStatusRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 invalid delivery status, got %d", badStatusRec.Code)
	}

	// Optimistic lock mismatch returns 409.
	staleBody, _ := json.Marshal(f13.UpdateOutboxRequest{
		ExpectedVersion: 7,
		DeliveryStatus:  f13.DeliveryStatusDispatched,
	})
	staleReq := httptest.NewRequest(http.MethodPatch, "/api/v2/gootrjberg/cloudevents/"+created.ID, bytes.NewReader(staleBody))
	staleReq.Header.Set("X-API-Key", "raw-a-f13")
	staleRec := httptest.NewRecorder()
	env.h.ServeUpdate(staleRec, staleReq, created.ID)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 version conflict, got %d", staleRec.Code)
	}

	// Transition pending -> dispatched (v2, attempts=1).
	dispBody, _ := json.Marshal(f13.UpdateOutboxRequest{
		ExpectedVersion: 1,
		DeliveryStatus:  f13.DeliveryStatusDispatched,
	})
	dispReq := httptest.NewRequest(http.MethodPatch, "/api/v2/gootrjberg/cloudevents/"+created.ID, bytes.NewReader(dispBody))
	dispReq.Header.Set("X-API-Key", "raw-a-f13")
	dispRec := httptest.NewRecorder()
	env.h.ServeUpdate(dispRec, dispReq, created.ID)
	if dispRec.Code != http.StatusOK {
		t.Fatalf("expected 200 dispatched, got %d: %s", dispRec.Code, dispRec.Body.String())
	}
	var dispatched f13.OutboxResponse
	if err := json.Unmarshal(dispRec.Body.Bytes(), &dispatched); err != nil {
		t.Fatalf("unmarshal dispatched: %v", err)
	}
	if dispatched.Version != 2 || dispatched.DeliveryAttempts != 1 || dispatched.DeliveryStatus != f13.DeliveryStatusDispatched {
		t.Fatalf("unexpected dispatched response: %+v", dispatched)
	}

	// Transition dispatched -> acknowledged (v3, attempts still 1).
	ackBody, _ := json.Marshal(f13.UpdateOutboxRequest{
		ExpectedVersion: 2,
		DeliveryStatus:  f13.DeliveryStatusAcknowledged,
	})
	ackReq := httptest.NewRequest(http.MethodPatch, "/api/v2/gootrjberg/cloudevents/"+created.ID, bytes.NewReader(ackBody))
	ackReq.Header.Set("X-API-Key", "raw-a-f13")
	ackRec := httptest.NewRecorder()
	env.h.ServeUpdate(ackRec, ackReq, created.ID)
	if ackRec.Code != http.StatusOK {
		t.Fatalf("expected 200 acknowledged, got %d: %s", ackRec.Code, ackRec.Body.String())
	}
	var acked f13.OutboxResponse
	if err := json.Unmarshal(ackRec.Body.Bytes(), &acked); err != nil {
		t.Fatalf("unmarshal acked: %v", err)
	}
	if acked.Version != 3 || acked.DeliveryAttempts != 1 || acked.DeliveryStatus != f13.DeliveryStatusAcknowledged {
		t.Fatalf("unexpected acked response: %+v", acked)
	}

	// SSE replay with Last-Event-ID set to firstEventID returns only dispatched and acknowledged events.
	sseReq := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/cloudevents/"+created.ID+"/events", nil)
	sseReq.Header.Set("X-API-Key", "raw-a-f13")
	sseReq.Header.Set("Last-Event-ID", firstEventID)
	sseRec := httptest.NewRecorder()
	env.h.ServeEvents(sseRec, sseReq, created.ID)
	if sseRec.Code != http.StatusOK {
		t.Fatalf("expected 200 sse, got %d", sseRec.Code)
	}
	sseBody := sseRec.Body.String()
	if strings.Contains(sseBody, "id: "+firstEventID) {
		t.Fatalf("SSE replay must exclude Last-Event-ID %s", firstEventID)
	}
	if !strings.Contains(sseBody, "id: "+dispatched.CloudEvent.ID) || !strings.Contains(sseBody, "id: "+acked.CloudEvent.ID) {
		t.Fatalf("SSE replay missing subsequent events: %s", sseBody)
	}
}
