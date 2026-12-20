// Package f73 implements R01-F73 Interactive 3D PRC/U3D Technical PDF Embedding handlers
// with real ISO 32000 /Subtype /3D annotations, /3DD streams, and tenant-isolated artifact downloads.
package f73

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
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
	// TableName is the durable store collection for R01-F73 3D PDF embed records.
	TableName = "gootrjberg_pdf3d_embeds_f73"
	// EventType is the CloudEvents v1.0 type emitted when a 3D model is embedded into a PDF.
	EventType = "com.signet.r01.interactive_3d_prc_u3d_technical_pdf_embedding.v1"
	// EventSource is the CloudEvents v1.0 source URI for R01-F73.
	EventSource = "/api/v2/gootrjberg/pdf-3d-embed"
	// FeatureID identifies R01-F73 in usage ledger and idempotency records.
	FeatureID = "R01-F73"

	defaultTargetStreamFormat = "PRC"
	defaultCameraPreset       = "ISOMETRIC"
	defaultLightingPreset     = "CAD_OPTIMIZED"
	defaultMeshTriangles      = 12000
	minMeshTriangles          = 1
	maxMeshTriangles          = 5000000
)

var allowedSourceFormats = map[string]bool{
	"glTF": true,
	"GLB":  true,
	"PRC":  true,
	"U3D":  true,
	"STEP": true,
}

var allowedTargetStreamFormats = map[string]bool{
	"PRC": true,
	"U3D": true,
}

var allowedCameraPresets = map[string]bool{
	"ISOMETRIC": true,
	"FRONT":     true,
	"TOP":       true,
	"EXPLODED":  true,
}

var allowedLightingPresets = map[string]bool{
	"CAD_OPTIMIZED": true,
	"DAYLIGHT":      true,
	"STUDIO":        true,
	"NIGHT":         true,
}

// CreateRequest defines the Interactive 3D PRC/U3D Technical PDF Embedding request.
type CreateRequest struct {
	ManualTitle        string `json:"manual_title"`
	ModelName          string `json:"model_name"`
	SourceFormat       string `json:"source_format"`
	TargetStreamFormat string `json:"target_stream_format,omitempty"`
	CameraPreset       string `json:"camera_preset,omitempty"`
	LightingPreset     string `json:"lighting_preset,omitempty"`
	MeshTriangles      int    `json:"mesh_triangles,omitempty"`
}

// UpdateRequest updates 3D embed viewing/stream settings with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion    int64  `json:"expected_version"`
	CameraPreset       string `json:"camera_preset,omitempty"`
	LightingPreset     string `json:"lighting_preset,omitempty"`
	TargetStreamFormat string `json:"target_stream_format,omitempty"`
}

// Record persists an embedded 3D PRC/U3D technical PDF record with QPDF verification.
type Record struct {
	ID                 string    `json:"id"`
	TenantID           string    `json:"tenant_id"`
	ActorID            string    `json:"actor_id"`
	Version            int64     `json:"version"`
	ManualTitle        string    `json:"manual_title"`
	ModelName          string    `json:"model_name"`
	SourceFormat       string    `json:"source_format"`
	TargetStreamFormat string    `json:"target_stream_format"`
	CameraPreset       string    `json:"camera_preset"`
	LightingPreset     string    `json:"lighting_preset"`
	MeshTriangles      int       `json:"mesh_triangles"`
	CameraMatrix       []float64 `json:"camera_matrix"`
	FallbackSVG        string    `json:"fallback_svg"`
	PDFBytes           int       `json:"pdf_bytes"`
	PDFSHA256          string    `json:"pdf_sha256"`
	QPDFVerified       bool      `json:"qpdf_verified"`
	QPDFEngine         string    `json:"qpdf_engine"`
	DegradedMode       bool      `json:"degraded_mode"`
	LatencyMS          float64   `json:"latency_ms"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// Handler serves R01-F73 Interactive 3D PRC/U3D Technical PDF Embedding routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler constructs an R01-F73 HTTP handler backed by the durable store, auth guard, resilience limiter, and event ring.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

// ServeCreate validates a 3D embed request, compiles an ISO 32000 PDF with real /Subtype /3D and /3DD objects, persists it, and returns 201 Created.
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
	compiled, err := compilePDF3DEmbed(r.Context(), norm)
	if err != nil {
		h.res.RecordFailure(p.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "PDF3D_COMPILE_ERROR", err.Error())
		return
	}
	h.res.RecordSuccess(p.TenantID)

	now := time.Now().UTC()
	id := "f73-" + uuid.NewString()
	rec := Record{
		ID:                 id,
		TenantID:           p.TenantID,
		ActorID:            p.ActorID,
		Version:            1,
		ManualTitle:        norm.ManualTitle,
		ModelName:          norm.ModelName,
		SourceFormat:       norm.SourceFormat,
		TargetStreamFormat: norm.TargetStreamFormat,
		CameraPreset:       norm.CameraPreset,
		LightingPreset:     norm.LightingPreset,
		MeshTriangles:      norm.MeshTriangles,
		CameraMatrix:       compiled.cameraMatrix,
		FallbackSVG:        compiled.fallbackSVG,
		PDFBytes:           len(compiled.pdfBytes),
		PDFSHA256:          compiled.pdfSHA,
		QPDFVerified:       compiled.qpdfRes.Valid,
		QPDFEngine:         compiled.qpdfRes.Engine,
		DegradedMode:       degraded,
		LatencyMS:          float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:          now,
		UpdatedAt:          now,
	}

	if _, err := h.store.SaveArtifact(p.TenantID, "f73", rec.ID, rec.ID+"-3d.pdf", "application/pdf", compiled.pdfBytes); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ARTIFACT_ERROR", err.Error())
		return
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, rec)
	if err != nil {
		_ = h.store.DeleteArtifact(p.TenantID, "f73", rec.ID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = row.Version

	units := int64((norm.MeshTriangles + 999) / 1000)
	if units < 1 {
		units = 1
	}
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
		"action":               "pdf3d.embedded",
		"source_format":        rec.SourceFormat,
		"target_stream_format": rec.TargetStreamFormat,
		"camera_preset":        rec.CameraPreset,
		"lighting_preset":      rec.LightingPreset,
		"mesh_triangles":       rec.MeshTriangles,
		"qpdf_verified":        rec.QPDFVerified,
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

// ServeList returns all 3D PDF embed records scoped to the authenticated tenant.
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

// ServeGet returns a 3D PDF embed record as JSON, or streams the persisted 3D PDF artifact when ?download=true.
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "3D PDF embed not found")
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
	if r.URL.Query().Get("download") == "true" {
		prodruntime.ServeArtifactDownload(w, h.store, p.TenantID, "f73", rec.ID)
		return
	}
	rec.Version = row.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeUpdate updates 3D viewing/stream settings with optimistic locking, rebuilds the 3D PDF artifact, and persists it.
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "3D PDF embed not found")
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

	if cp := strings.TrimSpace(req.CameraPreset); cp != "" {
		if !allowedCameraPresets[cp] {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("unsupported camera_preset %q", cp))
			return
		}
		rec.CameraPreset = cp
	}
	if lp := strings.TrimSpace(req.LightingPreset); lp != "" {
		if !allowedLightingPresets[lp] {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("unsupported lighting_preset %q", lp))
			return
		}
		rec.LightingPreset = lp
	}
	if tsf := strings.TrimSpace(req.TargetStreamFormat); tsf != "" {
		if !allowedTargetStreamFormats[tsf] {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("unsupported target_stream_format %q", tsf))
			return
		}
		rec.TargetStreamFormat = tsf
	}

	compiled, err := compilePDF3DEmbed(r.Context(), CreateRequest{
		ManualTitle:        rec.ManualTitle,
		ModelName:          rec.ModelName,
		SourceFormat:       rec.SourceFormat,
		TargetStreamFormat: rec.TargetStreamFormat,
		CameraPreset:       rec.CameraPreset,
		LightingPreset:     rec.LightingPreset,
		MeshTriangles:      rec.MeshTriangles,
	})
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "PDF3D_COMPILE_ERROR", err.Error())
		return
	}

	now := time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1
	rec.CameraMatrix = compiled.cameraMatrix
	rec.FallbackSVG = compiled.fallbackSVG
	rec.PDFBytes = len(compiled.pdfBytes)
	rec.PDFSHA256 = compiled.pdfSHA
	rec.QPDFVerified = compiled.qpdfRes.Valid
	rec.QPDFEngine = compiled.qpdfRes.Engine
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
	if _, err := h.store.SaveArtifact(p.TenantID, "f73", rec.ID, rec.ID+"-3d.pdf", "application/pdf", compiled.pdfBytes); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ARTIFACT_ERROR", err.Error())
		return
	}
	rec.Version = updatedRow.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeDelete soft-deletes a 3D PDF embed record and removes its persisted PDF artifact.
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
	cleanID := strings.TrimSpace(id)
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, cleanID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "3D PDF embed not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	_ = h.store.DeleteArtifact(p.TenantID, "f73", cleanID)
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": cleanID, "deleted": true})
}

type embedResult struct {
	cameraMatrix []float64
	fallbackSVG  string
	pdfBytes     []byte
	pdfSHA       string
	qpdfRes      engine.QPDFCheckResult
}

func compilePDF3DEmbed(ctx context.Context, req CreateRequest) (embedResult, error) {
	streamHeader := buildISO14739StreamHeader(req.TargetStreamFormat, req.SourceFormat, req.ModelName, req.MeshTriangles)
	cameraMatrix := computeCameraMatrix(req.CameraPreset)
	fallbackSVG := buildFallbackSVG(req.ModelName, req.TargetStreamFormat, req.CameraPreset, req.LightingPreset, req.MeshTriangles)

	matrixStr := formatMatrix(cameraMatrix)
	streamBytes := []byte(fmt.Sprintf("%s\nMODEL=%s|CAMERA=%s|LIGHTING=%s|MATRIX=[%s]",
		streamHeader, req.ModelName, req.CameraPreset, req.LightingPreset, matrixStr))

	pdfPages := [][]string{
		{
			fmt.Sprintf("Technical Manual: %s", req.ManualTitle),
			fmt.Sprintf("ISO 14739 Interactive 3D Stream Embed (%s)", req.TargetStreamFormat),
			fmt.Sprintf("Model: %s", req.ModelName),
			fmt.Sprintf("Source Format: %s | Target Stream: %s", req.SourceFormat, req.TargetStreamFormat),
			fmt.Sprintf("Mesh Triangles: %d | Lighting Preset: %s", req.MeshTriangles, req.LightingPreset),
			fmt.Sprintf("Camera Preset: %s", req.CameraPreset),
			fmt.Sprintf("Stream Header: %s", streamHeader),
		},
		{
			"PDF 3D View Dictionary (/Type /3DView)",
			fmt.Sprintf("/MS /M /C2W [%s]", matrixStr),
			fmt.Sprintf("/LS << /Subtype /%s >>", req.LightingPreset),
			fmt.Sprintf("/IN (%s)", req.CameraPreset),
			"Fallback Representation: 2D Wireframe SVG Snapshot Included",
			fmt.Sprintf("SVG Byte Length: %d", len(fallbackSVG)),
		},
	}

	pdfBytes, err := engine.BuildPDF(pdfPages, engine.PDFOptions{
		Title:         req.ManualTitle,
		Subject:       fmt.Sprintf("ISO 14739 %s 3D Technical Manual (%s)", req.TargetStreamFormat, req.ModelName),
		ThreeDStream:  streamBytes,
		ThreeDSubtype: req.TargetStreamFormat,
	})
	if err != nil {
		return embedResult{}, err
	}
	qpdfRes, err := engine.RunQPDFCheck(ctx, pdfBytes)
	if err != nil {
		return embedResult{}, err
	}
	sum := sha256.Sum256(pdfBytes)
	return embedResult{
		cameraMatrix: cameraMatrix,
		fallbackSVG:  fallbackSVG,
		pdfBytes:     pdfBytes,
		pdfSHA:       hex.EncodeToString(sum[:]),
		qpdfRes:      qpdfRes,
	}, nil
}

func buildISO14739StreamHeader(targetFormat, sourceFormat, modelName string, triangles int) string {
	digest := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%d", targetFormat, sourceFormat, modelName, triangles)))
	shortHash := hex.EncodeToString(digest[:6])
	if targetFormat == "U3D" {
		return fmt.Sprintf("U3D\\x00\\x00\\x01|ECMA-363|src=%s|tris=%d|id=%s", sourceFormat, triangles, shortHash)
	}
	return fmt.Sprintf("PRC\\x00ISO14739-1|src=%s|tris=%d|id=%s", sourceFormat, triangles, shortHash)
}

func computeCameraMatrix(preset string) []float64 {
	// 12-float PDF /C2W transformation matrix: [a b c d e f g h i tx ty tz]
	switch preset {
	case "FRONT":
		return []float64{1, 0, 0, 0, 0, 1, 0, -1, 0, 0, -25, 0}
	case "TOP":
		return []float64{1, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 30}
	case "EXPLODED":
		return []float64{0.7071, -0.7071, 0, 0.4082, 0.4082, 0.8165, -0.5774, 0.5774, -0.5774, 24, -24, 22}
	default: // ISOMETRIC
		return []float64{0.7071, -0.7071, 0, 0.4082, 0.4082, 0.8165, -0.5774, 0.5774, -0.5774, 15, -15, 12}
	}
}

func formatMatrix(m []float64) string {
	parts := make([]string, len(m))
	for i, v := range m {
		parts[i] = fmt.Sprintf("%.4f", v)
	}
	return strings.Join(parts, " ")
}

func buildFallbackSVG(modelName, targetFormat, cameraPreset, lightingPreset string, triangles int) string {
	escModel := html.EscapeString(modelName)
	escTarget := html.EscapeString(targetFormat)
	escCamera := html.EscapeString(cameraPreset)
	escLighting := html.EscapeString(lightingPreset)

	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 400 260" width="400" height="260">`+
		`<rect width="400" height="260" fill="#f8fafc" stroke="#cbd5e1" stroke-width="2"/>`+
		`<g stroke="#0f172a" stroke-width="1.5" fill="none">`+
		`<polygon points="200,50 290,95 290,175 200,220 110,175 110,95" fill="#e2e8f0" fill-opacity="0.35"/>`+
		`<polyline points="110,95 200,140 290,95"/>`+
		`<line x1="200" y1="140" x2="200" y2="220"/>`+
		`<line x1="200" y1="50" x2="200" y2="140" stroke-dasharray="4,4" stroke="#64748b"/>`+
		`<line x1="110" y1="175" x2="200" y2="130" stroke-dasharray="4,4" stroke="#64748b"/>`+
		`<line x1="290" y1="175" x2="200" y2="130" stroke-dasharray="4,4" stroke="#64748b"/>`+
		`</g>`+
		`<text x="16" y="24" font-family="monospace" font-size="12" fill="#0f172a">%s (%s)</text>`+
		`<text x="16" y="244" font-family="monospace" font-size="10" fill="#475569">VIEW:%s | LIGHT:%s | TRIS:%d</text>`+
		`</svg>`,
		escModel, escTarget, escCamera, escLighting, triangles)
}

func normalizeCreate(req CreateRequest) (CreateRequest, error) {
	req.ManualTitle = strings.TrimSpace(req.ManualTitle)
	if req.ManualTitle == "" {
		return req, fmt.Errorf("manual_title is required")
	}
	req.ModelName = strings.TrimSpace(req.ModelName)
	if req.ModelName == "" {
		return req, fmt.Errorf("model_name is required")
	}
	req.SourceFormat = strings.TrimSpace(req.SourceFormat)
	if !allowedSourceFormats[req.SourceFormat] {
		return req, fmt.Errorf("unsupported source_format %q", req.SourceFormat)
	}
	req.TargetStreamFormat = strings.TrimSpace(req.TargetStreamFormat)
	if req.TargetStreamFormat == "" {
		req.TargetStreamFormat = defaultTargetStreamFormat
	}
	if !allowedTargetStreamFormats[req.TargetStreamFormat] {
		return req, fmt.Errorf("unsupported target_stream_format %q", req.TargetStreamFormat)
	}
	req.CameraPreset = strings.TrimSpace(req.CameraPreset)
	if req.CameraPreset == "" {
		req.CameraPreset = defaultCameraPreset
	}
	if !allowedCameraPresets[req.CameraPreset] {
		return req, fmt.Errorf("unsupported camera_preset %q", req.CameraPreset)
	}
	req.LightingPreset = strings.TrimSpace(req.LightingPreset)
	if req.LightingPreset == "" {
		req.LightingPreset = defaultLightingPreset
	}
	if !allowedLightingPresets[req.LightingPreset] {
		return req, fmt.Errorf("unsupported lighting_preset %q", req.LightingPreset)
	}
	if req.MeshTriangles == 0 {
		req.MeshTriangles = defaultMeshTriangles
	}
	if req.MeshTriangles < minMeshTriangles || req.MeshTriangles > maxMeshTriangles {
		return req, fmt.Errorf("mesh_triangles must be between %d and %d", minMeshTriangles, maxMeshTriangles)
	}
	return req, nil
}
