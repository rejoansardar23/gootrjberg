// Package f60 implements R01-F60 Accessible Chart-to-Data-Table Dual Embedding with PDF/UA StructTreeRoot tagging and downloadable artifacts.
package f60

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
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/engine"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

// Feature constants for R01-F60 durable storage and CloudEvents.
const (
	// TableName is the durable store table for F60 chart-table records.
	TableName = "gootrjberg_chart_tables_f60"
	// EventType is the CloudEvent type emitted by F60.
	EventType = "com.signet.r01.accessible_chart_to_data_table_dual_embedding.v1"
	// EventSource is the CloudEvent source URI for F60.
	EventSource = "/api/v2/gootrjberg/chart-data-table"
	// FeatureID is the canonical billing and idempotency feature identifier.
	FeatureID = "R01-F60"

	minColumns = 2
	maxColumns = 20
	minRows    = 1
	maxRows    = 500
)

var allowedChartTypes = map[string]bool{
	"bar":  true,
	"line": true,
	"pie":  true,
	"area": true,
}

// CreateRequest defines the accessible chart-to-data-table dual embedding request.
type CreateRequest struct {
	ChartTitle  string     `json:"chart_title"`
	ChartType   string     `json:"chart_type,omitempty"`
	Headers     []string   `json:"headers"`
	Rows        [][]string `json:"rows"`
	AriaSummary string     `json:"aria_summary,omitempty"`
}

// UpdateRequest updates a chart-table dual embedding record with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64      `json:"expected_version"`
	ChartTitle      string     `json:"chart_title,omitempty"`
	ChartType       string     `json:"chart_type,omitempty"`
	Headers         []string   `json:"headers,omitempty"`
	Rows            [][]string `json:"rows,omitempty"`
	AriaSummary     string     `json:"aria_summary,omitempty"`
}

// Record persists an accessible SVG chart, semantic HTML data table, and tagged PDF artifact.
type Record struct {
	ID                  string     `json:"id"`
	TenantID            string     `json:"tenant_id"`
	ActorID             string     `json:"actor_id"`
	Version             int64      `json:"version"`
	ChartTitle          string     `json:"chart_title"`
	ChartType           string     `json:"chart_type"`
	Headers             []string   `json:"headers"`
	Rows                [][]string `json:"rows"`
	AriaSummary         string     `json:"aria_summary"`
	ChartSVG            string     `json:"chart_svg"`
	AccessibleTableHTML string     `json:"accessible_table_html"`
	CellCount           int        `json:"cell_count"`
	StructTreeTableTag  bool       `json:"struct_tree_table_tagged"`
	PDFBytes            int        `json:"pdf_bytes"`
	PDFSHA256           string     `json:"pdf_sha256"`
	QPDFVerified        bool       `json:"qpdf_verified"`
	QPDFEngine          string     `json:"qpdf_engine"`
	DegradedMode        bool       `json:"degraded_mode"`
	LatencyMS           float64    `json:"latency_ms"`
	CreatedAt           time.Time  `json:"created_at"`
	UpdatedAt           time.Time  `json:"updated_at"`
}

// Handler serves R01-F60 Accessible Chart-to-Data-Table Dual Embedding routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F60 with durable storage, auth guard, resilience, and CloudEvents.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

// ServeCreate builds an accessible SVG chart, semantic HTML table, and PDF/UA tagged PDF artifact.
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
	id := "f60-" + uuid.NewString()
	artifacts, err := buildDualEmbedding(r.Context(), norm.ChartTitle, norm.ChartType, norm.Headers, norm.Rows, norm.AriaSummary)
	if err != nil {
		h.res.RecordFailure(p.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "CHART_TABLE_ERROR", err.Error())
		return
	}
	h.res.RecordSuccess(p.TenantID)

	cellCount := len(norm.Headers) * len(norm.Rows)
	rec := Record{
		ID:                  id,
		TenantID:            p.TenantID,
		ActorID:             p.ActorID,
		Version:             1,
		ChartTitle:          norm.ChartTitle,
		ChartType:           norm.ChartType,
		Headers:             norm.Headers,
		Rows:                norm.Rows,
		AriaSummary:         norm.AriaSummary,
		ChartSVG:            artifacts.chartSVG,
		AccessibleTableHTML: artifacts.tableHTML,
		CellCount:           cellCount,
		StructTreeTableTag:  true,
		PDFBytes:            len(artifacts.pdfBytes),
		PDFSHA256:           artifacts.pdfSHA,
		QPDFVerified:        artifacts.qpdfCheck.Valid,
		QPDFEngine:          artifacts.qpdfCheck.Engine,
		DegradedMode:        degraded,
		LatencyMS:           float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:           now,
		UpdatedAt:           now,
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, rec)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = row.Version

	if _, err := h.store.SaveArtifact(p.TenantID, "f60", rec.ID, rec.ID+".pdf", "application/pdf", artifacts.pdfBytes); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ARTIFACT_ERROR", err.Error())
		return
	}

	units := int64(cellCount)
	if units < 1 {
		units = 1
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
		"action":                   "chart_table.embedded",
		"record_id":                rec.ID,
		"chart_type":               rec.ChartType,
		"cell_count":               rec.CellCount,
		"struct_tree_table_tagged": rec.StructTreeTableTag,
		"pdf_sha256":               rec.PDFSHA256,
		"qpdf_verified":            rec.QPDFVerified,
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
	targetID := strings.TrimSpace(id)
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, targetID)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "chart table record not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	if targetID != "" && r.URL.Query().Get("download") == "true" {
		prodruntime.ServeArtifactDownload(w, h.store, p.TenantID, "f60", targetID)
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "chart table record not found")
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

	if strings.TrimSpace(req.ChartTitle) != "" {
		rec.ChartTitle = strings.TrimSpace(req.ChartTitle)
	}
	if strings.TrimSpace(req.ChartType) != "" {
		ct := strings.ToLower(strings.TrimSpace(req.ChartType))
		if !allowedChartTypes[ct] {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "chart_type must be bar, line, pie, or area")
			return
		}
		rec.ChartType = ct
	}
	if len(req.Headers) > 0 {
		rec.Headers = trimHeaders(req.Headers)
	}
	if len(req.Rows) > 0 {
		rec.Rows = req.Rows
	}
	if err := validateTable(rec.Headers, rec.Rows); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	if strings.TrimSpace(req.AriaSummary) != "" {
		rec.AriaSummary = strings.TrimSpace(req.AriaSummary)
	} else if rec.AriaSummary == "" {
		rec.AriaSummary = defaultAriaSummary(rec.ChartTitle, rec.ChartType, len(rec.Rows), len(rec.Headers))
	}

	now := time.Now().UTC()
	artifacts, err := buildDualEmbedding(r.Context(), rec.ChartTitle, rec.ChartType, rec.Headers, rec.Rows, rec.AriaSummary)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "CHART_TABLE_ERROR", err.Error())
		return
	}
	rec.Version = req.ExpectedVersion + 1
	rec.ChartSVG = artifacts.chartSVG
	rec.AccessibleTableHTML = artifacts.tableHTML
	rec.CellCount = len(rec.Headers) * len(rec.Rows)
	rec.StructTreeTableTag = true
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "chart table record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updatedRow.Version

	if _, err := h.store.SaveArtifact(p.TenantID, "f60", rec.ID, rec.ID+".pdf", "application/pdf", artifacts.pdfBytes); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ARTIFACT_ERROR", err.Error())
		return
	}

	h.events.Publish(p.TenantID, rec.ID, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, rec.ID, p.TenantID, map[string]any{
		"action":    "chart_table.updated",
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
	targetID := strings.TrimSpace(id)
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, targetID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "chart table record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	_ = h.store.DeleteArtifact(p.TenantID, "f60", targetID)
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"id":      targetID,
		"deleted": true,
	})
}

type dualEmbeddingArtifacts struct {
	chartSVG  string
	tableHTML string
	pdfBytes  []byte
	pdfSHA    string
	qpdfCheck engine.QPDFCheckResult
}

func buildDualEmbedding(ctx context.Context, title, chartType string, headers []string, rows [][]string, ariaSummary string) (dualEmbeddingArtifacts, error) {
	svg := BuildChartSVG(title, chartType, headers, rows, ariaSummary)
	tableHTML := BuildAccessibleTableHTML(title, headers, rows)

	lines := make([]string, 0, 4+len(rows))
	lines = append(lines,
		fmt.Sprintf("Chart Title: %s", title),
		fmt.Sprintf("Chart Type: %s", chartType),
		fmt.Sprintf("ARIA Summary: %s", ariaSummary),
		fmt.Sprintf("Headers: %s", strings.Join(headers, " | ")),
	)
	for i, row := range rows {
		lines = append(lines, fmt.Sprintf("Row %d: %s", i+1, strings.Join(row, " | ")))
	}

	pdfBytes, err := engine.BuildPDF([][]string{lines}, engine.PDFOptions{
		Title:   title,
		Author:  "Gootrjberg Accessibility Pipeline",
		Subject: fmt.Sprintf("Accessible %s Chart-to-Data-Table Dual Embedding", chartType),
		TaggedTable: &engine.PDFTaggedTable{
			Summary: ariaSummary,
			Headers: headers,
			Rows:    len(rows),
		},
	})
	if err != nil {
		return dualEmbeddingArtifacts{}, err
	}
	qpdfRes, err := engine.RunQPDFCheck(ctx, pdfBytes)
	if err != nil {
		return dualEmbeddingArtifacts{}, err
	}
	sum := sha256.Sum256(pdfBytes)
	return dualEmbeddingArtifacts{
		chartSVG:  svg,
		tableHTML: tableHTML,
		pdfBytes:  pdfBytes,
		pdfSHA:    hex.EncodeToString(sum[:]),
		qpdfCheck: qpdfRes,
	}, nil
}

// BuildChartSVG renders a crisp, XML-escaped accessible vector SVG chart from column 1 numeric values.
func BuildChartSVG(title, chartType string, headers []string, rows [][]string, ariaSummary string) string {
	const (
		width    = 640.0
		height   = 320.0
		padLeft  = 56.0
		padRight = 24.0
		padTop   = 44.0
		padBot   = 48.0
	)
	plotW := width - padLeft - padRight
	plotH := height - padTop - padBot

	values := make([]float64, 0, len(rows))
	labels := make([]string, 0, len(rows))
	maxVal := 0.0
	sumVal := 0.0
	for _, row := range rows {
		label := ""
		if len(row) > 0 {
			label = row[0]
		}
		v := 0.0
		if len(row) > 1 {
			v = parseNumeric(row[1])
		}
		labels = append(labels, label)
		values = append(values, v)
		if v > maxVal {
			maxVal = v
		}
		if v > 0 {
			sumVal += v
		}
	}
	if maxVal <= 0 {
		maxVal = 1
	}

	var b strings.Builder
	escTitle := html.EscapeString(title)
	escDesc := html.EscapeString(ariaSummary)
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %.0f %.0f" role="img" aria-label="%s">`, width, height, escTitle)
	fmt.Fprintf(&b, `<title>%s</title>`, escTitle)
	fmt.Fprintf(&b, `<desc>%s</desc>`, escDesc)
	fmt.Fprintf(&b, `<rect x="0" y="0" width="%.0f" height="%.0f" fill="#ffffff"/>`, width, height)
	fmt.Fprintf(&b, `<text x="%.1f" y="26" font-family="sans-serif" font-size="16" font-weight="600" fill="#111827">%s</text>`, padLeft, escTitle)

	switch chartType {
	case "pie":
		cx := width / 2
		cy := padTop + plotH/2
		radius := math.Min(plotW, plotH) * 0.42
		if sumVal <= 0 {
			fmt.Fprintf(&b, `<circle cx="%.1f" cy="%.1f" r="%.1f" fill="#e5e7eb" stroke="#9ca3af"/>`, cx, cy, radius)
		} else {
			palette := []string{"#2563eb", "#0d9488", "#d97706", "#dc2626", "#7c3aed", "#059669"}
			angle := -math.Pi / 2
			for i, v := range values {
				if v <= 0 {
					continue
				}
				slice := (v / sumVal) * 2 * math.Pi
				color := palette[i%len(palette)]
				if slice >= 2*math.Pi-1e-9 {
					fmt.Fprintf(&b, `<circle cx="%.1f" cy="%.1f" r="%.1f" fill="%s"><title>%s: %g</title></circle>`, cx, cy, radius, color, html.EscapeString(labels[i]), v)
				} else {
					x1 := cx + radius*math.Cos(angle)
					y1 := cy + radius*math.Sin(angle)
					endAngle := angle + slice
					x2 := cx + radius*math.Cos(endAngle)
					y2 := cy + radius*math.Sin(endAngle)
					largeArc := 0
					if slice > math.Pi {
						largeArc = 1
					}
					fmt.Fprintf(&b, `<path d="M %.2f %.2f L %.2f %.2f A %.2f %.2f 0 %d 1 %.2f %.2f Z" fill="%s" stroke="#ffffff" stroke-width="1"><title>%s: %g</title></path>`,
						cx, cy, x1, y1, radius, radius, largeArc, x2, y2, color, html.EscapeString(labels[i]), v)
					angle = endAngle
				}
			}
		}
	case "line", "area":
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="#9ca3af" stroke-width="1"/>`, padLeft, padTop+plotH, padLeft+plotW, padTop+plotH)
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="#9ca3af" stroke-width="1"/>`, padLeft, padTop, padLeft, padTop+plotH)

		var pts strings.Builder
		var areaPts strings.Builder
		step := 0.0
		if len(values) > 1 {
			step = plotW / float64(len(values)-1)
		}
		coords := make([][2]float64, 0, len(values))
		for i, v := range values {
			x := padLeft + float64(i)*step
			if len(values) == 1 {
				x = padLeft + plotW/2
			}
			clamped := v
			if clamped < 0 {
				clamped = 0
			}
			y := padTop + plotH - (clamped/maxVal)*plotH
			coords = append(coords, [2]float64{x, y})
			if i > 0 {
				pts.WriteByte(' ')
				areaPts.WriteByte(' ')
			}
			fmt.Fprintf(&pts, "%.2f,%.2f", x, y)
			fmt.Fprintf(&areaPts, "%.2f,%.2f", x, y)
		}
		if chartType == "area" && len(coords) > 0 {
			firstX := coords[0][0]
			lastX := coords[len(coords)-1][0]
			baseY := padTop + plotH
			fmt.Fprintf(&b, `<polygon points="%.2f,%.2f %s %.2f,%.2f" fill="#2563eb" fill-opacity="0.18"/>`, firstX, baseY, areaPts.String(), lastX, baseY)
		}
		fmt.Fprintf(&b, `<polyline fill="none" stroke="#2563eb" stroke-width="2.5" points="%s"/>`, pts.String())
		for i, c := range coords {
			fmt.Fprintf(&b, `<circle cx="%.2f" cy="%.2f" r="3.5" fill="#1d4ed8"><title>%s: %g</title></circle>`, c[0], c[1], html.EscapeString(labels[i]), values[i])
			fmt.Fprintf(&b, `<text x="%.2f" y="%.1f" text-anchor="middle" font-family="sans-serif" font-size="10" fill="#374151">%s</text>`, c[0], padTop+plotH+16, html.EscapeString(labels[i]))
		}
	default: // "bar"
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="#9ca3af" stroke-width="1"/>`, padLeft, padTop+plotH, padLeft+plotW, padTop+plotH)
		fmt.Fprintf(&b, `<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="#9ca3af" stroke-width="1"/>`, padLeft, padTop, padLeft, padTop+plotH)
		n := len(values)
		if n > 0 {
			slotW := plotW / float64(n)
			barW := slotW * 0.65
			for i, v := range values {
				clamped := v
				if clamped < 0 {
					clamped = 0
				}
				bh := (clamped / maxVal) * plotH
				x := padLeft + float64(i)*slotW + (slotW-barW)/2
				y := padTop + plotH - bh
				fmt.Fprintf(&b, `<rect x="%.2f" y="%.2f" width="%.2f" height="%.2f" rx="2" fill="#2563eb"><title>%s: %g</title></rect>`, x, y, barW, bh, html.EscapeString(labels[i]), v)
				fmt.Fprintf(&b, `<text x="%.2f" y="%.1f" text-anchor="middle" font-family="sans-serif" font-size="10" fill="#374151">%s</text>`, x+barW/2, padTop+plotH+16, html.EscapeString(labels[i]))
			}
		}
	}

	if len(headers) > 1 {
		fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle" font-family="sans-serif" font-size="10" fill="#6b7280">%s</text>`, padLeft+plotW/2, height-8, html.EscapeString(headers[1]))
	}
	b.WriteString(`</svg>`)
	return b.String()
}

// BuildAccessibleTableHTML generates a WCAG / PDF/UA-2 semantic HTML data table with escaped values.
func BuildAccessibleTableHTML(caption string, headers []string, rows [][]string) string {
	var b strings.Builder
	b.WriteString(`<table>`)
	fmt.Fprintf(&b, `<caption>%s</caption>`, html.EscapeString(caption))
	b.WriteString(`<thead><tr>`)
	for _, h := range headers {
		fmt.Fprintf(&b, `<th scope="col">%s</th>`, html.EscapeString(h))
	}
	b.WriteString(`</tr></thead><tbody>`)
	for _, row := range rows {
		b.WriteString(`<tr>`)
		for _, cell := range row {
			fmt.Fprintf(&b, `<td>%s</td>`, html.EscapeString(cell))
		}
		b.WriteString(`</tr>`)
	}
	b.WriteString(`</tbody></table>`)
	return b.String()
}

func parseNumeric(raw string) float64 {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "$")
	s = strings.TrimSuffix(s, "%")
	s = strings.ReplaceAll(s, ",", "")
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

func defaultAriaSummary(title, chartType string, rowCount, colCount int) string {
	return fmt.Sprintf("%s chart titled %q with %d rows and %d columns.", chartType, title, rowCount, colCount)
}

func trimHeaders(headers []string) []string {
	out := make([]string, len(headers))
	for i, h := range headers {
		out[i] = strings.TrimSpace(h)
	}
	return out
}

func normalizeCreate(req CreateRequest) (CreateRequest, error) {
	req.ChartTitle = strings.TrimSpace(req.ChartTitle)
	if req.ChartTitle == "" {
		return req, fmt.Errorf("chart_title is required")
	}
	req.ChartType = strings.ToLower(strings.TrimSpace(req.ChartType))
	if req.ChartType == "" {
		req.ChartType = "bar"
	}
	if !allowedChartTypes[req.ChartType] {
		return req, fmt.Errorf("chart_type must be bar, line, pie, or area")
	}
	req.Headers = trimHeaders(req.Headers)
	if err := validateTable(req.Headers, req.Rows); err != nil {
		return req, err
	}
	req.AriaSummary = strings.TrimSpace(req.AriaSummary)
	if req.AriaSummary == "" {
		req.AriaSummary = defaultAriaSummary(req.ChartTitle, req.ChartType, len(req.Rows), len(req.Headers))
	}
	return req, nil
}

func validateTable(headers []string, rows [][]string) error {
	if len(headers) < minColumns || len(headers) > maxColumns {
		return fmt.Errorf("headers must contain between %d and %d columns", minColumns, maxColumns)
	}
	if len(rows) < minRows || len(rows) > maxRows {
		return fmt.Errorf("rows must contain between %d and %d entries", minRows, maxRows)
	}
	for i, row := range rows {
		if len(row) != len(headers) {
			return fmt.Errorf("row %d length (%d) does not match headers length (%d)", i+1, len(row), len(headers))
		}
	}
	return nil
}
