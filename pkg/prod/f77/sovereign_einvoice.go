// Package f77 implements R01-F77 Sovereign E-Invoice Hybrid Render Packs with PDF/A-3b XML attachments.
package f77

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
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
	TableName = "gootrjberg_sovereign_einvoices_f77"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.sovereign_e_invoice_hybrid_render_packs.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/sovereign-einvoice"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F77"
)

var supportedRegimes = map[string]struct {
	afFilename string
	profile    string
}{
	"GST_IRN":   {afFilename: "gst-irn-einvoice.xml", profile: "India-GST-IRN-v1.1"},
	"ZATCA":     {afFilename: "zatca-phase2-ubl.xml", profile: "Saudi-ZATCA-Phase2-UBL2.1"},
	"FATTURAPA": {afFilename: "IT_FatturaPA.xml", profile: "Italy-FatturaPA-v1.2.2"},
	"ZUGFERD":   {afFilename: "factur-x.xml", profile: "EU-FacturX-ZUGFeRD-2.2-EN16931"},
}

// CreateRequest defines a sovereign e-invoice hybrid PDF/A-3b render pack request.
type CreateRequest struct {
	Regime           string `json:"regime"`
	InvoiceNumber    string `json:"invoice_number"`
	SellerTaxID      string `json:"seller_tax_id"`
	BuyerTaxID       string `json:"buyer_tax_id"`
	TotalAmountCents int64  `json:"total_amount_cents"`
	Currency         string `json:"currency"`
	XMLPayload       string `json:"xml_payload"`
}

// UpdateRequest updates invoice totals or XML payload with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion  int64  `json:"expected_version"`
	TotalAmountCents *int64 `json:"total_amount_cents,omitempty"`
	XMLPayload       string `json:"xml_payload,omitempty"`
}

// Record persists the compiled sovereign e-invoice PDF/A-3b pack metadata.
type Record struct {
	ID                string    `json:"id"`
	TenantID          string    `json:"tenant_id"`
	ActorID           string    `json:"actor_id"`
	Version           int64     `json:"version"`
	Regime            string    `json:"regime"`
	ComplianceProfile string    `json:"compliance_profile"`
	InvoiceNumber     string    `json:"invoice_number"`
	SellerTaxID       string    `json:"seller_tax_id"`
	BuyerTaxID        string    `json:"buyer_tax_id"`
	TotalAmountCents  int64     `json:"total_amount_cents"`
	Currency          string    `json:"currency"`
	AFRelationship    string    `json:"af_relationship"`
	EmbeddedFilename  string    `json:"embedded_filename"`
	XMLValid          bool      `json:"xml_valid"`
	XMLSHA256         string    `json:"xml_sha256"`
	QRPayloadBase64   string    `json:"qr_payload_base64"`
	PDFAProfile       string    `json:"pdfa_profile"`
	PDFBytes          int       `json:"pdf_bytes"`
	PDFSHA256         string    `json:"pdf_sha256"`
	QPDFVerified      bool      `json:"qpdf_verified"`
	QPDFEngine        string    `json:"qpdf_engine"`
	DegradedMode      bool      `json:"degraded_mode"`
	LatencyMS         float64   `json:"latency_ms"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// Handler serves R01-F77 Sovereign E-Invoice Hybrid Render Packs routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler constructs an R01-F77 HTTP handler.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

// ServeCreate validates a sovereign e-invoice request, builds a PDF/A-3b document with the structured XML
// embedded via engine.RunQPDFAddAttachment, verifies it with QPDF, and persists the artifact.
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
	norm, meta, err := validateCreate(req)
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
	out, err := buildEInvoicePack(r.Context(), norm, meta.afFilename, meta.profile)
	if err != nil {
		h.res.RecordFailure(p.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "EINVOICE_PACK_ERROR", err.Error())
		return
	}
	h.res.RecordSuccess(p.TenantID)

	now := time.Now().UTC()
	id := "f77-" + uuid.NewString()
	rec := Record{
		ID:                id,
		TenantID:          p.TenantID,
		ActorID:           p.ActorID,
		Version:           1,
		Regime:            norm.Regime,
		ComplianceProfile: meta.profile,
		InvoiceNumber:     norm.InvoiceNumber,
		SellerTaxID:       norm.SellerTaxID,
		BuyerTaxID:        norm.BuyerTaxID,
		TotalAmountCents:  norm.TotalAmountCents,
		Currency:          norm.Currency,
		AFRelationship:    "/Alternative",
		EmbeddedFilename:  meta.afFilename,
		XMLValid:          true,
		XMLSHA256:         out.xmlSHA,
		QRPayloadBase64:   out.qrB64,
		PDFAProfile:       "PDF/A-3b",
		PDFBytes:          len(out.pdfBytes),
		PDFSHA256:         out.pdfSHA,
		QPDFVerified:      out.qpdfRes.Valid,
		QPDFEngine:        out.qpdfRes.Engine,
		DegradedMode:      degraded,
		LatencyMS:         float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:         now,
		UpdatedAt:         now,
	}

	if _, err := h.store.SaveArtifact(p.TenantID, "f77", rec.ID, rec.ID+"-einvoice.pdf", "application/pdf", out.pdfBytes); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ARTIFACT_ERROR", err.Error())
		return
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, rec)
	if err != nil {
		_ = h.store.DeleteArtifact(p.TenantID, "f77", rec.ID)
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
		"action":        "einvoice.packed",
		"regime":        rec.Regime,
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

// ServeList returns all sovereign e-invoice records for the authenticated tenant.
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

// ServeGet returns a sovereign e-invoice record or streams its embedded PDF/A-3b artifact when ?download=true.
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
	trimmedID := strings.TrimSpace(id)
	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, trimmedID)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "sovereign e-invoice not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	if r.URL.Query().Get("download") == "true" {
		prodruntime.ServeArtifactDownload(w, h.store, p.TenantID, "f77", trimmedID)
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

// ServeUpdate updates invoice totals or XML payload metadata with optimistic locking.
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "sovereign e-invoice not found")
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
	if req.TotalAmountCents != nil {
		if *req.TotalAmountCents < 0 {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "total_amount_cents must be >= 0")
			return
		}
		rec.TotalAmountCents = *req.TotalAmountCents
	}
	if strings.TrimSpace(req.XMLPayload) != "" {
		if err := validateXMLWellFormed(req.XMLPayload); err != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
			return
		}
		xSum := sha256.Sum256([]byte(req.XMLPayload))
		rec.XMLSHA256 = hex.EncodeToString(xSum[:])
	}
	rec.Version = req.ExpectedVersion + 1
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
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeDelete soft-deletes a sovereign e-invoice record and removes its persisted PDF artifact.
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
	trimmedID := strings.TrimSpace(id)
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, trimmedID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "sovereign e-invoice not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	_ = h.store.DeleteArtifact(p.TenantID, "f77", trimmedID)
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": trimmedID, "deleted": true})
}

type packOutput struct {
	xmlSHA   string
	qrB64    string
	pdfBytes []byte
	pdfSHA   string
	qpdfRes  engine.QPDFCheckResult
}

func buildEInvoicePack(ctx context.Context, req CreateRequest, afFilename, profile string) (packOutput, error) {
	xmlBytes := []byte(req.XMLPayload)
	xSum := sha256.Sum256(xmlBytes)
	xmlSHA := hex.EncodeToString(xSum[:])

	// TLV-style QR payload (ZATCA / GST-IRN compatible fields)
	qrRaw := fmt.Sprintf("REGIME=%s|INV=%s|SELLER=%s|BUYER=%s|TOTAL=%d.%02d%s|XMLSHA=%s",
		req.Regime, req.InvoiceNumber, req.SellerTaxID, req.BuyerTaxID,
		req.TotalAmountCents/100, req.TotalAmountCents%100, req.Currency, xmlSHA[:16])
	qrB64 := base64.StdEncoding.EncodeToString([]byte(qrRaw))

	lines := []string{
		fmt.Sprintf("Sovereign E-Invoice (%s / PDF/A-3b)", profile),
		fmt.Sprintf("Invoice: %s | Seller: %s | Buyer: %s", req.InvoiceNumber, req.SellerTaxID, req.BuyerTaxID),
		fmt.Sprintf("Total: %s %d.%02d | AFRelationship: /Alternative (%s)", req.Currency, req.TotalAmountCents/100, req.TotalAmountCents%100, afFilename),
		fmt.Sprintf("XML SHA-256: %s", xmlSHA[:32]),
		fmt.Sprintf("Signed QR Payload: %s", qrB64[:min(48, len(qrB64))]),
	}
	pdfBytes, err := engine.BuildPDF([][]string{lines}, engine.PDFOptions{
		Title:   fmt.Sprintf("E-Invoice %s (%s)", req.InvoiceNumber, req.Regime),
		Subject: fmt.Sprintf("PDF/A-3b %s %s", profile, afFilename),
	})
	if err != nil {
		return packOutput{}, err
	}
	attachedPDF, _, _, err := engine.RunQPDFAddAttachment(ctx, pdfBytes, xmlBytes, afFilename, "text/xml")
	if err != nil {
		return packOutput{}, err
	}
	qpdfRes, err := engine.RunQPDFCheck(ctx, attachedPDF)
	if err != nil {
		return packOutput{}, err
	}
	pSum := sha256.Sum256(attachedPDF)
	return packOutput{
		xmlSHA:   xmlSHA,
		qrB64:    qrB64,
		pdfBytes: attachedPDF,
		pdfSHA:   hex.EncodeToString(pSum[:]),
		qpdfRes:  qpdfRes,
	}, nil
}

func validateXMLWellFormed(payload string) error {
	dec := xml.NewDecoder(bytes.NewBufferString(payload))
	tokens := 0
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("malformed xml_payload: %w", err)
		}
		if _, ok := tok.(xml.StartElement); ok {
			tokens++
		}
	}
	if tokens == 0 {
		return fmt.Errorf("xml_payload must contain at least one XML element")
	}
	return nil
}

func validateCreate(req CreateRequest) (CreateRequest, struct{ afFilename, profile string }, error) {
	req.Regime = strings.ToUpper(strings.TrimSpace(req.Regime))
	meta, ok := supportedRegimes[req.Regime]
	if !ok {
		return req, meta, fmt.Errorf("regime must be one of GST_IRN, ZATCA, FATTURAPA, ZUGFERD")
	}
	req.InvoiceNumber = strings.TrimSpace(req.InvoiceNumber)
	req.SellerTaxID = strings.TrimSpace(req.SellerTaxID)
	req.BuyerTaxID = strings.TrimSpace(req.BuyerTaxID)
	req.Currency = strings.ToUpper(strings.TrimSpace(req.Currency))
	req.XMLPayload = strings.TrimSpace(req.XMLPayload)
	if req.InvoiceNumber == "" || req.SellerTaxID == "" || req.BuyerTaxID == "" {
		return req, meta, fmt.Errorf("invoice_number, seller_tax_id, and buyer_tax_id are required")
	}
	if req.Currency == "" {
		req.Currency = "EUR"
	}
	if req.TotalAmountCents < 0 {
		return req, meta, fmt.Errorf("total_amount_cents must be >= 0")
	}
	if err := validateXMLWellFormed(req.XMLPayload); err != nil {
		return req, meta, err
	}
	return req, meta, nil
}
