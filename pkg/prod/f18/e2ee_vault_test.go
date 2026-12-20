package f18_test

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
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f18"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func TestF18AES256GCMEncryptionAndZeroPlaintextExposure(t *testing.T) {
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f18.json"), nil)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	secret := []byte("unit-test-signing-secret-must-be-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new guard: %v", err)
	}
	rawKey := "f18-operator-key-001"
	if err := store.UpsertAPIKey(context.Background(), db.APIKeyRecord{
		ID: "k-f18", TenantID: "t-vault", ActorID: "sec-ops", LookupHash: db.HashAPIKey(rawKey), Roles: []string{"operator"},
	}); err != nil {
		t.Fatalf("upsert key: %v", err)
	}

	h := f18.NewHandler(store, guard, prodruntime.NewTenantResilience(50, 100), prodruntime.NewEventRing(), secret)
	sensitive := "SSN-999-88-7777-TOP-SECRET"
	body := `{"vault_label":"tax-record","plaintext":"` + sensitive + `","relation":"owner"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/e2ee-vault", bytes.NewBufferString(body))
	req.Header.Set("X-API-Key", rawKey)
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), sensitive) {
		t.Fatalf("plaintext leaked in HTTP response!")
	}
	var out f18.VaultAuditRecord
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if out.CipherAlg != "AES-256-GCM" || out.CiphertextB64 == "" || out.EntryHash == "" {
		t.Fatalf("expected real AES-256-GCM ciphertext and hash chain, got %+v", out)
	}
}
