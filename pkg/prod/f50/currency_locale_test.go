package f50_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f50"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF50(t *testing.T) *f50.Handler {
	t.Helper()
	t.Setenv("GOOTRJBERG_PROD_SIGNING_SECRET", "ci-f50-verification-signing-secret-32-bytes-min")
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f50-state.json"), nil)
	if err != nil {
		t.Fatalf("OpenDurableStore: %v", err)
	}
	guard, err := auth.NewGuard(store, []byte("ci-f50-verification-signing-secret-32-bytes-min"))
	if err != nil {
		t.Fatalf("NewGuard: %v", err)
	}
	ctx := context.Background()
	if err := store.UpsertAPIKey(ctx, db.APIKeyRecord{
		ID:         "k-op",
		TenantID:   "tenant-alpha",
		ActorID:    "op-1",
		LookupHash: db.HashAPIKey("alpha-op-key"),
		Roles:      []string{"operator"},
	}); err != nil {
		t.Fatalf("UpsertAPIKey op: %v", err)
	}
	if err := store.UpsertAPIKey(ctx, db.APIKeyRecord{
		ID:         "k-view",
		TenantID:   "tenant-alpha",
		ActorID:    "view-1",
		LookupHash: db.HashAPIKey("alpha-view-key"),
		Roles:      []string{"viewer"},
	}); err != nil {
		t.Fatalf("UpsertAPIKey view: %v", err)
	}
	res := prodruntime.NewTenantResilience(50, 100)
	events := prodruntime.NewEventRing()
	return f50.NewHandler(store, guard, res, events)
}

func doJSON(t *testing.T, method, path, apiKey string, body any) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	return req
}

func TestMultiLocaleFormattingRTLAndPlurals(t *testing.T) {
	h := setupF50(t)

	cases := []struct {
		locale      string
		currency    string
		amountMinor int64
		pluralCount int
		wantPreview string
		wantDir     string
		wantPlural  string
	}{
		{"en-US", "USD", 123456789, 1, "$1,234,567.89", "ltr", "one"},
		{"en-GB", "GBP", 123456789, 2, "£1,234,567.89", "ltr", "other"},
		{"en-IN", "INR", 123456789, 0, "₹12,34,567.89", "ltr", "zero"},
		{"hi-IN", "INR", 123456789, 1, "₹12,34,567.89", "ltr", "one"},
		{"de-DE", "EUR", 129950, 2, "1.299,50 €", "ltr", "other"},
		{"fr-FR", "EUR", 123456789, 1, "1\u00a0234\u00a0567,89 €", "ltr", "one"},
		{"es-ES", "EUR", 129950, 5, "1.299,50 €", "ltr", "other"},
		{"pt-BR", "BRL", 129950, 1, "R$ 1.299,50", "ltr", "one"},
		{"ja-JP", "JPY", 1234567, 3, "¥1,234,567", "ltr", "other"},
		{"zh-CN", "CNY", 123456789, 1, "¥1,234,567.89", "ltr", "other"},
		{"ar-SA", "SAR", 129950, 2, "1,299.50 SAR", "rtl", "two"},
		{"ar-SA", "SAR", 129950, 5, "1,299.50 SAR", "rtl", "few"},
		{"ar-SA", "SAR", 129950, 15, "1,299.50 SAR", "rtl", "many"},
		{"he-IL", "ILS", 129950, 2, "1,299.50 ₪", "rtl", "two"},
		{"he-IL", "ILS", 129950, 20, "1,299.50 ₪", "rtl", "many"},
	}

	for _, tc := range cases {
		req := f50.CreateRequest{
			Locale:       tc.locale,
			CurrencyCode: tc.currency,
			AmountMinor:  tc.amountMinor,
			CLDRVersion:  "46",
			PluralCount:  tc.pluralCount,
		}
		rec := httptest.NewRecorder()
		h.ServeCreate(rec, doJSON(t, http.MethodPost, "/api/v2/gootrjberg/currency-locale", "alpha-op-key", req))
		if rec.Code != http.StatusCreated {
			t.Fatalf("locale=%s count=%d expected 201, got %d body=%s", tc.locale, tc.pluralCount, rec.Code, rec.Body.String())
		}
		var out f50.Record
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal record: %v", err)
		}
		if out.FormattedPreview != tc.wantPreview {
			t.Fatalf("locale=%s preview mismatch: got %q want %q", tc.locale, out.FormattedPreview, tc.wantPreview)
		}
		if out.FormattedAmount != tc.wantPreview {
			t.Fatalf("locale=%s formatted_amount mismatch: got %q want %q", tc.locale, out.FormattedAmount, tc.wantPreview)
		}
		if out.TextDirection != tc.wantDir {
			t.Fatalf("locale=%s dir mismatch: got %q want %q", tc.locale, out.TextDirection, tc.wantDir)
		}
		if out.PluralCategory != tc.wantPlural {
			t.Fatalf("locale=%s count=%d plural mismatch: got %q want %q", tc.locale, tc.pluralCount, out.PluralCategory, tc.wantPlural)
		}
	}
}

func TestCurrencyLocaleAuthAndOptimisticLock(t *testing.T) {
	h := setupF50(t)

	payload := f50.CreateRequest{
		Locale:       "de-DE",
		CurrencyCode: "EUR",
		AmountMinor:  129950,
		CLDRVersion:  "46",
		PluralCount:  2,
	}

	// Unauthenticated -> 401
	unauthRec := httptest.NewRecorder()
	h.ServeCreate(unauthRec, doJSON(t, http.MethodPost, "/api/v2/gootrjberg/currency-locale", "", payload))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauth, got %d", unauthRec.Code)
	}

	// Viewer write -> 403
	viewerRec := httptest.NewRecorder()
	h.ServeCreate(viewerRec, doJSON(t, http.MethodPost, "/api/v2/gootrjberg/currency-locale", "alpha-view-key", payload))
	if viewerRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 viewer write, got %d", viewerRec.Code)
	}

	// Create -> 201
	createRec := httptest.NewRecorder()
	h.ServeCreate(createRec, doJSON(t, http.MethodPost, "/api/v2/gootrjberg/currency-locale", "alpha-op-key", payload))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 created, got %d body=%s", createRec.Code, createRec.Body.String())
	}
	var rec f50.Record
	if err := json.Unmarshal(createRec.Body.Bytes(), &rec); err != nil {
		t.Fatalf("unmarshal record: %v", err)
	}

	// Update to ar-SA -> 200 v2 with rtl + few
	pluralFive := 5
	updPayload := f50.UpdateRequest{
		ExpectedVersion: 1,
		Locale:          "ar-SA",
		CurrencyCode:    "SAR",
		PluralCount:     &pluralFive,
	}
	updRec := httptest.NewRecorder()
	h.ServeUpdate(updRec, doJSON(t, http.MethodPut, "/api/v2/gootrjberg/currency-locale/update/"+rec.ID, "alpha-op-key", updPayload), rec.ID)
	if updRec.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d body=%s", updRec.Code, updRec.Body.String())
	}
	var updated f50.Record
	if err := json.Unmarshal(updRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 || updated.TextDirection != "rtl" || updated.PluralCategory != "few" {
		t.Fatalf("unexpected updated record: version=%d dir=%q plural=%q", updated.Version, updated.TextDirection, updated.PluralCategory)
	}

	// Stale version update -> 409
	staleRec := httptest.NewRecorder()
	h.ServeUpdate(staleRec, doJSON(t, http.MethodPut, "/api/v2/gootrjberg/currency-locale/update/"+rec.ID, "alpha-op-key", updPayload), rec.ID)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 optimistic lock conflict, got %d", staleRec.Code)
	}
}
