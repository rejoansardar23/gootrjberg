package signed

import (
	"bufio"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

func TestWebhookIntermediateChecksum(t *testing.T) {
	r := &StateRecord{ID: "audit", TenantID: "tenant-a", IdempotencyKey: "key", Method: "POST", KeyID: "key1", PayloadSHA256: strings.Repeat("a", 64), VectorClock: make(VectorClock)}
	for _, s := range []PipelineStatus{StatusPending, StatusValidated, StatusDelivering, StatusDelivered} {
		if _, err := TransitionState(r, s, "node-a", "event", nil, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
	}
	if err := VerifyAuditChain(r); err != nil {
		t.Fatalf("original record: %v", err)
	}
	for i := range r.Deltas {
		cp := cloneStateRecord(r)
		cp.Deltas[i].Checksum = strings.Repeat("0", 64)
		if err := VerifyAuditChain(cp); err == nil {
			t.Fatalf("corrupted checksum at %d accepted", i)
		}
		cp = cloneStateRecord(r)
		cp.Deltas[i].Detail += "changed"
		if err := VerifyAuditChain(cp); err == nil {
			t.Fatalf("modified event %d accepted", i)
		}
	}
	if _, err := CompactSnapshot(r, 2); err != nil {
		t.Fatal(err)
	}
	if err := VerifyAuditChain(r); err != nil {
		t.Fatal(err)
	}
	r.Deltas[0].PreviousChecksum = strings.Repeat("0", 64)
	if err := VerifyAuditChain(r); err == nil {
		t.Fatal("corrupted compaction boundary accepted")
	}
	if _, err := CompactSnapshot(r, 0); err == nil {
		t.Fatal("compaction discarded damaged history")
	}
}

func TestInitialSyncBeforeLiveEvents(t *testing.T) {
	hub := NewWSHub(1)
	defer hub.CloseAll()
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	if err := client.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	_, err := hub.register("tenant", "job", server, func() ([]byte, error) { return nil, errors.New("gone") })
	if err == nil {
		t.Fatal("failed lookup must not consume a session")
	}
	ws, err := hub.register("tenant", "job", server, func() ([]byte, error) { return []byte("snapshot"), nil })
	if err != nil {
		t.Fatal(err)
	}
	defer hub.Unregister(ws)
	hub.Broadcast("tenant", "job", WSMessage{Kind: "update"})
	r := bufio.NewReader(client)
	_, frame, err := ReadWSFrame(r, MaxWSFrameBytes, false)
	if err != nil || string(frame) != "snapshot" {
		t.Fatalf("initial sync: %q %v", frame, err)
	}
	_, frame, err = ReadWSFrame(r, MaxWSFrameBytes, false)
	if err != nil || !strings.Contains(string(frame), "update") {
		t.Fatalf("update: %q %v", frame, err)
	}
}
