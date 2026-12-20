// Package f62 implements the production Gootrjberg feature module.
package f62

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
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
	TableName = "gootrjberg_design_frames_f62"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.headless_figma_penpot_frame_to_print_pdf.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/design-frame-pdf"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F62"

	maxNodes = 500
	mmToPt   = 72.0 / 25.4
)

var (
	allowedDesignTools = map[string]bool{
		"figma":  true,
		"penpot": true,
	}
	allowedNodeTypes = map[string]bool{
		"FRAME":     true,
		"TEXT":      true,
		"RECTANGLE": true,
		"VECTOR":    true,
	}
	hexColorRe      = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
	templateTokenRe = regexp.MustCompile(`\{\{\s*([a-zA-Z0-9_.-]+)\s*\}\}`)
)

// FrameNode represents a single vector, frame, rectangle, or text node imported from Figma or Penpot.
type FrameNode struct {
	ID      string  `json:"id"`
	Type    string  `json:"type"`
	Text    string  `json:"text,omitempty"`
	X       float64 `json:"x"`
	Y       float64 `json:"y"`
	Width   float64 `json:"width"`
	Height  float64 `json:"height"`
	FillHex string  `json:"fill_hex,omitempty"`
}

// CMYKColor holds the exact CMYK separation converted from an #RRGGBB sRGB fill color.
type CMYKColor struct {
	Hex string  `json:"hex"`
	C   float64 `json:"c"`
	M   float64 `json:"m"`
	Y   float64 `json:"y"`
	K   float64 `json:"k"`
}

// CreateRequest defines the headless Figma/Penpot frame-to-print-PDF conversion request.
type CreateRequest struct {
	DesignTool string            `json:"design_tool,omitempty"`
	FrameName  string            `json:"frame_name"`
	WidthMM    float64           `json:"width_mm,omitempty"`
	HeightMM   float64           `json:"height_mm,omitempty"`
	BleedMM    float64           `json:"bleed_mm,omitempty"`
	Variables  map[string]string `json:"variables,omitempty"`
	Nodes      []FrameNode       `json:"nodes"`
}

// UpdateRequest updates a design frame conversion record with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64             `json:"expected_version"`
	FrameName       string            `json:"frame_name,omitempty"`
	BleedMM         *float64          `json:"bleed_mm,omitempty"`
	Variables       map[string]string `json:"variables,omitempty"`
	Nodes           []FrameNode       `json:"nodes,omitempty"`
}

// Record persists a compiled design frame, CMYK palette, layered SVG, and QPDF-verified print PDF/X-6 metadata.
type Record struct {
	ID               string            `json:"id"`
	TenantID         string            `json:"tenant_id"`
	ActorID          string            `json:"actor_id"`
	Version          int64             `json:"version"`
	DesignTool       string            `json:"design_tool"`
	FrameName        string            `json:"frame_name"`
	WidthMM          float64           `json:"width_mm"`
	HeightMM         float64           `json:"height_mm"`
	BleedMM          float64           `json:"bleed_mm"`
	Variables        map[string]string `json:"variables,omitempty"`
	Nodes            []FrameNode       `json:"nodes"`
	SubstitutedCount int               `json:"substituted_count"`
	CMYKPalette      []CMYKColor       `json:"cmyk_palette"`
	CompiledSVG      string            `json:"compiled_svg"`
	PDFBytes         int               `json:"pdf_bytes"`
	PDFSHA256        string            `json:"pdf_sha256"`
	QPDFVerified     bool              `json:"qpdf_verified"`
	QPDFEngine       string            `json:"qpdf_engine"`
	DegradedMode     bool              `json:"degraded_mode"`
	LatencyMS        float64           `json:"latency_ms"`
	CreatedAt        time.Time         `json:"created_at"`
	UpdatedAt        time.Time         `json:"updated_at"`
}

// Handler serves R01-F62 Headless Figma/Penpot Frame-to-Print-PDF routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F62 with durable storage, auth guard, resilience, and CloudEvents.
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
	norm, err := normalizeCreate(req)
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
	now := time.Now().UTC()
	id := "f62-" + uuid.NewString()

	artifacts, err := compileFrameToPrintPDF(r.Context(), norm.DesignTool, norm.FrameName, norm.WidthMM, norm.HeightMM, norm.BleedMM, norm.Variables, norm.Nodes)
	if err != nil {
		h.res.RecordFailure(p.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "FRAME_COMPILE_ERROR", err.Error())
		return
	}
	h.res.RecordSuccess(p.TenantID)

	rec := Record{
		ID:               id,
		TenantID:         p.TenantID,
		ActorID:          p.ActorID,
		Version:          1,
		DesignTool:       norm.DesignTool,
		FrameName:        norm.FrameName,
		WidthMM:          norm.WidthMM,
		HeightMM:         norm.HeightMM,
		BleedMM:          norm.BleedMM,
		Variables:        norm.Variables,
		Nodes:            artifacts.resolvedNodes,
		SubstitutedCount: artifacts.substitutedCount,
		CMYKPalette:      artifacts.cmykPalette,
		CompiledSVG:      artifacts.compiledSVG,
		PDFBytes:         len(artifacts.pdfBytes),
		PDFSHA256:        artifacts.pdfSHA,
		QPDFVerified:     artifacts.qpdfCheck.Valid,
		QPDFEngine:       artifacts.qpdfCheck.Engine,
		DegradedMode:     degraded,
		LatencyMS:        float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:        now,
		UpdatedAt:        now,
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, rec)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = row.Version

	units := int64(len(norm.Nodes))
	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      units,
		CostMicros: units * 250,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"action":            "design_frame.compiled",
		"record_id":         rec.ID,
		"design_tool":       rec.DesignTool,
		"frame_name":        rec.FrameName,
		"node_count":        len(rec.Nodes),
		"substituted_count": rec.SubstitutedCount,
		"pdf_sha256":        rec.PDFSHA256,
		"qpdf_verified":     rec.QPDFVerified,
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
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"items": items,
		"count": len(items),
	})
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "design frame record not found")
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "design frame record not found")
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

	if strings.TrimSpace(req.FrameName) != "" {
		rec.FrameName = strings.TrimSpace(req.FrameName)
	}
	if req.BleedMM != nil {
		if *req.BleedMM < 0 || *req.BleedMM > 25 {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "bleed_mm must be between 0 and 25")
			return
		}
		rec.BleedMM = *req.BleedMM
	}
	if req.Variables != nil {
		rec.Variables = req.Variables
	}
	if len(req.Nodes) > 0 {
		validated, vErr := validateNodes(req.Nodes)
		if vErr != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", vErr.Error())
			return
		}
		rec.Nodes = validated
	}

	now := time.Now().UTC()
	artifacts, err := compileFrameToPrintPDF(r.Context(), rec.DesignTool, rec.FrameName, rec.WidthMM, rec.HeightMM, rec.BleedMM, rec.Variables, rec.Nodes)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "FRAME_COMPILE_ERROR", err.Error())
		return
	}
	rec.Version = req.ExpectedVersion + 1
	rec.Nodes = artifacts.resolvedNodes
	rec.SubstitutedCount = artifacts.substitutedCount
	rec.CMYKPalette = artifacts.cmykPalette
	rec.CompiledSVG = artifacts.compiledSVG
	rec.PDFBytes = len(artifacts.pdfBytes)
	rec.PDFSHA256 = artifacts.pdfSHA
	rec.QPDFVerified = artifacts.qpdfCheck.Valid
	rec.QPDFEngine = artifacts.qpdfCheck.Engine
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = now

	updatedRow, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, rec.ID, req.ExpectedVersion, rec)
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
			return
		}
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "design frame record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updatedRow.Version

	h.events.Publish(p.TenantID, rec.ID, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, rec.ID, p.TenantID, map[string]any{
		"action":    "design_frame.updated",
		"record_id": rec.ID,
		"version":   rec.Version,
	}))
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
	// Soft-delete target record only; immutable prod_usage_ledger is NEVER refunded.
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, strings.TrimSpace(id)); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "design frame record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"id":      strings.TrimSpace(id),
		"deleted": true,
	})
}

type frameArtifacts struct {
	resolvedNodes    []FrameNode
	substitutedCount int
	cmykPalette      []CMYKColor
	compiledSVG      string
	pdfBytes         []byte
	pdfSHA           string
	qpdfCheck        engine.QPDFCheckResult
}

func compileFrameToPrintPDF(ctx context.Context, designTool, frameName string, widthMM, heightMM, bleedMM float64, variables map[string]string, nodes []FrameNode) (frameArtifacts, error) {
	resolved, subCount := SubstituteVariables(nodes, variables)
	palette := ExtractCMYKPalette(resolved)
	svg := CompileLayeredSVG(frameName, widthMM, heightMM, bleedMM, resolved)

	pageW := (widthMM + 2*bleedMM) * mmToPt
	pageH := (heightMM + 2*bleedMM) * mmToPt

	lines := []string{
		fmt.Sprintf("Frame: %s | Tool: %s", frameName, designTool),
		fmt.Sprintf("Trim: %.2f x %.2f mm | Bleed: %.2f mm", widthMM, heightMM, bleedMM),
		fmt.Sprintf("Nodes: %d | Substitutions: %d | CMYK Swatches: %d", len(resolved), subCount, len(palette)),
	}
	for _, n := range resolved {
		if n.Type == "TEXT" && strings.TrimSpace(n.Text) != "" {
			lines = append(lines, fmt.Sprintf("[TEXT %s] %s", n.ID, n.Text))
		} else {
			lines = append(lines, fmt.Sprintf("[%s %s] (%.1f, %.1f) %.1fx%.1f %s", n.Type, n.ID, n.X, n.Y, n.Width, n.Height, n.FillHex))
		}
	}
	for _, sw := range palette {
		lines = append(lines, fmt.Sprintf("CMYK %s -> C=%.4f M=%.4f Y=%.4f K=%.4f", sw.Hex, sw.C, sw.M, sw.Y, sw.K))
	}

	pdfBytes, err := engine.BuildPDF([][]string{lines}, engine.PDFOptions{
		Title:        frameName,
		Author:       "Gootrjberg Design Frame Compiler",
		Subject:      fmt.Sprintf("Headless %s Frame-to-Print-PDF/X-6", designTool),
		PageWidthPt:  pageW,
		PageHeightPt: pageH,
		PDFXProfile:  "PDF/X-6:2020",
	})
	if err != nil {
		return frameArtifacts{}, err
	}
	qpdfRes, err := engine.RunQPDFCheck(ctx, pdfBytes)
	if err != nil {
		return frameArtifacts{}, err
	}
	pdfSum := sha256.Sum256(pdfBytes)
	return frameArtifacts{
		resolvedNodes:    resolved,
		substitutedCount: subCount,
		cmykPalette:      palette,
		compiledSVG:      svg,
		pdfBytes:         pdfBytes,
		pdfSHA:           hex.EncodeToString(pdfSum[:]),
		qpdfCheck:        qpdfRes,
	}, nil
}

// SubstituteVariables replaces {{key}} tokens in TEXT nodes using the variables map and returns the resolved nodes and substitution count.
func SubstituteVariables(nodes []FrameNode, variables map[string]string) ([]FrameNode, int) {
	resolved := make([]FrameNode, len(nodes))
	count := 0
	for i, n := range nodes {
		cp := n
		if cp.Type == "TEXT" && len(variables) > 0 && cp.Text != "" {
			cp.Text = templateTokenRe.ReplaceAllStringFunc(cp.Text, func(match string) string {
				sub := templateTokenRe.FindStringSubmatch(match)
				if len(sub) < 2 {
					return match
				}
				if val, ok := variables[sub[1]]; ok {
					count++
					return val
				}
				return match
			})
		}
		resolved[i] = cp
	}
	return resolved, count
}

// HexToCMYK converts a valid #RRGGBB sRGB color string into CMYK values in [0, 1].
func HexToCMYK(hexColor string) (CMYKColor, bool) {
	h := strings.TrimSpace(hexColor)
	if !hexColorRe.MatchString(h) {
		return CMYKColor{}, false
	}
	rv, err := strconv.ParseUint(h[1:3], 16, 8)
	if err != nil {
		return CMYKColor{}, false
	}
	gv, err := strconv.ParseUint(h[3:5], 16, 8)
	if err != nil {
		return CMYKColor{}, false
	}
	bv, err := strconv.ParseUint(h[5:7], 16, 8)
	if err != nil {
		return CMYKColor{}, false
	}
	r := float64(rv) / 255.0
	g := float64(gv) / 255.0
	b := float64(bv) / 255.0
	k := 1.0 - math.Max(r, math.Max(g, b))
	var c, m, y float64
	if k < 1.0 {
		denom := 1.0 - k
		c = (1.0 - r - k) / denom
		m = (1.0 - g - k) / denom
		y = (1.0 - b - k) / denom
	}
	return CMYKColor{
		Hex: strings.ToUpper(h),
		C:   round4(c),
		M:   round4(m),
		Y:   round4(y),
		K:   round4(k),
	}, true
}

// ExtractCMYKPalette deduplicates and converts all valid #RRGGBB fill_hex values into a sorted CMYK palette.
func ExtractCMYKPalette(nodes []FrameNode) []CMYKColor {
	seen := make(map[string]CMYKColor)
	for _, n := range nodes {
		if n.FillHex == "" {
			continue
		}
		if cmyk, ok := HexToCMYK(n.FillHex); ok {
			seen[cmyk.Hex] = cmyk
		}
	}
	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]CMYKColor, 0, len(keys))
	for _, k := range keys {
		out = append(out, seen[k])
	}
	return out
}

// CompileLayeredSVG renders nodes and a bleed/trim guide box into an XML-escaped layered SVG document.
func CompileLayeredSVG(frameName string, widthMM, heightMM, bleedMM float64, nodes []FrameNode) string {
	totalW := widthMM + 2*bleedMM
	totalH := heightMM + 2*bleedMM

	var b strings.Builder
	fmt.Fprintf(&b, `<?xml version="1.0" encoding="UTF-8"?>`+"\n")
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" width="%.2fmm" height="%.2fmm" viewBox="0 0 %.2f %.2f" data-frame="%s">`+"\n",
		totalW, totalH, totalW, totalH, html.EscapeString(frameName))
	fmt.Fprintf(&b, `  <title>%s</title>`+"\n", html.EscapeString(frameName))

	// Layer 1: Bleed & Trim guide box
	b.WriteString(`  <g id="layer-bleed-guides">` + "\n")
	fmt.Fprintf(&b, `    <rect id="bleed-box" x="0" y="0" width="%.2f" height="%.2f" fill="#FFFFFF" stroke="#FF00FF" stroke-width="0.25"/>`+"\n", totalW, totalH)
	fmt.Fprintf(&b, `    <rect id="trim-box" x="%.2f" y="%.2f" width="%.2f" height="%.2f" fill="none" stroke="#00FFFF" stroke-width="0.25" stroke-dasharray="2,2"/>`+"\n", bleedMM, bleedMM, widthMM, heightMM)
	b.WriteString(`  </g>` + "\n")

	// Layer 2: Design nodes
	b.WriteString(`  <g id="layer-nodes">` + "\n")
	for _, n := range nodes {
		x := n.X + bleedMM
		y := n.Y + bleedMM
		fill := "none"
		if hexColorRe.MatchString(strings.TrimSpace(n.FillHex)) {
			fill = strings.ToUpper(strings.TrimSpace(n.FillHex))
		}
		escID := html.EscapeString(n.ID)
		switch n.Type {
		case "FRAME":
			fmt.Fprintf(&b, `    <g id="frame-%s"><rect x="%.2f" y="%.2f" width="%.2f" height="%.2f" fill="%s" stroke="#000000" stroke-width="0.2"/></g>`+"\n",
				escID, x, y, n.Width, n.Height, fill)
		case "RECTANGLE":
			fmt.Fprintf(&b, `    <rect id="%s" x="%.2f" y="%.2f" width="%.2f" height="%.2f" fill="%s"/>`+"\n",
				escID, x, y, n.Width, n.Height, fill)
		case "VECTOR":
			fmt.Fprintf(&b, `    <path id="%s" d="M %.2f %.2f h %.2f v %.2f h %.2f Z" fill="%s"/>`+"\n",
				escID, x, y, n.Width, n.Height, -n.Width, fill)
		case "TEXT":
			textFill := fill
			if textFill == "none" {
				textFill = "#000000"
			}
			fmt.Fprintf(&b, `    <text id="%s" x="%.2f" y="%.2f" fill="%s" font-family="Helvetica, sans-serif" font-size="10">%s</text>`+"\n",
				escID, x, y, textFill, html.EscapeString(n.Text))
		}
	}
	b.WriteString(`  </g>` + "\n")
	b.WriteString(`</svg>`)
	return b.String()
}

func normalizeCreate(req CreateRequest) (CreateRequest, error) {
	req.DesignTool = strings.ToLower(strings.TrimSpace(req.DesignTool))
	if req.DesignTool == "" {
		req.DesignTool = "figma"
	}
	if !allowedDesignTools[req.DesignTool] {
		return req, fmt.Errorf("design_tool must be figma or penpot")
	}
	req.FrameName = strings.TrimSpace(req.FrameName)
	if req.FrameName == "" {
		return req, fmt.Errorf("frame_name is required")
	}
	if req.WidthMM == 0 {
		req.WidthMM = 210
	}
	if req.WidthMM < 20 || req.WidthMM > 2000 {
		return req, fmt.Errorf("width_mm must be between 20 and 2000")
	}
	if req.HeightMM == 0 {
		req.HeightMM = 297
	}
	if req.HeightMM < 20 || req.HeightMM > 2000 {
		return req, fmt.Errorf("height_mm must be between 20 and 2000")
	}
	if req.BleedMM == 0 {
		req.BleedMM = 3.0
	}
	if req.BleedMM < 0 || req.BleedMM > 25 {
		return req, fmt.Errorf("bleed_mm must be between 0 and 25")
	}
	nodes, err := validateNodes(req.Nodes)
	if err != nil {
		return req, err
	}
	req.Nodes = nodes
	return req, nil
}

func validateNodes(nodes []FrameNode) ([]FrameNode, error) {
	if len(nodes) == 0 || len(nodes) > maxNodes {
		return nil, fmt.Errorf("nodes must contain between 1 and %d entries", maxNodes)
	}
	out := make([]FrameNode, 0, len(nodes))
	for i, n := range nodes {
		n.ID = strings.TrimSpace(n.ID)
		if n.ID == "" {
			n.ID = fmt.Sprintf("node-%d", i+1)
		}
		n.Type = strings.ToUpper(strings.TrimSpace(n.Type))
		if !allowedNodeTypes[n.Type] {
			return nil, fmt.Errorf("node %d type must be one of FRAME, TEXT, RECTANGLE, VECTOR", i+1)
		}
		if n.Width < 0 || n.Height < 0 {
			return nil, fmt.Errorf("node %d width and height must be non-negative", i+1)
		}
		n.FillHex = strings.TrimSpace(n.FillHex)
		if n.FillHex != "" && !hexColorRe.MatchString(n.FillHex) {
			return nil, fmt.Errorf("node %d fill_hex must be #RRGGBB", i+1)
		}
		out = append(out, n)
	}
	return out, nil
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}
