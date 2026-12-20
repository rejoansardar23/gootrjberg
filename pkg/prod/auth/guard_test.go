package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
)

const testSigningSecret = "unit-test-gootrjberg-signing-secret-at-least-32-bytes"

func newTestGuard(t *testing.T) (*Guard, *db.DurableStore) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "prod.json"), nil)
	if err != nil {
		t.Fatalf("open durable store: %v", err)
	}
	guard, err := NewGuard(store, []byte(testSigningSecret))
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	return guard, store
}

func TestGuardRejectsSpoofedHeadersOnly(t *testing.T) {
	guard, _ := newTestGuard(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/rebac", nil)
	req.Header.Set("X-Tenant-ID", "tenant-a")
	req.Header.Set("X-Actor-ID", "attacker")
	req.Header.Set("X-Actor-Roles", "admin")
	req.Header.Set("X-Actor-Permissions", "*")

	_, gErr := guard.Authenticate(context.Background(), req, "admin")
	if gErr == nil || gErr.StatusCode != http.StatusUnauthorized || gErr.Code != "UNAUTHENTICATED" {
		t.Fatalf("expected 401 UNAUTHENTICATED, got %+v", gErr)
	}

	rec := httptest.NewRecorder()
	WriteGuardError(rec, gErr)
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", got)
	}
}

func TestGuardAPIKeyLookupTenantMismatchAndRoleEnforcement(t *testing.T) {
	guard, store := newTestGuard(t)
	rawKey := "gtb_live_key_alpha_999"
	if err := store.UpsertAPIKey(context.Background(), db.APIKeyRecord{
		ID:         "k1",
		TenantID:   "tenant-a",
		ActorID:    "user-1",
		LookupHash: db.HashAPIKey(rawKey),
		Roles:      []string{"viewer"},
	}); err != nil {
		t.Fatalf("upsert api key: %v", err)
	}

	// Positive: valid key + matching role
	reqOK := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/rebac", nil)
	reqOK.Header.Set("X-API-Key", rawKey)
	p, gErr := guard.Authenticate(context.Background(), reqOK, "viewer")
	if gErr != nil || p.TenantID != "tenant-a" || p.ActorID != "user-1" {
		t.Fatalf("expected authenticated tenant-a, got p=%+v err=%+v", p, gErr)
	}

	// Negative: insufficient role -> 403 FORBIDDEN_ROLE
	_, gErr = guard.Authenticate(context.Background(), reqOK, "operator")
	if gErr == nil || gErr.StatusCode != http.StatusForbidden || gErr.Code != "FORBIDDEN_ROLE" {
		t.Fatalf("expected 403 FORBIDDEN_ROLE, got %+v", gErr)
	}

	// Negative: X-Tenant-ID mismatch -> 403 TENANT_HEADER_MISMATCH
	reqMismatch := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/rebac", nil)
	reqMismatch.Header.Set("X-API-Key", rawKey)
	reqMismatch.Header.Set("X-Tenant-ID", "tenant-b")
	_, gErr = guard.Authenticate(context.Background(), reqMismatch, "viewer")
	if gErr == nil || gErr.StatusCode != http.StatusForbidden || gErr.Code != "TENANT_HEADER_MISMATCH" {
		t.Fatalf("expected 403 TENANT_HEADER_MISMATCH, got %+v", gErr)
	}

	// Negative: EnforceTenantMatch -> 403 TENANT_MISMATCH
	if tmErr := EnforceTenantMatch(p, "tenant-b"); tmErr == nil || tmErr.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 TENANT_MISMATCH, got %+v", tmErr)
	}
}

func TestGuardBearerTokenSignatureAndEmptyRolesFailClosed(t *testing.T) {
	guard, _ := newTestGuard(t)

	tok, err := SignBearerToken([]byte(testSigningSecret), Principal{
		TenantID: "tenant-x",
		ActorID:  "svc-1",
		Roles:    []string{"operator"},
	}, time.Minute)
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/ai-router", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	p, gErr := guard.Authenticate(context.Background(), req, "operator")
	if gErr != nil || p.TenantID != "tenant-x" {
		t.Fatalf("expected valid bearer principal, got p=%+v err=%+v", p, gErr)
	}

	// Tampered signature -> 401
	reqTampered := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/ai-router", nil)
	reqTampered.Header.Set("Authorization", "Bearer "+tok+"tampered")
	_, gErr = guard.Authenticate(context.Background(), reqTampered, "operator")
	if gErr == nil || gErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on tampered token, got %+v", gErr)
	}

	// Empty roles -> 403 FORBIDDEN_ROLE
	emptyTok, err := SignBearerToken([]byte(testSigningSecret), Principal{
		TenantID: "tenant-x",
		ActorID:  "svc-2",
		Roles:    nil,
	}, time.Minute)
	if err != nil {
		t.Fatalf("sign empty-role token: %v", err)
	}
	reqEmpty := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/ai-router", nil)
	reqEmpty.Header.Set("Authorization", "Bearer "+emptyTok)
	_, gErr = guard.Authenticate(context.Background(), reqEmpty)
	if gErr == nil || gErr.StatusCode != http.StatusForbidden || gErr.Code != "FORBIDDEN_ROLE" {
		t.Fatalf("expected 403 FORBIDDEN_ROLE on empty roles, got %+v", gErr)
	}
}
