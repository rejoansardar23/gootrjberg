package grpc

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRetryEventContinuity(t *testing.T) {
	var mu sync.Mutex
	var bodies [][]byte
	effects := make(map[string]bool)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		key := r.Header.Get(HeaderIdempotencyKey)
		if key == "" || key != r.Header.Get("ce-id") {
			t.Error("missing or inconsistent event identity")
		}
		mu.Lock()
		defer mu.Unlock()
		bodies = append(bodies, body)
		if !effects[key] {
			effects[key] = true // Receiver committed the effect, but the first acknowledgement fails.
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer receiver.Close()
	dir := t.TempDir()
	env := newTestServerEnv(t, dir, AuthModeLocalRBAC, "tenant-a=local-test-token", "", true)
	defer env.Close()
	client := NewClient(env.httpSrv.URL, "local-test-token", "tenant-a", env.httpSrv.Client())
	req := &SubmitStreamRequest{StreamTopic: "orders", TargetURL: receiver.URL, Payload: json.RawMessage(`{"order":9007199254740993}`)}
	got, _, err := client.Submit(t.Context(), "order-1", req)
	if err != nil {
		t.Fatal(err)
	}
	if got.Record.Status != JobStatusDelivered || got.Record.DeliveryCount != 1 {
		t.Fatalf("wrong delivery state: %s, count %d", got.Record.Status, got.Record.DeliveryCount)
	}
	env.Close()
	reopened, err := NewStateStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := reopened.Get(got.Record.ID)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := json.Marshal(buildCloudEvent(saved, saved.CreatedAt.Add(time.Minute)))
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 || !bytes.Equal(bodies[0], bodies[1]) || len(effects) != 1 || !effects[got.Record.ID] {
		t.Fatalf("received %d attempts with %d distinct IDs", len(bodies), len(effects))
	}
	if !bytes.Contains(bodies[0], req.Payload) {
		t.Error("numeric order identifier changed before delivery")
	}
	if !bytes.Equal(bodies[0], replay) {
		t.Error("same event regenerated with different content after restart")
	}
}

func TestDistinctNumericOrders(t *testing.T) {
	req := &SubmitStreamRequest{Payload: json.RawMessage("9007199254740993")}
	first, _, err := CanonicalRequestDigest(req)
	if err != nil {
		t.Fatal(err)
	}
	req.Payload = json.RawMessage("9007199254740992")
	second, _, err := CanonicalRequestDigest(req)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Error("distinct orders shared an idempotency digest")
	}
	req.Payload = json.RawMessage("1 2")
	if _, _, err := CanonicalRequestDigest(req); !errors.Is(err, ErrValidation) {
		t.Errorf("trailing JSON accepted: %v", err)
	}
}

func TestPermanentFailureReplay(t *testing.T) {
	var attempts atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer receiver.Close()
	dir := t.TempDir()
	req := &SubmitStreamRequest{StreamTopic: "orders", TargetURL: receiver.URL}
	for i := range 2 {
		env := newTestServerEnv(t, dir, AuthModeLocalRBAC, "tenant-a=local-test-token", "", true)
		client := NewClient(env.httpSrv.URL, "local-test-token", "tenant-a", env.httpSrv.Client())
		_, hdr, err := client.Submit(t.Context(), "failed-order", req)
		env.Close()
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable || apiErr.Envelope.Retryable || apiErr.Envelope.Code != CodeProviderUnavailable {
			t.Fatalf("request %d lost permanent failure: %v", i, err)
		}
		if (hdr.Get(HeaderIdempotencyReplayed) == "true") != (i == 1) {
			t.Errorf("wrong replay flag on request %d", i)
		}
	}
	if attempts.Load() != 1 {
		t.Errorf("permanent failure sent %d times", attempts.Load())
	}
}

func TestUncommittedDeliveryIsNotSuccess(t *testing.T) {
	dir := t.TempDir()
	env := newTestServerEnv(t, dir, AuthModeLocalRBAC, "tenant-a=local-test-token", "", true)
	defer env.Close()
	effects := t.TempDir()
	var attempts atomic.Int32
	// Admission succeeds. The receiver commits before the sender loses its terminal write.
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get(HeaderIdempotencyKey)
		if key == "" || !filepath.IsLocal(key) || key != filepath.Base(key) || key != r.Header.Get("ce-id") {
			t.Error("missing stable event key")
			w.WriteHeader(400)
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		name := filepath.Join(effects, key)
		// A create-only receipt represents the downstream effect. Reopen it on retry.
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			prior, readErr := os.ReadFile(name)
			if readErr != nil || !bytes.Equal(prior, raw) {
				t.Error("redelivery changed the event")
			}
		} else if err != nil {
			t.Error(err)
			w.WriteHeader(500)
			return
		} else {
			if _, err := f.Write(raw); err != nil {
				t.Error(err)
			}
			if err := f.Sync(); err != nil {
				t.Error(err)
			}
			if err := f.Close(); err != nil {
				t.Error(err)
			}
		}
		if attempts.Add(1) == 1 {
			store := env.svc.store
			store.mu.Lock()
			store.stateFile = store.stateDir
			store.mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer receiver.Close()
	req := &SubmitStreamRequest{StreamTopic: "orders", TargetURL: receiver.URL}
	client := NewClient(env.httpSrv.URL, "local-test-token", "tenant-a", env.httpSrv.Client())
	_, _, err := client.Submit(t.Context(), "unsaved-order", req)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("terminal write failed but submit returned %v", err)
	}
	env.Close()
	recovered := newTestServerEnv(t, dir, AuthModeLocalRBAC, "tenant-a=local-test-token", "", true)
	defer recovered.Close()
	pending := recovered.svc.store.ListPending()
	if len(pending) != 1 {
		t.Fatalf("found %d pending jobs after restart", len(pending))
	}
	if err := recovered.svc.RecoverPending(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		rec, err := recovered.svc.store.Get(pending[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		if rec.Status == JobStatusDelivered {
			if err := VerifyAuditChain(rec); err != nil {
				t.Fatal(err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("job stuck in %s after restart", rec.Status)
		}
		time.Sleep(5 * time.Millisecond)
	}
	client = NewClient(recovered.httpSrv.URL, "local-test-token", "tenant-a", recovered.httpSrv.Client())
	got, _, err := client.Submit(t.Context(), "unsaved-order", req)
	if err != nil || !got.IdempotencyReplayed || got.Record.ID != pending[0].ID || got.Record.Status != JobStatusDelivered {
		t.Fatalf("replay did not recover the delivered job: %v", err)
	}
	entries, err := os.ReadDir(effects)
	if err != nil || len(entries) != 1 || entries[0].Name() != pending[0].ID || attempts.Load() != 2 {
		t.Fatalf("got %d requests, %d effects: %v", attempts.Load(), len(entries), err)
	}
}
