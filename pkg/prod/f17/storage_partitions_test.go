package f17_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f17"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	f17TestSecret = "f17-test-signing-secret-must-be-at-least-32-bytes"
	f17KeyTenantA = "f17-key-tenant-a-operator"
	f17KeyTenantB = "f17-key-tenant-b-operator"
	f17KeyViewerA = "f17-key-tenant-a-viewer"
)

func newF17Fixture(t *testing.T) (*f17.Handler, *db.DurableStore) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f17_state.json"), nil)
	if err != nil {
		t.Fatalf("open durable store: %v", err)
	}
	ctx := context.Background()
	keys := []struct {
		raw      string
		id       string
		tenantID string
		actorID  string
		roles    []string
	}{
		{f17KeyTenantA, "k-a-op", "tenant-a", "actor-a", []string{"operator"}},
		{f17KeyTenantB, "k-b-op", "tenant-b", "actor-b", []string{"operator"}},
		{f17KeyViewerA, "k-a-vw", "tenant-a", "viewer-a", []string{"viewer"}},
	}
	for _, k := range keys {
		if err := store.UpsertAPIKey(ctx, db.APIKeyRecord{
			ID:         k.id,
			TenantID:   k.tenantID,
			ActorID:    k.actorID,
			LookupHash: db.HashAPIKey(k.raw),
			Roles:      k.roles,
		}); err != nil {
			t.Fatalf("upsert api key %s: %v", k.id, err)
		}
	}
	guard, err := auth.NewGuard(store, []byte(f17TestSecret))
	if err != nil {
		t.Fatalf("new auth guard: %v", err)
	}
	res := prodruntime.NewTenantResilience(1000, 1000)
	events := prodruntime.NewEventRing()
	return f17.NewHandler(store, guard, res, events), store
}

func doF17Request(handler http.HandlerFunc, method, target, apiKey string, body any, headers map[string]string) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, target, &buf)
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

func TestStoragePartitions_CreateAndBackupChecksum(t *testing.T) {
	h, store := newF17Fixture(t)

	rec := doF17Request(
		h.ServeCreate,
		http.MethodPost,
		"/api/v2/gootrjberg/storage/partitions",
		f17KeyTenantA,
		map[string]any{
			"id":              "part-1",
			"bucket_name":     "signet-archive-prod",
			"time_range":      "2026-12",
			"shard_count":     32,
			"object_prefix":   "tenants/a",
			"storage_class":   "GLACIER",
			"retention_days":  90,
			"backup_schedule": "0 3 * * *",
		},
		map[string]string{"Idempotency-Key": "idem-f17-create-1"},
	)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 Created, got %d: %s", rec.Code, rec.Body.String())
	}

	var created f17.PartitionCatalog
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created partition: %v", err)
	}
	if created.ID != "part-1" || created.TenantID != "tenant-a" || created.FeatureID != f17.FeatureID {
		t.Fatalf("unexpected identity fields: %+v", created)
	}
	if created.Version != 1 {
		t.Fatalf("expected version 1, got %d", created.Version)
	}

	expectedShard := f17.ComputeTenantShard("tenant-a", 32)
	if created.ShardIndex != expectedShard {
		t.Fatalf("expected shard_index %d, got %d", expectedShard, created.ShardIndex)
	}
	expectedKey := f17.BuildPartitionKey(expectedShard, "2026-12")
	if created.PartitionKey != expectedKey {
		t.Fatalf("expected partition_key %q, got %q", expectedKey, created.PartitionKey)
	}
	expectedSHA := f17.ComputeBackupSHA256(created)
	if created.BackupSHA256 == "" || created.BackupSHA256 != expectedSHA {
		t.Fatalf("backup checksum mismatch: got %q, want %q", created.BackupSHA256, expectedSHA)
	}

	replay := doF17Request(
		h.ServeCreate,
		http.MethodPost,
		"/api/v2/gootrjberg/storage/partitions",
		f17KeyTenantA,
		map[string]any{
			"id":              "part-1",
			"bucket_name":     "signet-archive-prod",
			"time_range":      "2026-12",
			"shard_count":     32,
			"object_prefix":   "tenants/a",
			"storage_class":   "GLACIER",
			"retention_days":  90,
			"backup_schedule": "0 3 * * *",
		},
		map[string]string{"Idempotency-Key": "idem-f17-create-1"},
	)
	if replay.Code != http.StatusCreated {
		t.Fatalf("expected replayed 201, got %d: %s", replay.Code, replay.Body.String())
	}
	if replay.Header().Get("X-Idempotent-Replay") != "true" {
		t.Fatalf("expected X-Idempotent-Replay header to be true")
	}

	units, cost := store.TotalUsage(context.Background(), "tenant-a", f17.FeatureID)
	if units != 1 || cost != 100 {
		t.Fatalf("expected 1 unit / 100 cost_micros after create+replay, got %d / %d", units, cost)
	}
}

func TestStoragePartitions_TenantIsolation(t *testing.T) {
	h, _ := newF17Fixture(t)

	rec := doF17Request(
		h.ServeCreate,
		http.MethodPost,
		"/api/v2/gootrjberg/storage/partitions",
		f17KeyTenantA,
		map[string]any{
			"id":          "part-iso-1",
			"bucket_name": "bucket-a",
			"time_range":  "2026-Q4",
		},
		nil,
	)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	getB := doF17Request(
		h.ServeGet,
		http.MethodGet,
		"/api/v2/gootrjberg/storage/partitions/part-iso-1",
		f17KeyTenantB,
		nil,
		nil,
	)
	if getB.Code != http.StatusNotFound {
		t.Fatalf("expected tenant-b GET to return 404, got %d: %s", getB.Code, getB.Body.String())
	}

	listB := doF17Request(
		h.ServeList,
		http.MethodGet,
		"/api/v2/gootrjberg/storage/partitions",
		f17KeyTenantB,
		nil,
		nil,
	)
	if listB.Code != http.StatusOK {
		t.Fatalf("expected tenant-b LIST 200, got %d: %s", listB.Code, listB.Body.String())
	}
	var listResp f17.ListPartitionsResponse
	if err := json.Unmarshal(listB.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal list response: %v", err)
	}
	if listResp.Total != 0 || len(listResp.Items) != 0 {
		t.Fatalf("expected 0 items for tenant-b, got %d", listResp.Total)
	}

	viewerWrite := doF17Request(
		h.ServeCreate,
		http.MethodPost,
		"/api/v2/gootrjberg/storage/partitions",
		f17KeyViewerA,
		map[string]any{
			"bucket_name": "bucket-v",
			"time_range":  "2026-Q4",
		},
		nil,
	)
	if viewerWrite.Code != http.StatusForbidden {
		t.Fatalf("expected viewer POST to return 403, got %d", viewerWrite.Code)
	}

	unauth := doF17Request(h.ServeList, http.MethodGet, "/api/v2/gootrjberg/storage/partitions", "", nil, nil)
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected unauthenticated GET to return 401, got %d", unauth.Code)
	}
}

func TestStoragePartitions_OptimisticLockConflictAndSoftDelete(t *testing.T) {
	h, store := newF17Fixture(t)

	createRec := doF17Request(
		h.ServeCreate,
		http.MethodPost,
		"/api/v2/gootrjberg/storage/partitions",
		f17KeyTenantA,
		map[string]any{
			"id":          "part-lock-1",
			"bucket_name": "bucket-lock",
			"time_range":  "2026-12",
		},
		nil,
	)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}
	var created f17.PartitionCatalog
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created: %v", err)
	}

	updateRec := doF17Request(
		h.ServeUpdate,
		http.MethodPut,
		"/api/v2/gootrjberg/storage/partitions/part-lock-1",
		f17KeyTenantA,
		map[string]any{
			"expected_version": 1,
			"retention_days":   60,
			"storage_class":    "NEARLINE",
		},
		nil,
	)
	if updateRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on valid update, got %d: %s", updateRec.Code, updateRec.Body.String())
	}
	var updated f17.PartitionCatalog
	if err := json.Unmarshal(updateRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 {
		t.Fatalf("expected version 2, got %d", updated.Version)
	}
	if updated.BackupSHA256 == created.BackupSHA256 {
		t.Fatalf("expected backup_sha256 to change after retention/storage_class update")
	}

	staleRec := doF17Request(
		h.ServeUpdate,
		http.MethodPut,
		"/api/v2/gootrjberg/storage/partitions/part-lock-1",
		f17KeyTenantA,
		map[string]any{
			"expected_version": 1,
			"retention_days":   120,
		},
		nil,
	)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 Conflict on stale version, got %d: %s", staleRec.Code, staleRec.Body.String())
	}

	delRec := doF17Request(
		h.ServeDelete,
		http.MethodDelete,
		"/api/v2/gootrjberg/storage/partitions/part-lock-1",
		f17KeyTenantA,
		nil,
		nil,
	)
	if delRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on soft-delete, got %d: %s", delRec.Code, delRec.Body.String())
	}

	getAfterDel := doF17Request(
		h.ServeGet,
		http.MethodGet,
		"/api/v2/gootrjberg/storage/partitions/part-lock-1",
		f17KeyTenantA,
		nil,
		nil,
	)
	if getAfterDel.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after soft-delete, got %d: %s", getAfterDel.Code, getAfterDel.Body.String())
	}

	units, cost := store.TotalUsage(context.Background(), "tenant-a", f17.FeatureID)
	if units != 2 || cost != 150 {
		t.Fatalf("expected immutable usage 2 units / 150 micros after soft-delete, got %d / %d", units, cost)
	}
}
