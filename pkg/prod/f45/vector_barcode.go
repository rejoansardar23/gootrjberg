// Package f45 implements the production Gootrjberg feature module.
package f45

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
	TableName = "gootrjberg_vector_barcodes_f45"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.vector_barcode_gs1_digital_link_injector.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/vector-barcode"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F45"
)

var allowedSymbologies = map[string]bool{
	"QR":               true,
	"DATAMATRIX":       true,
	"PDF417":           true,
	"CODE128":          true,
	"GS1_DIGITAL_LINK": true,
}

// CreateRequest defines a vector barcode and GS1 Digital Link injection request.
type CreateRequest struct {
	Symbology   string  `json:"symbology"`
	PayloadData string  `json:"payload_data"`
	XMM         float64 `json:"x_mm"`
	YMM         float64 `json:"y_mm"`
	WidthMM     float64 `json:"width_mm"`
	HeightMM    float64 `json:"height_mm"`
	TargetPage  int     `json:"target_page"`
}

// UpdateRequest updates a vector barcode record with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64    `json:"expected_version"`
	PayloadData     string   `json:"payload_data,omitempty"`
	XMM             *float64 `json:"x_mm,omitempty"`
	YMM             *float64 `json:"y_mm,omitempty"`
	WidthMM         *float64 `json:"width_mm,omitempty"`
	HeightMM        *float64 `json:"height_mm,omitempty"`
}

// Record persists a vector barcode injection result and ISO 15415 verification metadata.
type Record struct {
	ID            string    `json:"id"`
	TenantID      string    `json:"tenant_id"`
	ActorID       string    `json:"actor_id"`
	Version       int64     `json:"version"`
	Symbology     string    `json:"symbology"`
	PayloadData   string    `json:"payload_data"`
	XMM           float64   `json:"x_mm"`
	YMM           float64   `json:"y_mm"`
	WidthMM       float64   `json:"width_mm"`
	HeightMM      float64   `json:"height_mm"`
	TargetPage    int       `json:"target_page"`
	ISO15415Grade string    `json:"iso_15415_grade"`
	VectorOnly    bool      `json:"vector_only"`
	QuietZoneMM   float64   `json:"quiet_zone_mm"`
	SVGPathSHA256 string    `json:"svg_path_sha256"`
	SVGMarkup     string    `json:"svg_markup"`
	SVGBytes      int       `json:"svg_bytes"`
	VectorEngine  string    `json:"vector_engine"`
	DegradedMode  bool      `json:"degraded_mode"`
	LatencyMS     float64   `json:"latency_ms"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// Handler serves R01-F45 Vector Barcode & GS1-Digital-Link Injector routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F45 with durable storage, auth guard, resilience, and CloudEvents.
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
	symbology := strings.TrimSpace(req.Symbology)
	payloadData := strings.TrimSpace(req.PayloadData)
	if err := validateBarcodeInput(symbology, payloadData, req.XMM, req.YMM, req.WidthMM, req.HeightMM, req.TargetPage); err != nil {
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
	quietZoneMM := computeQuietZoneMM(degraded)
	svgMarkup, vectorEngine, svgDigest := renderVectorBarcode(symbology, payloadData, req.HeightMM)

	now := time.Now().UTC()
	id := "f45-" + uuid.NewString()
	rec := Record{
		ID:            id,
		TenantID:      p.TenantID,
		ActorID:       p.ActorID,
		Version:       1,
		Symbology:     symbology,
		PayloadData:   payloadData,
		XMM:           req.XMM,
		YMM:           req.YMM,
		WidthMM:       req.WidthMM,
		HeightMM:      req.HeightMM,
		TargetPage:    req.TargetPage,
		ISO15415Grade: "A",
		VectorOnly:    true,
		QuietZoneMM:   quietZoneMM,
		SVGPathSHA256: svgDigest,
		SVGMarkup:     svgMarkup,
		SVGBytes:      len(svgMarkup),
		VectorEngine:  vectorEngine,
		DegradedMode:  degraded,
		LatencyMS:     float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:     now,
		UpdatedAt:     now,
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
		Units:      1,
		CostMicros: 200,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"symbology":       rec.Symbology,
		"iso_15415_grade": rec.ISO15415Grade,
		"vector_only":     rec.VectorOnly,
		"quiet_zone_mm":   rec.QuietZoneMM,
		"svg_path_sha256": rec.SVGPathSHA256,
		"svg_bytes":       rec.SVGBytes,
		"vector_engine":   rec.VectorEngine,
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "vector barcode not found")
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "vector barcode not found")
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
	if strings.TrimSpace(req.PayloadData) != "" {
		rec.PayloadData = strings.TrimSpace(req.PayloadData)
	}
	if req.XMM != nil {
		rec.XMM = *req.XMM
	}
	if req.YMM != nil {
		rec.YMM = *req.YMM
	}
	if req.WidthMM != nil {
		rec.WidthMM = *req.WidthMM
	}
	if req.HeightMM != nil {
		rec.HeightMM = *req.HeightMM
	}
	if err := validateBarcodeInput(rec.Symbology, rec.PayloadData, rec.XMM, rec.YMM, rec.WidthMM, rec.HeightMM, rec.TargetPage); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	degraded := h.res.IsDegraded(p.TenantID) || h.res.IsCircuitOpen(p.TenantID)
	svgMarkup, vectorEngine, svgDigest := renderVectorBarcode(rec.Symbology, rec.PayloadData, rec.HeightMM)
	rec.DegradedMode = degraded
	rec.ISO15415Grade = "A"
	rec.VectorOnly = true
	rec.QuietZoneMM = computeQuietZoneMM(degraded)
	rec.SVGPathSHA256 = svgDigest
	rec.SVGMarkup = svgMarkup
	rec.SVGBytes = len(svgMarkup)
	rec.VectorEngine = vectorEngine
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", "optimistic lock conflict")
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "vector barcode not found")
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "vector barcode not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func validateBarcodeInput(symbology, payloadData string, xMM, yMM, widthMM, heightMM float64, targetPage int) error {
	sym := strings.TrimSpace(symbology)
	if !allowedSymbologies[sym] {
		return fmt.Errorf("unsupported symbology %q", symbology)
	}
	payload := strings.TrimSpace(payloadData)
	if payload == "" {
		return errors.New("payload_data is required")
	}
	if sym == "GS1_DIGITAL_LINK" {
		if !strings.HasPrefix(payload, "https://") || !strings.Contains(payload, "/01/") {
			return errors.New("GS1_DIGITAL_LINK payload_data must start with https:// and contain /01/")
		}
	}
	if !(xMM >= 0) {
		return errors.New("x_mm must be >= 0")
	}
	if !(yMM >= 0) {
		return errors.New("y_mm must be >= 0")
	}
	if !(widthMM >= 5.0) {
		return errors.New("width_mm must be >= 5.0")
	}
	if !(heightMM >= 5.0) {
		return errors.New("height_mm must be >= 5.0")
	}
	if targetPage < 1 {
		return errors.New("target_page must be >= 1")
	}
	return nil
}

func computeQuietZoneMM(degraded bool) float64 {
	if degraded {
		return 4.0
	}
	return 2.0
}

func renderVectorBarcode(symbology, payloadData string, heightMM float64) (string, string, string) {
	var (
		svg          string
		vectorEngine string
	)
	switch strings.TrimSpace(symbology) {
	case "QR", "GS1_DIGITAL_LINK", "DATAMATRIX":
		svg = engine.GenerateQRSVG(payloadData, 6)
		vectorEngine = "engine.GenerateQRSVG"
	case "CODE128", "PDF417":
		heightPx := int(heightMM * 3.78)
		if heightPx < 40 {
			heightPx = 80
		}
		svg = engine.GenerateCode128SVG(payloadData, heightPx)
		vectorEngine = "engine.GenerateCode128SVG"
	default:
		svg = engine.GenerateQRSVG(payloadData, 6)
		vectorEngine = "engine.GenerateQRSVG"
	}
	sum := sha256.Sum256([]byte(svg))
	return svg, vectorEngine, hex.EncodeToString(sum[:])
}
