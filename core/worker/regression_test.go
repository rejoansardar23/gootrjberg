package worker

import (
	"context"

	"fmt"
	"runtime"
	"strings"
	"testing"
)

// Measure single allocation sites in the planner after the shared index has been built.
// This test must run alone because the Go allocation profiler is process-wide.
func TestQuerySortBudget(t *testing.T) {
	const budget = 65536
	const count = 65536
	auth, err := NewAuthPolicy(AuthModeLocalRBAC, "tenant-a=tok-a", "", "")
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(ServiceConfig{Auth: auth, StateDir: t.TempDir(), SpillDir: t.TempDir(), MaxQueryMemoryBytes: budget})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close(context.Background()) })
	srv := newTestEchoServer(t, svc)
	client := NewClient(srv.URL, "tok-a", "tenant-a", srv.Client())
	idx := svc.index
	for i := range count {
		err := idx.IndexDocument(IndexedDocument{ExternalID: fmt.Sprintf("doc-%d", i), TenantID: "tenant-a", SourcePool: "pool", Status: "ready", Score: float64(i % 100)})
		if err != nil {
			t.Fatal(err)
		}
	}
	// Client requests a single result. The operator config supplies the hard ceiling.
	q := &QueryRequest{TenantID: "tenant-a", Limit: 1}
	old := runtime.MemProfileRate
	runtime.MemProfileRate = 1
	defer func() { runtime.MemProfileRate = old }()
	reply, _, err := client.Query(t.Context(), "review-budget", q)
	if err != nil {
		t.Fatal(err)
	}
	res := reply.Record.Result
	if res == nil || res.Plan == nil || res.Plan.SpillThreshold != budget {
		t.Fatal("expected query result with the configured threshold")
	}
	if len(res.Hits) != 1 || res.TotalMatched != count {
		t.Fatalf("control got %d matches", res.TotalMatched)
	}
	if res.Hits[0].ExternalID != "doc-99" || res.Spill.PeakMemoryBytes < 16 || res.Spill.PeakMemoryBytes > budget {
		t.Fatalf("invalid selection or accounting: %s %+v", res.Hits[0].ExternalID, res.Spill)
	}
	runtime.GC()
	runtime.GC()
	size, _ := runtime.MemProfile(nil, true)
	records := make([]runtime.MemProfileRecord, 2*size+256)
	n, ok := runtime.MemProfile(records, true)
	if !ok {
		t.Fatal("incomplete memory profile")
	}
	var largest int64
	for _, r := range records[:n] {
		if r.AllocObjects == 0 {
			continue
		}
		frames := runtime.CallersFrames(r.Stack())
		for {
			f, more := frames.Next()
			if strings.HasSuffix(f.Function, ".(*QueryPlanner).rankPage") {
				largest = max(largest, r.AllocBytes/r.AllocObjects)
				break
			}
			if !more {
				break
			}
		}
	}
	t.Logf("server budget=%d, largest observed ranking allocation=%d, reported peak=%d, spilled=%t", budget, largest, res.Spill.PeakMemoryBytes, res.Spill.SpilledToDisk)
	if largest > budget {
		t.Fatalf("a single ranking allocation exceeded the configured budget by a factor of %d", largest/budget)
	}
}

func TestBoundedRankingMatchesFullRanking(t *testing.T) {
	auth := NewR22BitmapAuthorizer()
	idx := NewFederatedIndex(auth)
	for i := range 4000 {
		d := IndexedDocument{ExternalID: fmt.Sprintf("job-%d", i), TenantID: "tenant", SourcePool: fmt.Sprintf("p%d", i%3), Score: float64((i * 7) % 31)}
		if err := idx.IndexDocument(d); err != nil {
			t.Fatal(err)
		}
	}
	p := NewQueryPlanner(idx, auth, []byte("local-test-only"), t.TempDir())
	small := QueryRequest{TenantID: "tenant", Limit: 17, MemoryBudgetBytes: 32768}
	full := QueryRequest{TenantID: "tenant", Limit: 17}
	for range 3 {
		a, err := p.Execute(t.Context(), &small, "test", false)
		if err != nil {
			t.Fatal(err)
		}
		b, err := p.Execute(t.Context(), &full, "test", false)
		if err != nil {
			t.Fatal(err)
		}
		if a.TotalMatched != 4000 || len(a.Hits) != 17 || !a.HasMore {
			t.Fatalf("lost matches: %d", a.TotalMatched)
		}
		for i, hit := range a.Hits {
			if hit.ExternalID != b.Hits[i].ExternalID || hit.RRFScore != b.Hits[i].RRFScore {
				t.Fatalf("rank %d differs", i)
			}
		}
		small.Cursor, full.Cursor = a.NextCursor, b.NextCursor
	}
}
