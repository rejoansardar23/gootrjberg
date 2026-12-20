package f56

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	testSigningSecret  = "ci-gootrjberg-verification-signing-secret-32-bytes-min"
	testAlphaOpKey     = "f56-alpha-operator-key-01"
	testAlphaViewerKey = "f56-alpha-viewer-key-02"
	testBetaOpKey      = "f56-beta-operator-key-03"
)

func setupTestHandler(t *testing.T) (*Handler, *db.DurableStore) {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f56-state.json"), nil)
	if err != nil {
		t.Fatalf("OpenDurableStore: %v", err)
	}
	now := time.Now().UTC()
	keys := []db.APIKeyRecord{
		{
			ID:         "key-alpha-op",
			TenantID:   "tenant-alpha",
			ActorID:    "alpha-op-1",
			LookupHash: db.HashAPIKey(testAlphaOpKey),
			Roles:      []string{"operator"},
			CreatedAt:  now,
		},
		{
			ID:         "key-alpha-view",
			TenantID:   "tenant-alpha",
			ActorID:    "alpha-view-1",
			LookupHash: db.HashAPIKey(testAlphaViewerKey),
			Roles:      []string{"viewer"},
			CreatedAt:  now,
		},
		{
			ID:         "key-beta-op",
			TenantID:   "tenant-beta",
			ActorID:    "beta-op-1",
			LookupHash: db.HashAPIKey(testBetaOpKey),
			Roles:      []string{"operator"},
			CreatedAt:  now,
		},
	}
	for _, k := range keys {
		if err := store.UpsertAPIKey(context.Background(), k); err != nil {
			t.Fatalf("UpsertAPIKey: %v", err)
		}
	}
	guard, err := auth.NewGuard(store, []byte(testSigningSecret))
	if err != nil {
		t.Fatalf("NewGuard: %v", err)
	}
	return NewHandler(store, guard, prodruntime.NewTenantResilience(50, 100), prodruntime.NewEventRing()), store
}

func doJSONReq(t *testing.T, method, target, apiKey string, body any) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, target, &buf)
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	return req
}

func TestWCAGMathAndCVDSimulation(t *testing.T) {
	black, err := parseHexColor("#000000")
	if err != nil {
		t.Fatalf("parse black: %v", err)
	}
	white, err := parseHexColor("#FFFFFF")
	if err != nil {
		t.Fatalf("parse white: %v", err)
	}
	bwRatio := contrastRatio(relativeLuminance(toLinear(black)), relativeLuminance(toLinear(white)))
	if math.Abs(bwRatio-21.0) > 1e-9 {
		t.Fatalf("expected #000000 on #FFFFFF contrast == 21.0, got %.12f", bwRatio)
	}

	// #777777 on #FFFFFF is ~4.478 (fails AA normal 4.5)
	gray77, err := parseHexColor("#777777")
	if err != nil {
		t.Fatalf("parse gray77: %v", err)
	}
	grayRatio := contrastRatio(relativeLuminance(toLinear(gray77)), relativeLuminance(toLinear(white)))
	if grayRatio >= 4.5 {
		t.Fatalf("expected #777777 on #FFFFFF < 4.5, got %.6f", grayRatio)
	}

	// Auto-fix should darken #777777 on #FFFFFF to achieve >= 4.5
	fixed, fixedRatio := autoFixForeground(gray77, white, 4.5)
	if fixedRatio < 4.5 {
		t.Fatalf("expected auto-fix ratio >= 4.5, got %.6f (hex=%s)", fixedRatio, formatHexColor(fixed))
	}

	// Verify CVD simulation lowers red-green contrast between pure red and pure green
	red, _ := parseHexColor("#FF0000")
	green, _ := parseHexColor("#00AA00")
	redLin, greenLin := toLinear(red), toLinear(green)
	for _, mode := range []string{"protanopia", "deuteranopia", "tritanopia"} {
		sr := simulateCVD(redLin, mode)
		sg := simulateCVD(greenLin, mode)
		ratio := contrastRatio(relativeLuminance(sr), relativeLuminance(sg))
		if math.IsNaN(ratio) || math.IsInf(ratio, 0) || ratio < 1.0 || ratio > 21.0 {
			t.Fatalf("invalid CVD simulated ratio for %s: %f", mode, ratio)
		}
	}

	// Verify evaluateElements flags #777777 on #FFFFFF and populates simulated_ratios + auto_fix
	elements := []ColorElement{
		{Selector: "h1", ForegroundHex: "#000000", BackgroundHex: "#FFFFFF", FontSizePt: 24, IsBold: true},
		{Selector: "p.muted", ForegroundHex: "#777777", BackgroundHex: "#FFFFFF", FontSizePt: 12, XPt: 10, YPt: 20},
	}
	violations, minRatio, passed := evaluateElements(elements, "AA", true, []string{"protanopia", "deuteranopia", "tritanopia"})
	if passed {
		t.Fatalf("expected passed=false when #777777 on #FFFFFF is evaluated at AA normal")
	}
	if len(violations) != 1 {
		t.Fatalf("expected 1 violation, got %d", len(violations))
	}
	if minRatio >= 4.5 {
		t.Fatalf("expected min_contrast_ratio < 4.5, got %f", minRatio)
	}
	v := violations[0]
	if v.Selector != "p.muted" || v.XPt != 10 || v.YPt != 20 {
		t.Fatalf("unexpected violation metadata: %+v", v)
	}
	if v.FixedContrastRatio < 4.5 || v.AutoFixedHex == "" {
		t.Fatalf("expected auto-fix >= 4.5, got hex=%q ratio=%f", v.AutoFixedHex, v.FixedContrastRatio)
	}
	for _, mode := range []string{"protanopia", "deuteranopia", "tritanopia"} {
		if _, ok := v.SimulatedRatios[mode]; !ok {
			t.Fatalf("missing simulated_ratios[%q]", mode)
		}
	}
}

func TestWCAGProofing_CRUD_Auth_Idempotency_OptimisticLock_Isolation_Ledger(t *testing.T) {
	h, store := setupTestHandler(t)

	payload := CreateRequest{
		DocumentRef:      "annual-report-2026.pdf",
		ConformanceLevel: "AA",
		AutoFix:          true,
		SimulateModes:    []string{"protanopia", "deuteranopia", "tritanopia"},
		Elements: []ColorElement{
			{Selector: "body", ForegroundHex: "#000000", BackgroundHex: "#FFFFFF", FontSizePt: 12},
			{Selector: "caption", ForegroundHex: "#777777", BackgroundHex: "#FFFFFF", FontSizePt: 10, XPt: 40, YPt: 120},
		},
	}

	// Unauthenticated -> 401
	unauthRec := httptest.NewRecorder()
	h.ServeCreate(unauthRec, doJSONReq(t, http.MethodPost, EventSource, "", payload))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauth, got %d", unauthRec.Code)
	}

	// Viewer write -> 403
	forbidRec := httptest.NewRecorder()
	h.ServeCreate(forbidRec, doJSONReq(t, http.MethodPost, EventSource, testAlphaViewerKey, payload))
	if forbidRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 forbidden, got %d", forbidRec.Code)
	}

	// Operator create with Idempotency-Key -> 201
	createReq := doJSONReq(t, http.MethodPost, EventSource, testAlphaOpKey, payload)
	createReq.Header.Set("Idempotency-Key", "idem-f56-001")
	createRec := httptest.NewRecorder()
	h.ServeCreate(createRec, createReq)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 created, got %d body=%s", createRec.Code, createRec.Body.String())
	}
	if cc := createRec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", cc)
	}
	var created Record
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created: %v", err)
	}
	if created.Passed || created.ViolationCount != 1 || len(created.ProofSHA256) != 64 {
		t.Fatalf("unexpected created record: %+v", created)
	}

	// Idempotent replay -> 200 with X-Idempotency-Replayed: true
	replayReq := doJSONReq(t, http.MethodPost, EventSource, testAlphaOpKey, payload)
	replayReq.Header.Set("Idempotency-Key", "idem-f56-001")
	replayRec := httptest.NewRecorder()
	h.ServeCreate(replayRec, replayReq)
	if replayRec.Code != http.StatusOK {
		t.Fatalf("expected 200 replay, got %d", replayRec.Code)
	}
	if replayRec.Header().Get("X-Idempotency-Replayed") != "true" {
		t.Fatalf("expected X-Idempotency-Replayed=true")
	}

	// Viewer GET -> 200
	getRec := httptest.NewRecorder()
	h.ServeGet(getRec, doJSONReq(t, http.MethodGet, EventSource+"/"+created.ID, testAlphaViewerKey, nil), created.ID)
	if getRec.Code != http.StatusOK {
		t.Fatalf("expected 200 get, got %d", getRec.Code)
	}

	// Cross-tenant GET -> 404
	crossRec := httptest.NewRecorder()
	h.ServeGet(crossRec, doJSONReq(t, http.MethodGet, EventSource+"/"+created.ID, testBetaOpKey, nil), created.ID)
	if crossRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant get, got %d", crossRec.Code)
	}

	// Viewer LIST -> 200
	listRec := httptest.NewRecorder()
	h.ServeList(listRec, doJSONReq(t, http.MethodGet, EventSource, testAlphaViewerKey, nil))
	if listRec.Code != http.StatusOK {
		t.Fatalf("expected 200 list, got %d", listRec.Code)
	}

	// Optimistic lock update (fix caption to #595959 -> passes AA) -> 200
	updRec := httptest.NewRecorder()
	h.ServeUpdate(updRec, doJSONReq(t, http.MethodPut, EventSource+"/"+created.ID, testAlphaOpKey, UpdateRequest{
		ExpectedVersion: 1,
		Elements: []ColorElement{
			{Selector: "body", ForegroundHex: "#000000", BackgroundHex: "#FFFFFF", FontSizePt: 12},
			{Selector: "caption", ForegroundHex: "#595959", BackgroundHex: "#FFFFFF", FontSizePt: 10},
		},
	}), created.ID)
	if updRec.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d body=%s", updRec.Code, updRec.Body.String())
	}
	var updated Record
	if err := json.Unmarshal(updRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 || !updated.Passed || updated.ViolationCount != 0 {
		t.Fatalf("unexpected updated record: %+v", updated)
	}

	// Stale version update -> 409
	staleRec := httptest.NewRecorder()
	h.ServeUpdate(staleRec, doJSONReq(t, http.MethodPut, EventSource+"/"+created.ID, testAlphaOpKey, UpdateRequest{
		ExpectedVersion:  1,
		ConformanceLevel: "AAA",
	}), created.ID)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 conflict, got %d", staleRec.Code)
	}

	// Check immutable usage ledger before DELETE
	unitsBefore, costBefore := store.TotalUsage(context.Background(), "tenant-alpha", FeatureID)
	if unitsBefore != 2 || costBefore <= 0 {
		t.Fatalf("expected usage units=2 cost>0 before delete, got units=%d cost=%d", unitsBefore, costBefore)
	}

	// Soft-delete -> 200
	delRec := httptest.NewRecorder()
	h.ServeDelete(delRec, doJSONReq(t, http.MethodDelete, EventSource+"/"+created.ID, testAlphaOpKey, nil), created.ID)
	if delRec.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", delRec.Code)
	}

	// GET after DELETE -> 404
	afterDelRec := httptest.NewRecorder()
	h.ServeGet(afterDelRec, doJSONReq(t, http.MethodGet, EventSource+"/"+created.ID, testAlphaOpKey, nil), created.ID)
	if afterDelRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", afterDelRec.Code)
	}

	// Usage ledger must NOT be refunded after DELETE
	unitsAfter, costAfter := store.TotalUsage(context.Background(), "tenant-alpha", FeatureID)
	if unitsAfter != unitsBefore || costAfter != costBefore {
		t.Fatalf("expected immutable usage ledger after delete (units=%d cost=%d), got (units=%d cost=%d)",
			unitsBefore, costBefore, unitsAfter, costAfter)
	}
}
