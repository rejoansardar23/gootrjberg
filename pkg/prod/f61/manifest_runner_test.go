package f61_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f61"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF61Handler(t *testing.T) (*f61.Handler, *db.DurableStore, string, string, string) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f61.json"), nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	secret := []byte("f61-test-signing-secret-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	opKey, viewerKey, otherKey := "f61-op-a", "f61-view-a", "f61-op-b"
	for _, k := range []db.APIKeyRecord{
		{ID: "k1", TenantID: "tenant-a", ActorID: "op-a", LookupHash: db.HashAPIKey(opKey), Roles: []string{"operator"}},
		{ID: "k2", TenantID: "tenant-a", ActorID: "view-a", LookupHash: db.HashAPIKey(viewerKey), Roles: []string{"viewer"}},
		{ID: "k3", TenantID: "tenant-b", ActorID: "op-b", LookupHash: db.HashAPIKey(otherKey), Roles: []string{"operator"}},
	} {
		if err := store.UpsertAPIKey(context.Background(), k); err != nil {
			t.Fatalf("seed key: %v", err)
		}
	}
	h := f61.NewHandler(store, guard, prodruntime.NewTenantResilience(100, 200), prodruntime.NewEventRing())
	return h, store, opKey, viewerKey, otherKey
}

func TestManifestRunnerDAGSSRFReadOnlyAndLifecycle(t *testing.T) {
	h, store, opKey, viewerKey, otherKey := setupF61Handler(t)

	// SSRF blocked (loopback/metadata IP)
	for _, bad := range []string{"http://example.com/api", "https://127.0.0.1/admin", "https://169.254.169.254/latest/meta-data", "https://localhost/internal"} {
		if err := f61.ValidateSSRFURL(bad); err == nil {
			t.Fatalf("expected SSRF block for %q", bad)
		}
	}
	if err := f61.ValidateSSRFURL("https://api.signet.example/v1/reports"); err != nil {
		t.Fatalf("expected valid public HTTPS URL, got %v", err)
	}

	// Cycle rejected 400
	cycleBody := `{"manifest_name":"cyclic","template_id":"t1","queries":[{"id":"a","kind":"sql","query":"SELECT 1","depends_on":["b"]},{"id":"b","kind":"sql","query":"SELECT 2","depends_on":["a"]}]}`
	reqCycle := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/manifest-runner", strings.NewReader(cycleBody))
	reqCycle.Header.Set("X-API-Key", opKey)
	recCycle := httptest.NewRecorder()
	h.ServeCreate(recCycle, reqCycle)
	if recCycle.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on cycle, got %d", recCycle.Code)
	}

	// Destructive SQL rejected 400
	dropBody := `{"manifest_name":"bad","template_id":"t1","queries":[{"id":"a","kind":"sql","query":"DROP TABLE users"}]}`
	reqDrop := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/manifest-runner", strings.NewReader(dropBody))
	reqDrop.Header.Set("X-API-Key", opKey)
	recDrop := httptest.NewRecorder()
	h.ServeCreate(recDrop, reqDrop)
	if recDrop.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on DROP TABLE, got %d", recDrop.Code)
	}

	// Valid DAG execution 201
	body := `{"manifest_name":"monthly-statements","template_id":"stmt-v2","queries":[{"id":"q_summary","kind":"graphql","query":"query { totalBalance }","depends_on":["q_accounts"],"rows":[{"total":"1200"}]},{"id":"q_accounts","kind":"sql","query":"SELECT id, balance FROM accounts","rows":[{"id":"A1","balance":"1200"}]}]}`
	req := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/manifest-runner", bytes.NewBufferString(body))
	req.Header.Set("X-API-Key", opKey)
	req.Header.Set("Idempotency-Key", "idem-f61-1")
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var created f61.Record
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !created.QPDFVerified || !created.SSRFChecked || len(created.ExecutionOrder) != 2 || created.ExecutionOrder[0] != "q_accounts" || created.ExecutionOrder[1] != "q_summary" {
		t.Fatalf("unexpected manifest run: %+v", created)
	}

	// Cross-tenant 404
	reqCross := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/manifest-runner/item/"+created.ID, nil)
	reqCross.Header.Set("X-API-Key", otherKey)
	recCross := httptest.NewRecorder()
	h.ServeGet(recCross, reqCross, created.ID)
	if recCross.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", recCross.Code)
	}

	// SSE 200
	reqSSE := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/manifest-runner/events/"+created.ID, nil)
	reqSSE.Header.Set("X-API-Key", viewerKey)
	recSSE := httptest.NewRecorder()
	h.ServeEvents(recSSE, reqSSE, created.ID)
	if recSSE.Code != http.StatusOK || !strings.Contains(recSSE.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("expected 200 SSE, got %d", recSSE.Code)
	}

	// Delete 200 + immutable usage ledger
	before, _ := store.TotalUsage(context.Background(), "tenant-a", f61.FeatureID)
	reqDel := httptest.NewRequest(http.MethodDelete, "/api/v2/gootrjberg/manifest-runner/delete/"+created.ID, nil)
	reqDel.Header.Set("X-API-Key", opKey)
	recDel := httptest.NewRecorder()
	h.ServeDelete(recDel, reqDel, created.ID)
	if recDel.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", recDel.Code)
	}
	after, _ := store.TotalUsage(context.Background(), "tenant-a", f61.FeatureID)
	if after != before || after < 2 {
		t.Fatalf("usage ledger must remain immutable: before=%d after=%d", before, after)
	}
}
