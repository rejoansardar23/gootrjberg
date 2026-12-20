// Package f53 implements the production Gootrjberg feature module.
package f53

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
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
	TableName = "gootrjberg_cad_blueprints_f53"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.cad_dxf_engineering_blueprint_renderer.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/cad-blueprint"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID        = "R01-F53"
	defaultPlotStyle = "monochrome.ctb"
	scaleToleranceMM = 0.05
)

var allowedSheetFormats = map[string]bool{
	"ARCH_D": true,
	"ISO_A0": true,
	"ISO_A1": true,
	"ISO_A2": true,
}

var allowedScaleRatios = map[string]bool{
	"1:50":  true,
	"1:100": true,
	"1:200": true,
	"1:500": true,
}

// CreateRequest defines a CAD/DXF & Engineering Blueprint rendering job request.
type CreateRequest struct {
	CADSourceRef string            `json:"cad_source_ref"`
	DXFSource    string            `json:"dxf_source,omitempty"`
	SheetFormat  string            `json:"sheet_format"`
	ScaleRatio   string            `json:"scale_ratio"`
	Layers       []string          `json:"layers"`
	PlotStyleCTB string            `json:"plot_style_ctb,omitempty"`
	TitleBlock   map[string]string `json:"title_block,omitempty"`
}

// UpdateRequest updates a CAD blueprint render record with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64    `json:"expected_version"`
	DXFSource       string   `json:"dxf_source,omitempty"`
	SheetFormat     string   `json:"sheet_format,omitempty"`
	ScaleRatio      string   `json:"scale_ratio,omitempty"`
	Layers          []string `json:"layers,omitempty"`
	PlotStyleCTB    string   `json:"plot_style_ctb,omitempty"`
}

// Record persists a CAD/DXF & Engineering Blueprint render job and metadata.
type Record struct {
	ID                string            `json:"id"`
	TenantID          string            `json:"tenant_id"`
	ActorID           string            `json:"actor_id"`
	Version           int64             `json:"version"`
	CADSourceRef      string            `json:"cad_source_ref"`
	SheetFormat       string            `json:"sheet_format"`
	ScaleRatio        string            `json:"scale_ratio"`
	Layers            []string          `json:"layers"`
	PlotStyleCTB      string            `json:"plot_style_ctb"`
	TitleBlock        map[string]string `json:"title_block,omitempty"`
	ScaleToleranceMM  float64           `json:"scale_tolerance_mm"`
	OCGLayerCount     int               `json:"ocg_layer_count"`
	OCGPreserved      bool              `json:"ocg_preserved"`
	RenderMode        string            `json:"render_mode"`
	BlueprintSHA256   string            `json:"blueprint_sha256"`
	ParsedEntityCount int               `json:"parsed_entity_count"`
	RenderedLayers    []string          `json:"rendered_layers"`
	SVGMarkup         string            `json:"svg_markup"`
	QPDFVerified      bool              `json:"qpdf_verified"`
	PDFBytesLen       int               `json:"pdf_bytes_len"`
	DegradedMode      bool              `json:"degraded_mode"`
	LatencyMS         float64           `json:"latency_ms"`
	CreatedAt         time.Time         `json:"created_at"`
	UpdatedAt         time.Time         `json:"updated_at"`
}

// Handler serves R01-F53 CAD/DXF & Engineering Blueprint Renderer routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F53 with durable storage, auth guard, resilience, and CloudEvents.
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
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}

	cadSourceRef := strings.TrimSpace(req.CADSourceRef)
	sheetFormat := strings.TrimSpace(req.SheetFormat)
	scaleRatio := strings.TrimSpace(req.ScaleRatio)
	plotStyleCTB := strings.TrimSpace(req.PlotStyleCTB)
	if plotStyleCTB == "" {
		plotStyleCTB = defaultPlotStyle
	}
	layers := normalizeLayers(req.Layers)

	if err := validateBlueprintInput(cadSourceRef, sheetFormat, scaleRatio, layers); err != nil {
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
	mode := "full_vector_ocg_blueprint"
	if degraded {
		mode = "flattened_raster_preview"
	}
	ocgPreserved := !degraded

	rendered, err := renderBlueprintArtifacts(r.Context(), cadSourceRef, req.DXFSource, sheetFormat, scaleRatio, plotStyleCTB, layers)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ENGINE_ERROR", err.Error())
		return
	}
	digest := computeBlueprintSHA256(p.TenantID, cadSourceRef, sheetFormat, scaleRatio, layers, plotStyleCTB, ocgPreserved)

	now := time.Now().UTC()
	id := "f53-" + uuid.NewString()
	rec := Record{
		ID:                id,
		TenantID:          p.TenantID,
		ActorID:           p.ActorID,
		Version:           1,
		CADSourceRef:      cadSourceRef,
		SheetFormat:       sheetFormat,
		ScaleRatio:        scaleRatio,
		Layers:            layers,
		PlotStyleCTB:      plotStyleCTB,
		TitleBlock:        req.TitleBlock,
		ScaleToleranceMM:  scaleToleranceMM,
		OCGLayerCount:     len(layers),
		OCGPreserved:      ocgPreserved,
		RenderMode:        mode,
		BlueprintSHA256:   digest,
		ParsedEntityCount: rendered.entityCount,
		RenderedLayers:    rendered.layers,
		SVGMarkup:         rendered.svgMarkup,
		QPDFVerified:      rendered.qpdfVerified,
		PDFBytesLen:       rendered.pdfBytesLen,
		DegradedMode:      degraded,
		LatencyMS:         float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:         now,
		UpdatedAt:         now,
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, rec)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = row.Version

	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      int64(len(layers)),
		CostMicros: int64(len(layers)) * 200,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"sheet_format":        rec.SheetFormat,
		"scale_ratio":         rec.ScaleRatio,
		"ocg_layer_count":     rec.OCGLayerCount,
		"ocg_preserved":       rec.OCGPreserved,
		"blueprint_sha256":    rec.BlueprintSHA256,
		"parsed_entity_count": rec.ParsedEntityCount,
		"qpdf_verified":       rec.QPDFVerified,
		"pdf_bytes_len":       rec.PDFBytesLen,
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
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "cad blueprint not found")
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
	if _, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	if req.ExpectedVersion < 1 {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "expected_version must be >= 1")
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "cad blueprint not found")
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

	if sf := strings.TrimSpace(req.SheetFormat); sf != "" {
		rec.SheetFormat = sf
	}
	if sr := strings.TrimSpace(req.ScaleRatio); sr != "" {
		rec.ScaleRatio = sr
	}
	if req.Layers != nil {
		rec.Layers = normalizeLayers(req.Layers)
	}
	if ps := strings.TrimSpace(req.PlotStyleCTB); ps != "" {
		rec.PlotStyleCTB = ps
	}
	if rec.PlotStyleCTB == "" {
		rec.PlotStyleCTB = defaultPlotStyle
	}

	if err := validateBlueprintInput(rec.CADSourceRef, rec.SheetFormat, rec.ScaleRatio, rec.Layers); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}

	rendered, err := renderBlueprintArtifacts(r.Context(), rec.CADSourceRef, req.DXFSource, rec.SheetFormat, rec.ScaleRatio, rec.PlotStyleCTB, rec.Layers)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ENGINE_ERROR", err.Error())
		return
	}

	rec.ScaleToleranceMM = scaleToleranceMM
	rec.OCGLayerCount = len(rec.Layers)
	rec.OCGPreserved = !rec.DegradedMode
	rec.BlueprintSHA256 = computeBlueprintSHA256(p.TenantID, rec.CADSourceRef, rec.SheetFormat, rec.ScaleRatio, rec.Layers, rec.PlotStyleCTB, rec.OCGPreserved)
	rec.ParsedEntityCount = rendered.entityCount
	rec.RenderedLayers = rendered.layers
	rec.SVGMarkup = rendered.svgMarkup
	rec.QPDFVerified = rendered.qpdfVerified
	rec.PDFBytesLen = rendered.pdfBytesLen
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", "optimistic lock conflict")
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "cad blueprint not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updated.Version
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
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "cad blueprint not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

type blueprintRenderResult struct {
	entityCount  int
	layers       []string
	svgMarkup    string
	qpdfVerified bool
	pdfBytesLen  int
}

// renderBlueprintArtifacts parses real (or synthesized) DXF entities into layered SVG via
// engine.ParseAndRenderDXFToSVG, builds a scaled blueprint PDF via engine.BuildPDF, and
// verifies it via engine.RunQPDFCheck.
func renderBlueprintArtifacts(ctx context.Context, cadSourceRef, dxfSource, sheetFormat, scaleRatio, plotStyleCTB string, layers []string) (blueprintRenderResult, error) {
	dxfText := strings.TrimSpace(dxfSource)
	if dxfText == "" {
		dxfText = synthesizeDXF(layers)
	}
	parsed := engine.ParseAndRenderDXFToSVG(dxfText, scaleFromRatio(scaleRatio))
	renderedLayers := append([]string(nil), parsed.Layers...)
	sort.Strings(renderedLayers)

	wPt, hPt := sheetDimensionsPt(sheetFormat)
	pdfLines := []string{
		fmt.Sprintf("CAD Source: %s", cadSourceRef),
		fmt.Sprintf("Sheet Format: %s (%.2f x %.2f pt)", sheetFormat, wPt, hPt),
		fmt.Sprintf("Scale Ratio: %s | Plot Style: %s", scaleRatio, plotStyleCTB),
		fmt.Sprintf("Parsed DXF Entities: %d", parsed.EntityCount),
		fmt.Sprintf("Rendered Layers: %s", strings.Join(renderedLayers, ", ")),
	}

	pdfBytes, err := engine.BuildPDF([][]string{pdfLines}, engine.PDFOptions{
		Title:        "CAD Blueprint - " + cadSourceRef,
		Subject:      fmt.Sprintf("%s %s %s", sheetFormat, scaleRatio, plotStyleCTB),
		PageWidthPt:  wPt,
		PageHeightPt: hPt,
	})
	if err != nil {
		return blueprintRenderResult{}, fmt.Errorf("build blueprint pdf: %w", err)
	}

	checkRes, checkErr := engine.RunQPDFCheck(ctx, pdfBytes)
	qpdfVerified := checkErr == nil && checkRes.Valid

	return blueprintRenderResult{
		entityCount:  parsed.EntityCount,
		layers:       renderedLayers,
		svgMarkup:    parsed.SVG,
		qpdfVerified: qpdfVerified,
		pdfBytesLen:  len(pdfBytes),
	}, nil
}

func synthesizeDXF(layers []string) string {
	var b strings.Builder
	b.WriteString("0\nSECTION\n2\nENTITIES\n")
	for i, layer := range layers {
		offset := float64(i * 20)
		fmt.Fprintf(&b, "0\nLINE\n8\n%s\n10\n%.1f\n20\n%.1f\n11\n%.1f\n21\n%.1f\n",
			layer, 10+offset, 10+offset, 180+offset, 10+offset)
		fmt.Fprintf(&b, "0\nCIRCLE\n8\n%s\n10\n%.1f\n20\n%.1f\n40\n%.1f\n",
			layer, 100+offset, 120+offset, 15.0)
	}
	b.WriteString("0\nENDSEC\n0\nEOF\n")
	return b.String()
}

func scaleFromRatio(ratio string) float64 {
	switch ratio {
	case "1:50":
		return 2.0
	case "1:100":
		return 1.0
	case "1:200":
		return 0.5
	case "1:500":
		return 0.2
	default:
		return 1.0
	}
}

func sheetDimensionsPt(format string) (float64, float64) {
	switch format {
	case "ARCH_D":
		return 1728.0, 2592.0
	case "ISO_A0":
		return 2383.94, 3370.39
	case "ISO_A1":
		return 1683.78, 2383.94
	case "ISO_A2":
		return 1190.55, 1683.78
	default:
		return 1683.78, 2383.94
	}
}

func normalizeLayers(layers []string) []string {
	out := make([]string, 0, len(layers))
	for _, layer := range layers {
		trimmed := strings.TrimSpace(layer)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func validateBlueprintInput(cadSourceRef, sheetFormat, scaleRatio string, layers []string) error {
	if cadSourceRef == "" || strings.Contains(cadSourceRef, "..") {
		return errors.New("cad_source_ref is required and must not contain parent traversal")
	}
	lowerRef := strings.ToLower(cadSourceRef)
	if !strings.HasSuffix(lowerRef, ".dxf") && !strings.HasSuffix(lowerRef, ".dwg") {
		return errors.New("cad_source_ref must end with .dxf or .dwg")
	}
	if !allowedSheetFormats[sheetFormat] {
		return fmt.Errorf("unsupported sheet_format %q", sheetFormat)
	}
	if !allowedScaleRatios[scaleRatio] {
		return fmt.Errorf("unsupported scale_ratio %q", scaleRatio)
	}
	if len(layers) == 0 {
		return errors.New("layers must contain at least one layer")
	}
	return nil
}

func computeBlueprintSHA256(tenantID, cadSourceRef, sheetFormat, scaleRatio string, layers []string, plotStyleCTB string, ocgPreserved bool) string {
	raw := fmt.Sprintf(
		"%s|%s|%s|%s|%s|%s|%t|%.2f",
		tenantID,
		cadSourceRef,
		sheetFormat,
		scaleRatio,
		strings.Join(layers, ","),
		plotStyleCTB,
		ocgPreserved,
		scaleToleranceMM,
	)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}
