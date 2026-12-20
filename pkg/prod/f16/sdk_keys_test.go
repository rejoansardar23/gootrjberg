package f16_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f16"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

type f16Env struct {
	statePath string
	store     *db.DurableStore
	guard     *auth.Guard
	res       *prodruntime.TenantResilience
	events    *prodruntime.EventRing
	h         *f16.Handler
}

func newF16Env(t *testing.T) f16Env {
	t.Helper()
	statePath := filepath.Join(t.TempDir(), "f16.json")
	store, err := db.OpenDurableStore(statePath, nil)
	if err != nil {
		t.Fatalf("open durable store: %v", err)
	}
	secret := []byte("test-signing-secret-f16-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new auth guard: %v", err)
	}
	res := prodruntime.NewTenantResilience(100, 100)
	events := prodruntime.NewEventRing()
	return f16Env{
		statePath: statePath,
		store:     store,
		guard:     guard,
		res:       res,
		events:    events,
		h:         f16.NewHandler(store, guard, res, events),
	}
}

func seedF16Key(t *testing.T, store *db.DurableStore, id, tenantID, actorID, rawKey string, roles ...string) {
	t.Helper()
	err := store.UpsertAPIKey(context.Background(), db.APIKeyRecord{
		ID:         id,
		TenantID:   tenantID,
		ActorID:    actorID,
		LookupHash: db.HashAPIKey(rawKey),
		Roles:      roles,
		CreatedAt:  time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("upsert api key: %v", err)
	}
}

func postF16Create(t *testing.T, h *f16.Handler, apiKey, idemKey string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/sdk-keys", bytes.NewReader(raw))
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	return rec
}

func TestSDKKeyLifecycleHashStorageAndNoPlaintextExposure(t *testing.T) {
	env := newF16Env(t)
	seedF16Key(t, env.store, "k-admin", "tenant-a", "actor-admin", "raw-admin-key-f16", "sdk_admin")

	// Reject unsupported sdk_target.
	badTargetRec := postF16Create(t, env.h, "raw-admin-key-f16", "", f16.CreateGrantRequest{
		Name:      "bad-sdk",
		SDKTarget: "cobol",
	})
	if badTargetRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 invalid sdk_target, got %d", badTargetRec.Code)
	}

	// Issue a new gRPC SDK API key.
	createRec := postF16Create(t, env.h, "raw-admin-key-f16", "f16-idem-1", f16.CreateGrantRequest{
		Name:      "prod-grpc-client",
		SDKTarget: "grpc",
		Roles:     []string{"viewer"},
		Scopes:    []string{"sdk:read"},
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}
	var created f16.CreateGrantResponse
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created: %v", err)
	}
	if !strings.HasPrefix(created.IssuedKeyOnce, "gtb_") {
		t.Fatalf("expected issued_key_once with gtb_ prefix, got %q", created.IssuedKeyOnce)
	}
	wantHash := db.HashAPIKey(created.IssuedKeyOnce)
	if created.LookupHash != wantHash {
		t.Fatalf("expected lookup_hash %q, got %q", wantHash, created.LookupHash)
	}

	// Disk persistence must store only SHA-256 hash, never plaintext key material.
	diskBytes, err := os.ReadFile(env.statePath)
	if err != nil {
		t.Fatalf("read state file: %v", err)
	}
	diskStr := string(diskBytes)
	if strings.Contains(diskStr, created.IssuedKeyOnce) {
		t.Fatalf("plaintext SDK key leaked into durable state file")
	}
	if !strings.Contains(diskStr, wantHash) {
		t.Fatalf("expected SHA-256 lookup_hash to be stored on disk")
	}

	// Newly issued key authenticates real requests to ServeList and never exposes plaintext.
	listWithIssued := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/sdk-keys", nil)
	listWithIssued.Header.Set("X-API-Key", created.IssuedKeyOnce)
	listRec := httptest.NewRecorder()
	env.h.ServeList(listRec, listRecReq(listWithIssued))
	if listRec.Code != http.StatusOK {
		t.Fatalf("expected 200 list with issued key, got %d: %s", listRec.Code, listRec.Body.String())
	}
	if strings.Contains(listRec.Body.String(), created.IssuedKeyOnce) {
		t.Fatalf("plaintext key leaked in ServeList response")
	}

	// GET response must never expose plaintext key material.
	getReq := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/sdk-keys/"+created.ID, nil)
	getReq.SetPathValue("id", created.ID)
	getReq.Header.Set("X-API-Key", "raw-admin-key-f16")
	getRec := httptest.NewRecorder()
	env.h.ServeGet(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("expected 200 get, got %d", getRec.Code)
	}
	if strings.Contains(getRec.Body.String(), created.IssuedKeyOnce) {
		t.Fatalf("plaintext key leaked in ServeGet response")
	}
}

func listRecReq(r *http.Request) *http.Request {
	return r
}

func TestSDKKeyRotationRevocationAndOptimisticLock(t *testing.T) {
	env := newF16Env(t)
	seedF16Key(t, env.store, "k-a", "tenant-a", "actor-a", "raw-a-f16", "sdk_admin")
	seedF16Key(t, env.store, "k-b", "tenant-b", "actor-b", "raw-b-f16", "sdk_admin")

	// Issue key 1.
	c1 := postF16Create(t, env.h, "raw-a-f16", "", f16.CreateGrantRequest{
		Name:      "ts-client-v1",
		SDKTarget: "typescript",
		Roles:     []string{"viewer"},
	})
	if c1.Code != http.StatusCreated {
		t.Fatalf("expected 201 key1, got %d: %s", c1.Code, c1.Body.String())
	}
	var key1 f16.CreateGrantResponse
	if err := json.Unmarshal(c1.Body.Bytes(), &key1); err != nil {
		t.Fatalf("unmarshal key1: %v", err)
	}

	// Issue rotated key 2.
	c2 := postF16Create(t, env.h, "raw-a-f16", "", f16.CreateGrantRequest{
		Name:      "ts-client-v2",
		SDKTarget: "typescript",
		Roles:     []string{"viewer"},
	})
	if c2.Code != http.StatusCreated {
		t.Fatalf("expected 201 key2, got %d: %s", c2.Code, c2.Body.String())
	}
	var key2 f16.CreateGrantResponse
	if err := json.Unmarshal(c2.Body.Bytes(), &key2); err != nil {
		t.Fatalf("unmarshal key2: %v", err)
	}

	// Tenant B cannot GET tenant A's grant.
	getB := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/sdk-keys/"+key1.ID, nil)
	getB.SetPathValue("id", key1.ID)
	getB.Header.Set("X-API-Key", "raw-b-f16")
	getBRec := httptest.NewRecorder()
	env.h.ServeGet(getBRec, getB)
	if getBRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant get, got %d", getBRec.Code)
	}

	// Optimistic lock mismatch on revoke returns 409.
	revokedStatus := "revoked"
	staleBody, _ := json.Marshal(f16.UpdateGrantRequest{
		Version: 99,
		Status:  &revokedStatus,
	})
	staleReq := httptest.NewRequest(http.MethodPatch, "/api/v2/gootrjberg/sdk-keys/"+key1.ID, bytes.NewReader(staleBody))
	staleReq.SetPathValue("id", key1.ID)
	staleReq.Header.Set("X-API-Key", "raw-a-f16")
	staleRec := httptest.NewRecorder()
	env.h.ServeUpdate(staleRec, staleReq)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 version conflict, got %d: %s", staleRec.Code, staleRec.Body.String())
	}

	// Revoke key 1 with valid version 1.
	revokeBody, _ := json.Marshal(f16.UpdateGrantRequest{
		Version: 1,
		Status:  &revokedStatus,
	})
	revokeReq := httptest.NewRequest(http.MethodPatch, "/api/v2/gootrjberg/sdk-keys/"+key1.ID, bytes.NewReader(revokeBody))
	revokeReq.SetPathValue("id", key1.ID)
	revokeReq.Header.Set("X-API-Key", "raw-a-f16")
	revokeRec := httptest.NewRecorder()
	env.h.ServeUpdate(revokeRec, revokeReq)
	if revokeRec.Code != http.StatusOK {
		t.Fatalf("expected 200 revoke, got %d: %s", revokeRec.Code, revokeRec.Body.String())
	}

	// Revoked key 1 is rejected with 401; rotated key 2 still works with 200.
	useKey1 := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/sdk-keys", nil)
	useKey1.Header.Set("X-API-Key", key1.IssuedKeyOnce)
	useKey1Rec := httptest.NewRecorder()
	env.h.ServeList(useKey1Rec, useKey1)
	if useKey1Rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for revoked key1, got %d", useKey1Rec.Code)
	}

	useKey2 := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/sdk-keys", nil)
	useKey2.Header.Set("X-API-Key", key2.IssuedKeyOnce)
	useKey2Rec := httptest.NewRecorder()
	env.h.ServeList(useKey2Rec, useKey2)
	if useKey2Rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for active rotated key2, got %d", useKey2Rec.Code)
	}

	// Soft-deleting key 2 revokes it and returns 401 on reuse.
	delReq := httptest.NewRequest(http.MethodDelete, "/api/v2/gootrjberg/sdk-keys/"+key2.ID, nil)
	delReq.SetPathValue("id", key2.ID)
	delReq.Header.Set("X-API-Key", "raw-a-f16")
	delRec := httptest.NewRecorder()
	env.h.ServeDelete(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("expected 200 delete key2, got %d: %s", delRec.Code, delRec.Body.String())
	}

	afterDel := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/sdk-keys", nil)
	afterDel.Header.Set("X-API-Key", key2.IssuedKeyOnce)
	afterDelRec := httptest.NewRecorder()
	env.h.ServeList(afterDelRec, afterDel)
	if afterDelRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for deleted key2, got %d", afterDelRec.Code)
	}
}
