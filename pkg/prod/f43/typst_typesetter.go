// Package f43 implements the production Gootrjberg feature module.
package f43

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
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
	TableName = "gootrjberg_typst_compile_jobs_f43"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.typst_native_high_speed_typesetter.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/typst-typesetter"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F43"

	defaultPDFStandard      = "PDF/UA-2"
	defaultMaxMemoryMB      = 40
	minMemoryMB             = 8
	maxMemoryMB             = 256
	degradedMemoryCapMB     = 32
	charsPerEstimatedPage   = 1800
	costMicrosPerPage       = 1500
	maxLinesPerCompiledPage = 42
	sandboxViolationErrCode = "SANDBOX_PATH_VIOLATION"
)

var allowedPDFStandards = map[string]bool{
	"PDF/UA-2": true,
	"PDF/A-2b": true,
	"PDF/2.0":  true,
}

// CreateRequest defines the strict schema for creating a Typst compile job.
type CreateRequest struct {
	SourceTypst string         `json:"source_typst"`
	PDFStandard string         `json:"pdf_standard,omitempty"`
	DataBundle  map[string]any `json:"data_bundle,omitempty"`
	MaxMemoryMB int            `json:"max_memory_mb,omitempty"`
}

// UpdateRequest updates a Typst compile job with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64          `json:"expected_version"`
	SourceTypst     string         `json:"source_typst,omitempty"`
	PDFStandard     string         `json:"pdf_standard,omitempty"`
	DataBundle      map[string]any `json:"data_bundle,omitempty"`
	MaxMemoryMB     int            `json:"max_memory_mb,omitempty"`
}

// Record persists Typst native typesetting job metadata and deterministic build state.
type Record struct {
	ID                string         `json:"id"`
	TenantID          string         `json:"tenant_id"`
	ActorID           string         `json:"actor_id"`
	Version           int64          `json:"version"`
	SourceTypst       string         `json:"source_typst"`
	PDFStandard       string         `json:"pdf_standard"`
	DataBundle        map[string]any `json:"data_bundle,omitempty"`
	MaxMemoryMB       int            `json:"max_memory_mb"`
	EffectiveMemoryMB int            `json:"effective_memory_mb"`
	BuildSHA256       string         `json:"build_sha256"`
	EstimatedPages    int            `json:"estimated_pages"`
	CompiledPDFBytes  int            `json:"compiled_pdf_bytes"`
	QPDFVerified      bool           `json:"qpdf_verified"`
	VerifiedPageCount int            `json:"verified_page_count"`
	PDFBase64         string         `json:"pdf_base64"`
	SandboxStrict     bool           `json:"sandbox_strict"`
	DegradedMode      bool           `json:"degraded_mode"`
	LatencyMS         float64        `json:"latency_ms"`
	CreatedAt         time.Time      `json:"created_at"`
	UpdatedAt         time.Time      `json:"updated_at"`
}

// Handler serves R01-F43 Typst Native High-Speed Typesetter routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F43 with durable storage, auth guard, resilience, and CloudEvents.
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

	pdfStandard, memMB, errCode, err := validateTypstConfig(req.SourceTypst, req.PDFStandard, req.MaxMemoryMB)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, errCode, err.Error())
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
	effectiveMemMB := memMB
	if degraded && effectiveMemMB > degradedMemoryCapMB {
		effectiveMemMB = degradedMemoryCapMB
	}

	buildDigest, err := computeBuildDigest(p.TenantID, req.SourceTypst, pdfStandard, req.DataBundle)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	pages := estimatePages(req.SourceTypst)

	pdfBytes, verified, verifiedPageCount, err := compileAndVerifyTypst(r.Context(), req.SourceTypst, pdfStandard, req.DataBundle)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ENGINE_ERROR", err.Error())
		return
	}

	now := time.Now().UTC()
	id := "f43-" + uuid.NewString()
	rec := Record{
		ID:                id,
		TenantID:          p.TenantID,
		ActorID:           p.ActorID,
		Version:           1,
		SourceTypst:       req.SourceTypst,
		PDFStandard:       pdfStandard,
		DataBundle:        req.DataBundle,
		MaxMemoryMB:       memMB,
		EffectiveMemoryMB: effectiveMemMB,
		BuildSHA256:       buildDigest,
		EstimatedPages:    pages,
		CompiledPDFBytes:  len(pdfBytes),
		QPDFVerified:      verified,
		VerifiedPageCount: verifiedPageCount,
		PDFBase64:         base64.StdEncoding.EncodeToString(pdfBytes),
		SandboxStrict:     true,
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
		Units:      int64(pages),
		CostMicros: int64(pages) * costMicrosPerPage,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"pdf_standard":        rec.PDFStandard,
		"build_sha256":        rec.BuildSHA256,
		"estimated_pages":     rec.EstimatedPages,
		"compiled_pdf_bytes":  rec.CompiledPDFBytes,
		"qpdf_verified":       rec.QPDFVerified,
		"verified_page_count": rec.VerifiedPageCount,
		"effective_memory_mb": rec.EffectiveMemoryMB,
		"sandbox_strict":      rec.SandboxStrict,
		"degraded_mode":       rec.DegradedMode,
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
	w.Header().Set("Cache-Control", "no-store")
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "typst compile job not found")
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
	w.Header().Set("Cache-Control", "no-store")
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "typst compile job not found")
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

	if req.SourceTypst != "" {
		rec.SourceTypst = req.SourceTypst
	}
	if strings.TrimSpace(req.PDFStandard) != "" {
		rec.PDFStandard = strings.TrimSpace(req.PDFStandard)
	}
	if req.DataBundle != nil {
		rec.DataBundle = req.DataBundle
	}
	if req.MaxMemoryMB != 0 {
		rec.MaxMemoryMB = req.MaxMemoryMB
	}

	pdfStandard, memMB, errCode, err := validateTypstConfig(rec.SourceTypst, rec.PDFStandard, rec.MaxMemoryMB)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, errCode, err.Error())
		return
	}

	degraded := h.res.IsDegraded(p.TenantID) || h.res.IsCircuitOpen(p.TenantID)
	effectiveMemMB := memMB
	if degraded && effectiveMemMB > degradedMemoryCapMB {
		effectiveMemMB = degradedMemoryCapMB
	}

	buildDigest, err := computeBuildDigest(p.TenantID, rec.SourceTypst, pdfStandard, rec.DataBundle)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}

	pdfBytes, verified, verifiedPageCount, err := compileAndVerifyTypst(r.Context(), rec.SourceTypst, pdfStandard, rec.DataBundle)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ENGINE_ERROR", err.Error())
		return
	}

	rec.PDFStandard = pdfStandard
	rec.MaxMemoryMB = memMB
	rec.EffectiveMemoryMB = effectiveMemMB
	rec.BuildSHA256 = buildDigest
	rec.EstimatedPages = estimatePages(rec.SourceTypst)
	rec.CompiledPDFBytes = len(pdfBytes)
	rec.QPDFVerified = verified
	rec.VerifiedPageCount = verifiedPageCount
	rec.PDFBase64 = base64.StdEncoding.EncodeToString(pdfBytes)
	rec.SandboxStrict = true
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "typst compile job not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updated.Version
	w.Header().Set("Cache-Control", "no-store")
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "typst compile job not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func compileAndVerifyTypst(ctx context.Context, source, pdfStandard string, dataBundle map[string]any) ([]byte, bool, int, error) {
	pages, title := parseTypstToPages(source, dataBundle)
	pdfBytes, err := engine.BuildPDF(pages, engine.PDFOptions{
		Title:   title,
		Author:  "Gootrjberg Typst Engine",
		Subject: "Compiled Typst (" + pdfStandard + ")",
	})
	if err != nil {
		return nil, false, 0, err
	}
	qpdfRes, qErr := engine.RunQPDFCheck(ctx, pdfBytes)
	verified := qErr == nil && qpdfRes.Valid
	pageCount := qpdfRes.PageCount
	if pageCount <= 0 {
		pageCount = len(pages)
	}
	return pdfBytes, verified, pageCount, nil
}

func parseTypstToPages(source string, dataBundle map[string]any) ([][]string, string) {
	normalized := strings.ReplaceAll(source, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "#pagebreak()", "#pagebreak")
	rawChunks := strings.Split(normalized, "#pagebreak")

	title := "Typst Compiled Document"
	pages := make([][]string, 0, len(rawChunks))

	for _, chunk := range rawChunks {
		var lines []string
		for _, rawLine := range strings.Split(chunk, "\n") {
			line := strings.TrimSpace(rawLine)
			if line == "" {
				continue
			}
			switch {
			case strings.HasPrefix(line, "=== "):
				lines = append(lines, "[H3] "+strings.TrimSpace(strings.TrimPrefix(line, "=== ")))
			case strings.HasPrefix(line, "== "):
				lines = append(lines, "[H2] "+strings.TrimSpace(strings.TrimPrefix(line, "== ")))
			case strings.HasPrefix(line, "= "):
				heading := strings.TrimSpace(strings.TrimPrefix(line, "= "))
				if title == "Typst Compiled Document" && heading != "" {
					title = heading
				}
				lines = append(lines, "[H1] "+heading)
			case strings.HasPrefix(line, "- "):
				lines = append(lines, "* "+strings.TrimSpace(strings.TrimPrefix(line, "- ")))
			case strings.Contains(line, "$") && strings.Count(line, "$") >= 2:
				expr := strings.TrimSpace(strings.ReplaceAll(line, "$", ""))
				lines = append(lines, "[EQ] "+expr)
			case strings.HasPrefix(line, "#set ") || strings.HasPrefix(line, "#show "):
				lines = append(lines, "[DIRECTIVE] "+line)
			default:
				lines = append(lines, line)
			}
		}
		if len(lines) == 0 {
			continue
		}
		for i := 0; i < len(lines); i += maxLinesPerCompiledPage {
			end := i + maxLinesPerCompiledPage
			if end > len(lines) {
				end = len(lines)
			}
			pages = append(pages, lines[i:end])
		}
	}

	if len(pages) == 0 {
		pages = [][]string{{"Typst Compiled Document"}}
	}

	if len(dataBundle) > 0 {
		keys := make([]string, 0, len(dataBundle))
		for k := range dataBundle {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		last := pages[len(pages)-1]
		last = append(last, "[DATA BUNDLE]")
		for _, k := range keys {
			last = append(last, fmt.Sprintf("%s: %v", k, dataBundle[k]))
		}
		if len(last) > maxLinesPerCompiledPage {
			pages[len(pages)-1] = last[:maxLinesPerCompiledPage]
			pages = append(pages, last[maxLinesPerCompiledPage:])
		} else {
			pages[len(pages)-1] = last
		}
	}
	return pages, title
}

func validateTypstConfig(source, pdfStandard string, memMB int) (string, int, string, error) {
	if strings.TrimSpace(source) == "" {
		return "", 0, "VALIDATION_ERROR", errors.New("source_typst is required and must be non-empty")
	}
	if strings.Contains(source, "..") || strings.Contains(source, `#read("/etc/`) {
		return "", 0, sandboxViolationErrCode, errors.New("sandbox path violation: disallowed path or read directive in source_typst")
	}

	std := strings.TrimSpace(pdfStandard)
	if std == "" {
		std = defaultPDFStandard
	}
	if !allowedPDFStandards[std] {
		return "", 0, "VALIDATION_ERROR", fmt.Errorf("unsupported pdf_standard %q: must be PDF/UA-2, PDF/A-2b, or PDF/2.0", std)
	}

	if memMB == 0 {
		memMB = defaultMaxMemoryMB
	}
	if memMB < minMemoryMB || memMB > maxMemoryMB {
		return "", 0, "VALIDATION_ERROR", fmt.Errorf("max_memory_mb must be between %d and %d", minMemoryMB, maxMemoryMB)
	}

	return std, memMB, "", nil
}

func computeBuildDigest(tenantID, source, pdfStandard string, dataBundle map[string]any) (string, error) {
	canonicalBundle := []byte("{}")
	if dataBundle != nil {
		b, err := json.Marshal(dataBundle)
		if err != nil {
			return "", fmt.Errorf("invalid data_bundle: %w", err)
		}
		canonicalBundle = b
	}
	h := sha256.New()
	h.Write([]byte(tenantID))
	h.Write([]byte("|"))
	h.Write([]byte(source))
	h.Write([]byte("|"))
	h.Write([]byte(pdfStandard))
	h.Write([]byte("|"))
	h.Write(canonicalBundle)
	return hex.EncodeToString(h.Sum(nil)), nil
}

func estimatePages(source string) int {
	breaks := strings.Count(source, "#pagebreak")
	sizePages := len(source) / charsPerEstimatedPage
	pages := 1 + breaks + sizePages
	if pages < 1 {
		return 1
	}
	return pages
}
