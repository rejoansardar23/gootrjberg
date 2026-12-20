package f26_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f26"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	testSigningSecret = "test-signing-secret-f26-must-be-at-least-32-bytes"
	keyTenantAOp      = "key-f26-tenant-a-operator"
	keyTenantAViewer  = "key-f26-tenant-a-viewer"
	keyTenantBOp      = "key-f26-tenant-b-operator"
)

func newTestEnv(t *testing.T) (*f26.Handler, *db.DurableStore) {
	t.Helper()
	t.Setenv(auth.SigningSecretEnvVar, testSigningSecret)

	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f26_state.json"), nil)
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
	return f26.NewHandler(store, guard, prodruntime.NewTenantResilience(100, 200), prodruntime.NewEventRing()), store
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

func TestEnvelopeValidationAndMissingSecret(t *testing.T) {
	h, _ := newTestEnv(t)

	// Unauthenticated rejected.
	w := httptest.NewRecorder()
	h.ServeList(w, doJSONReq(http.MethodGet, "/api/v2/gootrjberg/email-edge", "", "", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without api key, got %d", w.Code)
	}

	cases := []struct {
		name string
		req  f26.CreateDeliveryRequest
	}{
		{name: "invalid domain no dot", req: f26.CreateDeliveryRequest{FromDomain: "localhost", Recipient: "u@example.com", Subject: "Hi"}},
		{name: "invalid domain traversal", req: f26.CreateDeliveryRequest{FromDomain: "mail..example.com", Recipient: "u@example.com", Subject: "Hi"}},
		{name: "invalid recipient no at", req: f26.CreateDeliveryRequest{FromDomain: "mail.example.com", Recipient: "invalid", Subject: "Hi"}},
		{name: "empty subject", req: f26.CreateDeliveryRequest{FromDomain: "mail.example.com", Recipient: "u@example.com", Subject: "   "}},
		{name: "invalid mta-sts mode", req: f26.CreateDeliveryRequest{FromDomain: "mail.example.com", Recipient: "u@example.com", Subject: "Hi", MTASTSMode: "none"}},
		{name: "invalid status", req: f26.CreateDeliveryRequest{FromDomain: "mail.example.com", Recipient: "u@example.com", Subject: "Hi", Status: "dropped"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeCreate(rec, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/email-edge", keyTenantAOp, "", tc.req))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s: expected 400, got %d: %s", tc.name, rec.Code, rec.Body.String())
			}
		})
	}

	// Missing signing secret fails closed with 503.
	t.Setenv(auth.SigningSecretEnvVar, "")
	w = httptest.NewRecorder()
	h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/email-edge", keyTenantAOp, "", f26.CreateDeliveryRequest{
		FromDomain: "mail.example.com",
		Recipient:  "alice@example.com",
		Subject:    "Welcome",
	}))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when signing secret unset, got %d: %s", w.Code, w.Body.String())
	}
}

func TestDKIMMetadataIdempotencyUpdateAndDelete(t *testing.T) {
	h, _ := newTestEnv(t)

	payload := f26.CreateDeliveryRequest{
		FromDomain: "notify.acme.test",
		Recipient:  "ops@acme.test",
		Subject:    "Quarterly Statement",
		MTASTSMode: "testing",
	}
	w := httptest.NewRecorder()
	h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/email-edge", keyTenantAOp, "idem-f26-1", payload))
	if w.Code != http.StatusCreated {
		t.Fatalf("create failed: %d %s", w.Code, w.Body.String())
	}
	var rec f26.DeliveryRecord
	if err := json.Unmarshal(w.Body.Bytes(), &rec); err != nil {
		t.Fatalf("decode created: %v", err)
	}
	if rec.DKIMSigHex == "" || len(rec.DKIMSigHex) != 64 {
		t.Fatalf("expected 64-hex DKIM HMAC signature, got %q", rec.DKIMSigHex)
	}
	if !strings.HasPrefix(rec.ReplyPipeToken, "reply_") {
		t.Fatalf("expected reply pipe token prefix reply_, got %q", rec.ReplyPipeToken)
	}
	if rec.MTASTSMode != "testing" || rec.Status != "queued" || rec.Version != 1 {
		t.Fatalf("unexpected delivery metadata: %+v", rec)
	}

	// Verify deterministic HMAC matches runtime helper.
	expectedSig := prodruntime.SignHMACSHA256([]byte(testSigningSecret), []byte("tenant-a|notify.acme.test|ops@acme.test|Quarterly Statement"))
	if rec.DKIMSigHex != expectedSig {
		t.Fatalf("dkim_sig_hex mismatch: got %q want %q", rec.DKIMSigHex, expectedSig)
	}

	// Idempotent replay returns 200 with header.
	w = httptest.NewRecorder()
	h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/email-edge", keyTenantAOp, "idem-f26-1", payload))
	if w.Code != http.StatusOK || w.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected idempotent replay 200, got %d replay=%q", w.Code, w.Header().Get("X-Idempotency-Replayed"))
	}

	// Different body with same Idempotency-Key returns 409.
	badPayload := payload
	badPayload.Subject = "Modified Subject"
	w = httptest.NewRecorder()
	h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/email-edge", keyTenantAOp, "idem-f26-1", badPayload))
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 idempotency conflict, got %d", w.Code)
	}

	// Updating envelope subject re-signs DKIM signature and bumps version to 2.
	w = httptest.NewRecorder()
	h.ServeUpdate(w, doJSONReq(http.MethodPut, "/api/v2/gootrjberg/email-edge/"+rec.ID, keyTenantAOp, "", f26.UpdateDeliveryRequest{
		ExpectedVersion: 1,
		Subject:         "Updated Statement",
		MTASTSMode:      "enforce",
		Status:          "delivered",
	}), rec.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("update failed: %d %s", w.Code, w.Body.String())
	}
	var updated f26.DeliveryRecord
	if err := json.Unmarshal(w.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode updated: %v", err)
	}
	if updated.Version != 2 || updated.Status != "delivered" || updated.MTASTSMode != "enforce" {
		t.Fatalf("unexpected updated record: %+v", updated)
	}
	if updated.DKIMSigHex == rec.DKIMSigHex || updated.ReplyPipeToken == rec.ReplyPipeToken {
		t.Fatalf("expected re-signed DKIM and reply token on envelope change")
	}

	// Stale expected_version returns 409.
	w = httptest.NewRecorder()
	h.ServeUpdate(w, doJSONReq(http.MethodPut, "/api/v2/gootrjberg/email-edge/"+rec.ID, keyTenantAOp, "", f26.UpdateDeliveryRequest{
		ExpectedVersion: 1,
		Status:          "replied",
	}), rec.ID)
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 version conflict, got %d", w.Code)
	}

	// Cross-tenant access denied.
	w = httptest.NewRecorder()
	h.ServeGet(w, doJSONReq(http.MethodGet, "/api/v2/gootrjberg/email-edge/"+rec.ID, keyTenantBOp, "", nil), rec.ID)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant get, got %d", w.Code)
	}

	// Soft-delete removes record from subsequent gets.
	w = httptest.NewRecorder()
	h.ServeDelete(w, doJSONReq(http.MethodDelete, "/api/v2/gootrjberg/email-edge/"+rec.ID, keyTenantAOp, "", nil), rec.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("delete failed: %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	h.ServeGet(w, doJSONReq(http.MethodGet, "/api/v2/gootrjberg/email-edge/"+rec.ID, keyTenantAViewer, "", nil), rec.ID)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", w.Code)
	}
}
