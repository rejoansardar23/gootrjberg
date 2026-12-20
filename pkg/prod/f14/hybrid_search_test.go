package f14_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f14"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

type f14Env struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
	h      *f14.Handler
}

func newF14Env(t *testing.T) f14Env {
	t.Helper()
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f14.json"), nil)
	if err != nil {
		t.Fatalf("open durable store: %v", err)
	}
	secret := []byte("test-signing-secret-f14-at-least-32-bytes")
	guard, err := auth.NewGuard(store, secret)
	if err != nil {
		t.Fatalf("new auth guard: %v", err)
	}
	res := prodruntime.NewTenantResilience(100, 100)
	events := prodruntime.NewEventRing()
	return f14Env{
		store:  store,
		guard:  guard,
		res:    res,
		events: events,
		h:      f14.NewHandler(store, guard, res, events),
	}
}

func seedF14Key(t *testing.T, store *db.DurableStore, id, tenantID, actorID, rawKey string, roles ...string) {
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

func postF14Create(t *testing.T, h *f14.Handler, apiKey string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v2/gootrjberg/search", bytes.NewReader(raw))
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, req)
	return rec
}

func TestHybridSearchBM25AndVectorScoringOrder(t *testing.T) {
	env := newF14Env(t)
	seedF14Key(t, env.store, "k-op", "tenant-a", "actor-op", "raw-op-key-f14", "operator")

	rec := postF14Create(t, env.h, "raw-op-key-f14", f14.CreateCheckpointRequest{
		IndexName:   "docs-v1",
		Query:       "invoice pdf rendering",
		QueryVector: []float64{1, 0, 0},
		Documents: []f14.SearchDocument{
			{DocID: "doc-irrelevant", Text: "weekly gardening checklist", Vector: []float64{0, 1, 0}},
			{DocID: "doc-vector-only", Text: "unrelated terms here", Vector: []float64{0.9, 0.1, 0}},
			{DocID: "doc-both", Text: "invoice pdf rendering engine invoice pdf", Vector: []float64{1, 0, 0}},
		},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}
	var got f14.CheckpointRecord
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if len(got.Results) != 3 {
		t.Fatalf("expected 3 ranked hits, got %d", len(got.Results))
	}
	if got.Results[0].DocID != "doc-both" || got.Results[0].Rank != 1 {
		t.Fatalf("expected doc-both ranked #1, got %+v", got.Results)
	}
	if got.Results[0].BM25Score <= 0 || got.Results[0].VectorScore <= 0 || got.Results[0].RRFScore <= got.Results[1].RRFScore {
		t.Fatalf("unexpected hybrid scores: %+v", got.Results)
	}
	if got.Results[2].DocID != "doc-irrelevant" {
		t.Fatalf("expected doc-irrelevant ranked last, got %+v", got.Results)
	}

	// Degraded mode falls back to lexical-only BM25 ranking.
	env.res.SetDegraded("tenant-a", true)
	degRec := postF14Create(t, env.h, "raw-op-key-f14", f14.CreateCheckpointRequest{
		IndexName:   "docs-v1",
		Query:       "invoice",
		QueryVector: []float64{1, 0, 0},
		Documents: []f14.SearchDocument{
			{DocID: "doc-vec", Text: "unrelated", Vector: []float64{1, 0, 0}},
			{DocID: "doc-lex", Text: "invoice summary invoice", Vector: []float64{0, 1, 0}},
		},
	})
	if degRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 degraded, got %d: %s", degRec.Code, degRec.Body.String())
	}
	var deg f14.CheckpointRecord
	if err := json.Unmarshal(degRec.Body.Bytes(), &deg); err != nil {
		t.Fatalf("unmarshal degraded: %v", err)
	}
	if !deg.DegradedMode || deg.Results[0].DocID != "doc-lex" || deg.Results[0].VectorScore != 0 {
		t.Fatalf("expected lexical-only fallback with doc-lex #1, got %+v", deg)
	}
}

func TestHybridSearchTenantIsolationUpdateAndDelete(t *testing.T) {
	env := newF14Env(t)
	seedF14Key(t, env.store, "k-a", "tenant-a", "actor-a", "raw-a-f14", "operator")
	seedF14Key(t, env.store, "k-b", "tenant-b", "actor-b", "raw-b-f14", "operator")

	createRec := postF14Create(t, env.h, "raw-a-f14", f14.CreateCheckpointRequest{
		IndexName: "search-idx",
		Query:     "contract",
		Documents: []f14.SearchDocument{
			{DocID: "d1", Text: "signed contract document"},
		},
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", createRec.Code, createRec.Body.String())
	}
	var created f14.CheckpointRecord
	if err := json.Unmarshal(createRec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal created: %v", err)
	}

	// Tenant B cannot GET tenant A's checkpoint.
	getB := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/search/"+created.ID, nil)
	getB.Header.Set("X-API-Key", "raw-b-f14")
	getBRec := httptest.NewRecorder()
	env.h.ServeGet(getBRec, getB, created.ID)
	if getBRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant get, got %d", getBRec.Code)
	}

	// Optimistic lock mismatch returns 409.
	staleBody, _ := json.Marshal(f14.UpdateCheckpointRequest{
		ExpectedVersion: 42,
		IndexName:       "search-idx-v2",
		CheckpointSeq:   10,
	})
	staleReq := httptest.NewRequest(http.MethodPatch, "/api/v2/gootrjberg/search/"+created.ID, bytes.NewReader(staleBody))
	staleReq.Header.Set("X-API-Key", "raw-a-f14")
	staleRec := httptest.NewRecorder()
	env.h.ServeUpdate(staleRec, staleReq, created.ID)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 version conflict, got %d", staleRec.Code)
	}

	// Valid update advances version and checkpoint_seq.
	okBody, _ := json.Marshal(f14.UpdateCheckpointRequest{
		ExpectedVersion: 1,
		IndexName:       "search-idx-v2",
		CheckpointSeq:   10,
	})
	okReq := httptest.NewRequest(http.MethodPatch, "/api/v2/gootrjberg/search/"+created.ID, bytes.NewReader(okBody))
	okReq.Header.Set("X-API-Key", "raw-a-f14")
	okRec := httptest.NewRecorder()
	env.h.ServeUpdate(okRec, okReq, created.ID)
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d: %s", okRec.Code, okRec.Body.String())
	}
	var updated f14.CheckpointRecord
	if err := json.Unmarshal(okRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 || updated.IndexName != "search-idx-v2" || updated.CheckpointSeq != 10 {
		t.Fatalf("unexpected updated checkpoint: %+v", updated)
	}

	// Soft-delete removes checkpoint while preserving immutable usage.
	delReq := httptest.NewRequest(http.MethodDelete, "/api/v2/gootrjberg/search/"+created.ID, nil)
	delReq.Header.Set("X-API-Key", "raw-a-f14")
	delRec := httptest.NewRecorder()
	env.h.ServeDelete(delRec, delReq, created.ID)
	if delRec.Code != http.StatusOK {
		t.Fatalf("expected 200 delete, got %d", delRec.Code)
	}

	getAfter := httptest.NewRequest(http.MethodGet, "/api/v2/gootrjberg/search/"+created.ID, nil)
	getAfter.Header.Set("X-API-Key", "raw-a-f14")
	getAfterRec := httptest.NewRecorder()
	env.h.ServeGet(getAfterRec, getAfter, created.ID)
	if getAfterRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after delete, got %d", getAfterRec.Code)
	}

	units, cost := env.store.TotalUsage(context.Background(), "tenant-a", f14.FeatureID)
	if units != 1 || cost != 50 {
		t.Fatalf("expected immutable usage units=1 cost=50, got units=%d cost=%d", units, cost)
	}
}
