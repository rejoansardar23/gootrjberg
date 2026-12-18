package grpc

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func BenchmarkSchedulerThroughput10KPerMin(b *testing.B) {
	const batchSize = 500

	var (
		lagMu   sync.Mutex
		lagsMs  = make([]float64, 0, batchSize*4)
		total   int64
		doneCh  chan struct{}
		batchMu sync.Mutex
		batchN  int64
	)

	sched := NewDurableScheduler(SchedulerConfig{
		WorkerCount:   MaxConcurrentDispatchesDefault,
		MaxQueueDepth: MaxQueueDepthDefault,
		OnDispatch: func(_ context.Context, rec *StateRecord) error {
			lagMu.Lock()
			lagsMs = append(lagsMs, float64(rec.DispatchLagMs))
			lagMu.Unlock()

			batchMu.Lock()
			batchN--
			if batchN == 0 && doneCh != nil {
				close(doneCh)
			}
			batchMu.Unlock()
			return nil
		},
	})
	sched.Start()
	defer func() {
		_ = sched.Stop(context.Background())
	}()

	startAll := time.Now()
	b.ResetTimer()

	for iter := range b.N {
		ch := make(chan struct{})
		batchMu.Lock()
		doneCh = ch
		batchN = batchSize
		batchMu.Unlock()

		now := time.Now().UTC()
		for j := range batchSize {
			due := now
			rec := &StateRecord{
				ID:           fmt.Sprintf("bench_%d_%d", iter, j),
				TenantID:     "bench-tenant",
				StreamTopic:  "bench.sla",
				TargetURL:    "https://hooks.example.com/bench",
				Status:       JobStatusScheduled,
				ScheduledFor: &due,
			}
			if err := sched.Enqueue(rec); err != nil {
				b.Fatalf("enqueue failed: %v", err)
			}
		}

		<-ch
		total += batchSize
	}

	b.StopTimer()
	elapsed := time.Since(startAll)
	triggersPerMin := float64(total) / elapsed.Minutes()

	lagMu.Lock()
	slices.Sort(lagsMs)
	p95Lag := percentileFloat64(lagsMs, 0.95)
	lagMu.Unlock()

	b.ReportMetric(triggersPerMin, "triggers/min")
	b.ReportMetric(p95Lag, "p95_lag_ms")
}

func BenchmarkIdempotentDedupConcurrent(b *testing.B) {
	store, err := NewStateStore("")
	if err != nil {
		b.Fatalf("NewStateStore: %v", err)
	}

	var deliveries atomic.Int64
	disp := NewResilientDispatcher(DispatcherConfig{
		Deliver: func(_ context.Context, _ *StateRecord, _ CloudEvent) (int, bool, error) {
			deliveries.Add(1)
			return http.StatusOK, false, nil
		},
	})

	const (
		tenantID = "bench-tenant"
		idemKey  = "bench-idem-concurrent"
		digest   = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	)

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			rec, replayed, reserveErr := store.ReserveIdempotent(tenantID, idemKey, digest, func() (*StateRecord, error) {
				now := time.Now().UTC()
				r := &StateRecord{
					ID:             "job_bench_idem",
					TenantID:       tenantID,
					IdempotencyKey: idemKey,
					PayloadSHA256:  digest,
					SchemaVersion:  SchemaVersionV2,
					StreamTopic:    "bench.idem",
					TargetURL:      "https://hooks.example.com/idem",
					CreatedAt:      now,
					UpdatedAt:      now,
				}
				if tErr := TransitionState(r, JobStatusQueued, "accepted", now); tErr != nil {
					return nil, tErr
				}
				return r, nil
			})
			if reserveErr != nil {
				b.Errorf("ReserveIdempotent failed: %v", reserveErr)
				return
			}
			if !replayed {
				if dErr := disp.Dispatch(context.Background(), rec); dErr != nil {
					b.Errorf("Dispatch failed: %v", dErr)
					return
				}
			}
		}
	})
	b.StopTimer()

	if got := deliveries.Load(); got != 1 {
		b.Fatalf("expected exactly 1 side effect under concurrent contention, got %d", got)
	}
	b.ReportMetric(float64(deliveries.Load()), "side_effects")
}

func BenchmarkOfflineFallbackLatency(b *testing.B) {
	disp := NewResilientDispatcher(DispatcherConfig{})
	latenciesMs := make([]float64, 0, b.N)

	b.ResetTimer()
	for i := range b.N {
		now := time.Now().UTC()
		rec := &StateRecord{
			ID:            fmt.Sprintf("job_bench_fb_%d", i),
			TenantID:      "bench-tenant",
			PayloadSHA256: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			SchemaVersion: SchemaVersionV2,
			StreamTopic:   "bench.fallback",
			TargetURL:     "https://hooks.example.com/fallback",
			ForceFallback: true,
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		_ = TransitionState(rec, JobStatusQueued, "accepted", now)

		t0 := time.Now()
		if err := disp.Dispatch(context.Background(), rec); err != nil {
			b.Fatalf("fallback dispatch failed: %v", err)
		}
		latenciesMs = append(latenciesMs, float64(time.Since(t0).Microseconds())/1000.0)
	}
	b.StopTimer()

	slices.Sort(latenciesMs)
	p95Ms := percentileFloat64(latenciesMs, 0.95)
	b.ReportMetric(p95Ms, "p95_ms")
}

func BenchmarkGRPCFrameEncodeDecode(b *testing.B) {
	payload := bytes.Repeat([]byte(`{"stream":"r01-f07","seq":1}`), 32)
	b.SetBytes(int64(len(payload)))

	var buf bytes.Buffer
	buf.Grow(len(payload) + grpcFrameHeaderLen)

	b.ResetTimer()
	for range b.N {
		buf.Reset()
		if err := EncodeGRPCFrame(&buf, payload); err != nil {
			b.Fatalf("EncodeGRPCFrame failed: %v", err)
		}
		decoded, err := DecodeGRPCFrame(&buf, MaxPayloadBytes)
		if err != nil {
			b.Fatalf("DecodeGRPCFrame failed: %v", err)
		}
		if len(decoded) != len(payload) {
			b.Fatalf("decoded length mismatch: %d != %d", len(decoded), len(payload))
		}
	}
}

// BenchmarkSustainedSchedulerMinute measures actual pacing rather than
// extrapolating a short burst. Run with -benchtime=1x. Timings end at the
// dispatch callback, before any external receiver or network latency.
func BenchmarkSustainedSchedulerMinute(b *testing.B) {
	const count = 10000
	const interval = time.Minute / count
	var peak int64
	for b.Loop() {
		type observed struct {
			id  string
			lag int64
		}
		deliveries := make(chan observed, count+1)
		scheduler := NewDurableScheduler(SchedulerConfig{WorkerCount: MaxConcurrentDispatchesDefault, MaxQueueDepth: MaxQueueDepthDefault, OnDispatch: func(_ context.Context, r *StateRecord) error {
			deliveries <- observed{r.ID, r.DispatchLagMs}
			return nil
		}})
		start := time.Now().Add(150 * time.Millisecond)
		for i := range count {
			due := start.Add(time.Duration(i) * interval)
			if err := scheduler.Enqueue(&StateRecord{ID: fmt.Sprintf("paced_%d", i), Status: JobStatusScheduled, TenantID: "bench", StreamTopic: "scheduled", ScheduledFor: &due}); err != nil {
				b.Fatal(err)
			}
		}
		scheduler.Start()
		deadline := time.NewTimer(time.Until(start.Add(time.Minute + 1500*time.Millisecond)))
		seen := make(map[string]bool, count)
		for len(seen) < count {
			select {
			case event := <-deliveries:
				if seen[event.id] {
					b.Fatalf("duplicate dispatch %s", event.id)
				}
				seen[event.id] = true
				peak = max(peak, event.lag)
			case <-deadline.C:
				b.Fatalf("dispatched only %d triggers", len(seen))
			}
		}
		deadline.Stop()
		if err := scheduler.Stop(b.Context()); err != nil {
			b.Fatal(err)
		}
		if scheduler.DispatchedCount() != count || len(deliveries) > 0 || peak >= 1500 {
			b.Fatalf("count %d, extra %d, peak lag %dms", scheduler.DispatchedCount(), len(deliveries), peak)
		}
	}
	b.ReportMetric(float64(peak), "max_lag_ms")
	b.ReportMetric(count, "triggers/min")
}
