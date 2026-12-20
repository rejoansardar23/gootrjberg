package worker

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"
)

func percentileDurationMs(samples []time.Duration, p float64) float64 {
	if len(samples) == 0 {
		return 0
	}
	sorted := slices.Clone(samples)
	slices.Sort(sorted)
	idx := max(int(float64(len(sorted)-1)*p), 0)
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return float64(sorted[idx].Nanoseconds()) / 1e6
}

func BenchmarkRoaringAnd10M(b *testing.B) {
	const totalDocs uint32 = 10_000_000

	left := NewRoaringBitmap()
	left.addRange(1, totalDocs)

	right := NewRoaringBitmap()
	for id := uint32(1000); id <= totalDocs; id += 1000 {
		right.Add(id)
	}

	b.ReportAllocs()
	b.ResetTimer()
	var sink uint64
	for b.Loop() {
		inter := left.And(right)
		sink += inter.Cardinality()
	}
	b.StopTimer()
	if sink == 0 {
		b.Fatal("unexpected empty intersection")
	}
}

func BenchmarkComplexQuery10M(b *testing.B) {
	const totalDocs uint32 = 10_000_000

	authz := NewR22BitmapAuthorizer()
	idx := NewFederatedIndex(authz)
	// Insert every document through the real index. Only the status
	// predicate is selective, as in the original bitmap-only fixture.
	idx.docs = make(map[uint32]IndexedDocument, totalDocs)
	for i := range totalDocs {
		pool := "chromium"
		if i%2 == 1 {
			pool = "libreoffice"
		}
		status := "pending"
		if i%10000 == 0 || i%20000 == 1 {
			status = "ready"
		}
		if err := idx.IndexDocument(IndexedDocument{ExternalID: "bench-" + strconv.FormatUint(uint64(i), 10), TenantID: "tenant-bench", SourcePool: pool, Status: status, PayloadBytes: 256, Score: float64(i % 101)}); err != nil {
			b.Fatal(err)
		}
	}
	if len(idx.docs) != int(totalDocs) {
		b.Fatalf("indexed %d docs", len(idx.docs))
	}
	planner := NewQueryPlanner(idx, authz, []byte("bench-cursor-secret-32-bytes!!!!"), b.TempDir())
	req := &QueryRequest{
		TenantID: "tenant-bench",
		Sources:  []string{"chromium", "libreoffice"},
		Filters: []PredicateFilter{
			{Field: "status", Operator: "eq", Value: "ready"},
			{Field: "payload_bytes", Operator: "lte", Value: "1024"},
		},
		Limit: 50,
	}

	ctx := context.Background()
	latencies := make([]time.Duration, 0, 256)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		start := time.Now()
		res, err := planner.Execute(ctx, req, "primary_worker_pool", false)
		elapsed := time.Since(start)
		if err != nil {
			b.Fatalf("planner.Execute: %v", err)
		}
		if len(res.Hits) != 50 || res.TotalMatched != 1500 {
			b.Fatalf("unexpected 10M result: %d hits, %d matches", len(res.Hits), res.TotalMatched)
		}
		latencies = append(latencies, elapsed)
	}
	b.StopTimer()

	p50 := percentileDurationMs(latencies, 0.50)
	p95 := percentileDurationMs(latencies, 0.95)
	p99 := percentileDurationMs(latencies, 0.99)
	b.ReportMetric(p50, "p50_ms")
	b.ReportMetric(p95, "p95_ms")
	b.ReportMetric(p99, "p99_ms")
	if p95 >= 120.0 {
		b.Fatalf("10M complex query P95 latency %.2fms exceeded 120ms SLA", p95)
	}
}

func BenchmarkSpillToDisk512MiBCeiling(b *testing.B) {
	authz := NewR22BitmapAuthorizer()
	idx := NewFederatedIndex(authz)
	for i := range 64 {
		if err := idx.IndexDocument(IndexedDocument{
			ExternalID:    fmt.Sprintf("spill-bench-%03d", i),
			TenantID:      "tenant-spill-bench",
			SourcePool:    "chromium",
			Status:        "ready",
			Score:         float64(100 - i),
			PayloadBytes:  512,
			CreatedAtUnix: 1700000000 + int64(i),
		}); err != nil {
			b.Fatalf("IndexDocument %d: %v", i, err)
		}
	}

	planner := NewQueryPlanner(idx, authz, []byte("spill-bench-secret-32-bytes!!!!!"), b.TempDir())
	req := &QueryRequest{
		TenantID:          "tenant-spill-bench",
		Limit:             50,
		MemoryBudgetBytes: 2048,
	}
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		res, err := planner.Execute(ctx, req, "primary_worker_pool", false)
		if err != nil {
			b.Fatalf("planner.Execute spill: %v", err)
		}
		if !res.Spill.SpilledToDisk || res.Spill.SpillFilesCleaned != res.Spill.SpillFilesCreated {
			b.Fatalf("unexpected spill metrics: %+v", res.Spill)
		}
	}
}

func BenchmarkOfflineFallbackLatency(b *testing.B) {
	authz := NewR22BitmapAuthorizer()
	idx := NewFederatedIndex(authz)
	for i := range 32 {
		if err := idx.IndexDocument(IndexedDocument{
			ExternalID:    fmt.Sprintf("fb-doc-%02d", i),
			TenantID:      "tenant-fb",
			SourcePool:    "chromium",
			Status:        "ready",
			Score:         float64(50 - i),
			PayloadBytes:  256,
			CreatedAtUnix: 1700000000 + int64(i),
		}); err != nil {
			b.Fatalf("IndexDocument %d: %v", i, err)
		}
	}

	planner := NewQueryPlanner(idx, authz, []byte("fb-bench-secret-32-bytes!!!!!!!!"), b.TempDir())
	sup := NewPoolSupervisor(idx, planner, funcPoolExecutor{
		fn: func(_ context.Context, _ *QueryRequest) (*QueryResult, error) {
			return nil, ErrProviderUnavailable
		},
	}, 4, 16)

	// Open the breaker so every iteration exercises the deterministic offline fallback path.
	cb := NewCircuitBreaker(1, time.Hour, time.Minute)
	cb.RecordFailure(time.Now())
	sup.SetBreaker(cb)

	req := &QueryRequest{
		TenantID: "tenant-fb",
		Limit:    20,
	}
	ctx := context.Background()
	latencies := make([]time.Duration, 0, 256)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		start := time.Now()
		res, err := sup.ExecuteQuery(ctx, req)
		elapsed := time.Since(start)
		if err != nil {
			b.Fatalf("ExecuteQuery fallback: %v", err)
		}
		if !res.DegradedFallbackUsed || res.BackendUsed != "offline_fallback" {
			b.Fatalf("expected offline_fallback, got %+v", res)
		}
		latencies = append(latencies, elapsed)
	}
	b.StopTimer()

	p95 := percentileDurationMs(latencies, 0.95)
	b.ReportMetric(p95, "p95_ms")
	if p95 >= 500.0 {
		b.Fatalf("offline fallback P95 latency %.2fms exceeded 500ms SLA", p95)
	}
}
