// Package f44 implements the production Gootrjberg feature module.
package f44

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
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
	TableName = "gootrjberg_ixbrl_filings_f44"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.ixbrl_regulatory_filing_renderer.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/ixbrl-filing"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID               = "R01-F44"
	maxLinesPerArchivalPage = 42
)

var allowedAuthorities = map[string]bool{
	"SEC_EDGAR": true,
	"ESMA_ESEF": true,
	"UK_FRC":    true,
}

var allowedArchiveProfiles = map[string]bool{
	"PDF/A-4":  true,
	"PDF/A-2b": true,
}

// CreateRequest defines the strict iXBRL regulatory filing render & tag-parity request.
type CreateRequest struct {
	FilingAuthority   string            `json:"filing_authority"`
	TaxonomyVersion   string            `json:"taxonomy_version"`
	PDFArchiveProfile string            `json:"pdf_archive_profile,omitempty"`
	InlineFacts       map[string]string `json:"inline_facts"`
	VisibleFacts      map[string]string `json:"visible_facts"`
	XHTMLSource       string            `json:"xhtml_source,omitempty"`
}

// UpdateRequest updates an iXBRL filing record with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion   int64             `json:"expected_version"`
	TaxonomyVersion   string            `json:"taxonomy_version,omitempty"`
	PDFArchiveProfile string            `json:"pdf_archive_profile,omitempty"`
	InlineFacts       map[string]string `json:"inline_facts,omitempty"`
	VisibleFacts      map[string]string `json:"visible_facts,omitempty"`
	XHTMLSource       string            `json:"xhtml_source,omitempty"`
}

// Record persists an iXBRL filing render and cryptographic tag-to-visual parity attestation.
type Record struct {
	ID                string             `json:"id"`
	TenantID          string             `json:"tenant_id"`
	ActorID           string             `json:"actor_id"`
	Version           int64              `json:"version"`
	FilingAuthority   string             `json:"filing_authority"`
	TaxonomyVersion   string             `json:"taxonomy_version"`
	PDFArchiveProfile string             `json:"pdf_archive_profile"`
	InlineFacts       map[string]string  `json:"inline_facts"`
	VisibleFacts      map[string]string  `json:"visible_facts"`
	XHTMLSource       string             `json:"xhtml_source,omitempty"`
	ParsedFacts       []engine.IXBRLFact `json:"parsed_facts"`
	QPDFVerified      bool               `json:"qpdf_verified"`
	PDFBytesLen       int                `json:"pdf_bytes_len"`
	TagParityVerified bool               `json:"tag_parity_verified"`
	ParityMismatches  []string           `json:"parity_mismatches"`
	ParityCheckOnly   bool               `json:"parity_check_only"`
	FilingSHA256      string             `json:"filing_sha256"`
	AttestationHMAC   string             `json:"attestation_hmac"`
	DegradedMode      bool               `json:"degraded_mode"`
	LatencyMS         float64            `json:"latency_ms"`
	CreatedAt         time.Time          `json:"created_at"`
	UpdatedAt         time.Time          `json:"updated_at"`
}

// Handler serves R01-F44 iXBRL Regulatory Filing Renderer routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F44 with durable storage, auth guard, resilience, and SSE events.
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
	profile := strings.TrimSpace(req.PDFArchiveProfile)
	if profile == "" {
		profile = "PDF/A-4"
	}
	if err := validateIXBRL(req.FilingAuthority, req.TaxonomyVersion, profile, req.InlineFacts, req.VisibleFacts); err != nil {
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

	authority := strings.TrimSpace(req.FilingAuthority)
	taxonomy := strings.TrimSpace(req.TaxonomyVersion)
	xhtml := strings.TrimSpace(req.XHTMLSource)
	if xhtml == "" {
		xhtml = buildIXBRLXHTML(authority, taxonomy, req.InlineFacts)
	}
	parsedFacts, err := engine.ParseIXBRLFacts(xhtml)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "invalid xhtml_source: "+err.Error())
		return
	}
	if parsedFacts == nil {
		parsedFacts = []engine.IXBRLFact{}
	}

	degraded := h.res.IsDegraded(p.TenantID) || h.res.IsCircuitOpen(p.TenantID)
	parityOK, mismatches := evaluateParity(req.InlineFacts, req.VisibleFacts)
	qpdfVerified, pdfBytesLen, err := renderAndVerifyArchivePDF(r.Context(), authority, taxonomy, profile, parityOK, mismatches, parsedFacts)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ENGINE_ERROR", err.Error())
		return
	}

	digest := computeFilingDigest(p.TenantID, authority, taxonomy, profile, req.InlineFacts)
	sig := signAttestation(digest)

	now := time.Now().UTC()
	id := "f44-" + uuid.NewString()
	rec := Record{
		ID:                id,
		TenantID:          p.TenantID,
		ActorID:           p.ActorID,
		Version:           1,
		FilingAuthority:   authority,
		TaxonomyVersion:   taxonomy,
		PDFArchiveProfile: profile,
		InlineFacts:       req.InlineFacts,
		VisibleFacts:      req.VisibleFacts,
		XHTMLSource:       xhtml,
		ParsedFacts:       parsedFacts,
		QPDFVerified:      qpdfVerified,
		PDFBytesLen:       pdfBytesLen,
		TagParityVerified: parityOK,
		ParityMismatches:  mismatches,
		ParityCheckOnly:   degraded,
		FilingSHA256:      digest,
		AttestationHMAC:   sig,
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
		Units:      int64(len(req.InlineFacts)),
		CostMicros: int64(len(req.InlineFacts)) * 300,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"filing_authority":    rec.FilingAuthority,
		"tag_parity_verified": rec.TagParityVerified,
		"filing_sha256":       rec.FilingSHA256,
		"qpdf_verified":       rec.QPDFVerified,
		"pdf_bytes_len":       rec.PDFBytesLen,
		"parsed_fact_count":   len(rec.ParsedFacts),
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "iXBRL filing not found")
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
	if req.ExpectedVersion < 1 {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "expected_version must be >= 1")
		return
	}
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "iXBRL filing not found")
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
	if strings.TrimSpace(req.TaxonomyVersion) != "" {
		rec.TaxonomyVersion = strings.TrimSpace(req.TaxonomyVersion)
	}
	if strings.TrimSpace(req.PDFArchiveProfile) != "" {
		rec.PDFArchiveProfile = strings.TrimSpace(req.PDFArchiveProfile)
	}
	if len(req.InlineFacts) > 0 {
		rec.InlineFacts = req.InlineFacts
	}
	if len(req.VisibleFacts) > 0 {
		rec.VisibleFacts = req.VisibleFacts
	}
	if strings.TrimSpace(req.XHTMLSource) != "" {
		rec.XHTMLSource = strings.TrimSpace(req.XHTMLSource)
	} else if len(req.InlineFacts) > 0 || strings.TrimSpace(rec.XHTMLSource) == "" {
		rec.XHTMLSource = buildIXBRLXHTML(rec.FilingAuthority, rec.TaxonomyVersion, rec.InlineFacts)
	}
	if err := validateIXBRL(rec.FilingAuthority, rec.TaxonomyVersion, rec.PDFArchiveProfile, rec.InlineFacts, rec.VisibleFacts); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	parsedFacts, err := engine.ParseIXBRLFacts(rec.XHTMLSource)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "invalid xhtml_source: "+err.Error())
		return
	}
	if parsedFacts == nil {
		parsedFacts = []engine.IXBRLFact{}
	}
	rec.ParsedFacts = parsedFacts
	rec.TagParityVerified, rec.ParityMismatches = evaluateParity(rec.InlineFacts, rec.VisibleFacts)
	qpdfVerified, pdfBytesLen, err := renderAndVerifyArchivePDF(r.Context(), rec.FilingAuthority, rec.TaxonomyVersion, rec.PDFArchiveProfile, rec.TagParityVerified, rec.ParityMismatches, rec.ParsedFacts)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ENGINE_ERROR", err.Error())
		return
	}
	rec.QPDFVerified = qpdfVerified
	rec.PDFBytesLen = pdfBytesLen
	rec.FilingSHA256 = computeFilingDigest(p.TenantID, rec.FilingAuthority, rec.TaxonomyVersion, rec.PDFArchiveProfile, rec.InlineFacts)
	rec.AttestationHMAC = signAttestation(rec.FilingSHA256)
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", "optimistic lock conflict")
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "iXBRL filing not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updated.Version
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"version":             rec.Version,
		"tag_parity_verified": rec.TagParityVerified,
		"qpdf_verified":       rec.QPDFVerified,
		"pdf_bytes_len":       rec.PDFBytesLen,
		"parsed_fact_count":   len(rec.ParsedFacts),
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
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "iXBRL filing not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

// ServeEvents implements the ServeEvents contract for this production package.
func (h *Handler) ServeEvents(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if _, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "iXBRL filing not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	evs := h.events.List(p.TenantID, id, strings.TrimSpace(r.Header.Get("Last-Event-ID")))
	prodruntime.WriteSSE(w, evs)
}

func buildIXBRLXHTML(authority, taxonomy string, inlineFacts map[string]string) string {
	keys := make([]string, 0, len(inlineFacts))
	for k := range inlineFacts {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var body strings.Builder
	for _, k := range keys {
		val := inlineFacts[k]
		escName := html.EscapeString(k)
		escVal := html.EscapeString(val)
		if isNumericFact(val) {
			fmt.Fprintf(&body, `<p><span>%s: </span><ix:nonFraction name="%s" contextRef="ctx-current" unitRef="USD">%s</ix:nonFraction></p>`, escName, escName, escVal)
		} else {
			fmt.Fprintf(&body, `<p><span>%s: </span><ix:nonNumeric name="%s" contextRef="ctx-current">%s</ix:nonNumeric></p>`, escName, escName, escVal)
		}
	}
	return fmt.Sprintf(
		`<?xml version="1.0" encoding="UTF-8"?><html xmlns="http://www.w3.org/1999/xhtml" xmlns:ix="http://www.xbrl.org/2013/inlineXBRL"><head><title>%s %s Filing</title></head><body><h1>%s</h1><p>Taxonomy: %s</p>%s</body></html>`,
		html.EscapeString(authority), html.EscapeString(taxonomy), html.EscapeString(authority), html.EscapeString(taxonomy), body.String(),
	)
}

func isNumericFact(v string) bool {
	trimmed := strings.TrimSpace(v)
	if trimmed == "" {
		return false
	}
	hasDigit := false
	for _, r := range trimmed {
		if r >= '0' && r <= '9' {
			hasDigit = true
		} else if r != ',' && r != '.' && r != '-' && r != '+' && r != '$' && r != ' ' {
			return false
		}
	}
	return hasDigit
}

func renderAndVerifyArchivePDF(ctx context.Context, authority, taxonomy, profile string, parityOK bool, mismatches []string, facts []engine.IXBRLFact) (bool, int, error) {
	lines := []string{
		fmt.Sprintf("iXBRL Regulatory Filing (%s)", authority),
		fmt.Sprintf("Taxonomy: %s | Archive Profile: %s", taxonomy, profile),
		fmt.Sprintf("Tag Parity Verified: %t", parityOK),
	}
	if len(mismatches) > 0 {
		lines = append(lines, "Parity Mismatches: "+strings.Join(mismatches, ", "))
	}
	lines = append(lines, fmt.Sprintf("Extracted Inline XBRL Facts (%d):", len(facts)))
	for _, f := range facts {
		unitPart := ""
		if f.UnitRef != "" {
			unitPart = " unit=" + f.UnitRef
		}
		lines = append(lines, fmt.Sprintf("[%s] %s (%s%s) = %s", f.Tag, f.Name, f.ContextRef, unitPart, f.Value))
	}
	pages := make([][]string, 0, (len(lines)+maxLinesPerArchivalPage-1)/maxLinesPerArchivalPage)
	for i := 0; i < len(lines); i += maxLinesPerArchivalPage {
		end := i + maxLinesPerArchivalPage
		if end > len(lines) {
			end = len(lines)
		}
		pages = append(pages, lines[i:end])
	}
	pdfBytes, err := engine.BuildPDF(pages, engine.PDFOptions{
		Title:   "iXBRL Filing - " + authority,
		Author:  "Gootrjberg iXBRL Engine",
		Subject: "Taxonomy: " + taxonomy + " | " + profile,
	})
	if err != nil {
		return false, 0, err
	}
	qpdfRes, qErr := engine.RunQPDFCheck(ctx, pdfBytes)
	verified := qErr == nil && qpdfRes.Valid
	return verified, len(pdfBytes), nil
}

func validateIXBRL(authority, taxonomy, profile string, inlineFacts, visibleFacts map[string]string) error {
	if !allowedAuthorities[strings.TrimSpace(authority)] {
		return fmt.Errorf("unsupported filing_authority %q", authority)
	}
	if strings.TrimSpace(taxonomy) == "" {
		return errors.New("taxonomy_version is required")
	}
	if !allowedArchiveProfiles[strings.TrimSpace(profile)] {
		return fmt.Errorf("unsupported pdf_archive_profile %q", profile)
	}
	if len(inlineFacts) == 0 || len(visibleFacts) == 0 {
		return errors.New("inline_facts and visible_facts must both be non-empty")
	}
	return nil
}

func evaluateParity(inlineFacts, visibleFacts map[string]string) (bool, []string) {
	keys := make([]string, 0, len(inlineFacts))
	for k := range inlineFacts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	mismatches := make([]string, 0)
	for _, k := range keys {
		vis, ok := visibleFacts[k]
		if !ok || strings.TrimSpace(vis) != strings.TrimSpace(inlineFacts[k]) {
			mismatches = append(mismatches, k)
		}
	}
	return len(mismatches) == 0, mismatches
}

func computeFilingDigest(tenantID, authority, taxonomy, profile string, inlineFacts map[string]string) string {
	h := sha256.New()
	h.Write([]byte(tenantID + "|" + strings.TrimSpace(authority) + "|" + strings.TrimSpace(taxonomy) + "|" + strings.TrimSpace(profile)))
	keys := make([]string, 0, len(inlineFacts))
	for k := range inlineFacts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		h.Write([]byte("|" + k + "=" + inlineFacts[k]))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func signAttestation(digest string) string {
	secret, err := auth.LoadSigningSecretFromEnv()
	if err != nil {
		sum := sha256.Sum256([]byte("ixbrl-ephemeral:" + digest))
		return prodruntime.SignHMACSHA256(sum[:], []byte(digest))
	}
	return prodruntime.SignHMACSHA256(secret, []byte(digest))
}
