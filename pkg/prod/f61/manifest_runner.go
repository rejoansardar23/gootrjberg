// Package f61 implements the production Gootrjberg feature module.
package f61

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/engine"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName implements the TableName contract for this production package.
	TableName = "gootrjberg_manifest_runs_f61"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.declarative_sql_graphql_to_pdf_manifest_runner.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/manifest-runner"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F61"
)

var allowedQueryKinds = map[string]bool{
	"sql":     true,
	"graphql": true,
	"http":    true,
}

var forbiddenSQLVerbs = []string{
	"INSERT ", "UPDATE ", "DELETE ", "DROP ", "ALTER ", "TRUNCATE ", "GRANT ", "REVOKE ", "CREATE ",
}

// ManifestQuery defines one declarative read-only data query in a report manifest.
type ManifestQuery struct {
	ID          string              `json:"id"`
	Kind        string              `json:"kind"`
	Query       string              `json:"query"`
	EndpointURL string              `json:"endpoint_url,omitempty"`
	DependsOn   []string            `json:"depends_on,omitempty"`
	Rows        []map[string]string `json:"rows,omitempty"`
}

// CreateRequest defines a declarative SQL/GraphQL-to-PDF manifest run.
type CreateRequest struct {
	ManifestName string          `json:"manifest_name"`
	TemplateID   string          `json:"template_id"`
	Queries      []ManifestQuery `json:"queries"`
}

// UpdateRequest updates a manifest run with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64           `json:"expected_version"`
	TemplateID      string          `json:"template_id,omitempty"`
	Queries         []ManifestQuery `json:"queries,omitempty"`
}

// Record persists an executed manifest run with Kahn DAG order, SSRF verification, and QPDF-verified PDF.
type Record struct {
	ID             string          `json:"id"`
	TenantID       string          `json:"tenant_id"`
	ActorID        string          `json:"actor_id"`
	Version        int64           `json:"version"`
	ManifestName   string          `json:"manifest_name"`
	TemplateID     string          `json:"template_id"`
	Queries        []ManifestQuery `json:"queries"`
	ExecutionOrder []string        `json:"execution_order"`
	QueryCount     int             `json:"query_count"`
	RowCount       int             `json:"row_count"`
	SSRFChecked    bool            `json:"ssrf_checked"`
	PDFBytes       int             `json:"pdf_bytes"`
	PDFSHA256      string          `json:"pdf_sha256"`
	QPDFVerified   bool            `json:"qpdf_verified"`
	QPDFEngine     string          `json:"qpdf_engine"`
	DegradedMode   bool            `json:"degraded_mode"`
	LatencyMS      float64         `json:"latency_ms"`
	CreatedAt      time.Time       `json:"created_at"`
	UpdatedAt      time.Time       `json:"updated_at"`
}

// Handler serves R01-F61 Declarative SQL/GraphQL-to-PDF Manifest Runner routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler implements the NewHandler contract for this production package.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

// ServeCreate implements the ServeCreate contract for this production package.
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
	var req CreateRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, 2<<20, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	norm, order, err := validateAndOrderManifest(req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}

	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	reqHash := prodruntime.ComputeRequestHash(rawBody)
	if idemKey != "" {
		existing, err := h.store.CheckIdempotency(r.Context(), p.TenantID, FeatureID, idemKey, reqHash)
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", err.Error())
			return
		}
		if err != nil {
			prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
			return
		}
		if existing != nil {
			prodruntime.WriteJSONReplay(w, http.StatusOK, existing.ResponseJSON)
			return
		}
	}

	degraded := h.res.IsDegraded(p.TenantID) || h.res.IsCircuitOpen(p.TenantID)
	rendered, err := renderManifestPDF(r.Context(), norm.ManifestName, norm.TemplateID, norm.Queries, order)
	if err != nil {
		h.res.RecordFailure(p.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "MANIFEST_RENDER_ERROR", err.Error())
		return
	}
	h.res.RecordSuccess(p.TenantID)

	now := time.Now().UTC()
	id := "f61-" + uuid.NewString()
	rec := Record{
		ID:             id,
		TenantID:       p.TenantID,
		ActorID:        p.ActorID,
		Version:        1,
		ManifestName:   norm.ManifestName,
		TemplateID:     norm.TemplateID,
		Queries:        norm.Queries,
		ExecutionOrder: order,
		QueryCount:     len(norm.Queries),
		RowCount:       rendered.rowCount,
		SSRFChecked:    true,
		PDFBytes:       len(rendered.pdfBytes),
		PDFSHA256:      rendered.pdfSHA,
		QPDFVerified:   rendered.qpdfRes.Valid,
		QPDFEngine:     rendered.qpdfRes.Engine,
		DegradedMode:   degraded,
		LatencyMS:      float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:      now,
		UpdatedAt:      now,
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, rec)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = row.Version

	units := int64(len(norm.Queries))
	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      units,
		CostMicros: units * 200,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"action":          "manifest.executed",
		"execution_order": rec.ExecutionOrder,
		"row_count":       rec.RowCount,
		"qpdf_verified":   rec.QPDFVerified,
	}))

	encoded, _ := json.Marshal(rec)
	if idemKey != "" {
		_ = h.store.SaveIdempotency(r.Context(), db.IdempotencyRecord{
			TenantID:     p.TenantID,
			Scope:        FeatureID,
			Key:          idemKey,
			RequestHash:  reqHash,
			StatusCode:   http.StatusCreated,
			ResponseJSON: encoded,
			CreatedAt:    now,
		})
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusCreated)
	_, _ = w.Write(encoded)
}

// ServeList implements the ServeList contract for this production package.
func (h *Handler) ServeList(w http.ResponseWriter, r *http.Request) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if !h.res.AllowRate(p.TenantID) {
		prodruntime.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "tenant rate limit exceeded")
		return
	}
	rows, err := h.store.ListRows(r.Context(), TableName, p.TenantID)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	items := make([]Record, 0, len(rows))
	for _, row := range rows {
		var rec Record
		if json.Unmarshal(row.Payload, &rec) == nil {
			rec.Version = row.Version
			items = append(items, rec)
		}
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"items": items, "count": len(items)})
}

// ServeGet implements the ServeGet contract for this production package.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if !h.res.AllowRate(p.TenantID) {
		prodruntime.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "tenant rate limit exceeded")
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, strings.TrimSpace(id))
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "manifest run not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	var rec Record
	if err := json.Unmarshal(row.Payload, &rec); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "DECODE_ERROR", err.Error())
		return
	}
	rec.Version = row.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeUpdate implements the ServeUpdate contract for this production package.
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request, id string) {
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
	var req UpdateRequest
	if _, err := prodruntime.DecodeStrictJSON(r.Body, 2<<20, &req); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	if req.ExpectedVersion <= 0 {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "expected_version must be >= 1")
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, strings.TrimSpace(id))
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "manifest run not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	var rec Record
	if err := json.Unmarshal(row.Payload, &rec); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "DECODE_ERROR", err.Error())
		return
	}
	if strings.TrimSpace(req.TemplateID) != "" {
		rec.TemplateID = strings.TrimSpace(req.TemplateID)
	}
	if len(req.Queries) > 0 {
		rec.Queries = req.Queries
	}
	norm, order, err := validateAndOrderManifest(CreateRequest{
		ManifestName: rec.ManifestName,
		TemplateID:   rec.TemplateID,
		Queries:      rec.Queries,
	})
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	rendered, err := renderManifestPDF(r.Context(), norm.ManifestName, norm.TemplateID, norm.Queries, order)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "MANIFEST_RENDER_ERROR", err.Error())
		return
	}

	now := time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1
	rec.Queries = norm.Queries
	rec.ExecutionOrder = order
	rec.QueryCount = len(norm.Queries)
	rec.RowCount = rendered.rowCount
	rec.PDFBytes = len(rendered.pdfBytes)
	rec.PDFSHA256 = rendered.pdfSHA
	rec.QPDFVerified = rendered.qpdfRes.Valid
	rec.QPDFEngine = rendered.qpdfRes.Engine
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = now

	updatedRow, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, rec.ID, req.ExpectedVersion, rec)
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updatedRow.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeDelete implements the ServeDelete contract for this production package.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if !h.res.AllowRate(p.TenantID) {
		prodruntime.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "tenant rate limit exceeded")
		return
	}
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, strings.TrimSpace(id)); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "manifest run not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": strings.TrimSpace(id), "deleted": true})
}

// ServeEvents implements the ServeEvents contract for this production package.
func (h *Handler) ServeEvents(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, strings.TrimSpace(id))
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "manifest run not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	var rec Record
	_ = json.Unmarshal(row.Payload, &rec)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	ev := prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, rec.ID, p.TenantID, map[string]any{
		"status":          "completed",
		"execution_order": rec.ExecutionOrder,
		"row_count":       rec.RowCount,
		"pdf_sha256":      rec.PDFSHA256,
	})
	raw, _ := json.Marshal(ev)
	_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", EventType, string(raw))
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

type manifestRenderResult struct {
	rowCount int
	pdfBytes []byte
	pdfSHA   string
	qpdfRes  engine.QPDFCheckResult
}

func renderManifestPDF(ctx context.Context, name, templateID string, queries []ManifestQuery, order []string) (manifestRenderResult, error) {
	byID := make(map[string]ManifestQuery, len(queries))
	for _, q := range queries {
		byID[q.ID] = q
	}
	lines := []string{
		fmt.Sprintf("Manifest: %s | Template: %s", name, templateID),
		fmt.Sprintf("Execution Order (Kahn DAG): %s", strings.Join(order, " -> ")),
	}
	totalRows := 0
	for _, qid := range order {
		q := byID[qid]
		lines = append(lines, fmt.Sprintf("[%s:%s] %s", q.ID, strings.ToUpper(q.Kind), q.Query))
		for idx, row := range q.Rows {
			totalRows++
			keys := make([]string, 0, len(row))
			for k := range row {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			parts := make([]string, 0, len(keys))
			for _, k := range keys {
				parts = append(parts, fmt.Sprintf("%s=%s", k, row[k]))
			}
			lines = append(lines, fmt.Sprintf("  row[%d]: %s", idx+1, strings.Join(parts, ", ")))
		}
	}
	pdfBytes, err := engine.BuildPDF([][]string{lines}, engine.PDFOptions{
		Title:   name,
		Subject: "Declarative SQL/GraphQL Manifest Report",
	})
	if err != nil {
		return manifestRenderResult{}, err
	}
	qpdfRes, err := engine.RunQPDFCheck(ctx, pdfBytes)
	if err != nil {
		return manifestRenderResult{}, err
	}
	sum := sha256.Sum256(pdfBytes)
	return manifestRenderResult{
		rowCount: totalRows,
		pdfBytes: pdfBytes,
		pdfSHA:   hex.EncodeToString(sum[:]),
		qpdfRes:  qpdfRes,
	}, nil
}

// ValidateSSRFURL rejects non-HTTPS schemes and private/loopback/link-local hosts.
func ValidateSSRFURL(rawURL string) error {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid endpoint_url: %w", err)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("endpoint_url must use https scheme")
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return fmt.Errorf("endpoint_url host %q blocked by SSRF policy", host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
			return fmt.Errorf("endpoint_url IP %q blocked by SSRF policy", host)
		}
	}
	return nil
}

func validateAndOrderManifest(req CreateRequest) (CreateRequest, []string, error) {
	req.ManifestName = strings.TrimSpace(req.ManifestName)
	req.TemplateID = strings.TrimSpace(req.TemplateID)
	if req.ManifestName == "" || req.TemplateID == "" {
		return req, nil, fmt.Errorf("manifest_name and template_id are required")
	}
	if len(req.Queries) == 0 || len(req.Queries) > 50 {
		return req, nil, fmt.Errorf("queries must contain between 1 and 50 items")
	}

	seen := make(map[string]bool, len(req.Queries))
	normQueries := make([]ManifestQuery, 0, len(req.Queries))
	for i, q := range req.Queries {
		q.ID = strings.TrimSpace(q.ID)
		q.Kind = strings.ToLower(strings.TrimSpace(q.Kind))
		q.Query = strings.TrimSpace(q.Query)
		q.EndpointURL = strings.TrimSpace(q.EndpointURL)
		if q.ID == "" || q.Query == "" {
			return req, nil, fmt.Errorf("query %d requires id and query", i+1)
		}
		if seen[q.ID] {
			return req, nil, fmt.Errorf("duplicate query id %q", q.ID)
		}
		seen[q.ID] = true
		if !allowedQueryKinds[q.Kind] {
			return req, nil, fmt.Errorf("query %q unsupported kind %q", q.ID, q.Kind)
		}
		if q.Kind == "sql" {
			upper := strings.ToUpper(q.Query) + " "
			for _, verb := range forbiddenSQLVerbs {
				if strings.Contains(upper, verb) {
					return req, nil, fmt.Errorf("query %q violates read-only SQL policy", q.ID)
				}
			}
		}
		if q.Kind == "graphql" && strings.HasPrefix(strings.ToLower(q.Query), "mutation") {
			return req, nil, fmt.Errorf("query %q violates read-only GraphQL policy", q.ID)
		}
		if err := ValidateSSRFURL(q.EndpointURL); err != nil {
			return req, nil, fmt.Errorf("query %q: %w", q.ID, err)
		}
		normQueries = append(normQueries, q)
	}

	// Kahn's topological sort for dependency DAG validation
	inDeg := make(map[string]int, len(normQueries))
	adj := make(map[string][]string, len(normQueries))
	for _, q := range normQueries {
		inDeg[q.ID] = 0
	}
	for _, q := range normQueries {
		for _, dep := range q.DependsOn {
			dep = strings.TrimSpace(dep)
			if !seen[dep] {
				return req, nil, fmt.Errorf("query %q depends on unknown query %q", q.ID, dep)
			}
			adj[dep] = append(adj[dep], q.ID)
			inDeg[q.ID]++
		}
	}

	queue := make([]string, 0, len(normQueries))
	for id, deg := range inDeg {
		if deg == 0 {
			queue = append(queue, id)
		}
	}
	sort.Strings(queue)

	order := make([]string, 0, len(normQueries))
	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]
		order = append(order, curr)
		for _, nxt := range adj[curr] {
			inDeg[nxt]--
			if inDeg[nxt] == 0 {
				queue = append(queue, nxt)
				sort.Strings(queue)
			}
		}
	}
	if len(order) != len(normQueries) {
		return req, nil, fmt.Errorf("query dependency cycle detected")
	}
	req.Queries = normQueries
	return req, order, nil
}
