package f77_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/engine"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f77"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF77Handler(t *testing.T) (*f77.Handler, *db.DurableStore, string, string) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f77.json"), nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	guard, err := auth.NewGuard(store, []byte("f77-test-signing-secret-at-least-32-bytes"))
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	opKey, otherKey := "f77-op-a", "f77-op-b"
	for _, k := range []db.APIKeyRecord{
		{ID: "k1", TenantID: "tenant-a", ActorID: "op-a", LookupHash: db.HashAPIKey(opKey), Roles: []string{"operator"}},
		{ID: "k2", TenantID: "tenant-b", ActorID: "op-b", LookupHash: db.HashAPIKey(otherKey), Roles: []string{"operator"}},
	} {
		if err := store.UpsertAPIKey(context.Background(), k); err != nil {
			t.Fatalf("seed key: %v", err)
		}
	}
	return f77.NewHandler(store, guard, prodruntime.NewTenantResilience(100, 200), prodruntime.NewEventRing()), store, opKey, otherKey
}

func TestSovereignEInvoiceRegimesAndMalformedXMLRejection(t *testing.T) {
	h, store, opKey, otherKey := setupF77Handler(t)

	for _, regime := range []string{"GST_IRN", "ZATCA", "FATTURAPA", "ZUGFERD"} {
		body := `{"regime":"` + regime + `","invoice_number":"INV-1","seller_tax_id":"TAX-S1","buyer_tax_id":"TAX-B1","total_amount_cents":125000,"currency":"INR","xml_payload":"<Invoice><ID>INV-1</ID></Invoice>"}`
		req := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/sovereign-einvoice", bytes.NewBufferString(body))
		req.Header.Set("X-API-Key", opKey)
		rec := httptest.NewRecorder()
		h.ServeCreate(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("regime %s expected 201, got %d: %s", regime, rec.Code, rec.Body.String())
		}
		var created f77.Record
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !created.QPDFVerified || !created.XMLValid || created.AFRelationship != "/Alternative" || created.QRPayloadBase64 == "" {
			t.Fatalf("unexpected e-invoice record for %s: %+v", regime, created)
		}
		// Download real PDF/A-3b artifact with embedded XML
		reqDL := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/sovereign-einvoice/item/"+created.ID+"?download=true", nil)
		reqDL.Header.Set("X-API-Key", opKey)
		recDL := httptest.NewRecorder()
		h.ServeGet(recDL, reqDL, created.ID)
		if recDL.Code != http.StatusOK {
			t.Fatalf("regime %s expected 200 download, got %d: %s", regime, recDL.Code, recDL.Body.String())
		}
		if ct := recDL.Header().Get("Content-Type"); ct != "application/pdf" {
			t.Fatalf("regime %s expected Content-Type application/pdf, got %q", regime, ct)
		}
		pdfBytes := recDL.Body.Bytes()
		qpdfRes, err := engine.RunQPDFCheck(context.Background(), pdfBytes)
		if err != nil || !qpdfRes.Valid {
			t.Fatalf("regime %s downloaded PDF failed QPDF check: valid=%v err=%v", regime, qpdfRes.Valid, err)
		}
		if created.QPDFEngine != "pure-go-fallback" && !bytes.Contains(pdfBytes, []byte(created.EmbeddedFilename)) {
			t.Fatalf("regime %s expected downloaded PDF to reference embedded filename %q", regime, created.EmbeddedFilename)
		}
		// Cross-tenant 404
		reqCross := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/sovereign-einvoice/item/"+created.ID, nil)
		reqCross.Header.Set("X-API-Key", otherKey)
		recCross := httptest.NewRecorder()
		h.ServeGet(recCross, reqCross, created.ID)
		if recCross.Code != http.StatusNotFound {
			t.Fatalf("expected 404 cross-tenant, got %d", recCross.Code)
		}
	}

	// Malformed XML rejected with 400
	badBody := `{"regime":"ZATCA","invoice_number":"INV-2","seller_tax_id":"S","buyer_tax_id":"B","total_amount_cents":100,"xml_payload":"<Invoice><Broken>"}`
	reqBad := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/sovereign-einvoice", strings.NewReader(badBody))
	reqBad.Header.Set("X-API-Key", opKey)
	recBad := httptest.NewRecorder()
	h.ServeCreate(recBad, reqBad)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for malformed XML, got %d", recBad.Code)
	}

	total, _ := store.TotalUsage(context.Background(), "tenant-a", f77.FeatureID)
	if total != 4 {
		t.Fatalf("expected 4 usage units, got %d", total)
	}
}
