// Package f63 implements the production Gootrjberg feature module.
package f63

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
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
	TableName = "gootrjberg_legal_pleadings_f63"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.legal_pleading_paper_exhibit_tab_generator.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/legal-pleading"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F63"

	defaultJurisdiction = "US_CALIFORNIA"
	defaultBatesPrefix  = "EXH"
	maxParagraphs       = 200
	maxExhibits         = 100
	maxExhibitPages     = 500
	maxAuthorities      = 200
)

var jurisdictionLinesPerPage = map[string]int{
	"US_FEDERAL":          28,
	"US_CALIFORNIA":       28,
	"UK_HIGH_COURT":       32,
	"INDIA_SUPREME_COURT": 30,
	"EU_CJEU":             30,
}

// ExhibitInput describes an exhibit to receive a Bates-indexed divider tab.
type ExhibitInput struct {
	Label string `json:"label"`
	Title string `json:"title"`
	Pages int    `json:"pages,omitempty"`
}

// ExhibitTab represents a generated Bates-indexed exhibit divider tab.
type ExhibitTab struct {
	Label      string `json:"label"`
	Title      string `json:"title"`
	Pages      int    `json:"pages"`
	BatesStart string `json:"bates_start"`
	BatesEnd   string `json:"bates_end"`
}

// CreateRequest defines the input payload for generating legal pleading paper and exhibit tabs.
type CreateRequest struct {
	CaseCaption        string         `json:"case_caption"`
	Jurisdiction       string         `json:"jurisdiction,omitempty"`
	BatesPrefix        string         `json:"bates_prefix,omitempty"`
	BatesStart         int            `json:"bates_start,omitempty"`
	PleadingParagraphs []string       `json:"pleading_paragraphs"`
	Exhibits           []ExhibitInput `json:"exhibits,omitempty"`
	Authorities        []string       `json:"authorities,omitempty"`
}

// UpdateRequest updates a pleading record with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion    int64          `json:"expected_version"`
	Jurisdiction       string         `json:"jurisdiction,omitempty"`
	PleadingParagraphs []string       `json:"pleading_paragraphs,omitempty"`
	Exhibits           []ExhibitInput `json:"exhibits,omitempty"`
	Authorities        []string       `json:"authorities,omitempty"`
}

// Record persists a generated legal pleading paper and exhibit tab artifact.
type Record struct {
	ID                 string         `json:"id"`
	TenantID           string         `json:"tenant_id"`
	ActorID            string         `json:"actor_id"`
	Version            int64          `json:"version"`
	CaseCaption        string         `json:"case_caption"`
	Jurisdiction       string         `json:"jurisdiction"`
	LinesPerPage       int            `json:"lines_per_page"`
	BatesPrefix        string         `json:"bates_prefix"`
	BatesRange         string         `json:"bates_range"`
	PleadingParagraphs []string       `json:"pleading_paragraphs"`
	Exhibits           []ExhibitInput `json:"exhibits"`
	ExhibitTabs        []ExhibitTab   `json:"exhibit_tabs"`
	Authorities        []string       `json:"authorities"`
	AuthoritiesCount   int            `json:"authorities_count"`
	TotalPages         int            `json:"total_pages"`
	PDFBytes           int            `json:"pdf_bytes"`
	PDFSHA256          string         `json:"pdf_sha256"`
	QPDFVerified       bool           `json:"qpdf_verified"`
	QPDFEngine         string         `json:"qpdf_engine"`
	DegradedMode       bool           `json:"degraded_mode"`
	LatencyMS          float64        `json:"latency_ms"`
	CreatedAt          time.Time      `json:"created_at"`
	UpdatedAt          time.Time      `json:"updated_at"`
}

// Handler serves R01-F63 Legal Pleading Paper & Exhibit Tab Generator routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F63 with durable storage, auth guard, resilience, and CloudEvents.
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
	norm, linesPerPage, err := normalizeCreate(req)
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
	id := "f63-" + uuid.NewString()

	artifacts, err := buildPleadingArtifacts(
		r.Context(),
		norm.CaseCaption,
		norm.Jurisdiction,
		linesPerPage,
		norm.BatesPrefix,
		norm.BatesStart,
		norm.PleadingParagraphs,
		norm.Exhibits,
		norm.Authorities,
	)
	if err != nil {
		h.res.RecordFailure(p.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "PLEADING_BUILD_ERROR", err.Error())
		return
	}
	h.res.RecordSuccess(p.TenantID)

	rec := Record{
		ID:                 id,
		TenantID:           p.TenantID,
		ActorID:            p.ActorID,
		Version:            1,
		CaseCaption:        norm.CaseCaption,
		Jurisdiction:       norm.Jurisdiction,
		LinesPerPage:       linesPerPage,
		BatesPrefix:        norm.BatesPrefix,
		BatesRange:         artifacts.batesRange,
		PleadingParagraphs: norm.PleadingParagraphs,
		Exhibits:           norm.Exhibits,
		ExhibitTabs:        artifacts.exhibitTabs,
		Authorities:        artifacts.authorities,
		AuthoritiesCount:   len(artifacts.authorities),
		TotalPages:         artifacts.totalPages,
		PDFBytes:           len(artifacts.pdfBytes),
		PDFSHA256:          artifacts.pdfSHA,
		QPDFVerified:       artifacts.qpdfCheck.Valid,
		QPDFEngine:         artifacts.qpdfCheck.Engine,
		DegradedMode:       degraded,
		LatencyMS:          float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:          now,
		UpdatedAt:          now,
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, rec)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = row.Version

	units := int64(rec.TotalPages)
	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      units,
		CostMicros: units * 300,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"action":            "legal_pleading.generated",
		"record_id":         rec.ID,
		"jurisdiction":      rec.Jurisdiction,
		"lines_per_page":    rec.LinesPerPage,
		"bates_range":       rec.BatesRange,
		"authorities_count": rec.AuthoritiesCount,
		"total_pages":       rec.TotalPages,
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "pleading record not found")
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "pleading record not found")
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

	if strings.TrimSpace(req.Jurisdiction) != "" {
		jur := strings.ToUpper(strings.TrimSpace(req.Jurisdiction))
		lpp, ok := jurisdictionLinesPerPage[jur]
		if !ok {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "unsupported jurisdiction")
			return
		}
		rec.Jurisdiction = jur
		rec.LinesPerPage = lpp
	}
	if req.PleadingParagraphs != nil {
		paras, vErr := validateParagraphs(req.PleadingParagraphs)
		if vErr != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", vErr.Error())
			return
		}
		rec.PleadingParagraphs = paras
	}
	if req.Exhibits != nil {
		exhs, vErr := validateExhibits(req.Exhibits)
		if vErr != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", vErr.Error())
			return
		}
		rec.Exhibits = exhs
	}
	if req.Authorities != nil {
		auths, vErr := validateAuthorities(req.Authorities)
		if vErr != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", vErr.Error())
			return
		}
		rec.Authorities = auths
	}

	batesStart := extractBatesStart(rec.BatesPrefix, rec.ExhibitTabs)
	artifacts, err := buildPleadingArtifacts(
		r.Context(),
		rec.CaseCaption,
		rec.Jurisdiction,
		rec.LinesPerPage,
		rec.BatesPrefix,
		batesStart,
		rec.PleadingParagraphs,
		rec.Exhibits,
		rec.Authorities,
	)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "PLEADING_BUILD_ERROR", err.Error())
		return
	}

	now := time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1
	rec.BatesRange = artifacts.batesRange
	rec.ExhibitTabs = artifacts.exhibitTabs
	rec.Authorities = artifacts.authorities
	rec.AuthoritiesCount = len(artifacts.authorities)
	rec.TotalPages = artifacts.totalPages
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "pleading record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updatedRow.Version

	h.events.Publish(p.TenantID, rec.ID, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, rec.ID, p.TenantID, map[string]any{
		"action":    "legal_pleading.updated",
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "pleading record not found")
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

type pleadingArtifacts struct {
	exhibitTabs []ExhibitTab
	batesRange  string
	authorities []string
	totalPages  int
	pdfBytes    []byte
	pdfSHA      string
	qpdfCheck   engine.QPDFCheckResult
}

func buildPleadingArtifacts(
	ctx context.Context,
	caseCaption string,
	jurisdiction string,
	linesPerPage int,
	batesPrefix string,
	batesStart int,
	paragraphs []string,
	exhibits []ExhibitInput,
	authorities []string,
) (pleadingArtifacts, error) {
	tabs, batesRange := buildExhibitTabs(batesPrefix, batesStart, exhibits)
	sortedAuths := sortAndDeduplicateAuthorities(authorities)
	pages := buildPleadingPages(caseCaption, jurisdiction, linesPerPage, paragraphs, sortedAuths, tabs)

	pdfBytes, err := engine.BuildPDF(pages, engine.PDFOptions{
		Title:       caseCaption,
		Author:      "Gootrjberg Legal Pleading Engine",
		Subject:     fmt.Sprintf("%s Pleading Paper & Exhibit Tabs", jurisdiction),
		PDFXProfile: "PDF/X-6:2020",
	})
	if err != nil {
		return pleadingArtifacts{}, err
	}
	qpdfRes, err := engine.RunQPDFCheck(ctx, pdfBytes)
	if err != nil {
		return pleadingArtifacts{}, err
	}
	sum := sha256.Sum256(pdfBytes)
	return pleadingArtifacts{
		exhibitTabs: tabs,
		batesRange:  batesRange,
		authorities: sortedAuths,
		totalPages:  len(pages),
		pdfBytes:    pdfBytes,
		pdfSHA:      hex.EncodeToString(sum[:]),
		qpdfCheck:   qpdfRes,
	}, nil
}

func buildExhibitTabs(prefix string, start int, exhibits []ExhibitInput) ([]ExhibitTab, string) {
	if len(exhibits) == 0 {
		return []ExhibitTab{}, ""
	}
	if start < 1 {
		start = 1
	}
	tabs := make([]ExhibitTab, 0, len(exhibits))
	cur := start
	for _, ex := range exhibits {
		pgs := ex.Pages
		if pgs <= 0 {
			pgs = 1
		}
		bStart := formatBates(prefix, cur)
		bEnd := formatBates(prefix, cur+pgs-1)
		tabs = append(tabs, ExhibitTab{
			Label:      ex.Label,
			Title:      ex.Title,
			Pages:      pgs,
			BatesStart: bStart,
			BatesEnd:   bEnd,
		})
		cur += pgs
	}
	batesRange := fmt.Sprintf("%s..%s", tabs[0].BatesStart, tabs[len(tabs)-1].BatesEnd)
	return tabs, batesRange
}

func formatBates(prefix string, num int) string {
	return fmt.Sprintf("%s-%04d", prefix, num)
}

func extractBatesStart(prefix string, tabs []ExhibitTab) int {
	if len(tabs) == 0 {
		return 1
	}
	raw := strings.TrimPrefix(tabs[0].BatesStart, prefix+"-")
	if n, err := strconv.Atoi(raw); err == nil && n >= 1 {
		return n
	}
	return 1
}

func sortAndDeduplicateAuthorities(authorities []string) []string {
	if len(authorities) == 0 {
		return []string{}
	}
	seen := make(map[string]bool, len(authorities))
	out := make([]string, 0, len(authorities))
	for _, a := range authorities {
		trimmed := strings.TrimSpace(a)
		if trimmed == "" {
			continue
		}
		key := strings.ToLower(trimmed)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, trimmed)
	}
	sort.Slice(out, func(i, j int) bool {
		li := strings.ToLower(out[i])
		lj := strings.ToLower(out[j])
		if li == lj {
			return out[i] < out[j]
		}
		return li < lj
	})
	return out
}

func buildPleadingPages(
	caseCaption string,
	jurisdiction string,
	linesPerPage int,
	paragraphs []string,
	authorities []string,
	tabs []ExhibitTab,
) [][]string {
	if linesPerPage <= 0 {
		linesPerPage = 28
	}

	// Build raw numbered pleading lines with 01..N per page.
	allContentLines := make([]string, 0, len(paragraphs)+2)
	allContentLines = append(allContentLines, fmt.Sprintf("CASE: %s", caseCaption))
	allContentLines = append(allContentLines, fmt.Sprintf("JURISDICTION: %s (%d LINES/PAGE)", jurisdiction, linesPerPage))
	for _, p := range paragraphs {
		for _, ln := range strings.Split(p, "\n") {
			if t := strings.TrimSpace(ln); t != "" {
				allContentLines = append(allContentLines, t)
			}
		}
	}

	pages := make([][]string, 0, (len(allContentLines)+linesPerPage-1)/linesPerPage+1+len(tabs))
	for offset := 0; offset < len(allContentLines); offset += linesPerPage {
		end := offset + linesPerPage
		if end > len(allContentLines) {
			end = len(allContentLines)
		}
		pageLines := make([]string, 0, linesPerPage)
		for i := 0; i < end-offset; i++ {
			pageLines = append(pageLines, fmt.Sprintf("%02d  %s", i+1, allContentLines[offset+i]))
		}
		pages = append(pages, pageLines)
	}

	if len(authorities) > 0 {
		toaLines := make([]string, 0, len(authorities)+2)
		toaLines = append(toaLines, "TABLE OF AUTHORITIES")
		toaLines = append(toaLines, fmt.Sprintf("CASE: %s", caseCaption))
		for i, cite := range authorities {
			toaLines = append(toaLines, fmt.Sprintf("%d. %s", i+1, cite))
		}
		pages = append(pages, toaLines)
	}

	for _, tab := range tabs {
		tabLines := []string{
			fmt.Sprintf("EXHIBIT %s", tab.Label),
			tab.Title,
			fmt.Sprintf("PAGES: %d", tab.Pages),
			fmt.Sprintf("BATES: %s..%s", tab.BatesStart, tab.BatesEnd),
			fmt.Sprintf("CASE: %s", caseCaption),
		}
		pages = append(pages, tabLines)
	}

	return pages
}

func normalizeCreate(req CreateRequest) (CreateRequest, int, error) {
	req.CaseCaption = strings.TrimSpace(req.CaseCaption)
	if req.CaseCaption == "" {
		return req, 0, fmt.Errorf("case_caption is required")
	}

	req.Jurisdiction = strings.ToUpper(strings.TrimSpace(req.Jurisdiction))
	if req.Jurisdiction == "" {
		req.Jurisdiction = defaultJurisdiction
	}
	lpp, ok := jurisdictionLinesPerPage[req.Jurisdiction]
	if !ok {
		return req, 0, fmt.Errorf("jurisdiction must be one of US_FEDERAL, US_CALIFORNIA, UK_HIGH_COURT, INDIA_SUPREME_COURT, EU_CJEU")
	}

	req.BatesPrefix = strings.ToUpper(strings.TrimSpace(req.BatesPrefix))
	if req.BatesPrefix == "" {
		req.BatesPrefix = defaultBatesPrefix
	}
	if req.BatesStart == 0 {
		req.BatesStart = 1
	}
	if req.BatesStart < 1 {
		return req, 0, fmt.Errorf("bates_start must be >= 1")
	}

	paras, err := validateParagraphs(req.PleadingParagraphs)
	if err != nil {
		return req, 0, err
	}
	req.PleadingParagraphs = paras

	exhs, err := validateExhibits(req.Exhibits)
	if err != nil {
		return req, 0, err
	}
	req.Exhibits = exhs

	auths, err := validateAuthorities(req.Authorities)
	if err != nil {
		return req, 0, err
	}
	req.Authorities = auths

	return req, lpp, nil
}

func validateParagraphs(paragraphs []string) ([]string, error) {
	if len(paragraphs) == 0 || len(paragraphs) > maxParagraphs {
		return nil, fmt.Errorf("pleading_paragraphs must contain between 1 and %d items", maxParagraphs)
	}
	out := make([]string, 0, len(paragraphs))
	for i, p := range paragraphs {
		t := strings.TrimSpace(p)
		if t == "" {
			return nil, fmt.Errorf("pleading_paragraph %d must not be empty", i+1)
		}
		out = append(out, t)
	}
	return out, nil
}

func validateExhibits(exhibits []ExhibitInput) ([]ExhibitInput, error) {
	if len(exhibits) > maxExhibits {
		return nil, fmt.Errorf("exhibits must contain at most %d items", maxExhibits)
	}
	out := make([]ExhibitInput, 0, len(exhibits))
	for i, ex := range exhibits {
		label := strings.TrimSpace(ex.Label)
		title := strings.TrimSpace(ex.Title)
		if label == "" || title == "" {
			return nil, fmt.Errorf("exhibit %d requires non-empty label and title", i+1)
		}
		pages := ex.Pages
		if pages == 0 {
			pages = 1
		}
		if pages < 1 || pages > maxExhibitPages {
			return nil, fmt.Errorf("exhibit %d pages must be between 1 and %d", i+1, maxExhibitPages)
		}
		out = append(out, ExhibitInput{
			Label: label,
			Title: title,
			Pages: pages,
		})
	}
	return out, nil
}

func validateAuthorities(authorities []string) ([]string, error) {
	if len(authorities) > maxAuthorities {
		return nil, fmt.Errorf("authorities must contain at most %d citations", maxAuthorities)
	}
	out := make([]string, 0, len(authorities))
	for i, a := range authorities {
		t := strings.TrimSpace(a)
		if t == "" {
			return nil, fmt.Errorf("authority %d must not be empty", i+1)
		}
		out = append(out, t)
	}
	return out, nil
}
