// Package f72 implements the R01-F72 table-continuation and exact integer-cent subtotal carry-forward ledger engine.
package f72

import (
	"context"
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
	// TableName is the durable store table name for R01-F72 carry-forward ledger records.
	TableName = "gootrjberg_table_ledgers_f72"
	// EventType is the CloudEvents type emitted by R01-F72.
	EventType = "com.signet.r01.table_continuation_subtotal_carry_forward_engine.v1"
	// EventSource is the HTTP route prefix and CloudEvents source for R01-F72.
	EventSource = "/api/v2/gootrjberg/table-carry-forward"
	// FeatureID identifies the R01-F72 feature in usage ledgers and idempotency records.
	FeatureID = "R01-F72"
)

// LedgerRow represents one financial line item using exact integer cents (zero float rounding drift).
type LedgerRow struct {
	Description string `json:"description"`
	AmountCents int64  `json:"amount_cents"`
}

// PageSummary records brought-forward, page subtotal, and carried-forward totals for a single page.
type PageSummary struct {
	PageNumber          int   `json:"page_number"`
	ContinuedHeader     bool  `json:"continued_header"`
	BroughtForwardCents int64 `json:"brought_forward_cents"`
	PageSubtotalCents   int64 `json:"page_subtotal_cents"`
	CarriedForwardCents int64 `json:"carried_forward_cents"`
	RowCount            int   `json:"row_count"`
}

// CreateRequest defines a multi-page financial ledger with carry-forward subtotals.
type CreateRequest struct {
	LedgerTitle string      `json:"ledger_title"`
	Currency    string      `json:"currency,omitempty"`
	RowsPerPage int         `json:"rows_per_page,omitempty"`
	Rows        []LedgerRow `json:"rows"`
}

// UpdateRequest updates pagination settings with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64       `json:"expected_version"`
	RowsPerPage     int         `json:"rows_per_page,omitempty"`
	Rows            []LedgerRow `json:"rows,omitempty"`
}

// Record persists the paginated carry-forward ledger and QPDF-verified multi-page PDF.
type Record struct {
	ID              string        `json:"id"`
	TenantID        string        `json:"tenant_id"`
	ActorID         string        `json:"actor_id"`
	Version         int64         `json:"version"`
	LedgerTitle     string        `json:"ledger_title"`
	Currency        string        `json:"currency"`
	RowsPerPage     int           `json:"rows_per_page"`
	Rows            []LedgerRow   `json:"rows"`
	Pages           []PageSummary `json:"pages"`
	PageCount       int           `json:"page_count"`
	GrandTotalCents int64         `json:"grand_total_cents"`
	ExactMatch      bool          `json:"exact_match"`
	PDFBytes        int           `json:"pdf_bytes"`
	PDFSHA256       string        `json:"pdf_sha256"`
	QPDFVerified    bool          `json:"qpdf_verified"`
	QPDFEngine      string        `json:"qpdf_engine"`
	DegradedMode    bool          `json:"degraded_mode"`
	LatencyMS       float64       `json:"latency_ms"`
	CreatedAt       time.Time     `json:"created_at"`
	UpdatedAt       time.Time     `json:"updated_at"`
}

// Handler serves R01-F72 Table-Continuation & Subtotal Carry-Forward Engine routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F72 with durable storage, auth guard, resilience, and CloudEvents.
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
	out, err := compileCarryForwardLedger(r.Context(), norm)
	if err != nil {
		h.res.RecordFailure(p.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "LEDGER_COMPILE_ERROR", err.Error())
		return
	}
	h.res.RecordSuccess(p.TenantID)

	now := time.Now().UTC()
	id := "f72-" + uuid.NewString()
	rec := Record{
		ID:              id,
		TenantID:        p.TenantID,
		ActorID:         p.ActorID,
		Version:         1,
		LedgerTitle:     norm.LedgerTitle,
		Currency:        norm.Currency,
		RowsPerPage:     norm.RowsPerPage,
		Rows:            norm.Rows,
		Pages:           out.pages,
		PageCount:       len(out.pages),
		GrandTotalCents: out.grandTotal,
		ExactMatch:      out.exactMatch,
		PDFBytes:        len(out.pdfBytes),
		PDFSHA256:       out.pdfSHA,
		QPDFVerified:    out.qpdfRes.Valid,
		QPDFEngine:      out.qpdfRes.Engine,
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
	if _, err := h.store.SaveArtifact(p.TenantID, "f72", rec.ID, rec.ID+".pdf", "application/pdf", out.pdfBytes); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ARTIFACT_ERROR", err.Error())
		return
	}

	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      int64(rec.PageCount),
		CostMicros: int64(rec.PageCount) * 80,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"action":            "ledger.compiled",
		"page_count":        rec.PageCount,
		"grand_total_cents": rec.GrandTotalCents,
		"exact_match":       rec.ExactMatch,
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "table ledger not found")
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
		prodruntime.ServeArtifactDownload(w, h.store, p.TenantID, "f72", rec.ID)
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "table ledger not found")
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
	rpp := rec.RowsPerPage
	if req.RowsPerPage > 0 {
		if req.RowsPerPage > 100 {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "rows_per_page must be <= 100")
			return
		}
		rpp = req.RowsPerPage
	}
	rows := rec.Rows
	if len(req.Rows) > 0 {
		rows = req.Rows
	}
	out, err := compileCarryForwardLedger(r.Context(), CreateRequest{
		LedgerTitle: rec.LedgerTitle,
		Currency:    rec.Currency,
		RowsPerPage: rpp,
		Rows:        rows,
	})
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "LEDGER_COMPILE_ERROR", err.Error())
		return
	}
	rec.Version = req.ExpectedVersion + 1
	rec.RowsPerPage = rpp
	rec.Rows = rows
	rec.Pages = out.pages
	rec.PageCount = len(out.pages)
	rec.GrandTotalCents = out.grandTotal
	rec.ExactMatch = out.exactMatch
	rec.PDFBytes = len(out.pdfBytes)
	rec.PDFSHA256 = out.pdfSHA
	rec.QPDFVerified = out.qpdfRes.Valid
	rec.QPDFEngine = out.qpdfRes.Engine
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()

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
	if _, err := h.store.SaveArtifact(p.TenantID, "f72", rec.ID, rec.ID+".pdf", "application/pdf", out.pdfBytes); err != nil {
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "table ledger not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	_ = h.store.DeleteArtifact(p.TenantID, "f72", strings.TrimSpace(id))
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": strings.TrimSpace(id), "deleted": true})
}

type ledgerOutput struct {
	pages      []PageSummary
	grandTotal int64
	exactMatch bool
	pdfBytes   []byte
	pdfSHA     string
	qpdfRes    engine.QPDFCheckResult
}

func compileCarryForwardLedger(ctx context.Context, req CreateRequest) (ledgerOutput, error) {
	var pages []PageSummary
	var pdfPages [][]string
	var running int64
	var directSum int64
	for _, r := range req.Rows {
		directSum += r.AmountCents
	}

	pageNum := 1
	for i := 0; i < len(req.Rows); i += req.RowsPerPage {
		end := i + req.RowsPerPage
		if end > len(req.Rows) {
			end = len(req.Rows)
		}
		chunk := req.Rows[i:end]
		brought := running
		var pageSub int64
		lines := []string{fmt.Sprintf("%s — Page %d", req.LedgerTitle, pageNum)}
		continued := pageNum > 1
		if continued {
			lines = append(lines, fmt.Sprintf("Continued from previous page | Brought Forward: %s %s", req.Currency, formatCents(brought)))
		}
		for _, item := range chunk {
			pageSub += item.AmountCents
			lines = append(lines, fmt.Sprintf("%s: %s %s", item.Description, req.Currency, formatCents(item.AmountCents)))
		}
		running += pageSub
		lines = append(lines, fmt.Sprintf("Page Subtotal: %s %s | Carried Forward: %s %s", req.Currency, formatCents(pageSub), req.Currency, formatCents(running)))

		pages = append(pages, PageSummary{
			PageNumber:          pageNum,
			ContinuedHeader:     continued,
			BroughtForwardCents: brought,
			PageSubtotalCents:   pageSub,
			CarriedForwardCents: running,
			RowCount:            len(chunk),
		})
		pdfPages = append(pdfPages, lines)
		pageNum++
	}

	pdfBytes, err := engine.BuildPDF(pdfPages, engine.PDFOptions{
		Title:   req.LedgerTitle,
		Subject: "Table-Continuation & Subtotal Carry-Forward Ledger",
	})
	if err != nil {
		return ledgerOutput{}, err
	}
	qpdfRes, err := engine.RunQPDFCheck(ctx, pdfBytes)
	if err != nil {
		return ledgerOutput{}, err
	}
	sum := sha256.Sum256(pdfBytes)
	return ledgerOutput{
		pages:      pages,
		grandTotal: running,
		exactMatch: running == directSum,
		pdfBytes:   pdfBytes,
		pdfSHA:     hex.EncodeToString(sum[:]),
		qpdfRes:    qpdfRes,
	}, nil
}

func formatCents(c int64) string {
	sign := ""
	if c < 0 {
		sign = "-"
		c = -c
	}
	return fmt.Sprintf("%s%d.%02d", sign, c/100, c%100)
}

func normalizeCreate(req CreateRequest) (CreateRequest, error) {
	req.LedgerTitle = strings.TrimSpace(req.LedgerTitle)
	if req.LedgerTitle == "" {
		return req, fmt.Errorf("ledger_title is required")
	}
	req.Currency = strings.ToUpper(strings.TrimSpace(req.Currency))
	if req.Currency == "" {
		req.Currency = "USD"
	}
	if req.RowsPerPage == 0 {
		req.RowsPerPage = 20
	}
	if req.RowsPerPage < 1 || req.RowsPerPage > 100 {
		return req, fmt.Errorf("rows_per_page must be between 1 and 100")
	}
	if len(req.Rows) == 0 || len(req.Rows) > 5000 {
		return req, fmt.Errorf("rows must contain between 1 and 5000 entries")
	}
	for i := range req.Rows {
		req.Rows[i].Description = strings.TrimSpace(req.Rows[i].Description)
		if req.Rows[i].Description == "" {
			return req, fmt.Errorf("row[%d].description is required", i)
		}
	}
	return req, nil
}
