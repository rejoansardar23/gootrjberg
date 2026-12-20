package f29_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f29"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	testSigningSecret = "test-signing-secret-f29-must-be-at-least-32-bytes"
	keyTenantAOp      = "key-f29-tenant-a-operator"
	keyTenantAViewer  = "key-f29-tenant-a-viewer"
	keyTenantBOp      = "key-f29-tenant-b-operator"
)

func newTestEnv(t *testing.T) (*f29.Handler, *db.DurableStore, *prodruntime.TenantResilience) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f29_state.json"), nil)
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
	res := prodruntime.NewTenantResilience(100, 200)
	return f29.NewHandler(store, guard, res, prodruntime.NewEventRing()), store, res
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

func TestTTSValidation(t *testing.T) {
	h, _, _ := newTestEnv(t)

	cases := []struct {
		name string
		req  f29.CreateRequest
	}{
		{name: "empty text", req: f29.CreateRequest{Text: "   ", Locale: "en-US"}},
		{name: "text over 4000 chars", req: f29.CreateRequest{Text: strings.Repeat("a", 4001), Locale: "en-US"}},
		{name: "invalid locale", req: f29.CreateRequest{Text: "hello", Locale: "en/US"}},
		{name: "empty locale", req: f29.CreateRequest{Text: "hello", Locale: ""}},
		{name: "invalid codec", req: f29.CreateRequest{Text: "hello", Locale: "en-US", Codec: "mp3"}},
		{name: "invalid voice command", req: f29.CreateRequest{Text: "hello", Locale: "en-US", VoiceCommand: "drop_db"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/voice-tts", keyTenantAOp, "", tc.req))
			if w.Code != http.StatusBadRequest {
				t.Fatalf("%s: expected 400, got %d: %s", tc.name, w.Code, w.Body.String())
			}
		})
	}
}

func TestDegradedFallbackAndImmutableUsageLedger(t *testing.T) {
	h, store, res := newTestEnv(t)

	// Multilingual text with Hindi danda and English period produces 2 VAD segments.
	w := httptest.NewRecorder()
	h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/voice-tts", keyTenantAOp, "idem-f29-1", f29.CreateRequest{
		Text:         "नमस्ते दुनिया। Report ready.",
		Locale:       "hi-IN",
		Codec:        "pcm_16khz",
		VoiceCommand: "summarize",
	}))
	if w.Code != http.StatusCreated {
		t.Fatalf("create failed: %d %s", w.Code, w.Body.String())
	}
	var streamed f29.Record
	if err := json.Unmarshal(w.Body.Bytes(), &streamed); err != nil {
		t.Fatalf("decode streamed: %v", err)
	}
	if streamed.Status != "streamed" || streamed.DegradedMode || streamed.VADSegments != 2 || len(streamed.ChunkDigests) != 2 {
		t.Fatalf("unexpected streamed record: %+v", streamed)
	}

	// Degraded mode falls back to degraded_text_fallback with empty chunk digests.
	res.SetDegraded("tenant-a", true)
	w = httptest.NewRecorder()
	h.ServeCreate(w, doJSONReq(http.MethodPost, "/api/v2/gootrjberg/voice-tts", keyTenantAOp, "", f29.CreateRequest{
		Text:   "Fallback notice.",
		Locale: "en-US",
	}))
	if w.Code != http.StatusCreated {
		t.Fatalf("degraded create failed: %d %s", w.Code, w.Body.String())
	}
	var deg f29.Record
	if err := json.Unmarshal(w.Body.Bytes(), &deg); err != nil {
		t.Fatalf("decode degraded: %v", err)
	}
	if !deg.DegradedMode || deg.Status != "degraded_text_fallback" || len(deg.ChunkDigests) != 0 {
		t.Fatalf("expected degraded fallback with 0 chunks, got %+v", deg)
	}

	// Immutable usage ledger records 2 + 1 = 3 units (75 micros).
	unitsBefore, costBefore := store.TotalUsage(context.Background(), "tenant-a", f29.FeatureID)
	if unitsBefore != 3 || costBefore != 75 {
		t.Fatalf("expected 3 units / 75 micros, got %d / %d", unitsBefore, costBefore)
	}

	// Optimistic lock update conflict.
	res.SetDegraded("tenant-a", false)
	w = httptest.NewRecorder()
	h.ServeUpdate(w, doJSONReq(http.MethodPut, "/api/v2/gootrjberg/voice-tts/"+streamed.ID, keyTenantAOp, "", f29.UpdateRequest{
		ExpectedVersion: 1,
		Codec:           "wav",
	}), streamed.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("update failed: %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	h.ServeUpdate(w, doJSONReq(http.MethodPut, "/api/v2/gootrjberg/voice-tts/"+streamed.ID, keyTenantAOp, "", f29.UpdateRequest{
		ExpectedVersion: 1,
		Codec:           "opus_24khz",
	}), streamed.ID)
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 optimistic lock conflict, got %d", w.Code)
	}

	// Soft-delete preserves immutable usage ledger entries.
	w = httptest.NewRecorder()
	h.ServeDelete(w, doJSONReq(http.MethodDelete, "/api/v2/gootrjberg/voice-tts/"+streamed.ID, keyTenantAOp, "", nil), streamed.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("delete failed: %d %s", w.Code, w.Body.String())
	}
	unitsAfter, costAfter := store.TotalUsage(context.Background(), "tenant-a", f29.FeatureID)
	if unitsAfter != unitsBefore || costAfter != costBefore {
		t.Fatalf("usage ledger must be immutable on delete: before=(%d,%d) after=(%d,%d)", unitsBefore, costBefore, unitsAfter, costAfter)
	}

	// Tenant isolation on get and events.
	w = httptest.NewRecorder()
	h.ServeGet(w, doJSONReq(http.MethodGet, "/api/v2/gootrjberg/voice-tts/"+deg.ID, keyTenantBOp, "", nil), deg.ID)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant get, got %d", w.Code)
	}
	w = httptest.NewRecorder()
	h.ServeEvents(w, doJSONReq(http.MethodGet, "/api/v2/gootrjberg/voice-tts/"+deg.ID+"/events", keyTenantBOp, "", nil), deg.ID)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant events, got %d", w.Code)
	}
}
