// Package f66 implements the R01-F66 multi-layer PDF Optional Content Groups (OCG) generator.
package f66

import (
	"bytes"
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
	// TableName is the durable store table name for R01-F66 OCG document records.
	TableName = "gootrjberg_ocg_layers_f66"
	// EventType is the CloudEvents type emitted by R01-F66.
	EventType = "com.signet.r01.multi_layer_optional_content_groups_ocg.v1"
	// EventSource is the HTTP route prefix and CloudEvents source for R01-F66.
	EventSource = "/api/v2/gootrjberg/pdf-ocg-layers"
	// FeatureID identifies the R01-F66 feature in usage ledgers and idempotency records.
	FeatureID = "R01-F66"
)

var allowedUsageModes = map[string]bool{
	"both":        true,
	"print_only":  true,
	"screen_only": true,
}

// LayerSpec defines a single Optional Content Group (OCG) layer in a PDF.
type LayerSpec struct {
	Name           string `json:"name"`
	Content        string `json:"content"`
	DefaultVisible bool   `json:"default_visible"`
	UsageMode      string `json:"usage_mode,omitempty"`
	Language       string `json:"language,omitempty"`
}

// CreateRequest defines the Multi-Layer Optional Content Groups (OCG) creation request.
type CreateRequest struct {
	DocumentTitle string      `json:"document_title"`
	Layers        []LayerSpec `json:"layers"`
}

// UpdateRequest updates an OCG PDF record with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64       `json:"expected_version"`
	DocumentTitle   string      `json:"document_title,omitempty"`
	Layers          []LayerSpec `json:"layers,omitempty"`
}

// Record persists a multi-layer OCG PDF record with QPDF verification metadata.
type Record struct {
	ID                  string      `json:"id"`
	TenantID            string      `json:"tenant_id"`
	ActorID             string      `json:"actor_id"`
	Version             int64       `json:"version"`
	DocumentTitle       string      `json:"document_title"`
	Layers              []LayerSpec `json:"layers"`
	LayerCount          int         `json:"layer_count"`
	VisibleLayers       int         `json:"visible_layers"`
	HiddenLayers        int         `json:"hidden_layers"`
	OCPropertiesPresent bool        `json:"oc_properties_present"`
	PDFBytes            int         `json:"pdf_bytes"`
	PDFSHA256           string      `json:"pdf_sha256"`
	QPDFVerified        bool        `json:"qpdf_verified"`
	QPDFEngine          string      `json:"qpdf_engine"`
	DegradedMode        bool        `json:"degraded_mode"`
	LatencyMS           float64     `json:"latency_ms"`
	CreatedAt           time.Time   `json:"created_at"`
	UpdatedAt           time.Time   `json:"updated_at"`
}

// Handler serves R01-F66 Multi-Layer Optional Content Groups (OCG) routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F66 with durable storage, auth guard, resilience, and CloudEvents.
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
	built, err := buildAndVerifyOCGPDF(r.Context(), norm.DocumentTitle, norm.Layers)
	if err != nil {
		h.res.RecordFailure(p.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "OCG_BUILD_ERROR", err.Error())
		return
	}
	h.res.RecordSuccess(p.TenantID)

	now := time.Now().UTC()
	id := "f66-" + uuid.NewString()
	rec := Record{
		ID:                  id,
		TenantID:            p.TenantID,
		ActorID:             p.ActorID,
		Version:             1,
		DocumentTitle:       norm.DocumentTitle,
		Layers:              norm.Layers,
		LayerCount:          len(norm.Layers),
		VisibleLayers:       built.visibleCount,
		HiddenLayers:        built.hiddenCount,
		OCPropertiesPresent: built.ocPropertiesPresent,
		PDFBytes:            len(built.pdfBytes),
		PDFSHA256:           built.pdfSHA,
		QPDFVerified:        built.qpdfRes.Valid,
		QPDFEngine:          built.qpdfRes.Engine,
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
	if _, err := h.store.SaveArtifact(p.TenantID, "f66", rec.ID, rec.ID+".pdf", "application/pdf", built.pdfBytes); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ARTIFACT_ERROR", err.Error())
		return
	}

	units := int64(len(norm.Layers))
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
		"action":                "ocg_pdf.created",
		"layer_count":           rec.LayerCount,
		"visible_layers":        rec.VisibleLayers,
		"hidden_layers":         rec.HiddenLayers,
		"oc_properties_present": rec.OCPropertiesPresent,
		"qpdf_verified":         rec.QPDFVerified,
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "ocg document not found")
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
		prodruntime.ServeArtifactDownload(w, h.store, p.TenantID, "f66", rec.ID)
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "ocg document not found")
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
	if strings.TrimSpace(req.DocumentTitle) != "" {
		rec.DocumentTitle = strings.TrimSpace(req.DocumentTitle)
	}
	if len(req.Layers) > 0 {
		layers, vErr := validateLayers(req.Layers)
		if vErr != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", vErr.Error())
			return
		}
		rec.Layers = layers
	}

	built, err := buildAndVerifyOCGPDF(r.Context(), rec.DocumentTitle, rec.Layers)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "OCG_BUILD_ERROR", err.Error())
		return
	}
	now := time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1
	rec.LayerCount = len(rec.Layers)
	rec.VisibleLayers = built.visibleCount
	rec.HiddenLayers = built.hiddenCount
	rec.OCPropertiesPresent = built.ocPropertiesPresent
	rec.PDFBytes = len(built.pdfBytes)
	rec.PDFSHA256 = built.pdfSHA
	rec.QPDFVerified = built.qpdfRes.Valid
	rec.QPDFEngine = built.qpdfRes.Engine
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
	if _, err := h.store.SaveArtifact(p.TenantID, "f66", rec.ID, rec.ID+".pdf", "application/pdf", built.pdfBytes); err != nil {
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "ocg document not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	_ = h.store.DeleteArtifact(p.TenantID, "f66", strings.TrimSpace(id))
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": strings.TrimSpace(id), "deleted": true})
}

type ocgBuildResult struct {
	pdfBytes            []byte
	pdfSHA              string
	visibleCount        int
	hiddenCount         int
	ocPropertiesPresent bool
	qpdfRes             engine.QPDFCheckResult
}

func buildAndVerifyOCGPDF(ctx context.Context, title string, layers []LayerSpec) (ocgBuildResult, error) {
	pdfBytes, visible, hidden, err := BuildOCGPDF(title, layers)
	if err != nil {
		return ocgBuildResult{}, err
	}
	qpdfRes, err := engine.RunQPDFCheck(ctx, pdfBytes)
	if err != nil {
		return ocgBuildResult{}, err
	}
	sum := sha256.Sum256(pdfBytes)
	return ocgBuildResult{
		pdfBytes:            pdfBytes,
		pdfSHA:              hex.EncodeToString(sum[:]),
		visibleCount:        visible,
		hiddenCount:         hidden,
		ocPropertiesPresent: bytes.Contains(pdfBytes, []byte("/OCProperties")),
		qpdfRes:             qpdfRes,
	}, nil
}

// BuildOCGPDF constructs a pure-Go ISO 32000-1 PDF 1.5 document containing
// /OCProperties catalog metadata (/OCGs, /ON, /OFF, /Order) and /OC marked
// content sections with exact byte-accurate xref offsets.
func BuildOCGPDF(title string, layers []LayerSpec) ([]byte, int, int, error) {
	if len(layers) == 0 {
		return nil, 0, 0, fmt.Errorf("at least one layer is required")
	}

	ocgRefs := make([]string, 0, len(layers))
	onRefs := make([]string, 0, len(layers))
	offRefs := make([]string, 0, len(layers))
	propEntries := make([]string, 0, len(layers))
	ocgObjs := make([]string, 0, len(layers))

	var contentBuf bytes.Buffer
	fmt.Fprintf(&contentBuf, "BT\n/F1 14 Tf\n50 750 Td\n(%s) Tj\nET\n", pdfEscapeString(title))

	y := 720
	for i, layer := range layers {
		objNum := 6 + i
		ref := fmt.Sprintf("%d 0 R", objNum)
		resName := fmt.Sprintf("OC%d", i+1)

		ocgRefs = append(ocgRefs, ref)
		if layer.DefaultVisible {
			onRefs = append(onRefs, ref)
		} else {
			offRefs = append(offRefs, ref)
		}
		propEntries = append(propEntries, fmt.Sprintf("/%s %s", resName, ref))

		viewState, printState := "/ON", "/ON"
		switch layer.UsageMode {
		case "print_only":
			viewState = "/OFF"
			printState = "/ON"
		case "screen_only":
			viewState = "/ON"
			printState = "/OFF"
		}
		usageDict := fmt.Sprintf("<< /View << /ViewState %s >> /Print << /PrintState %s >>", viewState, printState)
		if layer.Language != "" {
			usageDict += fmt.Sprintf(" /Language << /Lang (%s) >>", pdfEscapeString(layer.Language))
		}
		usageDict += " >>"

		ocgObj := fmt.Sprintf("<< /Type /OCG /Name (%s) /Usage %s >>", pdfEscapeString(layer.Name), usageDict)
		ocgObjs = append(ocgObjs, ocgObj)

		label := fmt.Sprintf("[%s] %s", layer.Name, layer.Content)
		if layer.Language != "" {
			label = fmt.Sprintf("[%s | %s] %s", layer.Name, layer.Language, layer.Content)
		}
		if y < 50 {
			y = 720
		}
		fmt.Fprintf(&contentBuf, "/OC /%s BDC\nBT\n/F1 10 Tf\n50 %d Td\n(%s) Tj\nET\nEMC\n", resName, y, pdfEscapeString(label))
		y -= 18
	}

	ocgListStr := strings.Join(ocgRefs, " ")
	onListStr := strings.Join(onRefs, " ")
	offListStr := strings.Join(offRefs, " ")
	propListStr := strings.Join(propEntries, " ")

	catalogObj := fmt.Sprintf(
		"<< /Type /Catalog /Pages 2 0 R /OCProperties << /OCGs [%s] /D << /BaseState /OFF /ON [%s] /OFF [%s] /Order [%s] >> >> >>",
		ocgListStr, onListStr, offListStr, ocgListStr,
	)
	pagesObj := "<< /Type /Pages /Kids [3 0 R] /Count 1 >>"
	pageObj := fmt.Sprintf(
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R >> /Properties << %s >> >> /Contents 5 0 R >>",
		propListStr,
	)
	fontObj := "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>"

	streamBytes := contentBuf.Bytes()
	contentObj := fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(streamBytes), string(streamBytes))

	infoObj := fmt.Sprintf(
		"<< /Title (%s) /Subject (Multi-Layer Optional Content Groups PDF) /Producer (Gootrjberg R01-F66) >>",
		pdfEscapeString(title),
	)

	objs := make([]string, 0, 6+len(ocgObjs))
	objs = append(objs, catalogObj, pagesObj, pageObj, fontObj, contentObj)
	objs = append(objs, ocgObjs...)
	objs = append(objs, infoObj)
	infoObjNum := len(objs)

	var buf bytes.Buffer
	buf.WriteString("%PDF-1.5\n%\xe2\xe3\xcf\xd3\n")
	offsets := make([]int, len(objs)+1)
	for i, body := range objs {
		offsets[i+1] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", i+1, body)
	}
	xrefOffset := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n", len(objs)+1)
	buf.WriteString("0000000000 65535 f \n")
	for i := 1; i <= len(objs); i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R /Info %d 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, infoObjNum, xrefOffset)

	return buf.Bytes(), len(onRefs), len(offRefs), nil
}

func pdfEscapeString(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '(':
			b.WriteString(`\(`)
		case ')':
			b.WriteString(`\)`)
		case '\r', '\n', '\t':
			b.WriteByte(' ')
		default:
			if r >= 0x20 && r <= 0x7e {
				b.WriteRune(r)
			} else {
				b.WriteByte(' ')
			}
		}
	}
	return b.String()
}

func normalizeCreate(req CreateRequest) (CreateRequest, error) {
	req.DocumentTitle = strings.TrimSpace(req.DocumentTitle)
	if req.DocumentTitle == "" {
		return req, fmt.Errorf("document_title is required")
	}
	layers, err := validateLayers(req.Layers)
	if err != nil {
		return req, err
	}
	req.Layers = layers
	return req, nil
}

func validateLayers(layers []LayerSpec) ([]LayerSpec, error) {
	if len(layers) == 0 || len(layers) > 50 {
		return nil, fmt.Errorf("layers must contain between 1 and 50 entries")
	}
	seen := make(map[string]bool, len(layers))
	out := make([]LayerSpec, 0, len(layers))
	for i, l := range layers {
		name := strings.TrimSpace(l.Name)
		if name == "" {
			return nil, fmt.Errorf("layer %d requires non-empty name", i+1)
		}
		key := strings.ToLower(name)
		if seen[key] {
			return nil, fmt.Errorf("duplicate layer name %q", name)
		}
		seen[key] = true

		content := strings.TrimSpace(l.Content)
		if content == "" {
			return nil, fmt.Errorf("layer %d requires non-empty content", i+1)
		}

		mode := strings.ToLower(strings.TrimSpace(l.UsageMode))
		if mode == "" {
			mode = "both"
		}
		if !allowedUsageModes[mode] {
			return nil, fmt.Errorf("layer %d unsupported usage_mode %q", i+1, mode)
		}

		out = append(out, LayerSpec{
			Name:           name,
			Content:        content,
			DefaultVisible: l.DefaultVisible,
			UsageMode:      mode,
			Language:       strings.TrimSpace(l.Language),
		})
	}
	return out, nil
}
