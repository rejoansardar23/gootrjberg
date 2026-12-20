package f49_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/f49"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

func setupF49(t *testing.T) *f49.Handler {
	t.Helper()
	t.Setenv("GOOTRJBERG_PROD_SIGNING_SECRET", "ci-f49-verification-signing-secret-32-bytes-min")
	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "f49-state.json"), nil)
	if err != nil {
		t.Fatalf("OpenDurableStore: %v", err)
	}
	guard, err := auth.NewGuard(store, []byte("ci-f49-verification-signing-secret-32-bytes-min"))
	if err != nil {
		t.Fatalf("NewGuard: %v", err)
	}
	ctx := context.Background()
	if err := store.UpsertAPIKey(ctx, db.APIKeyRecord{
		ID:         "k-op",
		TenantID:   "tenant-alpha",
		ActorID:    "op-1",
		LookupHash: db.HashAPIKey("alpha-op-key"),
		Roles:      []string{"operator"},
	}); err != nil {
		t.Fatalf("UpsertAPIKey op: %v", err)
	}
	if err := store.UpsertAPIKey(ctx, db.APIKeyRecord{
		ID:         "k-view",
		TenantID:   "tenant-alpha",
		ActorID:    "view-1",
		LookupHash: db.HashAPIKey("alpha-view-key"),
		Roles:      []string{"viewer"},
	}); err != nil {
		t.Fatalf("UpsertAPIKey view: %v", err)
	}
	res := prodruntime.NewTenantResilience(50, 100)
	events := prodruntime.NewEventRing()
	return f49.NewHandler(store, guard, res, events)
}

func doJSON(t *testing.T, method, path, apiKey string, body any) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("X-API-Key", apiKey)
	}
	return req
}

func TestFHIRSynthesizedBundleAndPDFGeneration(t *testing.T) {
	h := setupF49(t)

	payload := f49.CreateRequest{
		ClinicalStandard: "FHIR_R4",
		PacketType:       "discharge_summary",
		PatientRef:       "mrn-88412",
		Allergies:        []string{"Penicillin"},
		Medications:      []string{"Atorvastatin 20mg"},
		CriticalLabs:     []string{"HbA1c 6.8%"},
	}

	// Unauthenticated -> 401
	unauthRec := httptest.NewRecorder()
	h.ServeCreate(unauthRec, doJSON(t, http.MethodPost, "/api/v2/gootrjberg/fhir-clinical", "", payload))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauth, got %d", unauthRec.Code)
	}

	// Viewer write -> 403
	viewerRec := httptest.NewRecorder()
	h.ServeCreate(viewerRec, doJSON(t, http.MethodPost, "/api/v2/gootrjberg/fhir-clinical", "alpha-view-key", payload))
	if viewerRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 viewer write, got %d", viewerRec.Code)
	}

	// Operator create with synthesized FHIR R4 Bundle -> 201
	createRec := httptest.NewRecorder()
	h.ServeCreate(createRec, doJSON(t, http.MethodPost, "/api/v2/gootrjberg/fhir-clinical", "alpha-op-key", payload))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 created, got %d body=%s", createRec.Code, createRec.Body.String())
	}

	var rec f49.Record
	if err := json.Unmarshal(createRec.Body.Bytes(), &rec); err != nil {
		t.Fatalf("unmarshal record: %v", err)
	}
	if !strings.Contains(rec.ClinicalHTML, "HL7 FHIR Bundle") {
		t.Fatalf("expected clinical_html to contain 'HL7 FHIR Bundle', got %q", rec.ClinicalHTML)
	}
	if len(rec.ExtractedSections) < 4 {
		t.Fatalf("expected >=4 extracted sections (Patient, AllergyIntolerance, MedicationStatement, Observation), got %v", rec.ExtractedSections)
	}
	if !rec.QPDFVerified {
		t.Fatalf("expected qpdf_verified=true")
	}
	if rec.PDFBytesLen <= 0 || rec.PDFBase64 == "" {
		t.Fatalf("expected non-empty pdf_base64 and pdf_bytes_len > 0")
	}
	pdfBytes, err := base64.StdEncoding.DecodeString(rec.PDFBase64)
	if err != nil {
		t.Fatalf("decode pdf_base64: %v", err)
	}
	if !bytes.HasPrefix(pdfBytes, []byte("%PDF-1.7")) {
		t.Fatalf("expected %%PDF-1.7 header")
	}
	if len(pdfBytes) != rec.PDFBytesLen {
		t.Fatalf("pdf_bytes_len mismatch: got %d want %d", rec.PDFBytesLen, len(pdfBytes))
	}

	// Optimistic lock update -> 200 v2
	updPayload := f49.UpdateRequest{
		ExpectedVersion: 1,
		PacketType:      "medication_list",
		Medications:     []string{"Atorvastatin 20mg", "Metformin 500mg"},
	}
	updRec := httptest.NewRecorder()
	h.ServeUpdate(updRec, doJSON(t, http.MethodPut, "/api/v2/gootrjberg/fhir-clinical/update/"+rec.ID, "alpha-op-key", updPayload), rec.ID)
	if updRec.Code != http.StatusOK {
		t.Fatalf("expected 200 update, got %d body=%s", updRec.Code, updRec.Body.String())
	}
	var updated f49.Record
	if err := json.Unmarshal(updRec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("unmarshal updated: %v", err)
	}
	if updated.Version != 2 || !updated.QPDFVerified {
		t.Fatalf("unexpected updated record: version=%d qpdf_verified=%t", updated.Version, updated.QPDFVerified)
	}

	// Stale version update -> 409
	staleRec := httptest.NewRecorder()
	h.ServeUpdate(staleRec, doJSON(t, http.MethodPut, "/api/v2/gootrjberg/fhir-clinical/update/"+rec.ID, "alpha-op-key", updPayload), rec.ID)
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 optimistic lock conflict, got %d", staleRec.Code)
	}
}

func TestFHIRRawCCDAXMLParsingAndInvalidPayload(t *testing.T) {
	h := setupF49(t)

	ccda := `<ClinicalDocument><recordTarget><patient><name><given>Elena</given></name></patient></recordTarget><component><structuredBody><component><section><title>Allergies</title></section></component><component><section><title>Medications</title></section></component></structuredBody></component></ClinicalDocument>`
	req := f49.CreateRequest{
		ClinicalStandard: "CCDA_R21",
		PacketType:       "allergy_card",
		PatientRef:       "ccda-pat-1",
		RawPayload:       ccda,
	}
	rec := httptest.NewRecorder()
	h.ServeCreate(rec, doJSON(t, http.MethodPost, "/api/v2/gootrjberg/fhir-clinical", "alpha-op-key", req))
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 for valid C-CDA XML, got %d body=%s", rec.Code, rec.Body.String())
	}
	var parsed f49.Record
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal ccda record: %v", err)
	}
	if !strings.Contains(parsed.ClinicalHTML, "ClinicalDocument") || len(parsed.ExtractedSections) < 2 {
		t.Fatalf("unexpected C-CDA parse result: sections=%v html=%q", parsed.ExtractedSections, parsed.ClinicalHTML)
	}
	if !parsed.QPDFVerified {
		t.Fatalf("expected C-CDA PDF to be QPDF verified")
	}

	// Malformed raw_payload -> 400
	badReq := f49.CreateRequest{
		ClinicalStandard: "FHIR_R4",
		PacketType:       "lab_panel",
		PatientRef:       "bad-pat-1",
		RawPayload:       "{not-valid-json",
	}
	badRec := httptest.NewRecorder()
	h.ServeCreate(badRec, doJSON(t, http.MethodPost, "/api/v2/gootrjberg/fhir-clinical", "alpha-op-key", badReq))
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for malformed raw_payload, got %d", badRec.Code)
	}
}
