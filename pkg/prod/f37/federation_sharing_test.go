package f37_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f37"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const testSigningSecretF37 = "f37-test-signing-secret-must-be-at-least-32-bytes"

type testEnvF37 struct {
	handler *f37.Handler
	store   *db.DurableStore
	res     *prodruntime.TenantResilience
	events  *prodruntime.EventRing
	keyA    string
	keyAVw  string
	keyB    string
}

func newTestEnvF37(t *testing.T) *testEnvF37 {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f37_state.json"), nil)
	if err != nil {
		t.Fatalf("OpenDurableStore: %v", err)
	}
	guard, err := auth.NewGuard(store, []byte(testSigningSecretF37))
	if err != nil {
		t.Fatalf("NewGuard: %v", err)
	}
	res := prodruntime.NewTenantResilience(50, 100)
	events := prodruntime.NewEventRing()

	ctx := context.Background()
	keyA := "f37-key-tenant-a-operator"
	keyAVw := "f37-key-tenant-a-viewer"
	keyB := "f37-key-tenant-b-operator"
	now := time.Now().UTC()

	for _, k := range []db.APIKeyRecord{
		{ID: "k-a-op", TenantID: "tenant-a", ActorID: "actor-a", LookupHash: db.HashAPIKey(keyA), Roles: []string{"operator"}, CreatedAt: now},
		{ID: "k-a-vw", TenantID: "tenant-a", ActorID: "viewer-a", LookupHash: db.HashAPIKey(keyAVw), Roles: []string{"viewer"}, CreatedAt: now},
		{ID: "k-b-op", TenantID: "tenant-b", ActorID: "actor-b", LookupHash: db.HashAPIKey(keyB), Roles: []string{"operator"}, CreatedAt: now},
	} {
		if err := store.UpsertAPIKey(ctx, k); err != nil {
			t.Fatalf("UpsertAPIKey %s: %v", k.ID, err)
		}
	}

	return &testEnvF37{
		handler: f37.NewHandler(store, guard, res, events),
		store:   store,
		res:     res,
		events:  events,
		keyA:    keyA,
		keyAVw:  keyAVw,
		keyB:    keyB,
	}
}

func doJSONF37(method, target, apiKey, idemKey string, body any) *http.Request {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, target, &buf)
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	return req
}

func TestFederationSharingGrantsExpirationAndRevocation(t *testing.T) {
	env := newTestEnvF37(t)

	// Create grant with default TTL (0 -> 3600s).
	before := time.Now().UTC()
	createRec := httptest.NewRecorder()
	env.handler.ServeCreate(createRec, doJSONF37(http.MethodPost, "/api/v2/gootrjberg/federation-sharing", env.keyA, "idem-fed-1", map[string]any{
		"partner_org_id":  "org-partner-eu",
		"dataset_ref":     "ds://contracts/2026-q4",
		"negotiated_caps": []string{"read:manifest", "verify:signature", "read:manifest"},
		"ttl_seconds":     0,
	}))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}

	var rec f37.Record
	if err := json.Unmarshal(createRec.Body.Bytes(), &rec); err != nil {
		t.Fatalf("unmarshal record: %v", err)
	}
	if rec.TTLSeconds != 3600 {
		t.Fatalf("expected default ttl_seconds 3600, got %d", rec.TTLSeconds)
	}
	if rec.ExpiresAt.Before(before.Add(3590 * time.Second)) {
		t.Fatalf("unexpected expires_at: %v", rec.ExpiresAt)
	}
	if strings.Join(rec.EffectiveCaps, ",") != "read:manifest,verify:signature" {
		t.Fatalf("expected normalized sorted effective_caps, got %v", rec.EffectiveCaps)
	}
	if len(rec.HandshakeSHA256) != 64 || len(rec.FederationTokenHMAC) != 64 {
		t.Fatalf("expected 64-char handshake digest and HMAC, got %d / %d", len(rec.HandshakeSHA256), len(rec.FederationTokenHMAC))
	}

	// Update TTL and narrow negotiated capabilities.
	updRec := httptest.NewRecorder()
	env.handler.ServeUpdate(updRec, doJSONF37(http.MethodPut, "/api/v2/gootrjberg/federation-sharing/"+rec.ID, env.keyA, "", map[string]any{
		"expected_version": 1,
		"negotiated_caps":  []string{"read:artifact"},
		"ttl_seconds":      120,
	}), rec.ID)
	if updRec.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d: %s", updRec.Code, updRec.Body.String())
	}
	var updated f37.Record
	if err := json.Unmarshal(updRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 || updated.TTLSeconds != 120 || strings.Join(updated.EffectiveCaps, ",") != "read:artifact" {
		t.Fatalf("unexpected updated grant: ver=%d ttl=%d caps=%v", updated.Version, updated.TTLSeconds, updated.EffectiveCaps)
	}

	// Stale expected_version returns 409 VERSION_CONFLICT.
	staleRec := httptest.NewRecorder()
	env.handler.ServeUpdate(staleRec, doJSONF37(http.MethodPut, "/api/v2/gootrjberg/federation-sharing/"+rec.ID, env.keyA, "", map[string]any{
		"expected_version": 1,
		"ttl_seconds":      300,
	}), rec.ID)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 conflict, got %d: %s", staleRec.Code, staleRec.Body.String())
	}

	// Revocation via soft-delete hides the grant from GET, UPDATE, and DELETE.
	delRec := httptest.NewRecorder()
	env.handler.ServeDelete(delRec, doJSONF37(http.MethodDelete, "/api/v2/gootrjberg/federation-sharing/"+rec.ID, env.keyA, "", nil), rec.ID)
	if delRec.Code != http.StatusOK {
		t.Fatalf("expected 200 revoke/delete, got %d", delRec.Code)
	}
	getAfter := httptest.NewRecorder()
	env.handler.ServeGet(getAfter, doJSONF37(http.MethodGet, "/api/v2/gootrjberg/federation-sharing/"+rec.ID, env.keyA, "", nil), rec.ID)
	if getAfter.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after revoke/delete, got %d", getAfter.Code)
	}
	delAgain := httptest.NewRecorder()
	env.handler.ServeDelete(delAgain, doJSONF37(http.MethodDelete, "/api/v2/gootrjberg/federation-sharing/"+rec.ID, env.keyA, "", nil), rec.ID)
	if delAgain.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on double delete, got %d", delAgain.Code)
	}
}

func TestFederationSharingValidationDegradedAndIsolation(t *testing.T) {
	env := newTestEnvF37(t)

	cases := []struct {
		name string
		body map[string]any
	}{
		{"empty partner_org_id", map[string]any{"partner_org_id": "", "dataset_ref": "ds://a", "negotiated_caps": []string{"read:manifest"}, "ttl_seconds": 120}},
		{"self federation forbidden", map[string]any{"partner_org_id": "tenant-a", "dataset_ref": "ds://a", "negotiated_caps": []string{"read:manifest"}, "ttl_seconds": 120}},
		{"empty dataset_ref", map[string]any{"partner_org_id": "org-b", "dataset_ref": " ", "negotiated_caps": []string{"read:manifest"}, "ttl_seconds": 120}},
		{"empty caps", map[string]any{"partner_org_id": "org-b", "dataset_ref": "ds://a", "negotiated_caps": []string{}, "ttl_seconds": 120}},
		{"disallowed cap", map[string]any{"partner_org_id": "org-b", "dataset_ref": "ds://a", "negotiated_caps": []string{"admin:write"}, "ttl_seconds": 120}},
		{"ttl below min", map[string]any{"partner_org_id": "org-b", "dataset_ref": "ds://a", "negotiated_caps": []string{"read:manifest"}, "ttl_seconds": 30}},
		{"ttl above max", map[string]any{"partner_org_id": "org-b", "dataset_ref": "ds://a", "negotiated_caps": []string{"read:manifest"}, "ttl_seconds": 90000}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			env.handler.ServeCreate(rec, doJSONF37(http.MethodPost, "/api/v2/gootrjberg/federation-sharing", env.keyA, "", tc.body))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s: expected 400, got %d: %s", tc.name, rec.Code, rec.Body.String())
			}
		})
	}

	// Degraded mode restricts effective_caps to ["verify:signature"].
	env.res.SetDegraded("tenant-a", true)
	degRec := httptest.NewRecorder()
	env.handler.ServeCreate(degRec, doJSONF37(http.MethodPost, "/api/v2/gootrjberg/federation-sharing", env.keyA, "", map[string]any{
		"partner_org_id":  "org-c",
		"dataset_ref":     "ds://audit",
		"negotiated_caps": []string{"read:manifest", "read:artifact", "subscribe:events"},
		"ttl_seconds":     600,
	}))
	if degRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 degraded create, got %d", degRec.Code)
	}
	var deg f37.Record
	if err := json.Unmarshal(degRec.Body.Bytes(), &deg); err != nil {
		t.Fatalf("unmarshal degraded: %v", err)
	}
	if !deg.DegradedMode || strings.Join(deg.EffectiveCaps, ",") != "verify:signature" {
		t.Fatalf("expected degraded caps [verify:signature], got degraded=%v caps=%v", deg.DegradedMode, deg.EffectiveCaps)
	}

	// Cross-tenant GET returns 404; unauth 401; viewer create 403.
	cross := httptest.NewRecorder()
	env.handler.ServeGet(cross, doJSONF37(http.MethodGet, "/api/v2/gootrjberg/federation-sharing/"+deg.ID, env.keyB, "", nil), deg.ID)
	if cross.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant GET, got %d", cross.Code)
	}
	unauth := httptest.NewRecorder()
	env.handler.ServeList(unauth, doJSONF37(http.MethodGet, "/api/v2/gootrjberg/federation-sharing", "", "", nil))
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", unauth.Code)
	}
	viewer := httptest.NewRecorder()
	env.handler.ServeCreate(viewer, doJSONF37(http.MethodPost, "/api/v2/gootrjberg/federation-sharing", env.keyAVw, "", map[string]any{}))
	if viewer.Code != http.StatusForbidden {
		t.Fatalf("expected 403 viewer create, got %d", viewer.Code)
	}
}
