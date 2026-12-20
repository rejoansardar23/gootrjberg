// Package f55 implements the R01-F55 anti-counterfeit microprinting and guilloché layer generator.
package f55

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
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/engine"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName is the durable store table name for R01-F55 microprint layer records.
	TableName = "gootrjberg_microprint_layers_f55"
	// EventType is the CloudEvents type emitted by R01-F55.
	EventType = "com.signet.r01.anti_counterfeit_microprinting_guilloche_layer.v1"
	// EventSource is the HTTP route prefix and CloudEvents source for R01-F55.
	EventSource = "/api/v2/gootrjberg/security-microprint"
	// FeatureID identifies the R01-F55 feature in usage ledgers and idempotency records.
	FeatureID = "R01-F55"

	maxDocumentIDLen   = 128
	defaultPointSizePt = 0.5
	minPointSizePt     = 0.4
	maxPointSizePt     = 1.0
	defaultPattern     = "rosette"
	defaultStrokeColor = "#1b365d"
)

var (
	allowedPatternStyles = map[string]bool{
		"rosette": true,
		"wave":    true,
		"lattice": true,
	}
	hexColorRegex = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
)

// CreateRequest defines the anti-counterfeit microprinting & guilloché layer request.
type CreateRequest struct {
	DocumentID     string  `json:"document_id"`
	DocumentTitle  string  `json:"document_title,omitempty"`
	PointSizePt    float64 `json:"point_size_pt,omitempty"`
	PatternStyle   string  `json:"pattern_style,omitempty"`
	VoidPantograph bool    `json:"void_pantograph,omitempty"`
	StrokeColor    string  `json:"stroke_color,omitempty"`
}

// UpdateRequest updates a microprint layer record with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64    `json:"expected_version"`
	PointSizePt     *float64 `json:"point_size_pt,omitempty"`
	PatternStyle    *string  `json:"pattern_style,omitempty"`
	VoidPantograph  *bool    `json:"void_pantograph,omitempty"`
	StrokeColor     *string  `json:"stroke_color,omitempty"`
}

// Record persists an anti-counterfeit microprinting & guilloché layer artifact.
type Record struct {
	ID              string    `json:"id"`
	TenantID        string    `json:"tenant_id"`
	ActorID         string    `json:"actor_id"`
	Version         int64     `json:"version"`
	DocumentID      string    `json:"document_id"`
	DocumentTitle   string    `json:"document_title"`
	PointSizePt     float64   `json:"point_size_pt"`
	PatternStyle    string    `json:"pattern_style"`
	VoidPantograph  bool      `json:"void_pantograph"`
	StrokeColor     string    `json:"stroke_color"`
	MicroprintToken string    `json:"microprint_token"`
	GuillocheSVG    string    `json:"guilloche_svg"`
	VectorPathCount int       `json:"vector_path_count"`
	PDFBytes        int       `json:"pdf_bytes"`
	PDFSHA256       string    `json:"pdf_sha256"`
	QPDFVerified    bool      `json:"qpdf_verified"`
	QPDFEngine      string    `json:"qpdf_engine"`
	DegradedMode    bool      `json:"degraded_mode"`
	LatencyMS       float64   `json:"latency_ms"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// Handler serves R01-F55 Anti-Counterfeit Microprinting & Guilloché Layer routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F55 with durable storage, auth guard, resilience, and CloudEvents.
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

	docID := strings.TrimSpace(req.DocumentID)
	docTitle := strings.TrimSpace(req.DocumentTitle)
	if docTitle == "" {
		docTitle = docID
	}
	pointSizePt := req.PointSizePt
	if pointSizePt == 0 {
		pointSizePt = defaultPointSizePt
	}
	patternStyle := strings.ToLower(strings.TrimSpace(req.PatternStyle))
	if patternStyle == "" {
		patternStyle = defaultPattern
	}
	strokeColor := strings.ToLower(strings.TrimSpace(req.StrokeColor))
	if strokeColor == "" {
		strokeColor = defaultStrokeColor
	}

	if err := validateLayerParams(docID, pointSizePt, patternStyle, strokeColor); err != nil {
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
	microprintToken := deriveMicroprintToken(p.TenantID, docID)
	svg, pathCount := generateGuillocheSVG(docID, docTitle, microprintToken, patternStyle, strokeColor, pointSizePt, req.VoidPantograph, degraded)

	pdfBytes, pdfSHA, qpdfVerified, qpdfEngine, err := buildAndVerifyPDF(
		r.Context(), docID, docTitle, microprintToken, patternStyle, strokeColor, pointSizePt, req.VoidPantograph, pathCount, degraded,
	)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "PDF_GENERATION_ERROR", err.Error())
		return
	}

	now := time.Now().UTC()
	id := "f55-" + uuid.NewString()
	rec := Record{
		ID:              id,
		TenantID:        p.TenantID,
		ActorID:         p.ActorID,
		Version:         1,
		DocumentID:      docID,
		DocumentTitle:   docTitle,
		PointSizePt:     pointSizePt,
		PatternStyle:    patternStyle,
		VoidPantograph:  req.VoidPantograph,
		StrokeColor:     strokeColor,
		MicroprintToken: microprintToken,
		GuillocheSVG:    svg,
		VectorPathCount: pathCount,
		PDFBytes:        len(pdfBytes),
		PDFSHA256:       pdfSHA,
		QPDFVerified:    qpdfVerified,
		QPDFEngine:      qpdfEngine,
		DegradedMode:    degraded,
		LatencyMS:       float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:       now,
		UpdatedAt:       now,
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, rec)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = row.Version
	if _, err := h.store.SaveArtifact(p.TenantID, "f55", rec.ID, rec.ID+".pdf", "application/pdf", pdfBytes); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ARTIFACT_ERROR", err.Error())
		return
	}

	units := int64(1)
	if req.VoidPantograph {
		units = 2
	}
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
		"document_id":       rec.DocumentID,
		"pattern_style":     rec.PatternStyle,
		"point_size_pt":     rec.PointSizePt,
		"void_pantograph":   rec.VoidPantograph,
		"vector_path_count": rec.VectorPathCount,
		"pdf_sha256":        rec.PDFSHA256,
		"qpdf_verified":     rec.QPDFVerified,
		"qpdf_engine":       rec.QPDFEngine,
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "microprint layer not found")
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
	if r.URL.Query().Get("download") == "true" {
		prodruntime.ServeArtifactDownload(w, h.store, p.TenantID, "f55", rec.ID)
		return
	}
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "microprint layer not found")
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

	if req.PointSizePt != nil {
		rec.PointSizePt = *req.PointSizePt
	}
	if req.PatternStyle != nil {
		rec.PatternStyle = strings.ToLower(strings.TrimSpace(*req.PatternStyle))
	}
	if req.VoidPantograph != nil {
		rec.VoidPantograph = *req.VoidPantograph
	}
	if req.StrokeColor != nil {
		rec.StrokeColor = strings.ToLower(strings.TrimSpace(*req.StrokeColor))
	}

	if err := validateLayerParams(rec.DocumentID, rec.PointSizePt, rec.PatternStyle, rec.StrokeColor); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}

	degraded := h.res.IsDegraded(p.TenantID) || h.res.IsCircuitOpen(p.TenantID)
	microprintToken := deriveMicroprintToken(p.TenantID, rec.DocumentID)
	svg, pathCount := generateGuillocheSVG(rec.DocumentID, rec.DocumentTitle, microprintToken, rec.PatternStyle, rec.StrokeColor, rec.PointSizePt, rec.VoidPantograph, degraded)

	pdfBytes, pdfSHA, qpdfVerified, qpdfEngine, err := buildAndVerifyPDF(
		r.Context(), rec.DocumentID, rec.DocumentTitle, microprintToken, rec.PatternStyle, rec.StrokeColor, rec.PointSizePt, rec.VoidPantograph, pathCount, degraded,
	)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "PDF_GENERATION_ERROR", err.Error())
		return
	}

	rec.MicroprintToken = microprintToken
	rec.GuillocheSVG = svg
	rec.VectorPathCount = pathCount
	rec.PDFBytes = len(pdfBytes)
	rec.PDFSHA256 = pdfSHA
	rec.QPDFVerified = qpdfVerified
	rec.QPDFEngine = qpdfEngine
	rec.DegradedMode = degraded
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", "optimistic lock conflict")
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "microprint layer not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updated.Version
	if _, err := h.store.SaveArtifact(p.TenantID, "f55", rec.ID, rec.ID+".pdf", "application/pdf", pdfBytes); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ARTIFACT_ERROR", err.Error())
		return
	}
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "microprint layer not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	_ = h.store.DeleteArtifact(p.TenantID, "f55", strings.TrimSpace(id))
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func validateLayerParams(docID string, pointSizePt float64, patternStyle, strokeColor string) error {
	if docID == "" || len(docID) > maxDocumentIDLen || strings.Contains(docID, "..") {
		return fmt.Errorf("document_id is required, must not contain .., and must be <= %d characters", maxDocumentIDLen)
	}
	if math.IsNaN(pointSizePt) || math.IsInf(pointSizePt, 0) || pointSizePt < minPointSizePt || pointSizePt > maxPointSizePt {
		return fmt.Errorf("point_size_pt must be between %.1f and %.1f", minPointSizePt, maxPointSizePt)
	}
	if !allowedPatternStyles[patternStyle] {
		return fmt.Errorf("pattern_style %q must be rosette, wave, or lattice", patternStyle)
	}
	if !hexColorRegex.MatchString(strokeColor) {
		return fmt.Errorf("stroke_color %q must be a valid #RRGGBB hex color", strokeColor)
	}
	return nil
}

func deriveMicroprintToken(tenantID, documentID string) string {
	sum := sha256.Sum256([]byte(tenantID + ":" + documentID))
	token24 := hex.EncodeToString(sum[:12])
	return fmt.Sprintf("SIGNET-VERIFIED:%s:%s", documentID, token24)
}

func generateGuillocheSVG(docID, docTitle, microprintText, patternStyle, strokeColor string, pointSizePt float64, voidPantograph, degraded bool) (string, int) {
	const (
		width  = 800.0
		height = 600.0
	)
	steps := 240
	layers := 4
	if degraded {
		steps = 60
		layers = 2
	}

	var b strings.Builder
	pathCount := 0
	escapedColor := html.EscapeString(strokeColor)
	escapedTitle := html.EscapeString(docTitle)
	escapedDocID := html.EscapeString(docID)
	escapedMicro := html.EscapeString(microprintText)

	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %.0f %.0f" width="%.0f" height="%.0f" data-feature="%s" data-document-id="%s" data-pattern="%s">`,
		width, height, width, height, FeatureID, escapedDocID, html.EscapeString(patternStyle))
	fmt.Fprintf(&b, `<title>%s — %s</title>`, FeatureID, escapedTitle)

	// Optional void-pantograph interference pattern.
	if voidPantograph {
		b.WriteString(`<g id="void-pantograph" opacity="0.28">`)
		lineStep := 20.0
		if degraded {
			lineStep = 40.0
		}
		for y := 48.0; y <= height-48.0; y += lineStep {
			fmt.Fprintf(&b, `<path d="M 48 %.1f L %.1f %.1f" stroke="%s" stroke-width="0.35" stroke-dasharray="1.5,2.5" fill="none"/>`,
				y, width-48.0, y, escapedColor)
			pathCount++
		}
		fmt.Fprintf(&b, `<text x="400" y="320" text-anchor="middle" font-family="monospace" font-size="72" font-weight="bold" fill="none" stroke="%s" stroke-width="0.6" stroke-dasharray="2,2" opacity="0.45">VOID</text>`, escapedColor)
		b.WriteString(`</g>`)
	}

	// Guilloché parametric curves.
	b.WriteString(`<g id="guilloche-border" fill="none" stroke-linecap="round">`)
	switch patternStyle {
	case "wave":
		for l := 0; l < layers; l++ {
			phase := float64(l) * (math.Pi / float64(layers))
			strokeW := 0.4 + float64(l)*0.12
			opacity := 0.45 + float64(l)*0.12
			// Top & bottom interlocking harmonic waves.
			for _, baseY := range []float64{30.0, height - 30.0} {
				var pts strings.Builder
				for i := 0; i <= steps; i++ {
					t := float64(i) / float64(steps)
					x := 20.0 + t*(width-40.0)
					y := baseY + 12.0*math.Sin(t*16.0*math.Pi+phase)*math.Cos(t*3.0*math.Pi)
					if i > 0 {
						pts.WriteByte(' ')
					}
					fmt.Fprintf(&pts, "%.2f,%.2f", x, y)
				}
				fmt.Fprintf(&b, `<polyline points="%s" stroke="%s" stroke-width="%.2f" opacity="%.2f"/>`,
					pts.String(), escapedColor, strokeW, opacity)
				pathCount++
			}
			// Left & right vertical harmonic waves.
			for _, baseX := range []float64{30.0, width - 30.0} {
				var pts strings.Builder
				for i := 0; i <= steps; i++ {
					t := float64(i) / float64(steps)
					y := 20.0 + t*(height-40.0)
					x := baseX + 12.0*math.Sin(t*12.0*math.Pi+phase)*math.Cos(t*3.0*math.Pi)
					if i > 0 {
						pts.WriteByte(' ')
					}
					fmt.Fprintf(&pts, "%.2f,%.2f", x, y)
				}
				fmt.Fprintf(&b, `<polyline points="%s" stroke="%s" stroke-width="%.2f" opacity="%.2f"/>`,
					pts.String(), escapedColor, strokeW, opacity)
				pathCount++
			}
		}
	case "lattice":
		for l := 0; l < layers; l++ {
			phase := float64(l) * (math.Pi / 2.0)
			strokeW := 0.38 + float64(l)*0.1
			opacity := 0.40 + float64(l)*0.13
			for _, baseY := range []float64{32.0, height - 32.0} {
				var pts strings.Builder
				for i := 0; i <= steps; i++ {
					t := float64(i) / float64(steps)
					x := 24.0 + t*(width-48.0)
					y := baseY + 10.0*math.Sin(t*24.0*math.Pi+phase) + 6.0*math.Cos(t*12.0*math.Pi-phase)
					if i > 0 {
						pts.WriteByte(' ')
					}
					fmt.Fprintf(&pts, "%.2f,%.2f", x, y)
				}
				fmt.Fprintf(&b, `<polyline points="%s" stroke="%s" stroke-width="%.2f" opacity="%.2f"/>`,
					pts.String(), escapedColor, strokeW, opacity)
				pathCount++
			}
			for _, baseX := range []float64{32.0, width - 32.0} {
				var pts strings.Builder
				for i := 0; i <= steps; i++ {
					t := float64(i) / float64(steps)
					y := 24.0 + t*(height-48.0)
					x := baseX + 10.0*math.Sin(t*18.0*math.Pi+phase) + 6.0*math.Cos(t*9.0*math.Pi-phase)
					if i > 0 {
						pts.WriteByte(' ')
					}
					fmt.Fprintf(&pts, "%.2f,%.2f", x, y)
				}
				fmt.Fprintf(&b, `<polyline points="%s" stroke="%s" stroke-width="%.2f" opacity="%.2f"/>`,
					pts.String(), escapedColor, strokeW, opacity)
				pathCount++
			}
		}
	default: // "rosette"
		centers := [][3]float64{
			{48, 48, 28},
			{width - 48, 48, 28},
			{48, height - 48, 28},
			{width - 48, height - 48, 28},
			{width / 2, height / 2, 110},
		}
		for _, c := range centers {
			cx, cy, R := c[0], c[1], c[2]
			for l := 0; l < layers; l++ {
				r := R * (0.28 + 0.08*float64(l))
				d := R * (0.35 + 0.05*float64(l))
				phase := float64(l) * 0.4
				var pts strings.Builder
				for i := 0; i <= steps; i++ {
					t := (float64(i) / float64(steps)) * 2.0 * math.Pi * 3.0
					x := cx + (R-r)*math.Cos(t+phase) + d*math.Cos(((R-r)/r)*t)
					y := cy + (R-r)*math.Sin(t+phase) - d*math.Sin(((R-r)/r)*t)
					if i > 0 {
						pts.WriteByte(' ')
					}
					fmt.Fprintf(&pts, "%.2f,%.2f", x, y)
				}
				fmt.Fprintf(&b, `<polyline points="%s" stroke="%s" stroke-width="%.2f" opacity="%.2f"/>`,
					pts.String(), escapedColor, 0.35+float64(l)*0.08, 0.38+float64(l)*0.12)
				pathCount++
			}
		}
	}
	b.WriteString(`</g>`)

	// Microtext perimeter band at requested point size (default 0.50pt).
	microLine := strings.Repeat(escapedMicro+" • ", 10)
	fmt.Fprintf(&b, `<g id="microtext-band" fill="%s" font-family="monospace" font-size="%.2fpt">`, escapedColor, pointSizePt)
	fmt.Fprintf(&b, `<text x="20" y="14">%s</text>`, microLine)
	fmt.Fprintf(&b, `<text x="20" y="%.1f">%s</text>`, height-8.0, microLine)
	b.WriteString(`</g></svg>`)

	return b.String(), pathCount
}

func buildAndVerifyPDF(ctx context.Context, docID, docTitle, microprintToken, patternStyle, strokeColor string, pointSizePt float64, voidPantograph bool, vectorPathCount int, degraded bool) ([]byte, string, bool, string, error) {
	lines := []string{
		fmt.Sprintf("Feature: %s (Anti-Counterfeit Microprinting & Guilloche Layer)", FeatureID),
		fmt.Sprintf("Document ID: %s", docID),
		fmt.Sprintf("Document Title: %s", docTitle),
		fmt.Sprintf("Microprint Token: %s", microprintToken),
		fmt.Sprintf("Pattern Style: %s", patternStyle),
		fmt.Sprintf("Point Size (pt): %.2f", pointSizePt),
		fmt.Sprintf("Stroke Color: %s", strokeColor),
		fmt.Sprintf("Void Pantograph: %t", voidPantograph),
		fmt.Sprintf("Vector Path Count: %d", vectorPathCount),
		fmt.Sprintf("Degraded Mode: %t", degraded),
	}
	pdfBytes, err := engine.BuildPDF([][]string{lines}, engine.PDFOptions{
		Title:   "Security Microprint Layer: " + docTitle,
		Subject: "R01-F55 Anti-Counterfeit Microprinting & Guilloche Layer",
	})
	if err != nil {
		return nil, "", false, "", fmt.Errorf("build microprint pdf: %w", err)
	}
	sum := sha256.Sum256(pdfBytes)
	pdfSHA := hex.EncodeToString(sum[:])

	checkRes, err := engine.RunQPDFCheck(ctx, pdfBytes)
	if err != nil {
		return pdfBytes, pdfSHA, false, checkRes.Engine, fmt.Errorf("qpdf verify failed: %w", err)
	}
	return pdfBytes, pdfSHA, checkRes.Valid, checkRes.Engine, nil
}
