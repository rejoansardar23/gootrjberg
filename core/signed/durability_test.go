package signed

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestReplayBoundToDeliveryAcrossRestart(t *testing.T) {
	var calls atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Query().Get("route") != "private-first" || r.Header.Get("X-Queue") != "queue-secret" {
			t.Error("incorrect routing at receiver")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer sink.Close()
	auth, err := NewAuthPolicy(AuthModeLocalRBAC, "tok-a:tenant-a:render:write")
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(t.TempDir(), "state.json")
	client := func() *Client {
		h := newTestServer(t, auth, nil, false, 16, state)
		return NewClient(h.srv.URL, "tenant-a", WithBearerToken("tok-a"))
	}
	req := PipelineRequest{WebhookURL: sink.URL + "/events?route=private-first", ExtraHeaders: map[string]string{"X-Queue": "queue-secret"}, EventPayload: []byte(`{"amount":7}`)}
	one, err := client().Submit(t.Context(), "delivery-key", &req)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(state)
	if err != nil || bytes.Contains(saved, []byte("private-first")) || bytes.Contains(saved, []byte("queue-secret")) {
		t.Fatalf("state missing or contains routing secrets: %v", err)
	}
	c := client()
	req.ExtraHeaders = map[string]string{"x-queue": "queue-secret"}
	again, err := c.Submit(t.Context(), "delivery-key", &req)
	if err != nil || again.ID != one.ID {
		t.Fatalf("restart replay failed: %v", err)
	}
	for _, tc := range []string{"query", "routing header", "signing key"} {
		t.Run(tc, func(t *testing.T) {
			change := req
			switch tc {
			case "query":
				change.WebhookURL = sink.URL + "/events?route=other"
			case "routing header":
				change.ExtraHeaders = map[string]string{"X-Queue": "other"}
			case "signing key":
				change.KeyID = "k-rotated"
			}
			_, err := c.Submit(t.Context(), "delivery-key", &change)
			if !errors.Is(err, ErrIdempotencyConflict) {
				t.Fatalf("changed delivery accepted under existing key: %v", err)
			}
		})
	}
	if calls.Load() != 1 {
		t.Fatalf("receiver invoked %d times", calls.Load())
	}
}

func TestStateStoreRejectsRollbackAndPersistsReceiptAtomically(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state.json")
	store, err := NewStateStore(state, 10)
	if err != nil {
		t.Fatal(err)
	}
	rec, _, err := store.CreateOrGetIdempotent("tenant", "retry", "https://example.org", "POST", "key", strings.Repeat("a", 64), 7, "a", "corr", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	stale := cloneStateRecord(rec)
	if _, err := TransitionState(rec, StatusValidated, "a", "ready", nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := store.Update(rec); err != nil {
		t.Fatal(err)
	}
	if err := store.Update(stale); err == nil {
		t.Fatal("stale writer rolled back accepted transition")
	}
	bad := cloneStateRecord(rec)
	if _, err := TransitionState(bad, StatusDelivering, "a", "start", nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	bad.Deltas[0].Detail = "tampered"
	if err := store.Update(bad); !errors.Is(err, ErrAuditChecksumMismatch) {
		t.Fatalf("accepted damaged audit: %v", err)
	}
	rec.OfflineReceipt = &OfflineReceipt{ReceiptID: "item", PipelineID: rec.ID, TenantID: rec.TenantID, PayloadSHA256: rec.PayloadSHA256}
	if _, err := TransitionState(rec, StatusDegradedFallback, "a", "offline", nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	store.stateFile = filepath.Join(state, "invalid")
	if err := store.Update(rec); err == nil {
		t.Fatal("expected disk error")
	}
	got, err := store.GetForTenant("tenant", rec.ID)
	if err != nil || got.Status != StatusValidated || len(store.ListOfflineReceipts("tenant")) != 0 {
		t.Fatalf("partial update: %v", err)
	}
	store.stateFile = state
	if err := store.Update(rec); err != nil {
		t.Fatal(err)
	}
	recovered, err := NewStateStore(state, 10)
	if err != nil {
		t.Fatal(err)
	}
	got, err = recovered.GetForTenant("tenant", rec.ID)
	if err != nil || got.Status != StatusDegradedFallback || got.OfflineReceipt == nil {
		t.Fatalf("missing offline state: %v", err)
	}
	list := recovered.ListOfflineReceipts("tenant")
	if len(list) != 1 || list[0].ReceiptID != got.OfflineReceipt.ReceiptID || len(recovered.ListOfflineReceipts("other")) != 0 {
		t.Fatal("receipt missing or visible to a different tenant")
	}
}
