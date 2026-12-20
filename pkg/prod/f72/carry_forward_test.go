package f72_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f72"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF72Handler(t *testing.T) (*f72.Handler, *db.DurableStore, string, string, string) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f72.json"), nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	guard, err := auth.NewGuard(store, []byte("f72-test-signing-secret-at-least-32-bytes"))
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	opKey, viewerKey, otherKey := "f72-op-a", "f72-view-a", "f72-op-b"
	for _, k := range []db.APIKeyRecord{
		{ID: "k1", TenantID: "tenant-a", ActorID: "op-a", LookupHash: db.HashAPIKey(opKey), Roles: []string{"operator"}},
		{ID: "k2", TenantID: "tenant-a", ActorID: "view-a", LookupHash: db.HashAPIKey(viewerKey), Roles: []string{"viewer"}},
		{ID: "k3", TenantID: "tenant-b", ActorID: "op-b", LookupHash: db.HashAPIKey(otherKey), Roles: []string{"operator"}},
	} {
		if err := store.UpsertAPIKey(context.Background(), k); err != nil {
			t.Fatalf("seed key: %v", err)
		}
	}
	return f72.NewHandler(store, guard, prodruntime.NewTenantResilience(100, 200), prodruntime.NewEventRing()), store, opKey, viewerKey, otherKey
}

func TestCarryForwardExactArithmeticAndQPDF(t *testing.T) {
	h, store, opKey, _, otherKey := setupF72Handler(t)

	body := `{"ledger_title":"Q4 General Ledger","currency":"USD","rows_per_page":2,"rows":[{"description":"Item 1","amount_cents":12500},{"description":"Item 2","amount_cents":4500},{"description":"Item 3","amount_cents":3000}]}`
	req := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/table-carry-forward", bytes.NewBufferString(body))
	req.Header.Set("X-API-Key", opKey)
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var created f72.Record
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !created.QPDFVerified || !created.ExactMatch || created.PageCount != 2 || created.GrandTotalCents != 20000 {
		t.Fatalf("unexpected ledger output: %+v", created)
	}
	if created.Pages[0].CarriedForwardCents != 17000 || !created.Pages[1].ContinuedHeader || created.Pages[1].BroughtForwardCents != 17000 || created.Pages[1].CarriedForwardCents != 20000 {
		t.Fatalf("carry-forward mismatch: %+v", created.Pages)
	}

	// Artifact download 200 with PDF (%PDF-) header and SHA-256
	reqDL := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/table-carry-forward?id="+created.ID+"&download=true", nil)
	reqDL.Header.Set("X-API-Key", opKey)
	recDL := httptest.NewRecorder()
	h.ServeGet(recDL, reqDL, created.ID)
	if recDL.Code != http.StatusOK || recDL.Header().Get("X-Artifact-SHA256") == "" || !bytes.HasPrefix(recDL.Body.Bytes(), []byte("%PDF-")) {
		t.Fatalf("expected 200 ledger PDF artifact with %%PDF- header and X-Artifact-SHA256, got status=%d sha=%q len=%d", recDL.Code, recDL.Header().Get("X-Artifact-SHA256"), recDL.Body.Len())
	}

	// Update rows_per_page=3 -> 1 page
	reqUpd := httptest.NewRequest(http.MethodPut, "/api/v2/gootrjberg/table-carry-forward/update/"+created.ID, strings.NewReader(`{"expected_version":1,"rows_per_page":3}`))
	reqUpd.Header.Set("X-API-Key", opKey)
	recUpd := httptest.NewRecorder()
	h.ServeUpdate(recUpd, reqUpd, created.ID)
	if recUpd.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d", recUpd.Code)
	}

	// Cross-tenant 404
	reqCross := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/table-carry-forward/item/"+created.ID, nil)
	reqCross.Header.Set("X-API-Key", otherKey)
	recCross := httptest.NewRecorder()
	h.ServeGet(recCross, reqCross, created.ID)
	if recCross.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", recCross.Code)
	}

	// Delete + immutable ledger
	before, _ := store.TotalUsage(context.Background(), "tenant-a", f72.FeatureID)
	reqDel := httptest.NewRequest(http.MethodDelete, "/api/v2/gootrjberg/table-carry-forward/delete/"+created.ID, nil)
	reqDel.Header.Set("X-API-Key", opKey)
	recDel := httptest.NewRecorder()
	h.ServeDelete(recDel, reqDel, created.ID)
	if recDel.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", recDel.Code)
	}
	after, _ := store.TotalUsage(context.Background(), "tenant-a", f72.FeatureID)
	if after != before || after < 2 {
		t.Fatalf("usage ledger must remain immutable: before=%d after=%d", before, after)
	}
}
