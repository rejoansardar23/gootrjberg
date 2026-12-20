// Package f28 implements the production Gootrjberg feature module.
package f28

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	// TableName is the durable SQL table for R01-F28 LightRAG graph entities.
	TableName = "gootrjberg_graph_sync_entities_f28"
	// EventType is the CloudEvents v1.0 type for R01-F28.
	EventType = "com.signet.r01.r42_lightrag_multi_hop_context_enrichment.v1"
	// FeatureID identifies Feature 28.
	FeatureID = "R01-F28"
)

// CreateGraphRequest validates a LightRAG multi-hop context enrichment request.
type CreateGraphRequest struct {
	GraphName  string              `json:"graph_name"`
	SeedEntity string              `json:"seed_entity"`
	MaxHops    int                 `json:"max_hops,omitempty"`
	EnforceDAG bool                `json:"enforce_dag,omitempty"`
	Edges      map[string][]string `json:"edges"`
}

// UpdateGraphRequest updates a persisted graph enrichment snapshot with optimistic locking.
type UpdateGraphRequest struct {
	ExpectedVersion int64               `json:"expected_version"`
	SeedEntity      string              `json:"seed_entity,omitempty"`
	MaxHops         int                 `json:"max_hops,omitempty"`
	EnforceDAG      bool                `json:"enforce_dag,omitempty"`
	Edges           map[string][]string `json:"edges,omitempty"`
}

// GraphEnrichmentRecord is persisted in gootrjberg_graph_sync_entities_f28.
type GraphEnrichmentRecord struct {
	ID               string              `json:"id"`
	TenantID         string              `json:"tenant_id"`
	ActorID          string              `json:"actor_id"`
	GraphName        string              `json:"graph_name"`
	SeedEntity       string              `json:"seed_entity"`
	MaxHops          int                 `json:"max_hops"`
	EffectiveHops    int                 `json:"effective_hops"`
	Edges            map[string][]string `json:"edges"`
	ReachedEntities  []string            `json:"reached_entities"`
	TopologicalOrder []string            `json:"topological_order,omitempty"`
	GraphSHA256      string              `json:"graph_sha256"`
	DegradedMode     bool                `json:"degraded_mode"`
	LatencyMS        float64             `json:"latency_ms"`
	Version          int64               `json:"version"`
	CreatedAt        time.Time           `json:"created_at"`
	UpdatedAt        time.Time           `json:"updated_at"`
}

// Handler serves R01-F28 LightRAG Multi-Hop Context Enrichment routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F28 to durable storage, auth guard, resilience, and SSE ring.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

// TraverseMultiHop runs deterministic BFS from seed up to maxHops and returns sorted reached entities.
func TraverseMultiHop(edges map[string][]string, seed string, maxHops int) []string {
	type qItem struct {
		node  string
		depth int
	}
	visited := map[string]bool{seed: true}
	queue := []qItem{{node: seed, depth: 0}}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if cur.depth >= maxHops {
			continue
		}
		for _, nxt := range edges[cur.node] {
			n := strings.TrimSpace(nxt)
			if n != "" && !visited[n] {
				visited[n] = true
				queue = append(queue, qItem{node: n, depth: cur.depth + 1})
			}
		}
	}
	out := make([]string, 0, len(visited))
	for k := range visited {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func computeGraphDigest(graphName, seed string, reached []string) string {
	sum := sha256.Sum256([]byte(graphName + "|" + seed + "|" + strings.Join(reached, ",")))
	return hex.EncodeToString(sum[:])
}

// ServeCreate executes multi-hop BFS enrichment (with optional Kahn DAG validation) and persists the snapshot.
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

	var req CreateGraphRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	graphName := strings.TrimSpace(req.GraphName)
	seed := strings.TrimSpace(req.SeedEntity)
	if graphName == "" || seed == "" || strings.Contains(graphName, "..") || len(req.Edges) == 0 {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_FAILED", "graph_name, seed_entity, and non-empty edges are required")
		return
	}
	maxHops := req.MaxHops
	if maxHops <= 0 {
		maxHops = 2
	}
	if maxHops > 3 {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_MAX_HOPS", "max_hops must be between 1 and 3")
		return
	}

	var topo []string
	if req.EnforceDAG {
		order, err := prodruntime.ValidateDAG(req.Edges)
		if err != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "DAG_CYCLE_DETECTED", err.Error())
			return
		}
		topo = order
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
	effHops := maxHops
	if degraded && effHops > 1 {
		effHops = 1
	}
	reached := TraverseMultiHop(req.Edges, seed, effHops)
	id := "f28-" + uuid.NewString()
	now := time.Now().UTC()
	rec := GraphEnrichmentRecord{
		ID:               id,
		TenantID:         p.TenantID,
		ActorID:          p.ActorID,
		GraphName:        graphName,
		SeedEntity:       seed,
		MaxHops:          maxHops,
		EffectiveHops:    effHops,
		Edges:            req.Edges,
		ReachedEntities:  reached,
		TopologicalOrder: topo,
		GraphSHA256:      computeGraphDigest(graphName, seed, reached),
		DegradedMode:     degraded,
		LatencyMS:        float64(time.Since(start).Microseconds()) / 1000.0,
		Version:          1,
		CreatedAt:        now,
		UpdatedAt:        now,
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
		Units:      int64(len(reached)),
		CostMicros: int64(len(reached)) * 35,
		TraceID:    id,
		CreatedAt:  now,
	})
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), "/api/v2/gootrjberg/lightrag-graph", EventType, id, p.TenantID, map[string]any{
		"id":            rec.ID,
		"graph_name":    rec.GraphName,
		"reached_count": len(rec.ReachedEntities),
		"graph_sha256":  rec.GraphSHA256,
		"version":       rec.Version,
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

// ServeList lists tenant-scoped LightRAG graph enrichment snapshots.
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
	items := make([]GraphEnrichmentRecord, 0, len(rows))
	for _, row := range rows {
		var rec GraphEnrichmentRecord
		if json.Unmarshal(row.Payload, &rec) == nil {
			rec.Version = row.Version
			items = append(items, rec)
		}
	}
	units, cost := h.store.TotalUsage(r.Context(), p.TenantID, FeatureID)
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"feature_id":        FeatureID,
		"tenant_id":         p.TenantID,
		"count":             len(items),
		"total_units":       units,
		"total_cost_micros": cost,
		"items":             items,
	})
}

// ServeGet returns a single tenant-scoped graph enrichment snapshot.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "graph snapshot not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var rec GraphEnrichmentRecord
	_ = json.Unmarshal(row.Payload, &rec)
	rec.Version = row.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeUpdate updates a graph snapshot under optimistic version locking.
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request, id string) {
	start := time.Now()
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	var req UpdateGraphRequest
	if _, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	if req.ExpectedVersion < 1 {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_FAILED", "expected_version must be >= 1")
		return
	}
	existing, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "graph snapshot not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var rec GraphEnrichmentRecord
	_ = json.Unmarshal(existing.Payload, &rec)
	if req.SeedEntity != "" {
		rec.SeedEntity = strings.TrimSpace(req.SeedEntity)
	}
	if req.MaxHops > 0 {
		if req.MaxHops > 3 {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_MAX_HOPS", "max_hops must be between 1 and 3")
			return
		}
		rec.MaxHops = req.MaxHops
	}
	if req.Edges != nil {
		if len(req.Edges) == 0 {
			prodruntime.WriteError(w, http.StatusBadRequest, "EMPTY_EDGES", "edges cannot be empty")
			return
		}
		rec.Edges = req.Edges
	}
	if req.EnforceDAG {
		order, err := prodruntime.ValidateDAG(rec.Edges)
		if err != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "DAG_CYCLE_DETECTED", err.Error())
			return
		}
		rec.TopologicalOrder = order
	}
	rec.EffectiveHops = rec.MaxHops
	rec.ReachedEntities = TraverseMultiHop(rec.Edges, rec.SeedEntity, rec.EffectiveHops)
	rec.GraphSHA256 = computeGraphDigest(rec.GraphName, rec.SeedEntity, rec.ReachedEntities)
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "graph snapshot not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "UPDATE_FAILED", err.Error())
		return
	}
	rec.Version = updated.Version
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), "/api/v2/gootrjberg/lightrag-graph", EventType, id, p.TenantID, map[string]any{
		"id":            rec.ID,
		"reached_count": len(rec.ReachedEntities),
		"version":       rec.Version,
	}))
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeDelete soft-deletes a graph enrichment snapshot without refunding usage.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "graph snapshot not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "DELETE_FAILED", err.Error())
		return
	}
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), "/api/v2/gootrjberg/lightrag-graph", EventType, id, p.TenantID, map[string]any{"id": id, "deleted": true}))
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": id, "deleted": true})
}
