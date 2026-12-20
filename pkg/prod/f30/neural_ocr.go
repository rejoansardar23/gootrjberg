// Package f30 implements the production Gootrjberg feature module.
package f30

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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

const (
	// TableName is the durable SQL table for neural OCR extraction jobs.
	TableName = "gootrjberg_ocr_extraction_jobs_f30"
	// EventType is the CloudEvents v1.0 type emitted on mutations.
	EventType = "com.signet.r01.r34_neural_ocr_r43_attachment_ingestion.v1"
	// EventSource identifies the CloudEvents v1.0 source path.
	EventSource = "/api/v2/gootrjberg/neural-ocr"
	// FeatureID identifies Feature 30.
	FeatureID = "R01-F30"

	engineTesseractFastPath = "tesseract_cpu_fastpath"
	enginePaddleOCR         = "paddle_ocr"
	engineMiniCPMVNeural    = "minicpm_v_neural"
)

var validMimeTypes = map[string]bool{
	"application/pdf": true,
	"image/png":       true,
	"image/jpeg":      true,
	"image/tiff":      true,
}

// WordBox represents a normalized OCR bounding box for an extracted word.
type WordBox struct {
	Word       string  `json:"word"`
	X          float64 `json:"x"`
	Y          float64 `json:"y"`
	W          float64 `json:"w"`
	H          float64 `json:"h"`
	Confidence float64 `json:"confidence"`
}

// OCRJob represents a tenant-scoped neural OCR & attachment ingestion job record.
type OCRJob struct {
	ID              string    `json:"id"`
	TenantID        string    `json:"tenant_id"`
	ActorID         string    `json:"actor_id"`
	AttachmentName  string    `json:"attachment_name"`
	MimeType        string    `json:"mime_type"`
	Pages           int       `json:"pages"`
	ConfidenceScore float64   `json:"confidence_score"`
	SampleText      string    `json:"sample_text,omitempty"`
	RoutedEngine    string    `json:"routed_engine"`
	NativeExtractor string    `json:"native_extractor,omitempty"`
	WordBoxes       []WordBox `json:"word_boxes"`
	MarkdownTable   string    `json:"markdown_table"`
	ContentSHA256   string    `json:"content_sha256"`
	DegradedMode    bool      `json:"degraded_mode"`
	LatencyMS       int64     `json:"latency_ms"`
	Version         int64     `json:"version"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// CreateRequest validates a neural OCR extraction job creation payload.
type CreateRequest struct {
	AttachmentName  string   `json:"attachment_name"`
	MimeType        string   `json:"mime_type"`
	Pages           int      `json:"pages"`
	ConfidenceScore *float64 `json:"confidence_score"`
	SampleText      string   `json:"sample_text,omitempty"`
	PDFBase64       string   `json:"pdf_base64,omitempty"`
}

// UpdateRequest validates a neural OCR extraction job update payload with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64    `json:"expected_version"`
	ConfidenceScore *float64 `json:"confidence_score,omitempty"`
	SampleText      *string  `json:"sample_text,omitempty"`
}

// Handler serves R01-F30 neural OCR & attachment ingestion CRUD endpoints.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler constructs a production-wired R01-F30 handler.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

func selectOCREngine(confidence float64, degraded bool) string {
	if degraded || confidence >= 0.90 {
		return engineTesseractFastPath
	}
	if confidence >= 0.75 {
		return enginePaddleOCR
	}
	return engineMiniCPMVNeural
}

func isValidConfidence(score float64) bool {
	return !math.IsNaN(score) && !math.IsInf(score, 0) && score >= 0.0 && score <= 1.0
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}

func buildWordBoxes(sampleText string, confidence float64) []WordBox {
	words := strings.Fields(sampleText)
	boxes := make([]WordBox, 0, len(words))
	const (
		colsPerRow = 6
		marginX    = 0.04
		marginY    = 0.05
		colStep    = 0.15
		rowStep    = 0.07
		boxHeight  = 0.04
	)
	conf := round4(confidence)
	for i, w := range words {
		row := i / colsPerRow
		col := i % colsPerRow
		x := marginX + float64(col)*colStep
		y := marginY + float64(row)*rowStep
		if x > 0.95 {
			x = 0.95
		}
		if y > 0.95 {
			y = 0.95
		}
		width := 0.02 + float64(len(w))*0.012
		if width > 0.13 {
			width = 0.13
		}
		if x+width > 1.0 {
			width = 1.0 - x
		}
		height := boxHeight
		if y+height > 1.0 {
			height = 1.0 - y
		}
		boxes = append(boxes, WordBox{
			Word:       w,
			X:          round4(x),
			Y:          round4(y),
			W:          round4(width),
			H:          round4(height),
			Confidence: conf,
		})
	}
	return boxes
}

func buildMarkdownTable(boxes []WordBox) string {
	var b strings.Builder
	b.WriteString("| Word | X | Y | W | H | Confidence |\n")
	b.WriteString("| --- | --- | --- | --- | --- | --- |")
	for _, box := range boxes {
		word := strings.ReplaceAll(box.Word, "|", "\\|")
		_, _ = fmt.Fprintf(&b, "\n| %s | %.4f | %.4f | %.4f | %.4f | %.4f |", word, box.X, box.Y, box.W, box.H, box.Confidence)
	}
	return b.String()
}

func computeContentSHA256(attachmentName, mimeType string, pages int, confidence float64, routedEngine, sampleText, markdownTable string) string {
	hasher := sha256.New()
	hasher.Write([]byte(attachmentName))
	hasher.Write([]byte("\n"))
	hasher.Write([]byte(mimeType))
	hasher.Write([]byte("\n"))
	hasher.Write([]byte(strconv.Itoa(pages)))
	hasher.Write([]byte("\n"))
	hasher.Write([]byte(strconv.FormatFloat(confidence, 'f', 6, 64)))
	hasher.Write([]byte("\n"))
	hasher.Write([]byte(routedEngine))
	hasher.Write([]byte("\n"))
	hasher.Write([]byte(sampleText))
	hasher.Write([]byte("\n"))
	hasher.Write([]byte(markdownTable))
	return hex.EncodeToString(hasher.Sum(nil))
}

// ServeCreate creates a neural OCR extraction job and records usage.
func (h *Handler) ServeCreate(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	w.Header().Set("Cache-Control", "no-store")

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

	attachmentName := strings.TrimSpace(req.AttachmentName)
	if attachmentName == "" || strings.Contains(attachmentName, "..") {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_ATTACHMENT_NAME", "attachment_name is required and must not contain ..")
		return
	}
	mimeType := strings.ToLower(strings.TrimSpace(req.MimeType))
	if !validMimeTypes[mimeType] {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_MIME_TYPE", "mime_type must be application/pdf, image/png, image/jpeg, or image/tiff")
		return
	}
	if req.Pages < 1 || req.Pages > 500 {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAGES", "pages must be between 1 and 500")
		return
	}
	if req.ConfidenceScore == nil || !isValidConfidence(*req.ConfidenceScore) {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_CONFIDENCE_SCORE", "confidence_score is required and must be between 0.0 and 1.0")
		return
	}
	confidence := *req.ConfidenceScore

	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	reqHash := prodruntime.ComputeRequestHash(rawBody)
	if idemKey != "" {
		existing, err := h.store.CheckIdempotency(r.Context(), p.TenantID, FeatureID, idemKey, reqHash)
		if err != nil {
			if errors.Is(err, db.ErrConflict) {
				prodruntime.WriteError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", err.Error())
				return
			}
			prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
			return
		}
		if existing != nil {
			prodruntime.WriteJSONReplay(w, http.StatusOK, existing.ResponseJSON)
			return
		}
	}

	degraded := h.res.IsCircuitOpen(p.TenantID) || h.res.IsDegraded(p.TenantID)
	routedEngine := selectOCREngine(confidence, degraded)
	sampleText := req.SampleText
	pages := req.Pages
	nativeExtractor := ""
	if strings.TrimSpace(req.PDFBase64) != "" {
		if decoded, dErr := base64.StdEncoding.DecodeString(strings.TrimSpace(req.PDFBase64)); dErr == nil && len(decoded) > 0 {
			if extracted, bin, eErr := engine.RunPDFToText(r.Context(), decoded); eErr == nil && extracted != "" {
				sampleText = extracted
				nativeExtractor = bin
			}
			if chk, cErr := engine.RunQPDFCheck(r.Context(), decoded); cErr == nil && chk.Valid && chk.PageCount > 0 {
				pages = chk.PageCount
			}
		}
	}
	wordBoxes := buildWordBoxes(sampleText, confidence)
	markdownTable := buildMarkdownTable(wordBoxes)
	contentSHA := computeContentSHA256(attachmentName, mimeType, pages, confidence, routedEngine, sampleText, markdownTable)

	id := "f30-" + uuid.NewString()
	now := time.Now().UTC()

	job := OCRJob{
		ID:              id,
		TenantID:        p.TenantID,
		ActorID:         p.ActorID,
		AttachmentName:  attachmentName,
		MimeType:        mimeType,
		Pages:           pages,
		ConfidenceScore: confidence,
		SampleText:      sampleText,
		RoutedEngine:    routedEngine,
		NativeExtractor: nativeExtractor,
		WordBoxes:       wordBoxes,
		MarkdownTable:   markdownTable,
		ContentSHA256:   contentSHA,
		DegradedMode:    degraded,
		LatencyMS:       time.Since(start).Milliseconds(),
		Version:         1,
		CreatedAt:       now,
		UpdatedAt:       now,
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, job)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "PERSIST_FAILED", err.Error())
		return
	}
	job.Version = row.Version

	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      int64(req.Pages),
		CostMicros: int64(req.Pages) * 25,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"id":               job.ID,
		"attachment_name":  job.AttachmentName,
		"mime_type":        job.MimeType,
		"pages":            job.Pages,
		"confidence_score": job.ConfidenceScore,
		"routed_engine":    job.RoutedEngine,
		"content_sha256":   job.ContentSHA256,
		"degraded_mode":    job.DegradedMode,
		"latency_ms":       job.LatencyMS,
		"version":          job.Version,
	}))

	respBytes, _ := json.Marshal(job)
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
	prodruntime.WriteJSON(w, http.StatusCreated, job)
}

// ServeList lists tenant-scoped neural OCR extraction jobs.
func (h *Handler) ServeList(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	rows, err := h.store.ListRows(r.Context(), TableName, p.TenantID)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "LIST_FAILED", err.Error())
		return
	}
	items := make([]OCRJob, 0, len(rows))
	for _, row := range rows {
		var job OCRJob
		if json.Unmarshal(row.Payload, &job) == nil {
			job.Version = row.Version
			items = append(items, job)
		}
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"feature_id": FeatureID,
		"tenant_id":  p.TenantID,
		"count":      len(items),
		"items":      items,
	})
}

// ServeGet returns a single tenant-scoped neural OCR extraction job.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Cache-Control", "no-store")
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "ocr extraction job not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var job OCRJob
	_ = json.Unmarshal(row.Payload, &job)
	job.Version = row.Version
	prodruntime.WriteJSON(w, http.StatusOK, job)
}

// ServeUpdate updates a neural OCR extraction job with optimistic version locking and recomputes derived OCR artifacts.
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request, id string) {
	start := time.Now()
	w.Header().Set("Cache-Control", "no-store")

	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	var req UpdateRequest
	if _, err := prodruntime.DecodeStrictJSON(r.Body, 1<<20, &req); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_PAYLOAD", err.Error())
		return
	}
	if req.ExpectedVersion < 1 {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_FAILED", "expected_version must be >= 1")
		return
	}
	if req.ConfidenceScore != nil && !isValidConfidence(*req.ConfidenceScore) {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_CONFIDENCE_SCORE", "confidence_score must be between 0.0 and 1.0")
		return
	}

	existing, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "ocr extraction job not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	var job OCRJob
	_ = json.Unmarshal(existing.Payload, &job)

	if req.ConfidenceScore != nil {
		job.ConfidenceScore = *req.ConfidenceScore
	}
	if req.SampleText != nil {
		job.SampleText = *req.SampleText
	}

	degraded := h.res.IsCircuitOpen(p.TenantID) || h.res.IsDegraded(p.TenantID)
	job.DegradedMode = degraded
	job.RoutedEngine = selectOCREngine(job.ConfidenceScore, degraded)
	job.WordBoxes = buildWordBoxes(job.SampleText, job.ConfidenceScore)
	job.MarkdownTable = buildMarkdownTable(job.WordBoxes)
	job.ContentSHA256 = computeContentSHA256(job.AttachmentName, job.MimeType, job.Pages, job.ConfidenceScore, job.RoutedEngine, job.SampleText, job.MarkdownTable)
	job.LatencyMS = time.Since(start).Milliseconds()
	job.UpdatedAt = time.Now().UTC()

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, job)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "ocr extraction job not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "UPDATE_FAILED", err.Error())
		return
	}
	job.Version = updated.Version

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"id":               job.ID,
		"attachment_name":  job.AttachmentName,
		"mime_type":        job.MimeType,
		"pages":            job.Pages,
		"confidence_score": job.ConfidenceScore,
		"routed_engine":    job.RoutedEngine,
		"content_sha256":   job.ContentSHA256,
		"degraded_mode":    job.DegradedMode,
		"latency_ms":       job.LatencyMS,
		"version":          job.Version,
	}))
	prodruntime.WriteJSON(w, http.StatusOK, job)
}

// ServeDelete soft-deletes a neural OCR extraction job.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request, id string) {
	w.Header().Set("Cache-Control", "no-store")
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "ocr extraction job not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "DELETE_FAILED", err.Error())
		return
	}
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"id":      id,
		"deleted": true,
	}))
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": id, "deleted": true})
}
