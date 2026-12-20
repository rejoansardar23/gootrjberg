// Package f65 implements R01-F65 Deterministic Clock, Geo & RNG Freeze Sandbox handlers
// with reproducible ISO 32000 PDF artifacts and tenant-isolated binary downloads.
package f65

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
	// TableName is the durable store collection for R01-F65 sandbox records.
	TableName = "gootrjberg_deterministic_sandboxes_f65"
	// EventType is the CloudEvents v1.0 type emitted when a sandbox is frozen.
	EventType = "com.signet.r01.deterministic_clock_geo_rng_freeze_sandbox.v1"
	// EventSource is the CloudEvents v1.0 source URI for R01-F65.
	EventSource = "/api/v2/gootrjberg/deterministic-sandbox"
	// FeatureID identifies R01-F65 in usage ledger and idempotency records.
	FeatureID = "R01-F65"
)

// CreateRequest defines the Deterministic Clock, Geo & RNG Freeze Sandbox request.
type CreateRequest struct {
	DocumentRef            string   `json:"document_ref"`
	FrozenTimestampRFC3339 string   `json:"frozen_timestamp_rfc3339"`
	Timezone               string   `json:"timezone,omitempty"`
	Locale                 string   `json:"locale,omitempty"`
	RNGSeed                *int64   `json:"rng_seed"`
	GeoLat                 float64  `json:"geo_lat,omitempty"`
	GeoLon                 float64  `json:"geo_lon,omitempty"`
	ContentLines           []string `json:"content_lines,omitempty"`
}

// UpdateRequest updates a sandbox configuration with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion        int64  `json:"expected_version"`
	Timezone               string `json:"timezone,omitempty"`
	Locale                 string `json:"locale,omitempty"`
	RNGSeed                *int64 `json:"rng_seed,omitempty"`
	FrozenTimestampRFC3339 string `json:"frozen_timestamp_rfc3339,omitempty"`
}

// Record persists a deterministic sandbox freeze profile, CDP shim, and verified PDF artifact.
type Record struct {
	ID                     string    `json:"id"`
	TenantID               string    `json:"tenant_id"`
	ActorID                string    `json:"actor_id"`
	Version                int64     `json:"version"`
	DocumentRef            string    `json:"document_ref"`
	FrozenTimestampRFC3339 string    `json:"frozen_timestamp_rfc3339"`
	Timezone               string    `json:"timezone"`
	Locale                 string    `json:"locale"`
	RNGSeed                int64     `json:"rng_seed"`
	GeoLat                 float64   `json:"geo_lat"`
	GeoLon                 float64   `json:"geo_lon"`
	ContentLines           []string  `json:"content_lines,omitempty"`
	CDPShimJS              string    `json:"cdp_shim_js"`
	ShimSHA256             string    `json:"shim_sha256"`
	ReproducibleVerified   bool      `json:"reproducible_verified"`
	PDFBytes               int       `json:"pdf_bytes"`
	PDFSHA256              string    `json:"pdf_sha256"`
	QPDFVerified           bool      `json:"qpdf_verified"`
	QPDFEngine             string    `json:"qpdf_engine"`
	DegradedMode           bool      `json:"degraded_mode"`
	LatencyMS              float64   `json:"latency_ms"`
	CreatedAt              time.Time `json:"created_at"`
	UpdatedAt              time.Time `json:"updated_at"`
}

// Handler serves R01-F65 Deterministic Clock, Geo & RNG Freeze Sandbox routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler constructs an R01-F65 HTTP handler backed by the durable store, auth guard, resilience limiter, and event ring.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

// ServeCreate validates a freeze profile, builds and verifies a reproducible PDF artifact, persists it, and returns 201 Created.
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
	spec, err := normalizeCreate(req)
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
	built, err := buildSandbox(r.Context(), spec)
	if err != nil {
		h.res.RecordFailure(p.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "SANDBOX_BUILD_ERROR", err.Error())
		return
	}
	h.res.RecordSuccess(p.TenantID)

	now := time.Now().UTC()
	id := "f65-" + uuid.NewString()
	rec := Record{
		ID:                     id,
		TenantID:               p.TenantID,
		ActorID:                p.ActorID,
		Version:                1,
		DocumentRef:            spec.documentRef,
		FrozenTimestampRFC3339: spec.frozenTimestamp,
		Timezone:               spec.timezone,
		Locale:                 spec.locale,
		RNGSeed:                spec.rngSeed,
		GeoLat:                 spec.geoLat,
		GeoLon:                 spec.geoLon,
		ContentLines:           spec.contentLines,
		CDPShimJS:              built.shimJS,
		ShimSHA256:             built.shimSHA,
		ReproducibleVerified:   built.reproducible,
		PDFBytes:               len(built.pdfBytes),
		PDFSHA256:              built.pdfSHA,
		QPDFVerified:           built.qpdfRes.Valid,
		QPDFEngine:             built.qpdfRes.Engine,
		DegradedMode:           degraded,
		LatencyMS:              float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:              now,
		UpdatedAt:              now,
	}

	if _, err := h.store.SaveArtifact(p.TenantID, "f65", rec.ID, rec.ID+".pdf", "application/pdf", built.pdfBytes); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ARTIFACT_ERROR", err.Error())
		return
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, rec)
	if err != nil {
		_ = h.store.DeleteArtifact(p.TenantID, "f65", rec.ID)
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
		"action":                "sandbox.frozen",
		"document_ref":          rec.DocumentRef,
		"reproducible_verified": rec.ReproducibleVerified,
		"pdf_sha256":            rec.PDFSHA256,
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

// ServeList returns all deterministic sandbox records scoped to the authenticated tenant.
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

// ServeGet returns a sandbox record as JSON, or streams the persisted deterministic PDF artifact when ?download=true.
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "sandbox not found")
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
	if r.URL.Query().Get("download") == "true" {
		prodruntime.ServeArtifactDownload(w, h.store, p.TenantID, "f65", rec.ID)
		return
	}
	rec.Version = row.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeUpdate updates a sandbox profile with optimistic locking, rebuilds the deterministic PDF artifact, and updates disk storage.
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "sandbox not found")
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

	if tsRaw := strings.TrimSpace(req.FrozenTimestampRFC3339); tsRaw != "" {
		parsed, pErr := time.Parse(time.RFC3339, tsRaw)
		if pErr != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "frozen_timestamp_rfc3339 must be valid RFC3339")
			return
		}
		rec.FrozenTimestampRFC3339 = parsed.UTC().Format(time.RFC3339)
	}
	if tz := strings.TrimSpace(req.Timezone); tz != "" {
		rec.Timezone = tz
	}
	if loc := strings.TrimSpace(req.Locale); loc != "" {
		rec.Locale = loc
	}
	if req.RNGSeed != nil {
		rec.RNGSeed = *req.RNGSeed
	}

	frozenTime, err := time.Parse(time.RFC3339, rec.FrozenTimestampRFC3339)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STATE_ERROR", "persisted frozen_timestamp_rfc3339 is invalid")
		return
	}

	spec := sandboxSpec{
		documentRef:     rec.DocumentRef,
		frozenTimestamp: rec.FrozenTimestampRFC3339,
		frozenEpochMS:   frozenTime.UnixMilli(),
		timezone:        rec.Timezone,
		locale:          rec.Locale,
		rngSeed:         rec.RNGSeed,
		geoLat:          rec.GeoLat,
		geoLon:          rec.GeoLon,
		contentLines:    rec.ContentLines,
	}
	built, err := buildSandbox(r.Context(), spec)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "SANDBOX_BUILD_ERROR", err.Error())
		return
	}

	now := time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1
	rec.CDPShimJS = built.shimJS
	rec.ShimSHA256 = built.shimSHA
	rec.ReproducibleVerified = built.reproducible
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
	if _, err := h.store.SaveArtifact(p.TenantID, "f65", rec.ID, rec.ID+".pdf", "application/pdf", built.pdfBytes); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "ARTIFACT_ERROR", err.Error())
		return
	}
	rec.Version = updatedRow.Version
	prodruntime.WriteJSON(w, http.StatusOK, rec)
}

// ServeDelete soft-deletes a sandbox record and removes its persisted PDF artifact.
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
	cleanID := strings.TrimSpace(id)
	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, cleanID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "sandbox not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	_ = h.store.DeleteArtifact(p.TenantID, "f65", cleanID)
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": cleanID, "deleted": true})
}

type sandboxSpec struct {
	documentRef     string
	frozenTimestamp string
	frozenEpochMS   int64
	timezone        string
	locale          string
	rngSeed         int64
	geoLat          float64
	geoLon          float64
	contentLines    []string
}

type sandboxResult struct {
	shimJS       string
	shimSHA      string
	reproducible bool
	pdfBytes     []byte
	pdfSHA       string
	qpdfRes      engine.QPDFCheckResult
}

func normalizeCreate(req CreateRequest) (sandboxSpec, error) {
	docRef := strings.TrimSpace(req.DocumentRef)
	if docRef == "" {
		return sandboxSpec{}, fmt.Errorf("document_ref is required")
	}
	tsRaw := strings.TrimSpace(req.FrozenTimestampRFC3339)
	if tsRaw == "" {
		return sandboxSpec{}, fmt.Errorf("frozen_timestamp_rfc3339 is required")
	}
	frozenTime, err := time.Parse(time.RFC3339, tsRaw)
	if err != nil {
		return sandboxSpec{}, fmt.Errorf("frozen_timestamp_rfc3339 must be valid RFC3339: %w", err)
	}
	if req.RNGSeed == nil {
		return sandboxSpec{}, fmt.Errorf("rng_seed is required")
	}
	if req.GeoLat < -90 || req.GeoLat > 90 {
		return sandboxSpec{}, fmt.Errorf("geo_lat must be between -90 and 90")
	}
	if req.GeoLon < -180 || req.GeoLon > 180 {
		return sandboxSpec{}, fmt.Errorf("geo_lon must be between -180 and 180")
	}
	tz := strings.TrimSpace(req.Timezone)
	if tz == "" {
		tz = "UTC"
	}
	loc := strings.TrimSpace(req.Locale)
	if loc == "" {
		loc = "en-US"
	}
	var lines []string
	if len(req.ContentLines) > 0 {
		lines = make([]string, 0, len(req.ContentLines))
		for _, line := range req.ContentLines {
			lines = append(lines, strings.TrimSpace(line))
		}
	}
	return sandboxSpec{
		documentRef:     docRef,
		frozenTimestamp: frozenTime.UTC().Format(time.RFC3339),
		frozenEpochMS:   frozenTime.UnixMilli(),
		timezone:        tz,
		locale:          loc,
		rngSeed:         *req.RNGSeed,
		geoLat:          req.GeoLat,
		geoLon:          req.GeoLon,
		contentLines:    lines,
	}, nil
}

func buildSandbox(ctx context.Context, spec sandboxSpec) (sandboxResult, error) {
	canonical1, shim1, pdf1, pdfSHA1, reproHash1, err := renderDeterministicPass(spec)
	if err != nil {
		return sandboxResult{}, err
	}
	canonical2, shim2, pdf2, pdfSHA2, reproHash2, err := renderDeterministicPass(spec)
	if err != nil {
		return sandboxResult{}, err
	}
	reproducible := canonical1 == canonical2 &&
		shim1 == shim2 &&
		bytes.Equal(pdf1, pdf2) &&
		pdfSHA1 == pdfSHA2 &&
		reproHash1 == reproHash2
	if !reproducible {
		return sandboxResult{}, fmt.Errorf("deterministic reproducibility check failed")
	}

	qpdfRes, err := engine.RunQPDFCheck(ctx, pdf1)
	if err != nil {
		return sandboxResult{}, err
	}
	shimSum := sha256.Sum256([]byte(shim1))
	return sandboxResult{
		shimJS:       shim1,
		shimSHA:      hex.EncodeToString(shimSum[:]),
		reproducible: reproducible,
		pdfBytes:     pdf1,
		pdfSHA:       pdfSHA1,
		qpdfRes:      qpdfRes,
	}, nil
}

func renderDeterministicPass(spec sandboxSpec) (string, string, []byte, string, string, error) {
	canonicalPayload := fmt.Sprintf(
		"doc=%s|ts=%s|epoch_ms=%d|tz=%s|locale=%s|seed=%d|lat=%.6f|lon=%.6f",
		spec.documentRef,
		spec.frozenTimestamp,
		spec.frozenEpochMS,
		spec.timezone,
		spec.locale,
		spec.rngSeed,
		spec.geoLat,
		spec.geoLon,
	)
	shimJS := generateCDPShim(spec)
	shimSum := sha256.Sum256([]byte(shimJS))
	shimSHA := hex.EncodeToString(shimSum[:])

	pageLines := []string{
		"R01-F65 Deterministic Clock, Geo & RNG Freeze Sandbox",
		fmt.Sprintf("Document Ref: %s", spec.documentRef),
		fmt.Sprintf("Frozen Timestamp: %s", spec.frozenTimestamp),
		fmt.Sprintf("Timezone: %s | Locale: %s", spec.timezone, spec.locale),
		fmt.Sprintf("RNG Seed: %d", spec.rngSeed),
		fmt.Sprintf("Geo Coordinates: %.6f, %.6f", spec.geoLat, spec.geoLon),
		fmt.Sprintf("CDP Shim SHA-256: %s", shimSHA),
	}
	for _, line := range spec.contentLines {
		if line != "" {
			pageLines = append(pageLines, line)
		}
	}

	pdfBytes, err := engine.BuildPDF([][]string{pageLines}, engine.PDFOptions{
		Title:             fmt.Sprintf("Deterministic Sandbox — %s", spec.documentRef),
		Subject:           "R01-F65 Frozen Clock Geo RNG Artifact",
		DeterministicSeed: fmt.Sprintf("%s:%d", spec.documentRef, spec.frozenEpochMS),
	})
	if err != nil {
		return "", "", nil, "", "", err
	}

	pdfSum := sha256.Sum256(pdfBytes)
	pdfSHA := hex.EncodeToString(pdfSum[:])

	h := sha256.New()
	h.Write([]byte(canonicalPayload))
	h.Write([]byte("\n"))
	h.Write([]byte(shimJS))
	h.Write([]byte("\n"))
	h.Write(pdfBytes)
	reproHash := hex.EncodeToString(h.Sum(nil))

	return canonicalPayload, shimJS, pdfBytes, pdfSHA, reproHash, nil
}

func generateCDPShim(spec sandboxSpec) string {
	tzJSON, _ := json.Marshal(spec.timezone)
	locJSON, _ := json.Marshal(spec.locale)
	seedU32 := uint32(spec.rngSeed & 0xFFFFFFFF) //#nosec G115 -- intentionally masked to lower 32 bits for Mulberry32 PRNG seed

	return fmt.Sprintf(`// CDP Page.addScriptToEvaluateOnNewDocument deterministic sandbox shim (R01-F65)
(() => {
  const FROZEN_EPOCH_MS = %d;
  const FROZEN_TZ = %s;
  const FROZEN_LOCALE = %s;
  const FROZEN_LAT = %.6f;
  const FROZEN_LON = %.6f;
  let _seed = %d >>> 0;

  // Override Date.now() and new Date()
  const NativeDate = Date;
  function FrozenDate(...args) {
    if (!new.target) {
      return new NativeDate(FROZEN_EPOCH_MS).toString();
    }
    if (args.length === 0) {
      return new NativeDate(FROZEN_EPOCH_MS);
    }
    return new NativeDate(...args);
  }
  Object.setPrototypeOf(FrozenDate, NativeDate);
  FrozenDate.prototype = NativeDate.prototype;
  FrozenDate.now = () => FROZEN_EPOCH_MS;
  FrozenDate.parse = NativeDate.parse;
  FrozenDate.UTC = NativeDate.UTC;
  globalThis.Date = FrozenDate;

  // Override Math.random() with seeded Mulberry32 PRNG
  Math.random = () => {
    _seed = (_seed + 0x6D2B79F5) >>> 0;
    let t = Math.imul(_seed ^ (_seed >>> 15), 1 | _seed);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };

  // Override Intl.DateTimeFormat to pin locale and timezone
  const NativeDateTimeFormat = Intl.DateTimeFormat;
  Intl.DateTimeFormat = function(locales, options) {
    const pinnedOptions = Object.assign({}, options || {}, { timeZone: FROZEN_TZ });
    return new NativeDateTimeFormat(locales || FROZEN_LOCALE, pinnedOptions);
  };
  Intl.DateTimeFormat.prototype = NativeDateTimeFormat.prototype;
  Intl.DateTimeFormat.supportedLocalesOf = NativeDateTimeFormat.supportedLocalesOf;

  // Override navigator.geolocation.getCurrentPosition
  if (typeof navigator !== "undefined" && navigator.geolocation) {
    const frozenPosition = {
      coords: {
        latitude: FROZEN_LAT,
        longitude: FROZEN_LON,
        accuracy: 1,
        altitude: null,
        altitudeAccuracy: null,
        heading: null,
        speed: null,
      },
      timestamp: FROZEN_EPOCH_MS,
    };
    navigator.geolocation.getCurrentPosition = (success) => {
      if (typeof success === "function") {
        success(frozenPosition);
      }
    };
  }
})();`, spec.frozenEpochMS, string(tzJSON), string(locJSON), spec.geoLat, spec.geoLon, seedU32)
}
