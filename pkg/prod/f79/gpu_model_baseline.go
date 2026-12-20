// Package f79 implements R01-F79 Shared Centralized GPU Baseline & Open-Weight AI Model Research.
package f79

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
	// FeatureID identifies R01-F79 in usage ledgers and CloudEvents.
	FeatureID = "R01-F79"
	// TableName is the durable persistence table for F79 GPU baseline evaluations.
	TableName = "prod_f79_gpu_baselines"
	// DedicatedPath is the primary REST route for R01-F79.
	DedicatedPath = "/api/v2/gootrjberg/gpu-model-baseline"
	// SlugAliasPath is the exact roadmap slug alias route for R01-F79.
	SlugAliasPath = "/api/v2/gootrjberg/shared-centralized-gpu-baseline-and-open-weight-ai-model-research"
)

type modelSpec struct {
	ID              string
	Modality        string
	ParamsB         float64
	License         string
	MinVRAMGB       float64
	CostPer1KPages  float64
	RecommendedRole string
}

type gpuSpec struct {
	Name        string
	VRAMGB      float64
	HourlyUSD   float64
	PagesPerSec float64
}

var verifiedModels = map[string]modelSpec{
	"granite-docling-v2-500m": {ID: "granite-docling-v2-500m", Modality: "doc_vlm", ParamsB: 0.5, License: "Apache-2.0", MinVRAMGB: 8, CostPer1KPages: 0.06, RecommendedRole: "Default high-speed Layout QA & PDF/UA tagger"},
	"granite-docling-v2-2b":   {ID: "granite-docling-v2-2b", Modality: "doc_vlm", ParamsB: 2.0, License: "Apache-2.0", MinVRAMGB: 12, CostPer1KPages: 0.16, RecommendedRole: "Complex financial/legal PDF layout & table verification"},
	"paddleocr-vl":            {ID: "paddleocr-vl", Modality: "doc_vlm", ParamsB: 0.9, License: "Apache-2.0", MinVRAMGB: 12, CostPer1KPages: 0.11, RecommendedRole: "109-language CJK/RTL/Indic PDF verification"},
	"deepseek-ocr":            {ID: "deepseek-ocr", Modality: "doc_vlm_moe", ParamsB: 3.0, License: "MIT", MinVRAMGB: 16, CostPer1KPages: 0.09, RecommendedRole: "Ultra-high-throughput batch PDF audit"},
	"olmocr-2-7b-1025":        {ID: "olmocr-2-7b-1025", Modality: "doc_vlm", ParamsB: 7.5, License: "Apache-2.0", MinVRAMGB: 24, CostPer1KPages: 0.18, RecommendedRole: "Enterprise PDF/UA ground-truth & fallback QA"},
	"qwen3-4b":                {ID: "qwen3-4b", Modality: "code_llm", ParamsB: 4.0, License: "Apache-2.0", MinVRAMGB: 8, CostPer1KPages: 0.05, RecommendedRole: "Low-cost HTML/CSS print-media repair"},
	"qwen3-8b":                {ID: "qwen3-8b", Modality: "code_llm", ParamsB: 8.0, License: "Apache-2.0", MinVRAMGB: 16, CostPer1KPages: 0.09, RecommendedRole: "Balanced HTML/CSS overflow & page-break repair"},
	"qwen3-30b-a3b":           {ID: "qwen3-30b-a3b", Modality: "code_llm_moe", ParamsB: 30.0, License: "Apache-2.0", MinVRAMGB: 48, CostPer1KPages: 0.22, RecommendedRole: "Max-quality HTML/CSS/WCAG-2.2 repair"},
}

var blockedModelSubstrings = []string{"marker", "surya", "mineru"}

var runpodGPUs = []gpuSpec{
	{Name: "RTX 3090 24G", VRAMGB: 24, HourlyUSD: 0.50, PagesPerSec: 12},
	{Name: "A40 48G", VRAMGB: 48, HourlyUSD: 0.59, PagesPerSec: 18},
	{Name: "L4 24G", VRAMGB: 24, HourlyUSD: 0.69, PagesPerSec: 15},
	{Name: "RTX 4090 24G", VRAMGB: 24, HourlyUSD: 0.89, PagesPerSec: 22},
	{Name: "L40S 48G", VRAMGB: 48, HourlyUSD: 1.09, PagesPerSec: 28},
	{Name: "A100 PCIe 80G", VRAMGB: 80, HourlyUSD: 2.09, PagesPerSec: 40},
	{Name: "H100 PCIe 80G", VRAMGB: 80, HourlyUSD: 2.89, PagesPerSec: 55},
	{Name: "H200 141G", VRAMGB: 141, HourlyUSD: 5.29, PagesPerSec: 80},
}

// CreateRequest defines the strict input payload for GPU baseline sizing and model selection.
type CreateRequest struct {
	WorkloadName        string  `json:"workload_name"`
	ModelID             string  `json:"model_id"`
	TrainingMethod      string  `json:"training_method"`  // "qlora", "paged_adamw_8bit", "full_bf16"
	CombinationTier     string  `json:"combination_tier"` // "low_cost", "balanced", "max_quality"
	MonthlyPDFs         int     `json:"monthly_pdfs"`
	PagesPerPDF         int     `json:"pages_per_pdf"`
	EnterprisePricePerK float64 `json:"enterprise_price_per_1k_usd"`
	PortfolioBudgetUSD  float64 `json:"portfolio_budget_usd"`
	SimulateFailure     bool    `json:"simulate_failure,omitempty"`
}

// UpdateRequest defines the optimistic-locked update payload for a GPU baseline record.
type UpdateRequest struct {
	ID                  string  `json:"id"`
	ExpectedVersion     int64   `json:"expected_version"`
	CombinationTier     string  `json:"combination_tier"`
	MonthlyPDFs         int     `json:"monthly_pdfs"`
	EnterprisePricePerK float64 `json:"enterprise_price_per_1k_usd"`
}

// GPUBaselineRecord is the persisted tenant-scoped GPU sizing and model economics dossier.
type GPUBaselineRecord struct {
	ID                  string    `json:"id"`
	TenantID            string    `json:"tenant_id"`
	ActorID             string    `json:"actor_id"`
	WorkloadName        string    `json:"workload_name"`
	ModelID             string    `json:"model_id"`
	ModelLicense        string    `json:"model_license"`
	ModelRole           string    `json:"model_role"`
	TrainingMethod      string    `json:"training_method"`
	CombinationTier     string    `json:"combination_tier"`
	TrainingVRAMGB      float64   `json:"training_vram_gb"`
	InferenceVRAMGB     float64   `json:"inference_vram_gb"`
	RecommendedGPU      string    `json:"recommended_gpu"`
	GPUHourlyUSD        float64   `json:"gpu_hourly_usd"`
	MonthlyPDFs         int       `json:"monthly_pdfs"`
	PagesPerPDF         int       `json:"pages_per_pdf"`
	CostPer1KPDFsUSD    float64   `json:"cost_per_1k_pdfs_usd"`
	EnterprisePricePerK float64   `json:"enterprise_price_per_1k_usd"`
	GrossMarginPct      float64   `json:"gross_margin_pct"`
	FTBudgetSplitPct    int       `json:"ft_budget_split_pct"`
	InfBudgetSplitPct   int       `json:"inf_budget_split_pct"`
	PDFValid            bool      `json:"pdf_valid"`
	PDFPageCount        int       `json:"pdf_page_count"`
	ArtifactSHA256      string    `json:"artifact_sha256"`
	ArtifactBytes       int       `json:"artifact_bytes"`
	DegradedMode        bool      `json:"degraded_mode"`
	LatencyMS           int64     `json:"latency_ms"`
	Version             int64     `json:"version"`
	CreatedAt           time.Time `json:"created_at"`
	UpdatedAt           time.Time `json:"updated_at"`
}

// Handler wires R01-F79 routes to durable storage, auth guard, resilience, and event ring.
type Handler struct {
	store *db.DurableStore
	guard *auth.Guard
	res   *prodruntime.TenantResilience
	ring  *prodruntime.EventRing
}

// NewHandler constructs a production R01-F79 handler.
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

func validateCreate(req CreateRequest) (modelSpec, error) {
	if strings.TrimSpace(req.WorkloadName) == "" {
		return modelSpec{}, errors.New("workload_name is required")
	}
	mid := strings.ToLower(strings.TrimSpace(req.ModelID))
	for _, blocked := range blockedModelSubstrings {
		if strings.Contains(mid, blocked) {
			return modelSpec{}, fmt.Errorf("model %q is blocked by commercial license policy (OpenRAIL-M/AGPL restriction)", req.ModelID)
		}
	}
	spec, ok := verifiedModels[mid]
	if !ok {
		return modelSpec{}, fmt.Errorf("unsupported model_id %q; must be a verified Apache-2.0/MIT model", req.ModelID)
	}
	switch strings.ToLower(strings.TrimSpace(req.TrainingMethod)) {
	case "", "qlora", "paged_adamw_8bit", "full_bf16":
	default:
		return modelSpec{}, errors.New("training_method must be qlora, paged_adamw_8bit, or full_bf16")
	}
	switch strings.ToLower(strings.TrimSpace(req.CombinationTier)) {
	case "", "low_cost", "balanced", "max_quality":
	default:
		return modelSpec{}, errors.New("combination_tier must be low_cost, balanced, or max_quality")
	}
	if req.MonthlyPDFs < 0 || req.MonthlyPDFs > 100000000 {
		return modelSpec{}, errors.New("monthly_pdfs must be between 0 and 100000000")
	}
	if req.PagesPerPDF < 0 || req.PagesPerPDF > 1000 {
		return modelSpec{}, errors.New("pages_per_pdf must be between 0 and 1000")
	}
	return spec, nil
}

func computeGPUEconomics(spec modelSpec, method, tier string, _, pagesPerPDF int, pricePerK, budget float64) (
	trainVRAM float64, infVRAM float64, chosen gpuSpec, costPer1K float64, marginPct float64, ftSplit int, infSplit int,
) {
	if method == "" {
		method = "qlora"
	}
	if tier == "" {
		tier = "balanced"
	}
	if pagesPerPDF <= 0 {
		pagesPerPDF = 5
	}
	if pricePerK <= 0 {
		pricePerK = 8.0
	}
	p := spec.ParamsB
	vAct := 2.0 + 0.5*p
	switch method {
	case "full_bf16":
		trainVRAM = 16.0*p + vAct
	case "paged_adamw_8bit":
		trainVRAM = 10.0*p + vAct
	default: // qlora
		pLoRA := 0.01 * p
		trainVRAM = 0.55*p + 10.0*pLoRA + (vAct * 0.35) + 1.5
	}
	infVRAM = spec.MinVRAMGB

	neededVRAM := math.Max(trainVRAM, infVRAM)
	chosen = runpodGPUs[len(runpodGPUs)-1]
	for _, g := range runpodGPUs {
		if g.VRAMGB >= neededVRAM {
			chosen = g
			if tier == "balanced" && g.Name == "A40 48G" {
				break
			}
			if tier == "low_cost" {
				break
			}
			if tier == "max_quality" && g.VRAMGB >= 48 {
				break
			}
		}
	}

	totalPagesPer1K := float64(1000 * pagesPerPDF)
	computeHoursPer1K := totalPagesPer1K / (chosen.PagesPerSec * 3600.0)
	costPer1K = math.Round((computeHoursPer1K*chosen.HourlyUSD+spec.CostPer1KPages*float64(pagesPerPDF)*0.25)*10000) / 10000
	if costPer1K < 0.05 {
		costPer1K = 0.15
	}
	marginPct = math.Round(((pricePerK-costPer1K)/pricePerK)*10000) / 100
	if marginPct < 0 {
		marginPct = 0
	}
	ftSplit, infSplit = 30, 70
	if budget >= 50000 {
		ftSplit, infSplit = 35, 65
	} else if budget >= 25000 {
		ftSplit, infSplit = 32, 68
	}
	trainVRAM = math.Round(trainVRAM*100) / 100
	return trainVRAM, infVRAM, chosen, costPer1K, marginPct, ftSplit, infSplit
}

// ServeCreate handles POST requests for GPU baseline sizing, license checks, and PDF dossier generation.
func (h *Handler) ServeCreate(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator", "admin")
	if gErr != nil {
		writeJSON(w, gErr.StatusCode, gErr)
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
	spec, err := validateCreate(req)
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

	method := strings.ToLower(strings.TrimSpace(req.TrainingMethod))
	if method == "" {
		method = "qlora"
	}
	tier := strings.ToLower(strings.TrimSpace(req.CombinationTier))
	if tier == "" {
		tier = "balanced"
	}
	monthly := req.MonthlyPDFs
	if monthly <= 0 {
		monthly = 10000
	}
	pagesPer := req.PagesPerPDF
	if pagesPer <= 0 {
		pagesPer = 5
	}
	pricePerK := req.EnterprisePricePerK
	if pricePerK <= 0 {
		pricePerK = 8.0
	}

	trainVRAM, infVRAM, gpu, costPer1K, marginPct, ftSplit, infSplit := computeGPUEconomics(
		spec, method, tier, monthly, pagesPer, pricePerK, req.PortfolioBudgetUSD,
	)

	lines := []string{
		fmt.Sprintf("Workload: %s | Model: %s (%s)", req.WorkloadName, spec.ID, spec.License),
		fmt.Sprintf("Role: %s", spec.RecommendedRole),
		fmt.Sprintf("Training Method: %s | Train VRAM: %.2f GB | Inference VRAM: %.2f GB", method, trainVRAM, infVRAM),
		fmt.Sprintf("Recommended GPU: %s ($%.2f/hr) | Tier: %s", gpu.Name, gpu.HourlyUSD, tier),
		fmt.Sprintf("Economics: $%.4f / 1K PDFs vs $%.2f price => %.2f%% Gross Margin", costPer1K, pricePerK, marginPct),
		fmt.Sprintf("Budget Split: %d%% Fine-Tuning / %d%% Inference", ftSplit, infSplit),
	}
	pdfBytes, err := engine.BuildPDF([][]string{lines}, engine.PDFOptions{
		Title:             "R01-F79 GPU Baseline & Model Economics Dossier",
		Author:            p.ActorID,
		Subject:           spec.ID,
		DeterministicSeed: fmt.Sprintf("f79:%s:%s:%s", p.TenantID, req.WorkloadName, spec.ID),
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	chk, _ := engine.RunQPDFCheck(r.Context(), pdfBytes)
	sum := sha256.Sum256(pdfBytes)
	id := "f79-" + uuid.NewString()
	artMeta, err := h.store.SaveArtifact(p.TenantID, "f79", id, id+"-gpu-dossier.pdf", "application/pdf", pdfBytes)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}

	now := time.Now().UTC()
	rec := GPUBaselineRecord{
		ID:                  id,
		TenantID:            p.TenantID,
		ActorID:             p.ActorID,
		WorkloadName:        strings.TrimSpace(req.WorkloadName),
		ModelID:             spec.ID,
		ModelLicense:        spec.License,
		ModelRole:           spec.RecommendedRole,
		TrainingMethod:      method,
		CombinationTier:     tier,
		TrainingVRAMGB:      trainVRAM,
		InferenceVRAMGB:     infVRAM,
		RecommendedGPU:      gpu.Name,
		GPUHourlyUSD:        gpu.HourlyUSD,
		MonthlyPDFs:         monthly,
		PagesPerPDF:         pagesPer,
		CostPer1KPDFsUSD:    costPer1K,
		EnterprisePricePerK: pricePerK,
		GrossMarginPct:      marginPct,
		FTBudgetSplitPct:    ftSplit,
		InfBudgetSplitPct:   infSplit,
		PDFValid:            chk.Valid,
		PDFPageCount:        chk.PageCount,
		ArtifactSHA256:      hex.EncodeToString(sum[:]),
		ArtifactBytes:       artMeta.SizeBytes,
		DegradedMode:        degraded,
		LatencyMS:           time.Since(start).Milliseconds(),
		Version:             1,
		CreatedAt:           now,
		UpdatedAt:           now,
	}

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
		CostMicros: 150,
		TraceID:    id,
		CreatedAt:  now,
	})
	h.ring.Publish(p.TenantID, FeatureID, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), DedicatedPath, "io.gootrjberg.f79.gpu_baseline.created", id, p.TenantID,
		map[string]any{"model_id": spec.ID, "gpu": gpu.Name, "margin_pct": marginPct},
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

// ServeList handles GET /list for tenant-scoped GPU baseline records.
func (h *Handler) ServeList(w http.ResponseWriter, r *http.Request) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator", "admin")
	if gErr != nil {
		writeJSON(w, gErr.StatusCode, gErr)
		return
	}
	rows, err := h.store.ListRows(r.Context(), TableName, p.TenantID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	items := make([]GPUBaselineRecord, 0, len(rows))
	for _, row := range rows {
		var rec GPUBaselineRecord
		if err := json.Unmarshal(row.Payload, &rec); err == nil {
			rec.Version = row.Version
			items = append(items, rec)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "count": len(items)})
}

// ServeGet handles GET by ?id=... and supports ?download=true for the real PDF dossier.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator", "admin")
	if gErr != nil {
		writeJSON(w, gErr.StatusCode, gErr)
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
		prodruntime.ServeArtifactDownload(w, h.store, p.TenantID, "f79", targetID)
		return
	}
	var rec GPUBaselineRecord
	if err := json.Unmarshal(row.Payload, &rec); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	rec.Version = row.Version
	writeJSON(w, http.StatusOK, rec)
}

// ServeUpdate handles optimistic-locked PUT updates to GPU baseline records.
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator", "admin")
	if gErr != nil {
		writeJSON(w, gErr.StatusCode, gErr)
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
	var rec GPUBaselineRecord
	if err := json.Unmarshal(row.Payload, &rec); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if req.CombinationTier != "" {
		rec.CombinationTier = strings.ToLower(strings.TrimSpace(req.CombinationTier))
	}
	if req.MonthlyPDFs > 0 {
		rec.MonthlyPDFs = req.MonthlyPDFs
	}
	if req.EnterprisePricePerK > 0 {
		rec.EnterprisePricePerK = req.EnterprisePricePerK
	}
	spec := verifiedModels[rec.ModelID]
	trainVRAM, infVRAM, gpu, costPer1K, marginPct, ftSplit, infSplit := computeGPUEconomics(
		spec, rec.TrainingMethod, rec.CombinationTier, rec.MonthlyPDFs, rec.PagesPerPDF, rec.EnterprisePricePerK, 25000,
	)
	rec.TrainingVRAMGB = trainVRAM
	rec.InferenceVRAMGB = infVRAM
	rec.RecommendedGPU = gpu.Name
	rec.GPUHourlyUSD = gpu.HourlyUSD
	rec.CostPer1KPDFsUSD = costPer1K
	rec.GrossMarginPct = marginPct
	rec.FTBudgetSplitPct = ftSplit
	rec.InfBudgetSplitPct = infSplit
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
	writeJSON(w, http.StatusOK, rec)
}

// ServeDelete soft-deletes the target record and removes its binary artifact without refunding usage.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator", "admin")
	if gErr != nil {
		writeJSON(w, gErr.StatusCode, gErr)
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
	_ = h.store.DeleteArtifact(p.TenantID, "f79", targetID)
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": targetID})
}

// ServeEvents streams tenant-scoped CloudEvents v1.0 frames over text/event-stream.
func (h *Handler) ServeEvents(w http.ResponseWriter, r *http.Request) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator", "admin")
	if gErr != nil {
		writeJSON(w, gErr.StatusCode, gErr)
		return
	}
	events := h.ring.List(p.TenantID, FeatureID, r.Header.Get("Last-Event-ID"))
	prodruntime.WriteSafeSSEEvents(w, events)
}
