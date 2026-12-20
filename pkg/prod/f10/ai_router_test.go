package f10_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f10"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

type f10Env struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
	h      *f10.Handler
}

func newF10Env(t *testing.T) f10Env {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f10.json"), nil)
	if err != nil {
		t.Fatalf("open durable store: %v", err)
	}
	secret := []byte("test-signing-secret-f10-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new auth guard: %v", err)
	}
	res := prodruntime.NewTenantResilience(100, 100)
	events := prodruntime.NewEventRing()
	return f10Env{
		store:  store,
		guard:  guard,
		res:    res,
		events: events,
		h:      f10.NewHandler(store, guard, res, events),
	}
}

func seedF10Key(t *testing.T, store *db.DurableStore, id, tenantID, actorID, rawKey string, roles ...string) {
	t.Helper()
	err := store.UpsertAPIKey(context.Background(), db.APIKeyRecord{
		ID:         id,
		TenantID:   tenantID,
		ActorID:    actorID,
		LookupHash: db.HashAPIKey(rawKey),
		Roles:      roles,
		CreatedAt:  time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("upsert api key: %v", err)
	}
}

func postF10Create(t *testing.T, h *f10.Handler, apiKey string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/ai-router", bytes.NewReader(raw))
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	return rec
}

func TestAIRouterModelTiersAndDegradedFallback(t *testing.T) {
	env := newF10Env(t)
	seedF10Key(t, env.store, "k-op", "tenant-a", "actor-op", "raw-op-key-f10", "operator")

	cases := []struct {
		name      string
		req       f10.RoutePromptRequest
		wantModel string
	}{
		{
			name: "high quality tier",
			req: f10.RoutePromptRequest{
				Prompt:         "Summarize quarterly architecture review",
				MinQualityTier: "high",
				MaxLatencyMs:   500,
				MaxCostMicros:  5000,
			},
			wantModel: "r38-pareto-quality-pro",
		},
		{
			name: "edge flash low latency",
			req: f10.RoutePromptRequest{
				Prompt:       "Quick classification",
				MaxLatencyMs: 100,
			},
			wantModel: "r38-pareto-edge-flash",
		},
		{
			name: "high quality falls back to edge when latency constrained",
			req: f10.RoutePromptRequest{
				Prompt:         "Urgent high tier fallback",
				MinQualityTier: "high",
				MaxLatencyMs:   80,
			},
			wantModel: "r38-pareto-edge-flash",
		},
		{
			name: "high quality falls back to balanced when cost constrained",
			req: f10.RoutePromptRequest{
				Prompt:         "Cost capped high tier fallback",
				MinQualityTier: "high",
				MaxCostMicros:  1000,
			},
			wantModel: "r38-pareto-balanced-v1",
		},
		{
			name: "default balanced tier",
			req: f10.RoutePromptRequest{
				Prompt: "Standard prompt routing",
			},
			wantModel: "r38-pareto-balanced-v1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := postF10Create(t, env.h, "raw-op-key-f10", tc.req)
			if rec.Code != http.StatusCreated {
				t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
			}
			var got f10.RoutingTraceRecord
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("unmarshal response: %v", err)
			}
			if got.ModelSelected != tc.wantModel {
				t.Fatalf("want model %q, got %q", tc.wantModel, got.ModelSelected)
			}
		})
	}
}

func TestAIRouterDLPAndPromptValidation(t *testing.T) {
	env := newF10Env(t)
	seedF10Key(t, env.store, "k-op", "tenant-a", "actor-op", "raw-op-key-f10-dlp", "operator")

	// Empty prompt rejected.
	emptyRec := postF10Create(t, env.h, "raw-op-key-f10-dlp", f10.RoutePromptRequest{Prompt: "   "})
	if emptyRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 empty prompt, got %d", emptyRec.Code)
	}

	// Negative numeric bounds rejected.
	negRec := postF10Create(t, env.h, "raw-op-key-f10-dlp", f10.RoutePromptRequest{
		Prompt:         "valid prompt",
		EstimatedToken: -10,
	})
	if negRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 negative tokens, got %d", negRec.Code)
	}

	// DLP redacts email, SSN, and API key secrets.
	rec := postF10Create(t, env.h, "raw-op-key-f10-dlp", f10.RoutePromptRequest{
		Prompt: "Contact alice@example.com with SSN 123-45-6789 and key sk-1234567890abcdef1234",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var got f10.RoutingTraceRecord
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if got.DLPRedactions != 3 {
		t.Fatalf("expected 3 DLP redactions, got %d (%s)", got.DLPRedactions, got.SanitizedPrompt)
	}
	for _, want := range []string{"[REDACTED_EMAIL]", "[REDACTED_SSN]", "[REDACTED_SECRET]"} {
		if !strings.Contains(got.SanitizedPrompt, want) {
			t.Fatalf("expected sanitized prompt to contain %q, got %q", want, got.SanitizedPrompt)
		}
	}
	if strings.Contains(got.SanitizedPrompt, "alice@example.com") || strings.Contains(got.SanitizedPrompt, "123-45-6789") {
		t.Fatalf("raw PII leaked into sanitized prompt: %q", got.SanitizedPrompt)
	}
}

func TestAIRouterUsageLedgerImmutabilityAndOptimisticLock(t *testing.T) {
	env := newF10Env(t)
	seedF10Key(t, env.store, "k-a", "tenant-a", "actor-a", "raw-a-f10", "operator")
	seedF10Key(t, env.store, "k-b", "tenant-b", "actor-b", "raw-b-f10", "operator")

	createRec := postF10Create(t, env.h, "raw-a-f10", f10.RoutePromptRequest{
		Prompt:         "Track immutable token usage",
		EstimatedToken: 500,
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}
	var created f10.RoutingTraceRecord
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created: %v", err)
	}

	// Cross-tenant GET returns 404.
	getB := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/ai-router/"+created.ID, nil)
	getB.Header.Set("X-API-Key", "raw-b-f10")
	getBRec := httptest.NewRecorder()
	env.h.ServeGet(getBRec, getB, created.ID)
	if getBRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant get, got %d", getBRec.Code)
	}

	// Stale expected_version fails with 409.
	staleBody, _ := json.Marshal(f10.UpdateTraceRequest{
		ExpectedVersion: 5,
		ReviewStatus:    "flagged",
	})
	staleReq := httptest.NewRequest(http.MethodPatch, "/api/v2/gootrjberg/ai-router/"+created.ID, bytes.NewReader(staleBody))
	staleReq.Header.Set("X-API-Key", "raw-a-f10")
	staleRec := httptest.NewRecorder()
	env.h.ServeUpdate(staleRec, staleReq, created.ID)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 version conflict, got %d", staleRec.Code)
	}

	// Soft-delete preserves immutable token budget ledger totals.
	delReq := httptest.NewRequest(http.MethodDelete, "/api/v2/gootrjberg/ai-router/"+created.ID, nil)
	delReq.Header.Set("X-API-Key", "raw-a-f10")
	delRec := httptest.NewRecorder()
	env.h.ServeDelete(delRec, delReq, created.ID)
	if delRec.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d: %s", delRec.Code, delRec.Body.String())
	}
	var delResp struct {
		Deleted              bool  `json:"deleted"`
		TokensConsumedLocked int64 `json:"tokens_consumed_locked"`
	}
	if err := json.Unmarshal(delRec.Body.Bytes(), &delResp); err != nil {
		t.Fatalf("unmarshal delete resp: %v", err)
	}
	if !delResp.Deleted || delResp.TokensConsumedLocked != 500 {
		t.Fatalf("expected deleted=true and tokens_consumed_locked=500, got %+v", delResp)
	}

	listReq := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/ai-router", nil)
	listReq.Header.Set("X-API-Key", "raw-a-f10")
	listRec := httptest.NewRecorder()
	env.h.ServeList(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("expected 200 list, got %d", listRec.Code)
	}
	var listResp struct {
		TokensConsumed int64                    `json:"tokens_consumed"`
		Items          []f10.RoutingTraceRecord `json:"items"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("unmarshal list resp: %v", err)
	}
	if len(listResp.Items) != 0 || listResp.TokensConsumed != 500 {
		t.Fatalf("expected 0 active items and 500 locked tokens, got items=%d tokens=%d", len(listResp.Items), listResp.TokensConsumed)
	}
}
