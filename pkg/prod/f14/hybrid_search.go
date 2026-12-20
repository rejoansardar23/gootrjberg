// Package f14 implements the production Gootrjberg feature module.
package f14

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName is the normalized SQL table for R01-F14 search sync checkpoints.
	TableName = "gootrjberg_search_sync_checkpoints_f14"
	// EventType is the CloudEvents v1.0 type for R01-F14.
	EventType = "com.signet.r01.r24_hybrid_lexical_vector_search_adapter.v1"
	// FeatureID identifies Feature 14.
	FeatureID = "R01-F14"

	defaultRRFK = 60
)

// SearchDocument represents an indexed tenant document for BM25 + quantized vector RRF fusion.
type SearchDocument struct {
	DocID  string    `json:"doc_id"`
	Text   string    `json:"text"`
	Vector []float64 `json:"vector,omitempty"`
}

// CreateCheckpointRequest validates a hybrid lexical-vector search & checkpoint request.
type CreateCheckpointRequest struct {
	IndexName   string           `json:"index_name"`
	Query       string           `json:"query"`
	QueryVector []float64        `json:"query_vector,omitempty"`
	Documents   []SearchDocument `json:"documents"`
	RRFK        int              `json:"rrf_k,omitempty"`
	TopK        int              `json:"top_k,omitempty"`
}

// UpdateCheckpointRequest updates a checkpoint sequence with optimistic version locking.
type UpdateCheckpointRequest struct {
	ExpectedVersion int64  `json:"expected_version"`
	IndexName       string `json:"index_name"`
	CheckpointSeq   int64  `json:"checkpoint_seq"`
}

// RankedHit is a fused BM25 + vector Reciprocal Rank Fusion hit.
type RankedHit struct {
	DocID       string  `json:"doc_id"`
	BM25Score   float64 `json:"bm25_score"`
	VectorScore float64 `json:"vector_score"`
	RRFScore    float64 `json:"rrf_score"`
	Rank        int     `json:"rank"`
}

// CheckpointRecord is persisted in gootrjberg_search_sync_checkpoints_f14.
type CheckpointRecord struct {
	ID              string      `json:"id"`
	TenantID        string      `json:"tenant_id"`
	ActorID         string      `json:"actor_id"`
	IndexName       string      `json:"index_name"`
	Query           string      `json:"query"`
	RRFK            int         `json:"rrf_k"`
	DocCount        int         `json:"doc_count"`
	CheckpointSeq   int64       `json:"checkpoint_seq"`
	ChecksumSHA256  string      `json:"checksum_sha256"`
	Results         []RankedHit `json:"results"`
	SearchLatencyMs float64     `json:"search_latency_ms"`
	DegradedMode    bool        `json:"degraded_mode"`
	Version         int64       `json:"version"`
	CreatedAt       time.Time   `json:"created_at"`
	UpdatedAt       time.Time   `json:"updated_at"`
}

// Handler serves R01-F14 Hybrid Lexical-Vector Search Adapter routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F14 to durable storage, auth guard, per-tenant resilience, and SSE ring.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

// ServeCreate executes BM25 + quantized vector RRF ranking and persists a tenant-scoped checkpoint.
func (h *Handler) ServeCreate(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if !h.res.AllowRate(p.TenantID) {
		prodruntime.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "tenant rate limit exceeded")
		return
	}

	var req CreateCheckpointRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, 2<<20, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	if strings.TrimSpace(req.IndexName) == "" || strings.TrimSpace(req.Query) == "" || len(req.Documents) == 0 {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_FAILED", "index_name, query, and non-empty documents are required")
		return
	}
	rrfK := req.RRFK
	if rrfK <= 0 {
		rrfK = defaultRRFK
	}
	topK := req.TopK
	if topK <= 0 || topK > len(req.Documents) {
		topK = len(req.Documents)
	}

	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	reqHash := prodruntime.ComputeRequestHash(rawBody)
	if idemKey != "" {
		existing, err := h.store.CheckIdempotency(r.Context(), p.TenantID, FeatureID, idemKey, reqHash)
		if err != nil {
			if errors.Is(err, db.ErrConflict) {
				prodruntime.WriteError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", err.Error())
				return
			}
			prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
			return
		}
		if existing != nil {
			prodruntime.WriteJSONReplay(w, http.StatusOK, existing.ResponseJSON)
			return
		}
	}

	degraded := h.res.IsCircuitOpen(p.TenantID) || h.res.IsDegraded(p.TenantID)
	hits := hybridRRF(req.Query, req.QueryVector, req.Documents, rrfK, degraded)
	if len(hits) > topK {
		hits = hits[:topK]
	}

	id := "f14-" + uuid.NewString()
	now := time.Now().UTC()
	sum := sha256.Sum256([]byte(p.TenantID + "|" + id + "|" + req.IndexName + "|" + req.Query))
	rec := CheckpointRecord{
		ID:              id,
		TenantID:        p.TenantID,
		ActorID:         p.ActorID,
		IndexName:       strings.TrimSpace(req.IndexName),
		Query:           strings.TrimSpace(req.Query),
		RRFK:            rrfK,
		DocCount:        len(req.Documents),
		CheckpointSeq:   1,
		ChecksumSHA256:  hex.EncodeToString(sum[:]),
		Results:         hits,
		SearchLatencyMs: float64(time.Since(start).Microseconds()) / 1000.0,
		DegradedMode:    degraded,
		Version:         1,
		CreatedAt:       now,
		UpdatedAt:       now,
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, rec)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "PERSIST_FAILED", err.Error())
		return
	}
	rec.Version = row.Version

	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      int64(len(req.Documents)),
		CostMicros: int64(len(req.Documents) * 50),
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), "/api/v2/gootrjberg/search", EventType, id, p.TenantID, map[string]any{
		"index_name":    rec.IndexName,
		"doc_count":     rec.DocCount,
		"degraded_mode": rec.DegradedMode,
	}))

	respBytes, _ := json.Marshal(rec)
	if idemKey != "" {
		_ = h.store.SaveIdempotency(r.Context(), db.IdempotencyRecord{
			TenantID:     p.TenantID,
			Scope:        FeatureID,
			Key:          idemKey,
			RequestHash:  reqHash,
			StatusCode:   http.StatusCreated,
			ResponseJSON: respBytes,
			CreatedAt:    now,
		})
	}

	prodruntime.WriteJSON(w, http.StatusCreated, rec)
}

// ServeList lists tenant-scoped search sync checkpoints and immutable usage totals.
func (h *Handler) ServeList(w http.ResponseWriter, r *http.Request) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	rows, err := h.store.ListRows(r.Context(), TableName, p.TenantID)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "LIST_FAILED", err.Error())
		return
	}
	items := make([]CheckpointRecord, 0, len(rows))
	for _, row := range rows {
		var rec CheckpointRecord
		if err := json.Unmarshal(row.Payload, &rec); err == nil {
			rec.Version = row.Version
			items = append(items, rec)
		}
	}
	units, cost := h.store.TotalUsage(r.Context(), p.TenantID, FeatureID)
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"tenant_id":         p.TenantID,
		"degraded_mode":     h.res.IsDegraded(p.TenantID),
		"usage_units":       units,
		"total_cost_micros": cost,
		"items":             items,
	})
}

// ServeGet retrieves a single tenant-scoped search sync checkpoint.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "search checkpoint not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var rec CheckpointRecord
	if err := json.Unmarshal(row.Payload, &rec); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "DECODE_FAILED", err.Error())
		return
	}
	rec.Version = row.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeUpdate advances a search sync checkpoint sequence with optimistic locking.
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	var req UpdateCheckpointRequest
	if _, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	if req.ExpectedVersion <= 0 || req.CheckpointSeq < 0 {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_FAILED", "expected_version > 0 and checkpoint_seq >= 0 are required")
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "search checkpoint not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var rec CheckpointRecord
	if err := json.Unmarshal(row.Payload, &rec); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "DECODE_FAILED", err.Error())
		return
	}
	if strings.TrimSpace(req.IndexName) != "" {
		rec.IndexName = strings.TrimSpace(req.IndexName)
	}
	rec.CheckpointSeq = req.CheckpointSeq
	rec.UpdatedAt = time.Now().UTC()
	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "UPDATE_FAILED", err.Error())
		return
	}
	rec.Version = updated.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeDelete soft-deletes a search checkpoint while preserving immutable usage ledger entries.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "search checkpoint not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "DELETE_FAILED", err.Error())
		return
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"deleted":                true,
		"id":                     id,
		"usage_ledger_preserved": true,
	})
}

func hybridRRF(query string, queryVec []float64, docs []SearchDocument, rrfK int, lexicalOnlyFallback bool) []RankedHit {
	qTerms := strings.Fields(strings.ToLower(query))
	type scored struct {
		idx int
		val float64
	}
	bm25List := make([]scored, len(docs))
	vecList := make([]scored, len(docs))
	for i, d := range docs {
		bm25List[i] = scored{idx: i, val: computeBM25Lite(qTerms, d.Text)}
		if !lexicalOnlyFallback && len(queryVec) > 0 && len(d.Vector) == len(queryVec) {
			vecList[i] = scored{idx: i, val: cosineSimilarity(queryVec, d.Vector)}
		}
	}

	sort.Slice(bm25List, func(i, j int) bool {
		if bm25List[i].val == bm25List[j].val {
			return docs[bm25List[i].idx].DocID < docs[bm25List[j].idx].DocID
		}
		return bm25List[i].val > bm25List[j].val
	})
	sort.Slice(vecList, func(i, j int) bool {
		if vecList[i].val == vecList[j].val {
			return docs[vecList[i].idx].DocID < docs[vecList[j].idx].DocID
		}
		return vecList[i].val > vecList[j].val
	})

	bm25Rank := make(map[int]int, len(docs))
	bm25Score := make(map[int]float64, len(docs))
	for r, s := range bm25List {
		bm25Rank[s.idx] = r + 1
		bm25Score[s.idx] = s.val
	}
	vecRank := make(map[int]int, len(docs))
	vecScore := make(map[int]float64, len(docs))
	for r, s := range vecList {
		vecRank[s.idx] = r + 1
		vecScore[s.idx] = s.val
	}

	hits := make([]RankedHit, len(docs))
	for i, d := range docs {
		score := 0.0
		if bm25Score[i] > 0 {
			score += 1.0 / float64(rrfK+bm25Rank[i])
		}
		if !lexicalOnlyFallback && len(queryVec) > 0 && len(d.Vector) == len(queryVec) && vecScore[i] > 0 {
			score += 1.0 / float64(rrfK+vecRank[i])
		}
		hits[i] = RankedHit{
			DocID:       d.DocID,
			BM25Score:   bm25Score[i],
			VectorScore: vecScore[i],
			RRFScore:    score,
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].RRFScore == hits[j].RRFScore {
			return hits[i].DocID < hits[j].DocID
		}
		return hits[i].RRFScore > hits[j].RRFScore
	})
	for i := range hits {
		hits[i].Rank = i + 1
	}
	return hits
}

func computeBM25Lite(queryTerms []string, docText string) float64 {
	if len(queryTerms) == 0 {
		return 0
	}
	tokens := strings.Fields(strings.ToLower(docText))
	if len(tokens) == 0 {
		return 0
	}
	tf := make(map[string]int, len(tokens))
	for _, tok := range tokens {
		tf[strings.Trim(tok, ".,;:!?\"'()[]{}")]++
	}
	const k1 = 1.5
	const b = 0.75
	docLenNorm := 1.0 - b + b*(float64(len(tokens))/20.0)
	var score float64
	for _, qt := range queryTerms {
		f := float64(tf[qt])
		if f > 0 {
			score += (f * (k1 + 1.0)) / (f + k1*docLenNorm)
		}
	}
	return score
}

func cosineSimilarity(a, b []float64) float64 {
	var dot, normA, normB float64
	for i := range a {
		dot += a[i] * b[i]
		normA += a[i] * a[i]
		normB += b[i] * b[i]
	}
	if normA == 0 || normB == 0 {
		return 0
	}
	return dot / (math.Sqrt(normA) * math.Sqrt(normB))
}
