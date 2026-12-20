package f78_test

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f78"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF78Handler(t *testing.T) (*f78.Handler, *db.DurableStore, string, string) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f78.json"), nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	guard, err := auth.NewGuard(store, []byte("f78-test-signing-secret-at-least-32-bytes"))
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	opKey, otherKey := "f78-op-a", "f78-op-b"
	for _, k := range []db.APIKeyRecord{
		{ID: "k1", TenantID: "tenant-a", ActorID: "op-a", LookupHash: db.HashAPIKey(opKey), Roles: []string{"operator"}},
		{ID: "k2", TenantID: "tenant-b", ActorID: "op-b", LookupHash: db.HashAPIKey(otherKey), Roles: []string{"operator"}},
	} {
		if err := store.UpsertAPIKey(context.Background(), k); err != nil {
			t.Fatalf("seed key: %v", err)
		}
	}
	return f78.NewHandler(store, guard, prodruntime.NewTenantResilience(100, 200), prodruntime.NewEventRing()), store, opKey, otherKey
}

func TestSignReadyBBoxCoordinateParityAndQPDF(t *testing.T) {
	h, store, opKey, otherKey := setupF78Handler(t)

	// 96px -> 72pt; 192px -> 144pt; width 240px -> 180pt; height 64px -> 48pt.
	// On LETTER (height 792pt): ury = 792 - 144 = 648; lly = 792 - 192 = 600.
	body := `{"document_title":"MSA Contract","page_size":"LETTER","fields":[{"field_name":"sig_ceo","field_type":"SIGNATURE","page":1,"x_px":96,"y_px":192,"width_px":240,"height_px":64}]}`
	req := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/sign-ready-acroform", bytes.NewBufferString(body))
	req.Header.Set("X-API-Key", opKey)
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var created f78.Record
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !created.QPDFVerified || len(created.FieldAnchors) != 1 {
		t.Fatalf("unexpected record: %+v", created)
	}
	bbox := created.FieldAnchors[0].BBoxPt
	if math.Abs(bbox[0]-72) > 0.01 || math.Abs(bbox[1]-600) > 0.01 || math.Abs(bbox[2]-252) > 0.01 || math.Abs(bbox[3]-648) > 0.01 {
		t.Fatalf("expected exact bbox [72, 600, 252, 648], got %v", bbox)
	}

	// Download real sign-ready PDF artifact
	reqDL := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/sign-ready-acroform/item/"+created.ID+"?download=true", nil)
	reqDL.Header.Set("X-API-Key", opKey)
	recDL := httptest.NewRecorder()
	h.ServeGet(recDL, reqDL, created.ID)
	if recDL.Code != http.StatusOK {
		t.Fatalf("expected 200 download, got %d: %s", recDL.Code, recDL.Body.String())
	}
	if ct := recDL.Header().Get("Content-Type"); ct != "application/pdf" {
		t.Fatalf("expected Content-Type application/pdf, got %q", ct)
	}
	pdfBytes := recDL.Body.Bytes()
	if !bytes.HasPrefix(pdfBytes, []byte("%PDF-")) {
		t.Fatalf("downloaded artifact is not a valid PDF")
	}
	if !bytes.Contains(pdfBytes, []byte("/AcroForm")) || !bytes.Contains(pdfBytes, []byte("/Subtype /Widget")) {
		t.Fatalf("expected downloaded PDF to contain /AcroForm and /Subtype /Widget")
	}
	if !bytes.Contains(pdfBytes, []byte("/SigFlags 3")) {
		t.Fatalf("expected downloaded PDF with SIGNATURE field to contain /SigFlags 3")
	}

	// Cross-tenant 404
	reqCross := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/sign-ready-acroform/item/"+created.ID, nil)
	reqCross.Header.Set("X-API-Key", otherKey)
	recCross := httptest.NewRecorder()
	h.ServeGet(recCross, reqCross, created.ID)
	if recCross.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", recCross.Code)
	}

	// Delete + immutable usage ledger
	before, _ := store.TotalUsage(context.Background(), "tenant-a", f78.FeatureID)
	reqDel := httptest.NewRequest(http.MethodDelete, "/api/v2/gootrjberg/sign-ready-acroform/delete/"+created.ID, nil)
	reqDel.Header.Set("X-API-Key", opKey)
	recDel := httptest.NewRecorder()
	h.ServeDelete(recDel, reqDel, created.ID)
	if recDel.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", recDel.Code)
	}
	after, _ := store.TotalUsage(context.Background(), "tenant-a", f78.FeatureID)
	if after != before || after < 1 {
		t.Fatalf("usage ledger must remain immutable: before=%d after=%d", before, after)
	}
}
