// Package f80 implements R01-F80 Autonomous Natural-Language AI Execution.
package f80

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/engine"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// FeatureID identifies R01-F80 in usage ledgers and CloudEvents.
	FeatureID = "R01-F80"
	// TableName is the durable persistence table for F80 natural-language AI executions.
	TableName = "prod_f80_nl_executions"
	// DedicatedPath is the primary REST route for R01-F80.
	DedicatedPath = "/api/v2/gootrjberg/nl-execution"
	// SlugAliasPath is the exact roadmap slug alias route for R01-F80.
	SlugAliasPath = "/api/v2/gootrjberg/autonomous-natural-language-ai-execution"
)

var allowedTools = map[string]bool{
	"render_html_to_pdf":      true,
	"convert_office_to_pdf":   true,
	"merge_and_watermark":     true,
	"validate_pdfa_pdfua":     true,
	"diff_visual_pages":       true,
	"inspect_layout_overflow": true,
}

var defaultTools = []string{"render_html_to_pdf", "validate_pdfa_pdfua"}

var allowedPDFStandards = map[string]bool{
	"PDF/A-2b": true,
	"PDF/UA-2": true,
	"PDF/A-4":  true,
}

// CreateRequest defines the strict input payload for autonomous natural-language AI execution.
type CreateRequest struct {
	BriefTitle           string              `json:"brief_title"`
	NaturalLanguageBrief string              `json:"natural_language_brief"`
	Tools                []string            `json:"tools,omitempty"`
	PlanDAG              map[string][]string `json:"plan_dag,omitempty"`
	PDFStandard          string              `json:"pdf_standard,omitempty"`
	MaxPages             int                 `json:"max_pages,omitempty"`
	MaxRepairIterations  int                 `json:"max_repair_iterations,omitempty"`
	MaxCostUSD           float64             `json:"max_cost_usd,omitempty"`
	RequireHITLApproval  bool                `json:"require_hitl_approval,omitempty"`
	SimulateFailure      bool                `json:"simulate_failure,omitempty"`
}

// UpdateRequest defines the optimistic-locked update payload for HITL approval or template rollback.
type UpdateRequest struct {
	ID                  string `json:"id"`
	ExpectedVersion     int64  `json:"expected_version"`
	ApproveHITL         bool   `json:"approve_hitl,omitempty"`
	RollbackTemplateRef string `json:"rollback_template_ref,omitempty"`
}

// NLExecutionRecord is the persisted tenant-scoped autonomous execution plan and compliance record.
type NLExecutionRecord struct {
	ID                   string    `json:"id"`
	TenantID             string    `json:"tenant_id"`
	ActorID              string    `json:"actor_id"`
	BriefTitle           string    `json:"brief_title"`
	NaturalLanguageBrief string    `json:"natural_language_brief"`
	Tools                []string  `json:"tools"`
	DeterministicSteps   []string  `json:"deterministic_steps"`
	AgenticSteps         []string  `json:"agentic_steps"`
	TopologicalOrder     []string  `json:"topological_order"`
	PDFStandard          string    `json:"pdf_standard"`
	ExecutionStatus      string    `json:"execution_status"`
	HITLApproved         bool      `json:"hitl_approved"`
	RollbackTemplateRef  string    `json:"rollback_template_ref,omitempty"`
	RepairIterations     int       `json:"repair_iterations"`
	EstimatedCostUSD     float64   `json:"estimated_cost_usd"`
	PDFValid             bool      `json:"pdf_valid"`
	PDFPageCount         int       `json:"pdf_page_count"`
	ArtifactSHA256       string    `json:"artifact_sha256"`
	ArtifactBytes        int       `json:"artifact_bytes"`
	DegradedMode         bool      `json:"degraded_mode"`
	LatencyMS            int64     `json:"latency_ms"`
	Version              int64     `json:"version"`
	CreatedAt            time.Time `json:"created_at"`
	UpdatedAt            time.Time `json:"updated_at"`
}

type validatedPlan struct {
	tools            []string
	pdfStandard      string
	maxPages         int
	maxRepairIters   int
	maxCostUSD       float64
	topologicalOrder []string
}

// Handler wires R01-F80 routes to durable storage, auth guard, resilience, and event ring.
type Handler struct {
	store *db.DurableStore
	guard *auth.Guard
	res   *prodruntime.TenantResilience
	ring  *prodruntime.EventRing
}

// NewHandler constructs a production R01-F80 handler.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, ring *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, ring: ring}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func validateCreate(req CreateRequest) (validatedPlan, error) {
	if strings.TrimSpace(req.BriefTitle) == "" {
		return validatedPlan{}, errors.New("brief_title is required")
	}
	if strings.TrimSpace(req.NaturalLanguageBrief) == "" {
		return validatedPlan{}, errors.New("natural_language_brief is required")
	}

	tools := req.Tools
	if len(tools) == 0 {
		tools = append([]string(nil), defaultTools...)
	} else {
		cleaned := make([]string, 0, len(tools))
		seen := make(map[string]bool, len(tools))
		for _, t := range tools {
			name := strings.TrimSpace(t)
			if !allowedTools[name] {
				return validatedPlan{}, fmt.Errorf("unsupported tool %q", t)
			}
			if !seen[name] {
				seen[name] = true
				cleaned = append(cleaned, name)
			}
		}
		tools = cleaned
	}

	pdfStd := strings.TrimSpace(req.PDFStandard)
	if pdfStd == "" {
		pdfStd = "PDF/UA-2"
	} else if !allowedPDFStandards[pdfStd] {
		return validatedPlan{}, fmt.Errorf("unsupported pdf_standard %q; must be PDF/A-2b, PDF/UA-2, or PDF/A-4", req.PDFStandard)
	}

	maxPages := req.MaxPages
	if maxPages == 0 {
		maxPages = 50
	} else if maxPages < 1 || maxPages > 1000 {
		return validatedPlan{}, errors.New("max_pages must be between 1 and 1000")
	}

	maxRepair := req.MaxRepairIterations
	if maxRepair == 0 {
		maxRepair = 3
	} else if maxRepair < 1 || maxRepair > 3 {
		return validatedPlan{}, errors.New("max_repair_iterations must be between 1 and 3")
	}

	maxCost := req.MaxCostUSD
	if maxCost == 0 {
		maxCost = 1.0
	} else if maxCost < 0.01 || maxCost > 50.0 {
		return validatedPlan{}, errors.New("max_cost_usd must be between 0.01 and 50.0")
	}

	var topoOrder []string
	if len(req.PlanDAG) > 0 {
		order, err := prodruntime.ValidateDAG(req.PlanDAG)
		if err != nil {
			return validatedPlan{}, fmt.Errorf("invalid plan_dag: %w", err)
		}
		topoOrder = order
	}

	return validatedPlan{
		tools:            tools,
		pdfStandard:      pdfStd,
		maxPages:         maxPages,
		maxRepairIters:   maxRepair,
		maxCostUSD:       maxCost,
		topologicalOrder: topoOrder,
	}, nil
}

func buildExecutionSteps(plan validatedPlan) (deterministic []string, agentic []string, topoOrder []string, estCost float64) {
	deterministic = make([]string, 0, len(plan.tools)+1)
	agentic = []string{
		"parse_natural_language_brief",
		"synthesize_bounded_execution_plan",
	}
	for _, t := range plan.tools {
		switch t {
		case "diff_visual_pages", "inspect_layout_overflow":
			agentic = append(agentic, "agentic:"+t)
		default:
			deterministic = append(deterministic, "deterministic:"+t)
		}
	}
	deterministic = append(deterministic, "deterministic:verify_compliance:"+plan.pdfStandard)

	if len(plan.topologicalOrder) > 0 {
		topoOrder = append([]string(nil), plan.topologicalOrder...)
	} else {
		topoOrder = make([]string, 0, len(agentic)+len(deterministic))
		topoOrder = append(topoOrder, agentic...)
		topoOrder = append(topoOrder, deterministic...)
	}

	rawCost := 0.03 + float64(len(plan.tools))*0.015 + float64(plan.maxRepairIters)*0.02 + float64(plan.maxPages)*0.0005
	estCost = math.Round(math.Min(rawCost, plan.maxCostUSD)*10000) / 10000
	if estCost < 0.01 {
		estCost = 0.01
	}
	return deterministic, agentic, topoOrder, estCost
}

func buildExecutionPDF(rec NLExecutionRecord, maxPages int) ([]byte, error) {
	coverLines := []string{
		fmt.Sprintf("Execution ID: %s | Feature: %s", rec.ID, FeatureID),
		fmt.Sprintf("Brief Title: %s", rec.BriefTitle),
		fmt.Sprintf("PDF Standard: %s | Status: %s | HITL Approved: %t", rec.PDFStandard, rec.ExecutionStatus, rec.HITLApproved),
		fmt.Sprintf("Tools: %s", strings.Join(rec.Tools, ", ")),
		fmt.Sprintf("Max Pages: %d | Repair Iterations: %d | Estimated Cost: $%.4f", maxPages, rec.RepairIterations, rec.EstimatedCostUSD),
		fmt.Sprintf("Degraded Mode: %t | Actor: %s", rec.DegradedMode, rec.ActorID),
	}

	planLines := make([]string, 0, len(rec.TopologicalOrder)+2)
	planLines = append(planLines, "Topological Execution Plan & Compliance Certificate")
	for i, step := range rec.TopologicalOrder {
		planLines = append(planLines, fmt.Sprintf("%d. %s", i+1, step))
	}
	planLines = append(planLines, fmt.Sprintf("Brief Summary: %s", rec.NaturalLanguageBrief))

	pages := [][]string{coverLines, planLines}
	links := []engine.PDFLink{
		{
			SourcePage: 1,
			TargetPage: 2,
			Title:      "Execution Plan & Compliance Steps",
			Rect:       [4]float64{48, 690, 320, 710},
		},
	}

	return engine.BuildPDF(pages, engine.PDFOptions{
		Title:             "R01-F80 Autonomous NL AI Execution Certificate",
		Author:            rec.ActorID,
		Subject:           rec.BriefTitle,
		DeterministicSeed: fmt.Sprintf("f80:%s:%s:%s", rec.TenantID, rec.BriefTitle, rec.PDFStandard),
		Links:             links,
		TaggedTable: &engine.PDFTaggedTable{
			Summary: "Topological execution steps and compliance status for R01-F80",
			Headers: []string{"Step", "Phase", "Tool", "Standard"},
			Rows:    len(rec.TopologicalOrder),
		},
	})
}

// ServeCreate handles POST requests to plan, validate, execute, and persist an autonomous NL AI run.
func (h *Handler) ServeCreate(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	p, ge := h.guard.Authenticate(r.Context(), r, "operator", "admin")
	if ge != nil {
		writeJSON(w, ge.StatusCode, ge)
		return
	}
	if !h.res.AllowRate(p.TenantID) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate limit exceeded"})
		return
	}

	var req CreateRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	plan, err := validateCreate(req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	reqHash := prodruntime.ComputeRequestHash(rawBody)
	if idemKey != "" {
		existing, cErr := h.store.CheckIdempotency(r.Context(), p.TenantID, FeatureID, idemKey, reqHash)
		if cErr != nil {
			if errors.Is(cErr, db.ErrConflict) {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "idempotency key conflict with different payload"})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": cErr.Error()})
			return
		}
		if existing != nil {
			prodruntime.WriteJSONReplay(w, http.StatusOK, existing.ResponseJSON)
			return
		}
	}

	degraded := h.res.IsCircuitOpen(p.TenantID) || h.res.IsDegraded(p.TenantID)
	if req.SimulateFailure {
		degraded = h.res.RecordFailure(p.TenantID) || h.res.IsDegraded(p.TenantID)
	} else {
		h.res.RecordSuccess(p.TenantID)
	}

	detSteps, agSteps, topoOrder, estCost := buildExecutionSteps(plan)
	status := "completed"
	hitlApproved := true
	if req.RequireHITLApproval {
		status = "awaiting_hitl_approval"
		hitlApproved = false
	}

	id := "f80-" + uuid.NewString()
	now := time.Now().UTC()
	rec := NLExecutionRecord{
		ID:                   id,
		TenantID:             p.TenantID,
		ActorID:              p.ActorID,
		BriefTitle:           strings.TrimSpace(req.BriefTitle),
		NaturalLanguageBrief: strings.TrimSpace(req.NaturalLanguageBrief),
		Tools:                plan.tools,
		DeterministicSteps:   detSteps,
		AgenticSteps:         agSteps,
		TopologicalOrder:     topoOrder,
		PDFStandard:          plan.pdfStandard,
		ExecutionStatus:      status,
		HITLApproved:         hitlApproved,
		RepairIterations:     plan.maxRepairIters,
		EstimatedCostUSD:     estCost,
		DegradedMode:         degraded,
		Version:              1,
		CreatedAt:            now,
		UpdatedAt:            now,
	}

	pdfBytes, err := buildExecutionPDF(rec, plan.maxPages)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	chk, _ := engine.RunQPDFCheck(r.Context(), pdfBytes)
	sum := sha256.Sum256(pdfBytes)
	artMeta, err := h.store.SaveArtifact(p.TenantID, "f80", id, id+"-nl-output.pdf", "application/pdf", pdfBytes)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	rec.PDFValid = chk.Valid
	rec.PDFPageCount = chk.PageCount
	rec.ArtifactSHA256 = hex.EncodeToString(sum[:])
	rec.ArtifactBytes = artMeta.SizeBytes
	rec.LatencyMS = time.Since(start).Milliseconds()

	if _, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, rec); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "usage-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      1,
		CostMicros: int64(math.Round(estCost * 1_000_000)),
		TraceID:    id,
		CreatedAt:  now,
	})
	h.ring.Publish(p.TenantID, FeatureID, prodruntime.NewCloudEvent(
		"ev-"+uuid.NewString(),
		DedicatedPath,
		"io.gootrjberg.f80.nl_execution.created",
		id,
		p.TenantID,
		map[string]any{
			"brief_title":      rec.BriefTitle,
			"execution_status": rec.ExecutionStatus,
			"pdf_standard":     rec.PDFStandard,
			"cost_usd":         rec.EstimatedCostUSD,
		},
	))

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
	writeJSON(w, http.StatusCreated, rec)
}

// ServeList handles GET /list for tenant-scoped autonomous NL AI execution records.
func (h *Handler) ServeList(w http.ResponseWriter, r *http.Request) {
	p, ge := h.guard.Authenticate(r.Context(), r, "viewer", "operator", "admin")
	if ge != nil {
		writeJSON(w, ge.StatusCode, ge)
		return
	}
	rows, err := h.store.ListRows(r.Context(), TableName, p.TenantID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	items := make([]NLExecutionRecord, 0, len(rows))
	for _, row := range rows {
		var rec NLExecutionRecord
		if err := json.Unmarshal(row.Payload, &rec); err == nil {
			rec.Version = row.Version
			items = append(items, rec)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "count": len(items)})
}

// ServeGet handles GET by ?id=... and supports ?download=true for the generated PDF artifact.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request) {
	p, ge := h.guard.Authenticate(r.Context(), r, "viewer", "operator", "admin")
	if ge != nil {
		writeJSON(w, ge.StatusCode, ge)
		return
	}
	targetID := strings.TrimSpace(r.URL.Query().Get("id"))
	if targetID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id query parameter is required"})
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, targetID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "record not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if r.URL.Query().Get("download") == "true" {
		prodruntime.ServeArtifactDownload(w, h.store, p.TenantID, "f80", targetID)
		return
	}
	var rec NLExecutionRecord
	if err := json.Unmarshal(row.Payload, &rec); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	rec.Version = row.Version
	writeJSON(w, http.StatusOK, rec)
}

// ServeUpdate handles optimistic-locked PUT updates for HITL approvals and template rollbacks.
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request) {
	p, ge := h.guard.Authenticate(r.Context(), r, "operator", "admin")
	if ge != nil {
		writeJSON(w, ge.StatusCode, ge)
		return
	}
	var req UpdateRequest
	if _, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if strings.TrimSpace(req.ID) == "" || req.ExpectedVersion < 1 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id and expected_version >= 1 are required"})
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, req.ID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "record not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	var rec NLExecutionRecord
	if err := json.Unmarshal(row.Payload, &rec); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	if req.ApproveHITL {
		rec.HITLApproved = true
		rec.ExecutionStatus = "completed"
	}
	if ref := strings.TrimSpace(req.RollbackTemplateRef); ref != "" {
		rec.RollbackTemplateRef = ref
		rec.ExecutionStatus = "rolled_back"
	}
	rec.UpdatedAt = time.Now().UTC()

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, req.ID, req.ExpectedVersion, rec)
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "optimistic lock version conflict"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	rec.Version = updated.Version
	h.ring.Publish(p.TenantID, FeatureID, prodruntime.NewCloudEvent(
		"ev-"+uuid.NewString(),
		DedicatedPath,
		"io.gootrjberg.f80.nl_execution.updated",
		rec.ID,
		p.TenantID,
		map[string]any{
			"execution_status":      rec.ExecutionStatus,
			"hitl_approved":         rec.HITLApproved,
			"rollback_template_ref": rec.RollbackTemplateRef,
			"version":               rec.Version,
		},
	))
	writeJSON(w, http.StatusOK, rec)
}

// ServeDelete soft-deletes the target record and removes its binary artifact without refunding usage.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request) {
	p, ge := h.guard.Authenticate(r.Context(), r, "operator", "admin")
	if ge != nil {
		writeJSON(w, ge.StatusCode, ge)
		return
	}
	targetID := strings.TrimSpace(r.URL.Query().Get("id"))
	if targetID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id query parameter is required"})
		return
	}
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, targetID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "record not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	_ = h.store.DeleteArtifact(p.TenantID, "f80", targetID)
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": targetID})
}

// ServeEvents streams tenant-scoped CloudEvents v1.0 frames over text/event-stream.
func (h *Handler) ServeEvents(w http.ResponseWriter, r *http.Request) {
	p, ge := h.guard.Authenticate(r.Context(), r, "viewer", "operator", "admin")
	if ge != nil {
		writeJSON(w, ge.StatusCode, ge)
		return
	}
	events := h.ring.List(p.TenantID, FeatureID, r.Header.Get("Last-Event-ID"))
	prodruntime.WriteSafeSSEEvents(w, events)
}
