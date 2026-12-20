package template

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTemplateReservationRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	store, err := NewStateStore(path, 2)
	if err != nil {
		t.Fatal(err)
	}
	r := &StateRecord{ID: "attempt-1", TenantID: "tenant-a", Entity: EntityName, IdempotencyKey: "merge-one", PayloadSHA256: strings.Repeat("a", 64), CreatedAt: time.Now().UTC()}
	if err := TransitionState(r, JobStatusQueued, "merge job accepted", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	// A temporary directory in the destination slot prevents the atomic rename.
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.ReserveIdempotent(r); err == nil {
		t.Fatal("expected write failure")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	got, replayed, err := store.ReserveIdempotent(r)
	if err != nil {
		t.Fatal(err)
	}
	_, statErr := os.Stat(path)
	if replayed || statErr != nil {
		t.Fatalf("retry after failed write returned replay=%t, status=%s, durable file exists=%t", replayed, got.Status, statErr == nil)
	}
}

func TestTemplateMergeAuditResult(t *testing.T) {
	r := &StateRecord{ID: "review", TenantID: "tenant-a", Entity: EntityName, IdempotencyKey: "merge-one", PayloadSHA256: strings.Repeat("a", 64), CreatedAt: time.Now().UTC(), SignatureVerified: true}
	for _, s := range []JobStatus{JobStatusQueued, JobStatusVerifying, JobStatusMerging, JobStatusCompleted} {
		if err := TransitionState(r, s, "merge", time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
	}
	if err := VerifyAuditChain(r); err != nil {
		t.Fatalf("control failed: %v", err)
	}
	r.SignatureVerified = false
	if err := VerifyAuditChain(r); err == nil {
		t.Fatal("changing the stored signature verdict did not invalidate the audit chain")
	}
}

func TestTemplateArtifactWriteFailureKeepsPendingState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.json")
	store, err := NewStateStore(path, 2)
	if err != nil {
		t.Fatal(err)
	}
	rec := &StateRecord{ID: "merge", TenantID: "tenant", PayloadSHA256: strings.Repeat("b", 64)}
	for _, st := range []JobStatus{JobStatusQueued, JobStatusVerifying, JobStatusMerging} {
		if err := TransitionState(rec, st, "run", time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Create(rec); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".bak"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	data := []byte("PDF bytes")
	rec.ArtifactSHA256 = fmt.Sprintf("%x", sha256.Sum256(data))
	if err := TransitionState(rec, JobStatusCompleted, "done", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := store.saveResult(rec.ID, data, rec); err == nil {
		t.Fatal("expected persistence failure")
	}
	pending, err := store.Get(rec.ID)
	if err != nil || pending.Status != JobStatusMerging || store.totalArtifactBytes != 0 {
		t.Fatalf("partial commit: %+v, %v", pending, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := store.saveResult(rec.ID, data, rec); err != nil {
		t.Fatal(err)
	}
	recovered, err := NewStateStore(path, 2)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := recovered.LoadArtifact(rec.ID)
	if err != nil || string(got) != string(data) {
		t.Fatalf("recovered %q, %v", got, err)
	}
}
