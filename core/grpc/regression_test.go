package grpc

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRetryFullQueue(t *testing.T) {
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	defer receiver.Close()
	env := newTestServerEnv(t, t.TempDir(), AuthModeLocalRBAC, "tenant-a=local-test-token", "", true)
	defer env.Close()
	scheduler := env.svc.scheduler
	scheduler.mu.Lock()
	scheduler.maxQueueDepth = 1
	scheduler.mu.Unlock()
	client := NewClient(env.httpSrv.URL, "local-test-token", "tenant-a", env.httpSrv.Client())
	req := &SubmitStreamRequest{StreamTopic: "review", TargetURL: receiver.URL, DelayMs: 600000, Async: true}
	first, _, err := client.Submit(t.Context(), "first", req)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = client.Submit(t.Context(), "second", req)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429, got %v", err)
	}
	if pending := env.svc.store.ListPending(); len(pending) != 1 || pending[0].ID != first.Record.ID {
		t.Fatal("rejected job survived in durable pending state")
	}
	if _, err := client.CancelJob(t.Context(), first.Record.ID); err != nil {
		t.Fatal(err)
	}
	if scheduler.PendingCount() != 0 {
		t.Fatal("queue should have space")
	}
	retry, _, err := client.Submit(t.Context(), "second", req)
	if err != nil {
		t.Fatal(err)
	}
	if scheduler.PendingCount() != 1 {
		t.Fatalf("after HTTP 429 and a retry with space available, status=%s, replay=%t, scheduler pending=%d", retry.Record.Status, retry.IdempotencyReplayed, scheduler.PendingCount())
	}
	if retry.IdempotencyReplayed {
		t.Fatal("rejected key should be a new admission")
	}
	duplicate, _, err := client.Submit(t.Context(), "second", req)
	if err != nil || !duplicate.IdempotencyReplayed || duplicate.Record.ID != retry.Record.ID || scheduler.PendingCount() != 1 {
		t.Fatalf("accepted duplicate changed the queue: %v", err)
	}
}
