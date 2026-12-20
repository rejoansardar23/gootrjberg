// Package f71 implements the R01-F71 automated print-shop CIP4 JDF/XJDF 2.2 job ticket generator.
package f71

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName is the durable store table name for R01-F71 XJDF job ticket records.
	TableName = "gootrjberg_xjdf_tickets_f71"
	// EventType is the CloudEvents type emitted by R01-F71.
	EventType = "com.signet.r01.automated_print_shop_jdf_xjdf_job_ticket_gen.v1"
	// EventSource is the HTTP route prefix and CloudEvents source for R01-F71.
	EventSource = "/api/v2/gootrjberg/xjdf-ticket"
	// FeatureID identifies the R01-F71 feature in usage ledgers and idempotency records.
	FeatureID = "R01-F71"

	xjdfNamespace = "http://www.CIP4.org/JDFSchema_2_0"
	xjdfVersion   = "2.2"
	xjdfJobPartID = "JP1"
	xjdfTypes     = "DigitalPrinting ConventionalPrinting Binding"
	maxQuantity   = 1000000
)

var allowedPressVendors = map[string]bool{
	"HP_INDIGO":  true,
	"HEIDELBERG": true,
	"RICOH":      true,
	"XEROX":      true,
}

var allowedBindings = map[string]bool{
	"NONE":          true,
	"SADDLE_STITCH": true,
	"PERFECT_BIND":  true,
	"WIRE_O":        true,
}

var _, cgnatNet, _ = net.ParseCIDR("100.64.0.0/10")

// CreateRequest defines the Automated Print-Shop JDF/XJDF Job Ticket generation request.
type CreateRequest struct {
	JobName             string `json:"job_name"`
	PressVendor         string `json:"press_vendor,omitempty"`
	PaperStock          string `json:"paper_stock"`
	Duplex              bool   `json:"duplex,omitempty"`
	Binding             string `json:"binding,omitempty"`
	Quantity            int    `json:"quantity"`
	ShippingDestination string `json:"shipping_destination,omitempty"`
	PressWebhookURL     string `json:"press_webhook_url,omitempty"`
}

// UpdateRequest updates a job ticket with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64  `json:"expected_version"`
	Quantity        *int   `json:"quantity,omitempty"`
	PaperStock      string `json:"paper_stock,omitempty"`
	Binding         string `json:"binding,omitempty"`
	Duplex          *bool  `json:"duplex,omitempty"`
}

// Record persists a generated CIP4 XJDF 2.2 job ticket with integrity digest.
type Record struct {
	ID                  string    `json:"id"`
	TenantID            string    `json:"tenant_id"`
	ActorID             string    `json:"actor_id"`
	Version             int64     `json:"version"`
	JobName             string    `json:"job_name"`
	PressVendor         string    `json:"press_vendor"`
	PaperStock          string    `json:"paper_stock"`
	Duplex              bool      `json:"duplex"`
	Binding             string    `json:"binding"`
	Quantity            int       `json:"quantity"`
	ShippingDestination string    `json:"shipping_destination,omitempty"`
	PressWebhookURL     string    `json:"press_webhook_url,omitempty"`
	XJDFVersion         string    `json:"xjdf_version"`
	XJDFXML             string    `json:"xjdf_xml"`
	XJDFSHA256          string    `json:"xjdf_sha256"`
	XMLValid            bool      `json:"xml_valid"`
	DegradedMode        bool      `json:"degraded_mode"`
	LatencyMS           float64   `json:"latency_ms"`
	CreatedAt           time.Time `json:"created_at"`
	UpdatedAt           time.Time `json:"updated_at"`
}

// Handler serves R01-F71 Automated Print-Shop JDF/XJDF Job Ticket Gen routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F71 with durable storage, auth guard, resilience, and CloudEvents.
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

	now := time.Now().UTC()
	id := "f71-" + uuid.NewString()
	degraded := h.res.IsDegraded(p.TenantID) || h.res.IsCircuitOpen(p.TenantID)

	built, err := buildXJDFTicket(id, norm.JobName, norm.PressVendor, norm.PaperStock, norm.Duplex, norm.Binding, norm.Quantity, norm.ShippingDestination, p.ActorID, now)
	if err != nil {
		h.res.RecordFailure(p.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "XJDF_BUILD_ERROR", err.Error())
		return
	}
	h.res.RecordSuccess(p.TenantID)

	rec := Record{
		ID:                  id,
		TenantID:            p.TenantID,
		ActorID:             p.ActorID,
		Version:             1,
		JobName:             norm.JobName,
		PressVendor:         norm.PressVendor,
		PaperStock:          norm.PaperStock,
		Duplex:              norm.Duplex,
		Binding:             norm.Binding,
		Quantity:            norm.Quantity,
		ShippingDestination: norm.ShippingDestination,
		PressWebhookURL:     norm.PressWebhookURL,
		XJDFVersion:         xjdfVersion,
		XJDFXML:             built.xmlStr,
		XJDFSHA256:          built.sha256Hex,
		XMLValid:            built.valid,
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
	if _, err := h.store.SaveArtifact(p.TenantID, "f71", rec.ID, rec.ID+".xjdf", "application/xml", []byte(built.xmlStr)); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ARTIFACT_ERROR", err.Error())
		return
	}

	units := int64(rec.Quantity)
	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      units,
		CostMicros: units * 25,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"action":       "xjdf.generated",
		"press_vendor": rec.PressVendor,
		"binding":      rec.Binding,
		"quantity":     rec.Quantity,
		"xml_valid":    rec.XMLValid,
		"xjdf_sha256":  rec.XJDFSHA256,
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "xjdf ticket not found")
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
		prodruntime.ServeArtifactDownload(w, h.store, p.TenantID, "f71", rec.ID)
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "xjdf ticket not found")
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
	if req.Quantity != nil {
		if *req.Quantity < 1 || *req.Quantity > maxQuantity {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("quantity must be between 1 and %d", maxQuantity))
			return
		}
		rec.Quantity = *req.Quantity
	}
	if ps := strings.TrimSpace(req.PaperStock); ps != "" {
		rec.PaperStock = ps
	}
	if b := strings.ToUpper(strings.TrimSpace(req.Binding)); b != "" {
		if !allowedBindings[b] {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("unsupported binding %q", b))
			return
		}
		rec.Binding = b
	}
	if req.Duplex != nil {
		rec.Duplex = *req.Duplex
	}

	now := time.Now().UTC()
	built, err := buildXJDFTicket(rec.ID, rec.JobName, rec.PressVendor, rec.PaperStock, rec.Duplex, rec.Binding, rec.Quantity, rec.ShippingDestination, p.ActorID, now)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "XJDF_BUILD_ERROR", err.Error())
		return
	}
	rec.Version = req.ExpectedVersion + 1
	rec.XJDFVersion = xjdfVersion
	rec.XJDFXML = built.xmlStr
	rec.XJDFSHA256 = built.sha256Hex
	rec.XMLValid = built.valid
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
	if _, err := h.store.SaveArtifact(p.TenantID, "f71", rec.ID, rec.ID+".xjdf", "application/xml", []byte(built.xmlStr)); err != nil {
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "xjdf ticket not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	_ = h.store.DeleteArtifact(p.TenantID, "f71", strings.TrimSpace(id))
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": strings.TrimSpace(id), "deleted": true})
}

func normalizeCreate(req CreateRequest) (CreateRequest, error) {
	req.JobName = strings.TrimSpace(req.JobName)
	if req.JobName == "" {
		return req, fmt.Errorf("job_name is required")
	}
	vendor := strings.ToUpper(strings.TrimSpace(req.PressVendor))
	if vendor == "" {
		vendor = "HP_INDIGO"
	}
	if !allowedPressVendors[vendor] {
		return req, fmt.Errorf("unsupported press_vendor %q", vendor)
	}
	req.PressVendor = vendor

	req.PaperStock = strings.TrimSpace(req.PaperStock)
	if req.PaperStock == "" {
		return req, fmt.Errorf("paper_stock is required")
	}

	binding := strings.ToUpper(strings.TrimSpace(req.Binding))
	if binding == "" {
		binding = "SADDLE_STITCH"
	}
	if !allowedBindings[binding] {
		return req, fmt.Errorf("unsupported binding %q", binding)
	}
	req.Binding = binding

	if req.Quantity < 1 || req.Quantity > maxQuantity {
		return req, fmt.Errorf("quantity must be between 1 and %d", maxQuantity)
	}

	req.ShippingDestination = strings.TrimSpace(req.ShippingDestination)
	req.PressWebhookURL = strings.TrimSpace(req.PressWebhookURL)
	if req.PressWebhookURL != "" {
		if err := validateWebhookURL(req.PressWebhookURL); err != nil {
			return req, err
		}
	}
	return req, nil
}

func validateWebhookURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid press_webhook_url: %w", err)
	}
	if strings.ToLower(u.Scheme) != "https" {
		return fmt.Errorf("press_webhook_url must use https scheme")
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return fmt.Errorf("press_webhook_url must include a host")
	}
	lowerHost := strings.ToLower(host)
	if lowerHost == "localhost" || strings.HasSuffix(lowerHost, ".localhost") || strings.HasSuffix(lowerHost, ".local") || strings.HasSuffix(lowerHost, ".internal") {
		return fmt.Errorf("press_webhook_url host %q is not permitted", host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedIP(ip) {
			return fmt.Errorf("press_webhook_url IP %q is not permitted", host)
		}
	}
	return nil
}

func isBlockedIP(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
		return true
	}
	if cgnatNet != nil && cgnatNet.Contains(ip) {
		return true
	}
	return false
}

type xjdfDocument struct {
	XMLName      xml.Name          `xml:"XJDF"`
	Xmlns        string            `xml:"xmlns,attr"`
	Version      string            `xml:"Version,attr"`
	JobID        string            `xml:"JobID,attr"`
	JobPartID    string            `xml:"JobPartID,attr"`
	Types        string            `xml:"Types,attr"`
	ResourceSets []xjdfResourceSet `xml:"ResourceSet"`
	AuditPool    xjdfAuditPool     `xml:"AuditPool"`
}

type xjdfResourceSet struct {
	Name              string                 `xml:"Name,attr"`
	Amount            string                 `xml:"Amount,attr,omitempty"`
	Media             *xjdfMedia             `xml:"Media,omitempty"`
	LayoutPreparation *xjdfLayoutPreparation `xml:"LayoutPreparationParams,omitempty"`
	BindingIntent     *xjdfBindingIntent     `xml:"BindingIntent,omitempty"`
	Component         *xjdfComponent         `xml:"Component,omitempty"`
}

type xjdfMedia struct {
	DescriptiveName string `xml:"DescriptiveName,attr"`
	StockID         string `xml:"StockID,attr"`
	DeviceVendor    string `xml:"DeviceVendor,attr"`
}

type xjdfLayoutPreparation struct {
	Sides string `xml:"Sides,attr"`
}

type xjdfBindingIntent struct {
	BindingType string `xml:"BindingType,attr"`
}

type xjdfComponent struct {
	ComponentType       string `xml:"ComponentType,attr"`
	ShippingDestination string `xml:"ShippingDestination,attr,omitempty"`
}

type xjdfAuditPool struct {
	Created xjdfCreated `xml:"Created"`
}

type xjdfCreated struct {
	AgentName    string `xml:"AgentName,attr"`
	AgentVersion string `xml:"AgentVersion,attr"`
	Author       string `xml:"Author,attr"`
	TimeStamp    string `xml:"TimeStamp,attr"`
	JobName      string `xml:"JobName,attr"`
}

type xjdfBuildResult struct {
	xmlStr    string
	sha256Hex string
	valid     bool
}

func buildXJDFTicket(jobID, jobName, pressVendor, paperStock string, duplex bool, binding string, quantity int, shippingDest, actorID string, ts time.Time) (xjdfBuildResult, error) {
	sides := "OneSidedFront"
	if duplex {
		sides = "TwoSidedHeadToHead"
	}
	qtyStr := fmt.Sprintf("%d", quantity)
	doc := xjdfDocument{
		Xmlns:     xjdfNamespace,
		Version:   xjdfVersion,
		JobID:     jobID,
		JobPartID: xjdfJobPartID,
		Types:     xjdfTypes,
		ResourceSets: []xjdfResourceSet{
			{
				Name: "Media",
				Media: &xjdfMedia{
					DescriptiveName: paperStock,
					StockID:         paperStock,
					DeviceVendor:    pressVendor,
				},
			},
			{
				Name: "LayoutPreparationParams",
				LayoutPreparation: &xjdfLayoutPreparation{
					Sides: sides,
				},
			},
			{
				Name: "BindingIntent",
				BindingIntent: &xjdfBindingIntent{
					BindingType: binding,
				},
			},
			{
				Name:   "Component",
				Amount: qtyStr,
				Component: &xjdfComponent{
					ComponentType:       "FinalProduct",
					ShippingDestination: shippingDest,
				},
			},
		},
		AuditPool: xjdfAuditPool{
			Created: xjdfCreated{
				AgentName:    FeatureID,
				AgentVersion: xjdfVersion,
				Author:       actorID,
				TimeStamp:    ts.UTC().Format(time.RFC3339),
				JobName:      jobName,
			},
		},
	}

	body, err := xml.MarshalIndent(doc, "", "  ")
	if err != nil {
		return xjdfBuildResult{}, err
	}
	rawXML := append([]byte(xml.Header), body...)

	// Verify serialized XML parses back cleanly.
	var parsed xjdfDocument
	if err := xml.Unmarshal(rawXML, &parsed); err != nil {
		return xjdfBuildResult{}, fmt.Errorf("xjdf xml verification failed: %w", err)
	}
	if parsed.Version != xjdfVersion || parsed.JobID != jobID {
		return xjdfBuildResult{}, fmt.Errorf("xjdf xml roundtrip mismatch")
	}

	sum := sha256.Sum256(rawXML)
	return xjdfBuildResult{
		xmlStr:    string(rawXML),
		sha256Hex: hex.EncodeToString(sum[:]),
		valid:     true,
	}, nil
}
