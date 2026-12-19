package worker

import (
	"bytes"
	"errors"
	"math"
	"os"
	"testing"
)

func TestQueryRechecksEntitlementBeforeRanking(t *testing.T) {
	auth := NewR22BitmapAuthorizer()
	index := NewFederatedIndex(auth)
	doc := IndexedDocument{TenantID: "tenant", DocID: 7, ExternalID: "original", SourcePool: "office", PermissionBits: 1}
	if err := index.IndexDocument(doc); err != nil {
		t.Fatal(err)
	}
	p := NewQueryPlanner(index, auth, []byte("fixture"), t.TempDir())
	req := &QueryRequest{TenantID: "tenant", RequiredPermission: 1, Limit: 5}
	plan, candidates, err := p.Plan(req)
	if err != nil || !candidates.Contains(7) {
		t.Fatalf("invalid control: %v", err)
	}
	doc.PermissionBits = 2
	doc.ExternalID = "replacement"
	if err := index.IndexDocument(doc); err != nil {
		t.Fatal(err)
	}
	tracker, err := NewQueryMemoryTracker(1<<20, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer tracker.Cleanup()
	hits, matched, err := p.rankPage(t.Context(), req, plan, candidates, tracker, 0)
	if err != nil || matched != 0 || len(hits) != 0 {
		t.Errorf("stale plan returned replacement: %d, %v", matched, err)
	}
	auth.RegisterZedToken("tenant", "snapshot", candidates)
	req.ZedToken = "snapshot"
	result, err := p.Execute(t.Context(), req, "test", false)
	if err != nil || result.TotalMatched != 0 || result.Plan.CandidateCount != 0 {
		t.Errorf("expected empty intersection: %v", err)
	}
	req.RequiredPermission = 2
	result, err = p.Execute(t.Context(), req, "test", false)
	if err != nil || result.TotalMatched != 1 || len(result.Hits) != 1 || result.Hits[0].ExternalID != "replacement" {
		t.Fatalf("valid intersection: %v", err)
	}
}

func TestSpillLifecycle(t *testing.T) {
	dir := t.TempDir()
	owner, err := NewQueryMemoryTracker(4096, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Cleanup()
	other, err := NewQueryMemoryTracker(4096, dir)
	if err != nil {
		t.Fatal(err)
	}
	path, err := owner.SpillHits([]FusedHit{{TenantID: "first", ExternalID: "original"}})
	if err != nil {
		t.Fatal(err)
	}
	if hits, err := other.ReadSpilledHits(path); err == nil || hits != nil {
		t.Error("tracker accepted an unrelated file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.ReplaceAll(raw, []byte("original"), []byte("replaced"))
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if hits, err := owner.ReadSpilledHits(path); err == nil || hits != nil {
		t.Error("modified rows were accepted")
	}
	if got := owner.Cleanup(); got.SpillFilesCleaned != 1 {
		t.Fatal("spill leaked after verification failure")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cleanup: %v", err)
	}
	if _, err := owner.Track(32); err != nil {
		t.Fatal(err)
	}
	if exceeded, err := owner.Track(math.MaxInt64); !exceeded && !errors.Is(err, ErrMemoryLimitExceeded) {
		t.Error("memory accounting wrapped")
	}
}

func TestIndexIDExhaustion(t *testing.T) {
	index := NewFederatedIndex(nil)
	doc := IndexedDocument{TenantID: "first", DocID: 1, ExternalID: "first", SourcePool: "main"}
	if err := index.IndexDocument(doc); err != nil {
		t.Fatal(err)
	}
	doc.DocID = math.MaxUint32
	doc.TenantID = "second"
	if err := index.IndexDocument(doc); err != nil {
		t.Fatal(err)
	}
	doc.DocID = 0
	for range 2 {
		if err := index.IndexDocument(doc); err == nil {
			t.Error("automatic identifier wrapped after maximum")
		}
	}
	if index.docs[1].TenantID != "first" {
		t.Fatal("original index changed")
	}
}
