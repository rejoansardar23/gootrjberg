package db

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestDurableStorePersistenceAndPermissions(t *testing.T) {
	ctx := context.Background()
	storePath := filepath.Join(t.TempDir(), "durable_state.json")

	store, err := OpenDurableStore(storePath, nil)
	if err != nil {
		t.Fatalf("OpenDurableStore failed: %v", err)
	}

	payload := map[string]string{"name": "alpha", "tier": "prod"}
	created, err := store.CreateRow(ctx, "projects", "tenant-a", "proj-1", payload)
	if err != nil {
		t.Fatalf("CreateRow failed: %v", err)
	}
	if created.Version != 1 {
		t.Fatalf("expected initial version 1, got %d", created.Version)
	}

	info, err := os.Stat(storePath)
	if err != nil {
		t.Fatalf("os.Stat(%s) failed: %v", storePath, err)
	}
	if mode := info.Mode() & 0o777; mode != 0o600 {
		t.Fatalf("expected file permissions 0600, got %04o", mode)
	}

	reopened, err := OpenDurableStore(storePath, nil)
	if err != nil {
		t.Fatalf("reopen OpenDurableStore failed: %v", err)
	}

	got, err := reopened.GetRow(ctx, "projects", "tenant-a", "proj-1")
	if err != nil {
		t.Fatalf("GetRow after reopen failed: %v", err)
	}
	if got.Version != 1 {
		t.Fatalf("expected reopened version 1, got %d", got.Version)
	}
	var decoded map[string]string
	if err := json.Unmarshal(got.Payload, &decoded); err != nil {
		t.Fatalf("unmarshal payload failed: %v", err)
	}
	if decoded["name"] != "alpha" || decoded["tier"] != "prod" {
		t.Fatalf("unexpected persisted payload: %+v", decoded)
	}
}

func TestDurableStoreTenantIsolation(t *testing.T) {
	ctx := context.Background()
	store, err := OpenDurableStore(filepath.Join(t.TempDir(), "isolation.json"), nil)
	if err != nil {
		t.Fatalf("OpenDurableStore failed: %v", err)
	}

	if _, err := store.CreateRow(ctx, "secrets", "tenant-a", "sec-1", map[string]string{"value": "top-secret"}); err != nil {
		t.Fatalf("CreateRow for tenant-a failed: %v", err)
	}

	if _, err := store.GetRow(ctx, "secrets", "tenant-b", "sec-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound when tenant-b reads tenant-a row, got %v", err)
	}

	tenantBRows, err := store.ListRows(ctx, "secrets", "tenant-b")
	if err != nil {
		t.Fatalf("ListRows for tenant-b failed: %v", err)
	}
	if len(tenantBRows) != 0 {
		t.Fatalf("expected 0 rows for tenant-b, got %d", len(tenantBRows))
	}

	if _, err := store.UpdateRow(ctx, "secrets", "tenant-b", "sec-1", 1, map[string]string{"value": "tampered"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound when tenant-b updates tenant-a row, got %v", err)
	}

	if err := store.SoftDeleteRow(ctx, "secrets", "tenant-b", "sec-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound when tenant-b deletes tenant-a row, got %v", err)
	}

	tenantARows, err := store.ListRows(ctx, "secrets", "tenant-a")
	if err != nil {
		t.Fatalf("ListRows for tenant-a failed: %v", err)
	}
	if len(tenantARows) != 1 || tenantARows[0].ID != "sec-1" {
		t.Fatalf("expected 1 row (sec-1) for tenant-a, got %+v", tenantARows)
	}
}

func TestDurableStoreOptimisticLocking(t *testing.T) {
	ctx := context.Background()
	store, err := OpenDurableStore(filepath.Join(t.TempDir(), "locking.json"), nil)
	if err != nil {
		t.Fatalf("OpenDurableStore failed: %v", err)
	}

	created, err := store.CreateRow(ctx, "configs", "tenant-a", "cfg-1", map[string]string{"state": "v1"})
	if err != nil {
		t.Fatalf("CreateRow failed: %v", err)
	}
	if created.Version != 1 {
		t.Fatalf("expected version 1, got %d", created.Version)
	}

	if _, err := store.UpdateRow(ctx, "configs", "tenant-a", "cfg-1", 99, map[string]string{"state": "bad"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for mismatched expectedVersion, got %v", err)
	}

	updated, err := store.UpdateRow(ctx, "configs", "tenant-a", "cfg-1", 1, map[string]string{"state": "v2"})
	if err != nil {
		t.Fatalf("UpdateRow with valid expectedVersion failed: %v", err)
	}
	if updated.Version != 2 {
		t.Fatalf("expected updated version 2, got %d", updated.Version)
	}

	if _, err := store.UpdateRow(ctx, "configs", "tenant-a", "cfg-1", 1, map[string]string{"state": "stale"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for stale expectedVersion 1 after version 2, got %v", err)
	}
}

func TestDurableStoreSoftDeleteNonResurrection(t *testing.T) {
	ctx := context.Background()
	store, err := OpenDurableStore(filepath.Join(t.TempDir(), "softdelete.json"), nil)
	if err != nil {
		t.Fatalf("OpenDurableStore failed: %v", err)
	}

	if _, err := store.CreateRow(ctx, "jobs", "tenant-a", "job-1", map[string]string{"status": "active"}); err != nil {
		t.Fatalf("CreateRow failed: %v", err)
	}

	if err := store.SoftDeleteRow(ctx, "jobs", "tenant-a", "job-1"); err != nil {
		t.Fatalf("SoftDeleteRow failed: %v", err)
	}

	if _, err := store.GetRow(ctx, "jobs", "tenant-a", "job-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound from GetRow after SoftDeleteRow, got %v", err)
	}

	if _, err := store.UpdateRow(ctx, "jobs", "tenant-a", "job-1", 2, map[string]string{"status": "revived"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound from UpdateRow after SoftDeleteRow, got %v", err)
	}

	if _, err := store.CreateRow(ctx, "jobs", "tenant-a", "job-1", map[string]string{"status": "resurrected"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict from CreateRow with soft-deleted ID, got %v", err)
	}

	if err := store.SoftDeleteRow(ctx, "jobs", "tenant-a", "job-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound from second SoftDeleteRow, got %v", err)
	}
}

func TestDurableStoreIdempotency(t *testing.T) {
	ctx := context.Background()
	store, err := OpenDurableStore(filepath.Join(t.TempDir(), "idempotency.json"), nil)
	if err != nil {
		t.Fatalf("OpenDurableStore failed: %v", err)
	}

	rec, err := store.CheckIdempotency(ctx, "tenant-a", "POST /v1/orders", "idem-key-1", "hash-aaa")
	if err != nil {
		t.Fatalf("initial CheckIdempotency failed: %v", err)
	}
	if rec != nil {
		t.Fatalf("expected nil record before save, got %+v", rec)
	}

	saved := IdempotencyRecord{
		TenantID:     "tenant-a",
		Scope:        "POST /v1/orders",
		Key:          "idem-key-1",
		RequestHash:  "hash-aaa",
		StatusCode:   201,
		ResponseJSON: json.RawMessage(`{"order_id":"ord-1"}`),
	}
	if err := store.SaveIdempotency(ctx, saved); err != nil {
		t.Fatalf("SaveIdempotency failed: %v", err)
	}

	hit, err := store.CheckIdempotency(ctx, "tenant-a", "POST /v1/orders", "idem-key-1", "hash-aaa")
	if err != nil {
		t.Fatalf("CheckIdempotency with identical hash failed: %v", err)
	}
	if hit == nil {
		t.Fatalf("expected saved idempotency record, got nil")
	}
	if hit.StatusCode != 201 || string(hit.ResponseJSON) != `{"order_id":"ord-1"}` {
		t.Fatalf("unexpected idempotency hit: %+v", hit)
	}

	if _, err := store.CheckIdempotency(ctx, "tenant-a", "POST /v1/orders", "idem-key-1", "hash-bbb"); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict when idempotency key reused with different hash, got %v", err)
	}

	otherTenantHit, err := store.CheckIdempotency(ctx, "tenant-b", "POST /v1/orders", "idem-key-1", "hash-aaa")
	if err != nil {
		t.Fatalf("CheckIdempotency for tenant-b failed: %v", err)
	}
	if otherTenantHit != nil {
		t.Fatalf("expected nil idempotency record for other tenant, got %+v", otherTenantHit)
	}
}

func TestDurableStoreImmutableUsageLedger(t *testing.T) {
	ctx := context.Background()
	storePath := filepath.Join(t.TempDir(), "usage.json")
	store, err := OpenDurableStore(storePath, nil)
	if err != nil {
		t.Fatalf("OpenDurableStore failed: %v", err)
	}

	if _, err := store.CreateRow(ctx, "traces", "tenant-a", "trace-1", map[string]string{"model": "v1"}); err != nil {
		t.Fatalf("CreateRow failed: %v", err)
	}

	if err := store.AppendUsage(ctx, UsageLedgerEntry{
		EntryID:    "u-1",
		TenantID:   "tenant-a",
		FeatureID:  "inference",
		ActorID:    "actor-1",
		Units:      150,
		CostMicros: 4500,
		TraceID:    "trace-1",
	}); err != nil {
		t.Fatalf("AppendUsage 1 failed: %v", err)
	}

	if err := store.AppendUsage(ctx, UsageLedgerEntry{
		EntryID:    "u-2",
		TenantID:   "tenant-a",
		FeatureID:  "inference",
		ActorID:    "actor-1",
		Units:      50,
		CostMicros: 1500,
		TraceID:    "trace-1",
	}); err != nil {
		t.Fatalf("AppendUsage 2 failed: %v", err)
	}

	if err := store.SoftDeleteRow(ctx, "traces", "tenant-a", "trace-1"); err != nil {
		t.Fatalf("SoftDeleteRow failed: %v", err)
	}

	units, costMicros := store.TotalUsage(ctx, "tenant-a", "inference")
	if units != 200 || costMicros != 6000 {
		t.Fatalf("expected immutable usage (200 units, 6000 cost_micros) after soft-delete, got (%d, %d)", units, costMicros)
	}

	reopened, err := OpenDurableStore(storePath, nil)
	if err != nil {
		t.Fatalf("reopen OpenDurableStore failed: %v", err)
	}
	reopenedUnits, reopenedCost := reopened.TotalUsage(ctx, "tenant-a", "inference")
	if reopenedUnits != 200 || reopenedCost != 6000 {
		t.Fatalf("expected immutable usage after reopen (200, 6000), got (%d, %d)", reopenedUnits, reopenedCost)
	}

	otherUnits, otherCost := reopened.TotalUsage(ctx, "tenant-b", "inference")
	if otherUnits != 0 || otherCost != 0 {
		t.Fatalf("expected zero usage for tenant-b, got (%d, %d)", otherUnits, otherCost)
	}
}
