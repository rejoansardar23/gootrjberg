// Package f64 implements the R01-F64 hybrid thermal label (ZPL/EPL) and archival PDF manifest compiler.
package f64

import (
	"context"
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
	// TableName is the durable store table name for R01-F64 thermal label records.
	TableName = "gootrjberg_thermal_labels_f64"
	// EventType is the CloudEvents type emitted by R01-F64.
	EventType = "com.signet.r01.thermal_label_zpl_epl_manifest_hybrid_output.v1"
	// EventSource is the HTTP route prefix and CloudEvents source for R01-F64.
	EventSource = "/api/v2/gootrjberg/thermal-zpl"
	// FeatureID identifies the R01-F64 feature in usage ledgers and idempotency records.
	FeatureID = "R01-F64"
)

var allowedFormats = map[string]bool{
	"ZPL":  true,
	"EPL":  true,
	"BOTH": true,
}

var allowedDPI = map[int]bool{
	203: true,
	300: true,
}

// CreateRequest defines a hybrid Thermal Label (ZPL/EPL) + archival PDF manifest request.
type CreateRequest struct {
	LabelTitle  string   `json:"label_title"`
	PrinterDPI  int      `json:"printer_dpi,omitempty"`
	Format      string   `json:"format,omitempty"`
	WidthIn     float64  `json:"width_in,omitempty"`
	HeightIn    float64  `json:"height_in,omitempty"`
	BarcodeData string   `json:"barcode_data,omitempty"`
	Lines       []string `json:"lines"`
}

// UpdateRequest updates a thermal label record with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64    `json:"expected_version"`
	PrinterDPI      int      `json:"printer_dpi,omitempty"`
	Format          string   `json:"format,omitempty"`
	BarcodeData     string   `json:"barcode_data,omitempty"`
	Lines           []string `json:"lines,omitempty"`
}

// Record persists compiled ZPL2/EPL2 thermal printer streams alongside a QPDF-verified archival PDF.
type Record struct {
	ID           string    `json:"id"`
	TenantID     string    `json:"tenant_id"`
	ActorID      string    `json:"actor_id"`
	Version      int64     `json:"version"`
	LabelTitle   string    `json:"label_title"`
	PrinterDPI   int       `json:"printer_dpi"`
	Format       string    `json:"format"`
	WidthDots    int       `json:"width_dots"`
	HeightDots   int       `json:"height_dots"`
	BarcodeData  string    `json:"barcode_data"`
	Lines        []string  `json:"lines"`
	ZPLStream    string    `json:"zpl_stream,omitempty"`
	ZPLSHA256    string    `json:"zpl_sha256"`
	EPLStream    string    `json:"epl_stream,omitempty"`
	PDFBytes     int       `json:"pdf_bytes"`
	PDFSHA256    string    `json:"pdf_sha256"`
	QPDFVerified bool      `json:"qpdf_verified"`
	QPDFEngine   string    `json:"qpdf_engine"`
	DegradedMode bool      `json:"degraded_mode"`
	LatencyMS    float64   `json:"latency_ms"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// Handler serves R01-F64 Thermal Label (ZPL/EPL) & Manifest Hybrid Output routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F64 with durable storage, auth guard, resilience, and CloudEvents.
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
	out, err := compileThermalHybrid(r.Context(), norm)
	if err != nil {
		h.res.RecordFailure(p.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "THERMAL_COMPILE_ERROR", err.Error())
		return
	}
	h.res.RecordSuccess(p.TenantID)

	now := time.Now().UTC()
	id := "f64-" + uuid.NewString()
	rec := Record{
		ID:           id,
		TenantID:     p.TenantID,
		ActorID:      p.ActorID,
		Version:      1,
		LabelTitle:   norm.LabelTitle,
		PrinterDPI:   norm.PrinterDPI,
		Format:       norm.Format,
		WidthDots:    out.widthDots,
		HeightDots:   out.heightDots,
		BarcodeData:  norm.BarcodeData,
		Lines:        norm.Lines,
		ZPLStream:    out.zpl,
		ZPLSHA256:    out.zplSHA,
		EPLStream:    out.epl,
		PDFBytes:     len(out.pdfBytes),
		PDFSHA256:    out.pdfSHA,
		QPDFVerified: out.qpdfRes.Valid,
		QPDFEngine:   out.qpdfRes.Engine,
		DegradedMode: degraded,
		LatencyMS:    float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:    now,
		UpdatedAt:    now,
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, rec)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = row.Version
	zplPayload := out.zpl
	if zplPayload == "" {
		zplPayload = out.epl
	}
	if _, err := h.store.SaveArtifact(p.TenantID, "f64", rec.ID, rec.ID+".zpl", "text/plain; charset=utf-8", []byte(zplPayload)); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ARTIFACT_ERROR", err.Error())
		return
	}

	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      1,
		CostMicros: 100,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"action":        "thermal.compiled",
		"format":        rec.Format,
		"printer_dpi":   rec.PrinterDPI,
		"qpdf_verified": rec.QPDFVerified,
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "thermal label not found")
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
		prodruntime.ServeArtifactDownload(w, h.store, p.TenantID, "f64", rec.ID)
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
	if req.ExpectedVersion <= 0 {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "expected_version must be >= 1")
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, strings.TrimSpace(id))
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "thermal label not found")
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
	dpi := rec.PrinterDPI
	if req.PrinterDPI > 0 {
		if !allowedDPI[req.PrinterDPI] {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "printer_dpi must be 203 or 300")
			return
		}
		dpi = req.PrinterDPI
	}
	format := rec.Format
	if strings.TrimSpace(req.Format) != "" {
		f := strings.ToUpper(strings.TrimSpace(req.Format))
		if !allowedFormats[f] {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "format must be ZPL, EPL, or BOTH")
			return
		}
		format = f
	}
	barcode := rec.BarcodeData
	if strings.TrimSpace(req.BarcodeData) != "" {
		barcode = strings.TrimSpace(req.BarcodeData)
	}
	lines := rec.Lines
	if len(req.Lines) > 0 {
		lines = req.Lines
	}

	out, err := compileThermalHybrid(r.Context(), CreateRequest{
		LabelTitle:  rec.LabelTitle,
		PrinterDPI:  dpi,
		Format:      format,
		WidthIn:     float64(rec.WidthDots) / float64(rec.PrinterDPI),
		HeightIn:    float64(rec.HeightDots) / float64(rec.PrinterDPI),
		BarcodeData: barcode,
		Lines:       lines,
	})
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "THERMAL_COMPILE_ERROR", err.Error())
		return
	}

	now := time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1
	rec.PrinterDPI = dpi
	rec.Format = format
	rec.WidthDots = out.widthDots
	rec.HeightDots = out.heightDots
	rec.BarcodeData = barcode
	rec.Lines = lines
	rec.ZPLStream = out.zpl
	rec.ZPLSHA256 = out.zplSHA
	rec.EPLStream = out.epl
	rec.PDFBytes = len(out.pdfBytes)
	rec.PDFSHA256 = out.pdfSHA
	rec.QPDFVerified = out.qpdfRes.Valid
	rec.QPDFEngine = out.qpdfRes.Engine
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
	zplPayload := out.zpl
	if zplPayload == "" {
		zplPayload = out.epl
	}
	if _, err := h.store.SaveArtifact(p.TenantID, "f64", rec.ID, rec.ID+".zpl", "text/plain; charset=utf-8", []byte(zplPayload)); err != nil {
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
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, strings.TrimSpace(id)); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "thermal label not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	_ = h.store.DeleteArtifact(p.TenantID, "f64", strings.TrimSpace(id))
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": strings.TrimSpace(id), "deleted": true})
}

type thermalOutput struct {
	widthDots  int
	heightDots int
	zpl        string
	zplSHA     string
	epl        string
	pdfBytes   []byte
	pdfSHA     string
	qpdfRes    engine.QPDFCheckResult
}

func compileThermalHybrid(ctx context.Context, req CreateRequest) (thermalOutput, error) {
	wDots := int(math.Round(req.WidthIn * float64(req.PrinterDPI)))
	hDots := int(math.Round(req.HeightIn * float64(req.PrinterDPI)))
	fontH := 28
	if req.PrinterDPI == 300 {
		fontH = 42
	}

	var zplB, eplB strings.Builder
	if req.Format == "ZPL" || req.Format == "BOTH" {
		fmt.Fprintf(&zplB, "^XA\n^PW%d\n^LL%d\n^CI28\n", wDots, hDots)
		y := 32
		fmt.Fprintf(&zplB, "^FO32,%d^A0N,%d,%d^FD%s^FS\n", y, fontH+8, fontH+8, sanitizeLabelText(req.LabelTitle))
		y += fontH + 24
		for _, ln := range req.Lines {
			fmt.Fprintf(&zplB, "^FO32,%d^A0N,%d,%d^FD%s^FS\n", y, fontH, fontH, sanitizeLabelText(ln))
			y += fontH + 14
		}
		if req.BarcodeData != "" {
			fmt.Fprintf(&zplB, "^FO32,%d^BY3^BCN,100,Y,N,N^FD%s^FS\n", y+20, sanitizeLabelText(req.BarcodeData))
		}
		zplB.WriteString("^XZ\n")
	}
	if req.Format == "EPL" || req.Format == "BOTH" {
		fmt.Fprintf(&eplB, "N\nq%d\nQ%d,24\n", wDots, hDots)
		y := 32
		fmt.Fprintf(&eplB, "A32,%d,0,4,1,1,N,\"%s\"\n", y, sanitizeLabelText(req.LabelTitle))
		y += 40
		for _, ln := range req.Lines {
			fmt.Fprintf(&eplB, "A32,%d,0,3,1,1,N,\"%s\"\n", y, sanitizeLabelText(ln))
			y += 30
		}
		if req.BarcodeData != "" {
			fmt.Fprintf(&eplB, "B32,%d,0,1,3,6,100,B,\"%s\"\n", y+16, sanitizeLabelText(req.BarcodeData))
		}
		eplB.WriteString("P1\n")
	}

	pdfLines := append([]string{fmt.Sprintf("Thermal Manifest (%s @ %d DPI)", req.Format, req.PrinterDPI)}, req.Lines...)
	if req.BarcodeData != "" {
		pdfLines = append(pdfLines, "Barcode: "+req.BarcodeData)
	}
	pdfBytes, err := engine.BuildPDF([][]string{pdfLines}, engine.PDFOptions{
		Title:        req.LabelTitle,
		Subject:      "Thermal ZPL/EPL Hybrid Archival Label",
		PageWidthPt:  req.WidthIn * 72.0,
		PageHeightPt: req.HeightIn * 72.0,
	})
	if err != nil {
		return thermalOutput{}, err
	}
	qpdfRes, err := engine.RunQPDFCheck(ctx, pdfBytes)
	if err != nil {
		return thermalOutput{}, err
	}
	zplStr := zplB.String()
	zplSum := sha256.Sum256([]byte(zplStr))
	pdfSum := sha256.Sum256(pdfBytes)
	return thermalOutput{
		widthDots:  wDots,
		heightDots: hDots,
		zpl:        zplStr,
		zplSHA:     hex.EncodeToString(zplSum[:]),
		epl:        eplB.String(),
		pdfBytes:   pdfBytes,
		pdfSHA:     hex.EncodeToString(pdfSum[:]),
		qpdfRes:    qpdfRes,
	}, nil
}

func normalizeCreate(req CreateRequest) (CreateRequest, error) {
	req.LabelTitle = strings.TrimSpace(req.LabelTitle)
	if req.LabelTitle == "" {
		return req, fmt.Errorf("label_title is required")
	}
	if req.PrinterDPI == 0 {
		req.PrinterDPI = 203
	}
	if !allowedDPI[req.PrinterDPI] {
		return req, fmt.Errorf("printer_dpi must be 203 or 300")
	}
	req.Format = strings.ToUpper(strings.TrimSpace(req.Format))
	if req.Format == "" {
		req.Format = "BOTH"
	}
	if !allowedFormats[req.Format] {
		return req, fmt.Errorf("format must be ZPL, EPL, or BOTH")
	}
	if req.WidthIn == 0 {
		req.WidthIn = 4.0
	}
	if req.HeightIn == 0 {
		req.HeightIn = 6.0
	}
	if req.WidthIn < 1 || req.WidthIn > 12 || req.HeightIn < 1 || req.HeightIn > 18 {
		return req, fmt.Errorf("label dimensions out of bounds")
	}
	if len(req.Lines) == 0 || len(req.Lines) > 50 {
		return req, fmt.Errorf("lines must contain between 1 and 50 items")
	}
	req.BarcodeData = strings.TrimSpace(req.BarcodeData)
	return req, nil
}

func sanitizeLabelText(s string) string {
	s = strings.ReplaceAll(s, "^", " ")
	s = strings.ReplaceAll(s, "~", " ")
	s = strings.ReplaceAll(s, `"`, "'")
	return strings.TrimSpace(s)
}
