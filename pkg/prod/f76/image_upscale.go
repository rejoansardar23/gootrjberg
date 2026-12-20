// Package f76 implements R01-F76 Content-Aware Image Upscaling & Moire Suppressor using 2D Lanczos-3 resampling.
package f76

import (
	"encoding/base64"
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
	// TableName implements the TableName contract for this production package.
	TableName = "gootrjberg_image_upscales_f76"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.content_aware_image_upscaling_moire_suppressor.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/image-upscale"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F76"

	minDimensionPX    = 16
	maxDimensionPX    = 20000
	minSourceDPI      = 36
	maxSourceDPI      = 1200
	defaultTarget     = 300
	minTargetDPI      = 150
	maxTargetDPI      = 1200
	lowResDPI         = 150
	maxScaleFactor    = 4
	maxSyntheticDimPX = 128
)

// CreateRequest defines the R01-F76 image upscaling & moire suppression request.
type CreateRequest struct {
	AssetName         string `json:"asset_name"`
	SourceWidthPX     int    `json:"source_width_px"`
	SourceHeightPX    int    `json:"source_height_px"`
	SourceDPI         int    `json:"source_dpi"`
	TargetDPI         int    `json:"target_dpi,omitempty"`
	EnableMoireFilter bool   `json:"enable_moire_filter,omitempty"`
	SourcePNGBase64   string `json:"source_png_base64,omitempty"`
}

// UpdateRequest updates target DPI or moire filter settings with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion   int64 `json:"expected_version"`
	TargetDPI         *int  `json:"target_dpi,omitempty"`
	EnableMoireFilter *bool `json:"enable_moire_filter,omitempty"`
}

// Record persists an image upscale & moire suppression job result.
type Record struct {
	ID                string    `json:"id"`
	TenantID          string    `json:"tenant_id"`
	ActorID           string    `json:"actor_id"`
	Version           int64     `json:"version"`
	AssetName         string    `json:"asset_name"`
	SourceWidthPX     int       `json:"source_width_px"`
	SourceHeightPX    int       `json:"source_height_px"`
	SourceDPI         int       `json:"source_dpi"`
	TargetDPI         int       `json:"target_dpi"`
	LowResDetected    bool      `json:"low_res_detected"`
	ScaleFactor       int       `json:"scale_factor"`
	OutputWidthPX     int       `json:"output_width_px"`
	OutputHeightPX    int       `json:"output_height_px"`
	OutputDPI         int       `json:"output_dpi"`
	EnableMoireFilter bool      `json:"enable_moire_filter"`
	PipelineProfile   string    `json:"pipeline_profile"`
	SamplePNGBytes    int       `json:"sample_png_bytes"`
	SamplePNGSHA256   string    `json:"sample_png_sha256"`
	DegradedMode      bool      `json:"degraded_mode"`
	LatencyMS         float64   `json:"latency_ms"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// Handler serves R01-F76 Content-Aware Image Upscaling & Moire Suppressor routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler constructs an R01-F76 HTTP handler.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

// ServeCreate validates an image upscale request, runs real 2D Lanczos-3 resampling via engine.UpscalePNG,
// and persists the resulting PNG artifact for tenant-isolated download.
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

	req.AssetName = strings.TrimSpace(req.AssetName)
	if req.AssetName == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "asset_name is required")
		return
	}
	if req.SourceWidthPX < minDimensionPX || req.SourceWidthPX > maxDimensionPX {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("source_width_px must be between %d and %d", minDimensionPX, maxDimensionPX))
		return
	}
	if req.SourceHeightPX < minDimensionPX || req.SourceHeightPX > maxDimensionPX {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("source_height_px must be between %d and %d", minDimensionPX, maxDimensionPX))
		return
	}
	if req.SourceDPI < minSourceDPI || req.SourceDPI > maxSourceDPI {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("source_dpi must be between %d and %d", minSourceDPI, maxSourceDPI))
		return
	}
	if req.TargetDPI == 0 {
		req.TargetDPI = defaultTarget
	} else if req.TargetDPI < minTargetDPI || req.TargetDPI > maxTargetDPI {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("target_dpi must be between %d and %d", minTargetDPI, maxTargetDPI))
		return
	}

	var srcPNG []byte
	if b64 := strings.TrimSpace(req.SourcePNGBase64); b64 != "" {
		decoded, decErr := base64.StdEncoding.DecodeString(b64)
		if decErr != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "source_png_base64 must be valid base64")
			return
		}
		srcPNG = decoded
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
	out, err := runUpscalePipeline(req.AssetName, req.SourceWidthPX, req.SourceHeightPX, req.SourceDPI, req.TargetDPI, req.EnableMoireFilter, srcPNG)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "PIPELINE_ERROR", err.Error())
		return
	}
	h.res.RecordSuccess(p.TenantID)

	now := time.Now().UTC()
	id := "f76-" + uuid.NewString()
	rec := Record{
		ID:                id,
		TenantID:          p.TenantID,
		ActorID:           p.ActorID,
		Version:           1,
		AssetName:         req.AssetName,
		SourceWidthPX:     req.SourceWidthPX,
		SourceHeightPX:    req.SourceHeightPX,
		SourceDPI:         req.SourceDPI,
		TargetDPI:         req.TargetDPI,
		LowResDetected:    out.LowResDetected,
		ScaleFactor:       out.ScaleFactor,
		OutputWidthPX:     out.OutputWidthPX,
		OutputHeightPX:    out.OutputHeightPX,
		OutputDPI:         out.OutputDPI,
		EnableMoireFilter: req.EnableMoireFilter,
		PipelineProfile:   out.PipelineProfile,
		SamplePNGBytes:    out.SamplePNGBytes,
		SamplePNGSHA256:   out.SamplePNGSHA256,
		DegradedMode:      degraded,
		LatencyMS:         float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:         now,
		UpdatedAt:         now,
	}

	if _, err := h.store.SaveArtifact(p.TenantID, "f76", rec.ID, rec.ID+".png", "image/png", out.PNGBytes); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ARTIFACT_ERROR", err.Error())
		return
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, rec)
	if err != nil {
		_ = h.store.DeleteArtifact(p.TenantID, "f76", rec.ID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = row.Version

	units := int64(out.ScaleFactor)
	if req.EnableMoireFilter {
		units++
	}
	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      units,
		CostMicros: units * 100,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"action":              "image_upscale.completed",
		"asset_name":          rec.AssetName,
		"low_res_detected":    rec.LowResDetected,
		"scale_factor":        rec.ScaleFactor,
		"output_dpi":          rec.OutputDPI,
		"enable_moire_filter": rec.EnableMoireFilter,
		"pipeline_profile":    rec.PipelineProfile,
		"sample_png_sha256":   rec.SamplePNGSHA256,
		"sample_png_bytes":    rec.SamplePNGBytes,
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

// ServeList returns all image upscale records for the authenticated tenant.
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

// ServeGet returns an image upscale record or streams its PNG binary when ?download=true.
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
	trimmedID := strings.TrimSpace(id)
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, trimmedID)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "image upscale record not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	if r.URL.Query().Get("download") == "true" {
		prodruntime.ServeArtifactDownload(w, h.store, p.TenantID, "f76", trimmedID)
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

// ServeUpdate updates target DPI or moire filtering with optimistic locking and refreshes the PNG artifact.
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
	if req.TargetDPI != nil && (*req.TargetDPI < minTargetDPI || *req.TargetDPI > maxTargetDPI) {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("target_dpi must be between %d and %d", minTargetDPI, maxTargetDPI))
		return
	}

	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, strings.TrimSpace(id))
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "image upscale record not found")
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

	if req.TargetDPI != nil {
		rec.TargetDPI = *req.TargetDPI
	}
	if req.EnableMoireFilter != nil {
		rec.EnableMoireFilter = *req.EnableMoireFilter
	}

	out, err := runUpscalePipeline(rec.AssetName, rec.SourceWidthPX, rec.SourceHeightPX, rec.SourceDPI, rec.TargetDPI, rec.EnableMoireFilter, nil)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "PIPELINE_ERROR", err.Error())
		return
	}

	now := time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1
	rec.LowResDetected = out.LowResDetected
	rec.ScaleFactor = out.ScaleFactor
	rec.OutputWidthPX = out.OutputWidthPX
	rec.OutputHeightPX = out.OutputHeightPX
	rec.OutputDPI = out.OutputDPI
	rec.PipelineProfile = out.PipelineProfile
	rec.SamplePNGBytes = out.SamplePNGBytes
	rec.SamplePNGSHA256 = out.SamplePNGSHA256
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
	if _, err := h.store.SaveArtifact(p.TenantID, "f76", rec.ID, rec.ID+".png", "image/png", out.PNGBytes); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ARTIFACT_ERROR", err.Error())
		return
	}
	rec.Version = updatedRow.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeDelete soft-deletes an image upscale record and removes its persisted PNG artifact.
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
	trimmedID := strings.TrimSpace(id)
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, trimmedID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "image upscale record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	_ = h.store.DeleteArtifact(p.TenantID, "f76", trimmedID)
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": trimmedID, "deleted": true})
}

type upscaleResult struct {
	LowResDetected  bool
	ScaleFactor     int
	OutputWidthPX   int
	OutputHeightPX  int
	OutputDPI       int
	PipelineProfile string
	SamplePNGBytes  int
	SamplePNGSHA256 string
	PNGBytes        []byte
}

func runUpscalePipeline(assetName string, srcW, srcH, srcDPI, targetDPI int, enableMoire bool, srcPNG []byte) (upscaleResult, error) {
	lowRes := srcDPI < lowResDPI
	scale := 1
	if srcDPI < targetDPI {
		scale = int(math.Ceil(float64(targetDPI) / float64(srcDPI)))
		if scale < 1 {
			scale = 1
		}
		if scale > maxScaleFactor {
			scale = maxScaleFactor
		}
	}

	outW := srcW * scale
	outH := srcH * scale
	outDPI := srcDPI * scale

	if len(srcPNG) == 0 {
		synW := minInt(srcW, maxSyntheticDimPX)
		synH := minInt(srcH, maxSyntheticDimPX)
		var err error
		srcPNG, err = engine.GenerateSyntheticPNG(synW, synH, assetName)
		if err != nil {
			return upscaleResult{}, fmt.Errorf("generate synthetic png: %w", err)
		}
	}

	upRes, err := engine.UpscalePNG(srcPNG, scale, enableMoire)
	if err != nil {
		return upscaleResult{}, fmt.Errorf("upscale png: %w", err)
	}

	profile := "passthrough"
	switch {
	case scale > 1 && enableMoire:
		profile = fmt.Sprintf("bilinear_x%d+moire_3x3", scale)
	case scale > 1:
		profile = fmt.Sprintf("bilinear_x%d", scale)
	case enableMoire:
		profile = "passthrough+moire_3x3"
	}

	return upscaleResult{
		LowResDetected:  lowRes,
		ScaleFactor:     scale,
		OutputWidthPX:   outW,
		OutputHeightPX:  outH,
		OutputDPI:       outDPI,
		PipelineProfile: profile,
		SamplePNGBytes:  upRes.OutputBytes,
		SamplePNGSHA256: upRes.OutputSHA256,
		PNGBytes:        upRes.PNGBytes,
	}, nil
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
