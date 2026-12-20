package f27_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f27"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	testSigningSecret = "test-signing-secret-f27-must-be-at-least-32-bytes"
	keyTenantAOp      = "key-f27-tenant-a-operator"
	keyTenantAViewer  = "key-f27-tenant-a-viewer"
	keyTenantBOp      = "key-f27-tenant-b-operator"
)

func newTestEnv(t *testing.T) (*f27.Handler, *db.DurableStore) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f27_state.json"), nil)
	if err != nil {
		t.Fatalf("open durable store: %v", err)
	}
	ctx := context.Background()
	keys := []struct {
		id     string
		tenant string
		actor  string
		raw    string
		roles  []string
	}{
		{id: "k1", tenant: "tenant-a", actor: "actor-a-op", raw: keyTenantAOp, roles: []string{"operator"}},
		{id: "k2", tenant: "tenant-a", actor: "actor-a-vw", raw: keyTenantAViewer, roles: []string{"viewer"}},
		{id: "k3", tenant: "tenant-b", actor: "actor-b-op", raw: keyTenantBOp, roles: []string{"operator"}},
	}
	for _, k := range keys {
		if err := store.UpsertAPIKey(ctx, db.APIKeyRecord{
			ID:         k.id,
			TenantID:   k.tenant,
			ActorID:    k.actor,
			LookupHash: db.HashAPIKey(k.raw),
			Roles:      k.roles,
		}); err != nil {
			t.Fatalf("upsert api key %s: %v", k.id, err)
		}
	}
	guard, err := auth.NewGuard(store, []byte(testSigningSecret))
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	return f27.NewHandler(store, guard, prodruntime.NewTenantResilience(100, 200), prodruntime.NewEventRing()), store
}

func doJSONReq(method, target, apiKey, idemKey string, body any) *http.Request {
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

func TestSCIMProtocolsHashChainAndValidation(t *testing.T) {
	h, store := newTestEnv(t)

	// Invalid protocol, group, relation, and empty members must return 400.
	badCases := []f27.CreateSCIMSyncRequest{
		{Protocol: "ldap", SCIMGroup: "eng", ReBACRelation: "viewer", Members: []string{"a@ex.com"}},
		{Protocol: "saml", SCIMGroup: "../admin", ReBACRelation: "viewer", Members: []string{"a@ex.com"}},
		{Protocol: "oidc", SCIMGroup: "eng", ReBACRelation: "superadmin", Members: []string{"a@ex.com"}},
		{Protocol: "scim", SCIMGroup: "eng", ReBACRelation: "operator", Members: []string{"  "}},
	}
	for i, tc := range badCases {
		w := httptest.NewRecorder()
		h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/sso-scim", keyTenantAOp, "", tc))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("case %d: expected 400, got %d: %s", i, w.Code, w.Body.String())
		}
	}

	// First SAML record starts hash chain at "genesis" and normalizes members.
	w := httptest.NewRecorder()
	h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/sso-scim", keyTenantAOp, "idem-f27-1", f27.CreateSCIMSyncRequest{
		Protocol:      "saml",
		SCIMGroup:     "sec-ops",
		ReBACRelation: "auditor",
		Members:       []string{"Bob@Ex.com", "alice@ex.com", "bob@ex.com"},
	}))
	if w.Code != http.StatusCreated {
		t.Fatalf("create saml failed: %d %s", w.Code, w.Body.String())
	}
	var first f27.SCIMSyncRecord
	if err := json.Unmarshal(w.Body.Bytes(), &first); err != nil {
		t.Fatalf("decode first: %v", err)
	}
	if first.PrevHash != "genesis" || len(first.EntryHash) != 64 {
		t.Fatalf("expected genesis prev_hash and 64-hex entry_hash, got prev=%q hash=%q", first.PrevHash, first.EntryHash)
	}
	if len(first.Members) != 2 || first.Members[0] != "alice@ex.com" || first.Members[1] != "bob@ex.com" {
		t.Fatalf("expected sorted deduplicated members, got %v", first.Members)
	}
	if len(first.Tuples) != 2 || first.Tuples[0].Object != "tenant:tenant-a" {
		t.Fatalf("unexpected ReBAC tuples: %+v", first.Tuples)
	}

	// Second OIDC record chains off the first entry hash.
	w = httptest.NewRecorder()
	h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/sso-scim", keyTenantAOp, "", f27.CreateSCIMSyncRequest{
		Protocol:      "oidc",
		SCIMGroup:     "platform",
		ReBACRelation: "operator",
		TargetObject:  "cluster:prod",
		Members:       []string{"carol@ex.com"},
	}))
	if w.Code != http.StatusCreated {
		t.Fatalf("create oidc failed: %d %s", w.Code, w.Body.String())
	}
	var second f27.SCIMSyncRecord
	if err := json.Unmarshal(w.Body.Bytes(), &second); err != nil {
		t.Fatalf("decode second: %v", err)
	}
	if second.PrevHash != first.EntryHash {
		t.Fatalf("broken hash chain: second.prev_hash=%q != first.entry_hash=%q", second.PrevHash, first.EntryHash)
	}
	if second.Tuples[0].Object != "cluster:prod" {
		t.Fatalf("expected custom target object, got %+v", second.Tuples[0])
	}

	// Updating advances prev_hash to previous entry_hash and enforces optimistic locking.
	w = httptest.NewRecorder()
	h.ServeUpdate(w, doJSONReq(http.MethodPut, "/api/v2/gootrjberg/sso-scim/"+first.ID, keyTenantAOp, "", f27.UpdateSCIMSyncRequest{
		ExpectedVersion: 1,
		ReBACRelation:   "owner",
		Members:         []string{"alice@ex.com", "dave@ex.com"},
	}), first.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("update failed: %d %s", w.Code, w.Body.String())
	}
	var updated f27.SCIMSyncRecord
	if err := json.Unmarshal(w.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode updated: %v", err)
	}
	if updated.Version != 2 || updated.PrevHash != first.EntryHash || updated.EntryHash == first.EntryHash {
		t.Fatalf("expected advanced hash chain at v2, got %+v", updated)
	}

	// Stale update returns 409.
	w = httptest.NewRecorder()
	h.ServeUpdate(w, doJSONReq(http.MethodPut, "/api/v2/gootrjberg/sso-scim/"+first.ID, keyTenantAOp, "", f27.UpdateSCIMSyncRequest{
		ExpectedVersion: 1,
		ReBACRelation:   "viewer",
	}), first.ID)
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 version conflict, got %d", w.Code)
	}

	// SSE events endpoint streams CloudEvents v1.0 for authorized viewer.
	w = httptest.NewRecorder()
	h.ServeEvents(w, doJSONReq(http.MethodGet, "/api/v2/gootrjberg/sso-scim/"+first.ID+"/events", keyTenantAViewer, "", nil), first.ID)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), f27.EventType) {
		t.Fatalf("expected SSE stream with event type, got %d: %s", w.Code, w.Body.String())
	}

	// Soft-delete does not refund immutable usage ledger.
	unitsBefore, costBefore := store.TotalUsage(context.Background(), "tenant-a", f27.FeatureID)
	if unitsBefore != 3 || costBefore != 120 {
		t.Fatalf("expected 3 units / 120 micros before delete, got %d / %d", unitsBefore, costBefore)
	}
	w = httptest.NewRecorder()
	h.ServeDelete(w, doJSONReq(http.MethodDelete, "/api/v2/gootrjberg/sso-scim/"+first.ID, keyTenantAOp, "", nil), first.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("delete failed: %d %s", w.Code, w.Body.String())
	}
	unitsAfter, costAfter := store.TotalUsage(context.Background(), "tenant-a", f27.FeatureID)
	if unitsAfter != unitsBefore || costAfter != costBefore {
		t.Fatalf("usage ledger mutated on delete: before=(%d,%d) after=(%d,%d)", unitsBefore, costBefore, unitsAfter, costAfter)
	}
}

func TestTenantIsolation(t *testing.T) {
	h, _ := newTestEnv(t)

	w := httptest.NewRecorder()
	h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/sso-scim", keyTenantAOp, "", f27.CreateSCIMSyncRequest{
		Protocol:      "scim",
		SCIMGroup:     "finance",
		ReBACRelation: "viewer",
		Members:       []string{"fin@ex.com"},
	}))
	if w.Code != http.StatusCreated {
		t.Fatalf("create failed: %d %s", w.Code, w.Body.String())
	}
	var rec f27.SCIMSyncRecord
	if err := json.Unmarshal(w.Body.Bytes(), &rec); err != nil {
		t.Fatalf("decode: %v", err)
	}

	// Tenant B cannot get, update, delete, or stream Tenant A's record.
	w = httptest.NewRecorder()
	h.ServeGet(w, doJSONReq(http.MethodGet, "/api/v2/gootrjberg/sso-scim/"+rec.ID, keyTenantBOp, "", nil), rec.ID)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant get, got %d", w.Code)
	}
	w = httptest.NewRecorder()
	h.ServeUpdate(w, doJSONReq(http.MethodPut, "/api/v2/gootrjberg/sso-scim/"+rec.ID, keyTenantBOp, "", f27.UpdateSCIMSyncRequest{
		ExpectedVersion: 1,
		ReBACRelation:   "owner",
	}), rec.ID)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant update, got %d", w.Code)
	}
	w = httptest.NewRecorder()
	h.ServeDelete(w, doJSONReq(http.MethodDelete, "/api/v2/gootrjberg/sso-scim/"+rec.ID, keyTenantBOp, "", nil), rec.ID)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant delete, got %d", w.Code)
	}
	w = httptest.NewRecorder()
	h.ServeEvents(w, doJSONReq(http.MethodGet, "/api/v2/gootrjberg/sso-scim/"+rec.ID+"/events", keyTenantBOp, "", nil), rec.ID)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant events, got %d", w.Code)
	}
	w = httptest.NewRecorder()
	h.ServeList(w, doJSONReq(http.MethodGet, "/api/v2/gootrjberg/sso-scim", keyTenantBOp, "", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("tenant-b list failed: %d", w.Code)
	}
	var listResp struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if listResp.Count != 0 {
		t.Fatalf("expected 0 items for tenant-b, got %d", listResp.Count)
	}
}
