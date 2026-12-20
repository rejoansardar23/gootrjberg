package signed

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

func BenchmarkHMACSignAndVerify(b *testing.B) {
	signer, err := NewHMACSigner("k-primary", "bench-signing-secret-0123456789", map[string]string{
		"k-rotated": "bench-rotated-secret-9876543210",
	}, DefaultReplayWindow)
	if err != nil {
		b.Fatalf("NewHMACSigner: %v", err)
	}
	payload := []byte(`{"event":"pdf.rendered","pipeline_id":"swp_bench","pages":12,"bytes":245760}`)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	ts := now.Unix()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		keyID, sig, err := signer.Sign("", ts, payload)
		if err != nil {
			b.Fatalf("Sign: %v", err)
		}
		if err := signer.Verify(keyID, ts, payload, sig, now); err != nil {
			b.Fatalf("Verify: %v", err)
		}
	}
}

func BenchmarkReconcileDeltasAndCompact(b *testing.B) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	deltas := make([]StateDelta, 64)
	nodes := [3]string{"node-a", "node-b", "node-c"}
	for i := range deltas {
		node := nodes[i%3]
		deltas[i] = StateDelta{
			Sequence:    uint64(i + 1),
			Lamport:     uint64(i/3 + 1),
			NodeID:      node,
			VectorClock: VectorClock{node: uint64(i/3 + 1)},
			From:        StatusDelivering,
			To:          StatusReconciling,
			Detail:      "bench-delta",
			Timestamp:   now.Add(time.Duration(i) * time.Millisecond),
			Checksum:    fmt.Sprintf("chk-%03d", i),
			Attributes:  map[string]string{"attempt": fmt.Sprintf("%d", i), "node": node},
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		base := &CompactedSnapshot{
			PipelineID:  "swp_bench",
			TenantID:    "tenant-bench",
			VectorClock: make(VectorClock),
		}
		snap, ordered, err := ReconcileDeltas(base, deltas)
		if err != nil {
			b.Fatalf("ReconcileDeltas: %v", err)
		}
		rec := &StateRecord{
			ID:                 "swp_bench",
			TenantID:           "tenant-bench",
			Status:             StatusDelivered,
			WebhookURLRedacted: "https://hooks.example.com/bench",
			Method:             http.MethodPost,
			KeyID:              "k-primary",
			Lamport:            snap.Lamport,
			VectorClock:        snap.VectorClock,
			Deltas:             ordered,
		}
		if _, err := CompactSnapshot(rec, 16); err != nil {
			b.Fatalf("CompactSnapshot: %v", err)
		}
	}
}

func BenchmarkBuildDeterministicOfflineReceipt(b *testing.B) {
	signer, err := NewHMACSigner("k-primary", "bench-offline-secret", nil, DefaultReplayWindow)
	if err != nil {
		b.Fatalf("NewHMACSigner: %v", err)
	}
	rec := &StateRecord{
		ID:                 "swp_bench_offline",
		TenantID:           "tenant-bench",
		WebhookURLRedacted: "https://hooks.example.com/events",
		KeyID:              "k-primary",
		Lamport:            42,
	}
	payload := []byte(`{"event":"pdf.rendered","id":"doc-bench-001","status":"queued"}`)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := BuildDeterministicOfflineReceipt(signer, rec, payload, "downstream_delivery_unavailable", now); err != nil {
			b.Fatalf("BuildDeterministicOfflineReceipt: %v", err)
		}
	}
}

func BenchmarkWSHubBroadcast50Sessions(b *testing.B) {
	const sessions = 50
	hub := NewWSHub(64)
	defer hub.CloseAll()

	conns := make([]net.Conn, 0, sessions*2)
	for range sessions {
		serverConn, clientConn := net.Pipe()
		conns = append(conns, serverConn, clientConn)
		go func(c net.Conn) {
			_, _ = io.Copy(io.Discard, c)
		}(clientConn)
		if _, err := hub.Register("tenant-bench", "swp_bench_ws", serverConn); err != nil {
			b.Fatalf("Register: %v", err)
		}
	}
	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()

	msg := WSMessage{
		Kind:       "delta",
		PipelineID: "swp_bench_ws",
		TenantID:   "tenant-bench",
		Deltas: []StateDelta{
			{
				Sequence: 10,
				Lamport:  10,
				NodeID:   "coordinator",
				From:     StatusDelivering,
				To:       StatusDelivered,
				Detail:   "bench-broadcast",
			},
		},
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		hub.Broadcast("tenant-bench", "swp_bench_ws", msg)
	}
}
