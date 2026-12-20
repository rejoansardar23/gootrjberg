package f34_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f34"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const testSigningSecretF34 = "f34-test-signing-secret-must-be-at-least-32-bytes"

type testEnvF34 struct {
	handler *f34.Handler
	store   *db.DurableStore
	res     *prodruntime.TenantResilience
	events  *prodruntime.EventRing
	keyA    string
	keyAVw  string
	keyB    string
}

func newTestEnvF34(t *testing.T) *testEnvF34 {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f34_state.json"), nil)
	if err != nil {
		t.Fatalf("OpenDurableStore: %v", err)
	}
	guard, err := auth.NewGuard(store, []byte(testSigningSecretF34))
	if err != nil {
		t.Fatalf("NewGuard: %v", err)
	}
	res := prodruntime.NewTenantResilience(50, 100)
	events := prodruntime.NewEventRing()

	ctx := context.Background()
	keyA := "f34-key-tenant-a-operator"
	keyAVw := "f34-key-tenant-a-viewer"
	keyB := "f34-key-tenant-b-operator"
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

	return &testEnvF34{
		handler: f34.NewHandler(store, guard, res, events),
		store:   store,
		res:     res,
		events:  events,
		keyA:    keyA,
		keyAVw:  keyAVw,
		keyB:    keyB,
	}
}

func doJSONF34(method, target, apiKey, idemKey string, body any) *http.Request {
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

func extractSSEIDs(body string) []string {
	var ids []string
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "id: ") {
			ids = append(ids, strings.TrimSpace(strings.TrimPrefix(line, "id: ")))
		}
	}
	return ids
}

func TestPWASyncCheckpointingDeduplicationAndOptimisticLock(t *testing.T) {
	env := newTestEnvF34(t)

	// Create with duplicate op_id in the same batch.
	createRec := httptest.NewRecorder()
	env.handler.ServeCreate(createRec, doJSONF34(http.MethodPost, "/api/v2/gootrjberg/pwa-sync", env.keyA, "idem-sync-1", map[string]any{
		"device_id":   "ios-device-01",
		"sync_cursor": 10,
		"mutations": []map[string]string{
			{"op_id": "op-1", "entity_id": "doc-1", "action": "create"},
			{"op_id": "op-2", "entity_id": "doc-2", "action": "update"},
			{"op_id": "op-1", "entity_id": "doc-1", "action": "create"},
		},
	}))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}

	var rec f34.Record
	if err := json.Unmarshal(createRec.Body.Bytes(), &rec); err != nil {
		t.Fatalf("unmarshal record: %v", err)
	}
	if rec.PushChannel != f34.DefaultPushChannel {
		t.Fatalf("expected default push_channel %q, got %q", f34.DefaultPushChannel, rec.PushChannel)
	}
	if rec.NextCursor != 12 {
		t.Fatalf("expected next_cursor 12 (2 unique ops), got %d", rec.NextCursor)
	}
	if len(rec.AppliedOps) != 2 || len(rec.DuplicateOps) != 1 || rec.DuplicateOps[0] != "op-1" {
		t.Fatalf("unexpected dedup result: applied=%v duplicate=%v", rec.AppliedOps, rec.DuplicateOps)
	}
	if len(rec.CursorChecksum) != 64 || rec.Status != f34.StatusSynced {
		t.Fatalf("unexpected checksum/status: len=%d status=%s", len(rec.CursorChecksum), rec.Status)
	}

	// Update with valid expected_version advances version and appends new op.
	nextCursor := int64(12)
	updRec := httptest.NewRecorder()
	env.handler.ServeUpdate(updRec, doJSONF34(http.MethodPut, "/api/v2/gootrjberg/pwa-sync/"+rec.ID, env.keyA, "", map[string]any{
		"expected_version": 1,
		"sync_cursor":      nextCursor,
		"push_channel":     "fcm",
		"mutations": []map[string]string{
			{"op_id": "op-2", "entity_id": "doc-2", "action": "update"},
			{"op_id": "op-3", "entity_id": "doc-3", "action": "delete"},
		},
	}), rec.ID)
	if updRec.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d: %s", updRec.Code, updRec.Body.String())
	}
	var updated f34.Record
	if err := json.Unmarshal(updRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 || updated.PushChannel != "fcm" || updated.NextCursor != 15 {
		t.Fatalf("unexpected updated record: ver=%d ch=%s next=%d", updated.Version, updated.PushChannel, updated.NextCursor)
	}

	// Stale expected_version returns 409 VERSION_CONFLICT.
	staleRec := httptest.NewRecorder()
	env.handler.ServeUpdate(staleRec, doJSONF34(http.MethodPut, "/api/v2/gootrjberg/pwa-sync/"+rec.ID, env.keyA, "", map[string]any{
		"expected_version": 1,
		"push_channel":     "apns",
	}), rec.ID)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 optimistic lock conflict, got %d: %s", staleRec.Code, staleRec.Body.String())
	}
}

func TestPWASyncSSEReplayAndTenantIsolation(t *testing.T) {
	env := newTestEnvF34(t)

	createRec := httptest.NewRecorder()
	env.handler.ServeCreate(createRec, doJSONF34(http.MethodPost, "/api/v2/gootrjberg/pwa-sync", env.keyA, "", map[string]any{
		"device_id":   "android-pixel-9",
		"sync_cursor": 0,
		"mutations":   []map[string]string{{"op_id": "op-a", "entity_id": "e-1", "action": "create"}},
	}))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d", createRec.Code)
	}
	var rec f34.Record
	if err := json.Unmarshal(createRec.Body.Bytes(), &rec); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	// Emit a second event via update.
	updRec := httptest.NewRecorder()
	env.handler.ServeUpdate(updRec, doJSONF34(http.MethodPut, "/api/v2/gootrjberg/pwa-sync/"+rec.ID, env.keyA, "", map[string]any{
		"expected_version": 1,
		"mutations":        []map[string]string{{"op_id": "op-b", "entity_id": "e-2", "action": "update"}},
	}), rec.ID)
	if updRec.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d", updRec.Code)
	}

	// Full SSE stream returns both events.
	sseAll := httptest.NewRecorder()
	env.handler.ServeEvents(sseAll, doJSONF34(http.MethodGet, "/api/v2/gootrjberg/pwa-sync/"+rec.ID+"/events", env.keyAVw, "", nil), rec.ID)
	if sseAll.Code != http.StatusOK {
		t.Fatalf("expected 200 SSE, got %d", sseAll.Code)
	}
	if ct := sseAll.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("expected text/event-stream, got %q", ct)
	}
	ids := extractSSEIDs(sseAll.Body.String())
	if len(ids) != 2 {
		t.Fatalf("expected 2 SSE events, got %d: %s", len(ids), sseAll.Body.String())
	}

	// Replay with Last-Event-ID set to first event returns only second event.
	replayReq := doJSONF34(http.MethodGet, "/api/v2/gootrjberg/pwa-sync/"+rec.ID+"/events", env.keyAVw, "", nil)
	replayReq.Header.Set("Last-Event-ID", ids[0])
	sseReplay := httptest.NewRecorder()
	env.handler.ServeEvents(sseReplay, replayReq, rec.ID)
	if sseReplay.Code != http.StatusOK {
		t.Fatalf("expected 200 SSE replay, got %d", sseReplay.Code)
	}
	replayedIDs := extractSSEIDs(sseReplay.Body.String())
	if len(replayedIDs) != 1 || replayedIDs[0] != ids[1] {
		t.Fatalf("expected only second event %q on replay, got %v", ids[1], replayedIDs)
	}

	// Cross-tenant SSE access returns 404.
	crossSSE := httptest.NewRecorder()
	env.handler.ServeEvents(crossSSE, doJSONF34(http.MethodGet, "/api/v2/gootrjberg/pwa-sync/"+rec.ID+"/events", env.keyB, "", nil), rec.ID)
	if crossSSE.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant SSE, got %d", crossSSE.Code)
	}
}

func TestPWASyncValidationDegradedAndDelete(t *testing.T) {
	env := newTestEnvF34(t)

	cases := []struct {
		name string
		body map[string]any
	}{
		{"empty device_id", map[string]any{"device_id": "", "sync_cursor": 0, "mutations": []map[string]string{{"op_id": "1", "entity_id": "e", "action": "create"}}}},
		{"negative sync_cursor", map[string]any{"device_id": "d1", "sync_cursor": -1, "mutations": []map[string]string{{"op_id": "1", "entity_id": "e", "action": "create"}}}},
		{"invalid push_channel", map[string]any{"device_id": "d1", "sync_cursor": 0, "push_channel": "sms", "mutations": []map[string]string{{"op_id": "1", "entity_id": "e", "action": "create"}}}},
		{"empty mutations", map[string]any{"device_id": "d1", "sync_cursor": 0, "mutations": []map[string]string{}}},
		{"invalid action", map[string]any{"device_id": "d1", "sync_cursor": 0, "mutations": []map[string]string{{"op_id": "1", "entity_id": "e", "action": "drop"}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			env.handler.ServeCreate(rec, doJSONF34(http.MethodPost, "/api/v2/gootrjberg/pwa-sync", env.keyA, "", tc.body))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s: expected 400, got %d: %s", tc.name, rec.Code, rec.Body.String())
			}
		})
	}

	// Degraded mode pauses sync.
	env.res.SetDegraded("tenant-a", true)
	degRec := httptest.NewRecorder()
	env.handler.ServeCreate(degRec, doJSONF34(http.MethodPost, "/api/v2/gootrjberg/pwa-sync", env.keyA, "", map[string]any{
		"device_id":   "dev-deg",
		"sync_cursor": 5,
		"mutations":   []map[string]string{{"op_id": "op-d", "entity_id": "e-d", "action": "create"}},
	}))
	if degRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 degraded create, got %d", degRec.Code)
	}
	var deg f34.Record
	if err := json.Unmarshal(degRec.Body.Bytes(), &deg); err != nil {
		t.Fatalf("unmarshal degraded: %v", err)
	}
	if !deg.DegradedMode || deg.Status != f34.StatusDegradedSyncPaused {
		t.Fatalf("expected degraded_sync_paused, got degraded=%v status=%s", deg.DegradedMode, deg.Status)
	}

	// Auth checks.
	unauth := httptest.NewRecorder()
	env.handler.ServeList(unauth, doJSONF34(http.MethodGet, "/api/v2/gootrjberg/pwa-sync", "", "", nil))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", unauth.Code)
	}
	viewerDel := httptest.NewRecorder()
	env.handler.ServeDelete(viewerDel, doJSONF34(http.MethodDelete, "/api/v2/gootrjberg/pwa-sync/"+deg.ID, env.keyAVw, "", nil), deg.ID)
	if viewerDel.Code != http.StatusForbidden {
		t.Fatalf("expected 403 viewer delete, got %d", viewerDel.Code)
	}

	// Soft-delete removes record from GET.
	delRec := httptest.NewRecorder()
	env.handler.ServeDelete(delRec, doJSONF34(http.MethodDelete, "/api/v2/gootrjberg/pwa-sync/"+deg.ID, env.keyA, "", nil), deg.ID)
	if delRec.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", delRec.Code)
	}
	getAfter := httptest.NewRecorder()
	env.handler.ServeGet(getAfter, doJSONF34(http.MethodGet, "/api/v2/gootrjberg/pwa-sync/"+deg.ID, env.keyA, "", nil), deg.ID)
	if getAfter.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", getAfter.Code)
	}
}
