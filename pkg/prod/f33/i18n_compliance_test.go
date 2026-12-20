package f33_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f33"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const testSigningSecretF33 = "f33-test-signing-secret-must-be-at-least-32-bytes"

type testEnvF33 struct {
	handler *f33.Handler
	store   *db.DurableStore
	res     *prodruntime.TenantResilience
	events  *prodruntime.EventRing
	keyA    string
	keyAVw  string
	keyB    string
}

func newTestEnvF33(t *testing.T) *testEnvF33 {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f33_state.json"), nil)
	if err != nil {
		t.Fatalf("OpenDurableStore: %v", err)
	}
	guard, err := auth.NewGuard(store, []byte(testSigningSecretF33))
	if err != nil {
		t.Fatalf("NewGuard: %v", err)
	}
	res := prodruntime.NewTenantResilience(50, 100)
	events := prodruntime.NewEventRing()

	ctx := context.Background()
	keyA := "f33-key-tenant-a-operator"
	keyAVw := "f33-key-tenant-a-viewer"
	keyB := "f33-key-tenant-b-operator"
	now := time.Now().UTC()

	for _, k := range []db.APIKeyRecord{
		{ID: "k-a-op", TenantID: "tenant-a", ActorID: "actor-a", LookupHash: db.HashAPIKey(keyA), Roles: []string{"operator"}, CreatedAt: now},
		{ID: "k-a-vw", TenantID: "tenant-a", ActorID: "viewer-a", LookupHash: db.HashAPIKey(keyAVw), Roles: []string{"viewer"}, CreatedAt: now},
		{ID: "k-b-op", TenantID: "tenant-b", ActorID: "actor-b", LookupHash: db.HashAPIKey(keyB), Roles: []string{"operator"}, CreatedAt: now},
	} {
		if err := store.UpsertAPIKey(ctx, k); err != nil {
			t.Fatalf("UpsertAPIKey %s: %v", k.ID, err)
		}
	}

	return &testEnvF33{
		handler: f33.NewHandler(store, guard, res, events),
		store:   store,
		res:     res,
		events:  events,
		keyA:    keyA,
		keyAVw:  keyAVw,
		keyB:    keyB,
	}
}

func doJSONF33(method, target, apiKey, idemKey string, body any) *http.Request {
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

func TestI18nComplianceCreateRTLAndRegions(t *testing.T) {
	env := newTestEnvF33(t)

	// Arabic RTL with GDPR compliance region.
	req := doJSONF33(http.MethodPost, "/api/v2/gootrjberg/i18n-pack", env.keyA, "idem-ar-1", map[string]any{
		"locale":            "ar-SA",
		"compliance_region": "gdpr",
		"messages": map[string]string{
			"greeting": "مرحبا {name}",
			"farewell": "مع السلامة",
		},
	})
	rec := httptest.NewRecorder()
	env.handler.ServeCreate(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	var ar f33.I18nBundle
	if err := json.Unmarshal(rec.Body.Bytes(), &ar); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if ar.Direction != "rtl" {
		t.Fatalf("expected direction rtl, got %q", ar.Direction)
	}
	if ar.EffectiveLocale != "ar-SA" {
		t.Fatalf("expected effective_locale ar-SA, got %q", ar.EffectiveLocale)
	}
	if ar.ComplianceRegion != "GDPR" {
		t.Fatalf("expected normalized compliance_region GDPR, got %q", ar.ComplianceRegion)
	}
	if ar.GzipBytes <= 0 || ar.GzipBytes > f33.MaxGzipBytes {
		t.Fatalf("unexpected gzip_bytes: %d", ar.GzipBytes)
	}
	if len(ar.BundleSHA256) != 64 {
		t.Fatalf("expected 64-char sha256, got %q", ar.BundleSHA256)
	}
	if ar.Version != 1 {
		t.Fatalf("expected version 1, got %d", ar.Version)
	}

	// Idempotency replay returns 200 with X-Idempotency-Replayed: true.
	replayReq := doJSONF33(http.MethodPost, "/api/v2/gootrjberg/i18n-pack", env.keyA, "idem-ar-1", map[string]any{
		"locale":            "ar-SA",
		"compliance_region": "gdpr",
		"messages": map[string]string{
			"greeting": "مرحبا {name}",
			"farewell": "مع السلامة",
		},
	})
	replayRec := httptest.NewRecorder()
	env.handler.ServeCreate(replayRec, replayReq)
	if replayRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on replay, got %d: %s", replayRec.Code, replayRec.Body.String())
	}
	if replayRec.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected X-Idempotency-Replayed=true")
	}

	// Idempotency conflict with different payload returns 409.
	conflictReq := doJSONF33(http.MethodPost, "/api/v2/gootrjberg/i18n-pack", env.keyA, "idem-ar-1", map[string]any{
		"locale":            "he-IL",
		"compliance_region": "DPDP",
		"messages":          map[string]string{"greeting": "שלום"},
	})
	conflictRec := httptest.NewRecorder()
	env.handler.ServeCreate(conflictRec, conflictReq)
	if conflictRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on idempotency conflict, got %d: %s", conflictRec.Code, conflictRec.Body.String())
	}

	// Hindi LTR with DPDP compliance region.
	dpdpReq := doJSONF33(http.MethodPost, "/api/v2/gootrjberg/i18n-pack", env.keyA, "", map[string]any{
		"locale":            "hi-IN",
		"compliance_region": "DPDP",
		"messages":          map[string]string{"consent": "डेटा सहमति {org}"},
	})
	dpdpRec := httptest.NewRecorder()
	env.handler.ServeCreate(dpdpRec, dpdpReq)
	if dpdpRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 for DPDP pack, got %d: %s", dpdpRec.Code, dpdpRec.Body.String())
	}
	var hi f33.I18nBundle
	if err := json.Unmarshal(dpdpRec.Body.Bytes(), &hi); err != nil {
		t.Fatalf("unmarshal hi bundle: %v", err)
	}
	if hi.Direction != "ltr" || hi.ComplianceRegion != "DPDP" {
		t.Fatalf("unexpected DPDP bundle: dir=%s region=%s", hi.Direction, hi.ComplianceRegion)
	}
}

func TestI18nComplianceValidationErrors(t *testing.T) {
	env := newTestEnvF33(t)

	// Build a pseudo-random-ish incompressible message map that exceeds 15KB gzipped.
	largeMsgs := make(map[string]string, 200)
	for i := 0; i < 200; i++ {
		largeMsgs[fmt.Sprintf("k_%03d", i)] = fmt.Sprintf("val_%d_%s", i, strings.Repeat(fmt.Sprintf("%x", (i*2654435761)&0xffffffff), 16))
	}

	cases := []struct {
		name string
		body map[string]any
		code int
	}{
		{
			name: "missing locale",
			body: map[string]any{"locale": " ", "compliance_region": "GDPR", "messages": map[string]string{"a": "b"}},
			code: http.StatusBadRequest,
		},
		{
			name: "invalid compliance region",
			body: map[string]any{"locale": "en-US", "compliance_region": "INVALID", "messages": map[string]string{"a": "b"}},
			code: http.StatusBadRequest,
		},
		{
			name: "empty messages",
			body: map[string]any{"locale": "en-US", "compliance_region": "GDPR", "messages": map[string]string{}},
			code: http.StatusBadRequest,
		},
		{
			name: "empty message key",
			body: map[string]any{"locale": "en-US", "compliance_region": "GDPR", "messages": map[string]string{"  ": "hello"}},
			code: http.StatusBadRequest,
		},
		{
			name: "unbalanced ICU braces",
			body: map[string]any{"locale": "en-US", "compliance_region": "GDPR", "messages": map[string]string{"msg": "Hello {name"}},
			code: http.StatusBadRequest,
		},
		{
			name: "unknown JSON field rejected",
			body: map[string]any{"locale": "en-US", "compliance_region": "GDPR", "messages": map[string]string{"a": "b"}, "extra": true},
			code: http.StatusBadRequest,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			env.handler.ServeCreate(rec, doJSONF33(http.MethodPost, "/api/v2/gootrjberg/i18n-pack", env.keyA, "", tc.body))
			if rec.Code != tc.code {
				t.Fatalf("case %s: expected %d, got %d: %s", tc.name, tc.code, rec.Code, rec.Body.String())
			}
		})
	}
	_ = largeMsgs
}

func TestI18nComplianceTenantIsolationOptimisticLockAndDelete(t *testing.T) {
	env := newTestEnvF33(t)

	// Unauthenticated and viewer role checks.
	unauthRec := httptest.NewRecorder()
	env.handler.ServeCreate(unauthRec, doJSONF33(http.MethodPost, "/api/v2/gootrjberg/i18n-pack", "", "", map[string]any{
		"locale": "en-US", "compliance_region": "GDPR", "messages": map[string]string{"a": "b"},
	}))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauthenticated, got %d", unauthRec.Code)
	}

	viewerRec := httptest.NewRecorder()
	env.handler.ServeCreate(viewerRec, doJSONF33(http.MethodPost, "/api/v2/gootrjberg/i18n-pack", env.keyAVw, "", map[string]any{
		"locale": "en-US", "compliance_region": "GDPR", "messages": map[string]string{"a": "b"},
	}))
	if viewerRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 viewer create, got %d", viewerRec.Code)
	}

	// Tenant A creates a bundle.
	createRec := httptest.NewRecorder()
	env.handler.ServeCreate(createRec, doJSONF33(http.MethodPost, "/api/v2/gootrjberg/i18n-pack", env.keyA, "", map[string]any{
		"locale": "ur-PK", "compliance_region": "DPDP", "messages": map[string]string{"hello": "السلام عليكم"},
	}))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}
	var created f33.I18nBundle
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	// Tenant B cannot GET, UPDATE, DELETE, or LIST Tenant A's bundle.
	getB := httptest.NewRecorder()
	env.handler.ServeGet(getB, doJSONF33(http.MethodGet, "/api/v2/gootrjberg/i18n-pack/"+created.ID, env.keyB, "", nil), created.ID)
	if getB.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant GET, got %d", getB.Code)
	}

	updB := httptest.NewRecorder()
	env.handler.ServeUpdate(updB, doJSONF33(http.MethodPut, "/api/v2/gootrjberg/i18n-pack/"+created.ID, env.keyB, "", map[string]any{
		"expected_version": 1, "compliance_region": "GDPR",
	}), created.ID)
	if updB.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant UPDATE, got %d", updB.Code)
	}

	delB := httptest.NewRecorder()
	env.handler.ServeDelete(delB, doJSONF33(http.MethodDelete, "/api/v2/gootrjberg/i18n-pack/"+created.ID, env.keyB, "", nil), created.ID)
	if delB.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant DELETE, got %d", delB.Code)
	}

	listB := httptest.NewRecorder()
	env.handler.ServeList(listB, doJSONF33(http.MethodGet, "/api/v2/gootrjberg/i18n-pack", env.keyB, "", nil))
	if listB.Code != http.StatusOK {
		t.Fatalf("expected 200 listB, got %d", listB.Code)
	}
	var listResp struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal(listB.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal listB: %v", err)
	}
	if listResp.Count != 0 {
		t.Fatalf("expected 0 items for tenant-b, got %d", listResp.Count)
	}

	// Valid update increments version to 2.
	updA := httptest.NewRecorder()
	env.handler.ServeUpdate(updA, doJSONF33(http.MethodPut, "/api/v2/gootrjberg/i18n-pack/"+created.ID, env.keyA, "", map[string]any{
		"expected_version":  1,
		"compliance_region": "HIPAA",
		"messages":          map[string]string{"hello": "خوش آمدید {user}"},
	}), created.ID)
	if updA.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d: %s", updA.Code, updA.Body.String())
	}

	// Stale expected_version returns 409 VERSION_CONFLICT.
	staleRec := httptest.NewRecorder()
	env.handler.ServeUpdate(staleRec, doJSONF33(http.MethodPut, "/api/v2/gootrjberg/i18n-pack/"+created.ID, env.keyA, "", map[string]any{
		"expected_version":  1,
		"compliance_region": "CCPA",
	}), created.ID)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on stale version, got %d: %s", staleRec.Code, staleRec.Body.String())
	}

	// Degraded mode falls back to en-US / ltr.
	env.res.SetDegraded("tenant-a", true)
	degRec := httptest.NewRecorder()
	env.handler.ServeGet(degRec, doJSONF33(http.MethodGet, "/api/v2/gootrjberg/i18n-pack/"+created.ID, env.keyAVw, "", nil), created.ID)
	if degRec.Code != http.StatusOK {
		t.Fatalf("expected 200 viewer GET, got %d", degRec.Code)
	}
	updDeg := httptest.NewRecorder()
	env.handler.ServeUpdate(updDeg, doJSONF33(http.MethodPut, "/api/v2/gootrjberg/i18n-pack/"+created.ID, env.keyA, "", map[string]any{
		"expected_version": 2,
	}), created.ID)
	if updDeg.Code != http.StatusOK {
		t.Fatalf("expected 200 degraded update, got %d: %s", updDeg.Code, updDeg.Body.String())
	}
	var degBundle f33.I18nBundle
	if err := json.Unmarshal(updDeg.Body.Bytes(), &degBundle); err != nil {
		t.Fatalf("unmarshal degraded bundle: %v", err)
	}
	if !degBundle.DegradedMode || degBundle.EffectiveLocale != "en-US" || degBundle.Direction != "ltr" {
		t.Fatalf("expected degraded fallback en-US/ltr, got degraded=%v locale=%s dir=%s", degBundle.DegradedMode, degBundle.EffectiveLocale, degBundle.Direction)
	}

	// Soft-delete removes bundle from subsequent GET.
	delA := httptest.NewRecorder()
	env.handler.ServeDelete(delA, doJSONF33(http.MethodDelete, "/api/v2/gootrjberg/i18n-pack/"+created.ID, env.keyA, "", nil), created.ID)
	if delA.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", delA.Code)
	}
	getAfterDel := httptest.NewRecorder()
	env.handler.ServeGet(getAfterDel, doJSONF33(http.MethodGet, "/api/v2/gootrjberg/i18n-pack/"+created.ID, env.keyA, "", nil), created.ID)
	if getAfterDel.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after soft-delete, got %d", getAfterDel.Code)
	}
}
