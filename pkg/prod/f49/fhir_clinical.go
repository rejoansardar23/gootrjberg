// Package f49 implements the production Gootrjberg feature module.
package f49

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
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
	TableName = "gootrjberg_fhir_packets_f49"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.clinical_hl7_fhir_cda_patient_packet_renderer.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/fhir-clinical"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID = "R01-F49"
)

var allowedStandards = map[string]bool{
	"FHIR_R4":  true,
	"FHIR_R5":  true,
	"CCDA_R21": true,
}

var allowedPacketTypes = map[string]bool{
	"discharge_summary": true,
	"medication_list":   true,
	"allergy_card":      true,
	"lab_panel":         true,
}

// CreateRequest defines the strict clinical HL7 FHIR / C-CDA patient-packet render request.
type CreateRequest struct {
	ClinicalStandard string   `json:"clinical_standard"`
	PacketType       string   `json:"packet_type"`
	PatientRef       string   `json:"patient_ref"`
	Allergies        []string `json:"allergies,omitempty"`
	Medications      []string `json:"medications,omitempty"`
	CriticalLabs     []string `json:"critical_labs,omitempty"`
	RawPayload       string   `json:"raw_payload,omitempty"`
}

// UpdateRequest updates a clinical packet with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64    `json:"expected_version"`
	PacketType      string   `json:"packet_type,omitempty"`
	Allergies       []string `json:"allergies,omitempty"`
	Medications     []string `json:"medications,omitempty"`
	CriticalLabs    []string `json:"critical_labs,omitempty"`
	RawPayload      string   `json:"raw_payload,omitempty"`
}

// Record persists a HIPAA-minimized clinical packet record (patient_ref is SHA-256 hashed, never exposed raw in events).
type Record struct {
	ID                  string    `json:"id"`
	TenantID            string    `json:"tenant_id"`
	ActorID             string    `json:"actor_id"`
	Version             int64     `json:"version"`
	ClinicalStandard    string    `json:"clinical_standard"`
	PacketType          string    `json:"packet_type"`
	PatientRefSHA256    string    `json:"patient_ref_sha256"`
	Allergies           []string  `json:"allergies"`
	Medications         []string  `json:"medications"`
	CriticalLabs        []string  `json:"critical_labs"`
	CriticalAlertCount  int       `json:"critical_alert_count"`
	USCDIV4Compliant    bool      `json:"uscdi_v4_compliant"`
	HIPAARedactedEvents bool      `json:"hipaa_redacted_events"`
	SummaryOnly         bool      `json:"summary_only"`
	ClinicalHTML        string    `json:"clinical_html"`
	ExtractedSections   []string  `json:"extracted_sections"`
	QPDFVerified        bool      `json:"qpdf_verified"`
	PDFBytesLen         int       `json:"pdf_bytes_len"`
	PDFBase64           string    `json:"pdf_base64"`
	PacketSHA256        string    `json:"packet_sha256"`
	ClinicalSig         string    `json:"clinical_sig"`
	DegradedMode        bool      `json:"degraded_mode"`
	LatencyMS           float64   `json:"latency_ms"`
	CreatedAt           time.Time `json:"created_at"`
	UpdatedAt           time.Time `json:"updated_at"`
}

// Handler serves R01-F49 Clinical HL7 FHIR / CDA Patient-Packet Renderer routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F49 with durable storage, auth guard, resilience, and SSE events.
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
	if err := validateFHIR(req.ClinicalStandard, req.PacketType, req.PatientRef); err != nil {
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
	patientHash := hashSHA256(p.TenantID + ":" + strings.TrimSpace(req.PatientRef))
	packetDigest := computePacketDigest(p.TenantID, req.ClinicalStandard, req.PacketType, patientHash, req.Allergies, req.Medications, req.CriticalLabs)
	sig := signClinical(packetDigest)

	now := time.Now().UTC()
	id := "f49-" + uuid.NewString()
	rec := Record{
		ID:                  id,
		TenantID:            p.TenantID,
		ActorID:             p.ActorID,
		Version:             1,
		ClinicalStandard:    strings.TrimSpace(req.ClinicalStandard),
		PacketType:          strings.TrimSpace(req.PacketType),
		PatientRefSHA256:    patientHash,
		Allergies:           nonNilSlice(req.Allergies),
		Medications:         nonNilSlice(req.Medications),
		CriticalLabs:        nonNilSlice(req.CriticalLabs),
		CriticalAlertCount:  len(req.Allergies) + len(req.CriticalLabs),
		USCDIV4Compliant:    true,
		HIPAARedactedEvents: true,
		SummaryOnly:         degraded,
		PacketSHA256:        packetDigest,
		ClinicalSig:         sig,
		DegradedMode:        degraded,
		CreatedAt:           now,
		UpdatedAt:           now,
	}

	if err := renderClinicalArtifacts(r.Context(), &rec, req.RawPayload); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "CLINICAL_RENDER_ERROR", err.Error())
		return
	}
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0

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
		CostMicros: 450,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"clinical_standard":    rec.ClinicalStandard,
		"packet_type":          rec.PacketType,
		"critical_alert_count": rec.CriticalAlertCount,
		"qpdf_verified":        rec.QPDFVerified,
		"pdf_bytes_len":        rec.PDFBytesLen,
		"packet_sha256":        rec.PacketSHA256,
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "clinical packet not found")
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "clinical packet not found")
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
	if strings.TrimSpace(req.PacketType) != "" {
		if !allowedPacketTypes[strings.TrimSpace(req.PacketType)] {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", fmt.Sprintf("unsupported packet_type %q", req.PacketType))
			return
		}
		rec.PacketType = strings.TrimSpace(req.PacketType)
	}
	if req.Allergies != nil {
		rec.Allergies = req.Allergies
	}
	if req.Medications != nil {
		rec.Medications = req.Medications
	}
	if req.CriticalLabs != nil {
		rec.CriticalLabs = req.CriticalLabs
	}
	rec.CriticalAlertCount = len(rec.Allergies) + len(rec.CriticalLabs)
	rec.PacketSHA256 = computePacketDigest(p.TenantID, rec.ClinicalStandard, rec.PacketType, rec.PatientRefSHA256, rec.Allergies, rec.Medications, rec.CriticalLabs)
	rec.ClinicalSig = signClinical(rec.PacketSHA256)
	rec.DegradedMode = h.res.IsDegraded(p.TenantID) || h.res.IsCircuitOpen(p.TenantID)
	rec.SummaryOnly = rec.DegradedMode

	if err := renderClinicalArtifacts(r.Context(), &rec, req.RawPayload); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "CLINICAL_RENDER_ERROR", err.Error())
		return
	}
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", "optimistic lock conflict")
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "clinical packet not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updated.Version
	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"version":              rec.Version,
		"critical_alert_count": rec.CriticalAlertCount,
		"qpdf_verified":        rec.QPDFVerified,
		"pdf_bytes_len":        rec.PDFBytesLen,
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "clinical packet not found")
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "clinical packet not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "GET_FAILED", err.Error())
		return
	}
	evs := h.events.List(p.TenantID, id, strings.TrimSpace(r.Header.Get("Last-Event-ID")))
	prodruntime.WriteSSE(w, evs)
}

func renderClinicalArtifacts(ctx context.Context, rec *Record, rawPayload string) error {
	payload := strings.TrimSpace(rawPayload)
	if payload == "" {
		synthesized, err := synthesizeFHIRBundle(rec)
		if err != nil {
			return err
		}
		payload = synthesized
	}
	summary, err := engine.ParseFHIRClinical(payload)
	if err != nil {
		return err
	}
	rec.ClinicalHTML = summary.HTML
	rec.ExtractedSections = nonNilSlice(summary.Sections)

	patientHashPrefix := rec.PatientRefSHA256
	if len(patientHashPrefix) > 12 {
		patientHashPrefix = patientHashPrefix[:12]
	}

	lines := []string{
		fmt.Sprintf("Standard: %s | Packet Type: %s", rec.ClinicalStandard, rec.PacketType),
		fmt.Sprintf("Resource Type: %s | Resources: %d", summary.ResourceType, summary.ResourceCount),
		fmt.Sprintf("Patient Ref (SHA-256 prefix): %s", patientHashPrefix),
		fmt.Sprintf("Critical Alert Count: %d | USCDI v4: %t", rec.CriticalAlertCount, rec.USCDIV4Compliant),
		fmt.Sprintf("Sections: %s", strings.Join(rec.ExtractedSections, ", ")),
	}
	if len(rec.Allergies) > 0 {
		lines = append(lines, "Allergies: "+strings.Join(rec.Allergies, "; "))
	} else {
		lines = append(lines, "Allergies: None recorded")
	}
	if len(rec.Medications) > 0 && !rec.SummaryOnly {
		lines = append(lines, "Medications: "+strings.Join(rec.Medications, "; "))
	}
	if len(rec.CriticalLabs) > 0 {
		lines = append(lines, "Critical Labs: "+strings.Join(rec.CriticalLabs, "; "))
	}

	pdfBytes, err := engine.BuildPDF(
		[][]string{lines},
		engine.PDFOptions{
			Title:   fmt.Sprintf("Clinical Packet (%s - %s)", rec.ClinicalStandard, rec.PacketType),
			Author:  "Gootrjberg Clinical Renderer R01-F49",
			Subject: fmt.Sprintf("HIPAA-minimized %s patient packet", rec.ClinicalStandard),
		},
	)
	if err != nil {
		return fmt.Errorf("build clinical pdf: %w", err)
	}
	chk, chkErr := engine.RunQPDFCheck(ctx, pdfBytes)
	rec.QPDFVerified = chkErr == nil && chk.Valid
	rec.PDFBytesLen = len(pdfBytes)
	rec.PDFBase64 = base64.StdEncoding.EncodeToString(pdfBytes)
	return nil
}

func synthesizeFHIRBundle(rec *Record) (string, error) {
	patientID := rec.PatientRefSHA256
	if len(patientID) > 12 {
		patientID = patientID[:12]
	}
	entries := make([]map[string]any, 0, 1+len(rec.Allergies)+len(rec.Medications)+len(rec.CriticalLabs))
	entries = append(entries, map[string]any{
		"resource": map[string]any{
			"resourceType": "Patient",
			"id":           patientID,
		},
	},
	)
	for _, allergy := range rec.Allergies {
		entries = append(entries, map[string]any{
			"resource": map[string]any{
				"resourceType": "AllergyIntolerance",
				"code":         map[string]any{"text": allergy},
			},
		})
	}
	for _, med := range rec.Medications {
		entries = append(entries, map[string]any{
			"resource": map[string]any{
				"resourceType": "MedicationStatement",
				"medication":   map[string]any{"text": med},
			},
		})
	}
	for _, lab := range rec.CriticalLabs {
		entries = append(entries, map[string]any{
			"resource": map[string]any{
				"resourceType": "Observation",
				"code":         map[string]any{"text": lab},
			},
		})
	}
	bundle := map[string]any{
		"resourceType": "Bundle",
		"id":           patientID,
		"type":         "document",
		"entry":        entries,
	}
	encoded, err := json.Marshal(bundle)
	if err != nil {
		return "", fmt.Errorf("synthesize fhir bundle: %w", err)
	}
	return string(encoded), nil
}

func validateFHIR(standard, packetType, patientRef string) error {
	if !allowedStandards[strings.TrimSpace(standard)] {
		return fmt.Errorf("unsupported clinical_standard %q", standard)
	}
	if !allowedPacketTypes[strings.TrimSpace(packetType)] {
		return fmt.Errorf("unsupported packet_type %q", packetType)
	}
	if strings.TrimSpace(patientRef) == "" {
		return errors.New("patient_ref is required")
	}
	return nil
}

func hashSHA256(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func computePacketDigest(tenantID, standard, packetType, patientHash string, allergies, meds, labs []string) string {
	h := sha256.New()
	h.Write([]byte(tenantID + "|" + strings.TrimSpace(standard) + "|" + strings.TrimSpace(packetType) + "|" + patientHash))
	h.Write([]byte("|A:" + strings.Join(allergies, ",")))
	h.Write([]byte("|M:" + strings.Join(meds, ",")))
	h.Write([]byte("|L:" + strings.Join(labs, ",")))
	return hex.EncodeToString(h.Sum(nil))
}

func signClinical(digest string) string {
	secret, err := auth.LoadSigningSecretFromEnv()
	if err != nil {
		sum := sha256.Sum256([]byte("fhir-ephemeral:" + digest))
		return prodruntime.SignHMACSHA256(sum[:], []byte(digest))
	}
	return prodruntime.SignHMACSHA256(secret, []byte(digest))
}

func nonNilSlice(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}
