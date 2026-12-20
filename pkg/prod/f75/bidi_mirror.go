// Package f75 implements the production Gootrjberg feature module.
package f75

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName implements the TableName contract for this production package.
	TableName = "gootrjberg_bidi_mirrors_f75"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.automated_bidi_rtl_ltr_mirror_layout_flipper.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/bidi-mirror"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID      = "R01-F75"
	rtlLogicalRule = `[dir="rtl"] { direction: rtl; unicode-bidi: isolate; text-align: start; }`
)

var rtlLocalePrefixes = map[string]bool{
	"ar": true,
	"he": true,
	"ur": true,
	"fa": true,
	"ps": true,
	"sd": true,
	"yi": true,
}

var (
	bidiPropRe = regexp.MustCompile(`(?i)\b(margin-left|margin-right|padding-left|padding-right|border-left|border-right)(\s*:)`)
	bidiValRe  = regexp.MustCompile(`(?i)\b(text-align|float)(\s*:\s*)(left|right)\b`)
)

// CreateRequest defines the Automated BiDi RTL/LTR Mirror-Layout Flipper request.
type CreateRequest struct {
	TemplateName  string   `json:"template_name"`
	TargetLocale  string   `json:"target_locale"`
	AutoMirrorRTL *bool    `json:"auto_mirror_rtl,omitempty"`
	SourceCSS     string   `json:"source_css"`
	TableColumns  []string `json:"table_columns,omitempty"`
}

// UpdateRequest updates a BiDi mirror record with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64    `json:"expected_version"`
	TargetLocale    *string  `json:"target_locale,omitempty"`
	AutoMirrorRTL   *bool    `json:"auto_mirror_rtl,omitempty"`
	SourceCSS       *string  `json:"source_css,omitempty"`
	TableColumns    []string `json:"table_columns,omitempty"`
}

// Record persists an RTL/LTR mirror transformation result.
type Record struct {
	ID                     string    `json:"id"`
	TenantID               string    `json:"tenant_id"`
	ActorID                string    `json:"actor_id"`
	Version                int64     `json:"version"`
	TemplateName           string    `json:"template_name"`
	TargetLocale           string    `json:"target_locale"`
	Direction              string    `json:"direction"`
	AutoMirrorRTL          bool      `json:"auto_mirror_rtl"`
	MirroredCSS            string    `json:"mirrored_css"`
	MirroredCSSSHA256      string    `json:"mirrored_css_sha256"`
	FlippedPropertiesCount int       `json:"flipped_properties_count"`
	MirroredColumns        []string  `json:"mirrored_columns"`
	DegradedMode           bool      `json:"degraded_mode"`
	LatencyMS              float64   `json:"latency_ms"`
	CreatedAt              time.Time `json:"created_at"`
	UpdatedAt              time.Time `json:"updated_at"`
}

// Handler serves R01-F75 Automated BiDi RTL/LTR Mirror-Layout Flipper routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler implements the NewHandler contract for this production package.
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

	req.TemplateName = strings.TrimSpace(req.TemplateName)
	if req.TemplateName == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "template_name is required")
		return
	}
	req.TargetLocale = strings.TrimSpace(req.TargetLocale)
	if req.TargetLocale == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "target_locale is required")
		return
	}
	req.SourceCSS = strings.TrimSpace(req.SourceCSS)
	if req.SourceCSS == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "source_css is required")
		return
	}

	isRTL := isRTLLocale(req.TargetLocale)
	autoMirror := false
	if req.AutoMirrorRTL != nil {
		autoMirror = *req.AutoMirrorRTL
	} else if isRTL {
		autoMirror = true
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
	direction, mirroredCSS, mirroredSHA, flippedCount, mirroredCols := transformBiDi(req.TargetLocale, autoMirror, req.SourceCSS, req.TableColumns)
	h.res.RecordSuccess(p.TenantID)

	now := time.Now().UTC()
	id := "f75-" + uuid.NewString()
	rec := Record{
		ID:                     id,
		TenantID:               p.TenantID,
		ActorID:                p.ActorID,
		Version:                1,
		TemplateName:           req.TemplateName,
		TargetLocale:           req.TargetLocale,
		Direction:              direction,
		AutoMirrorRTL:          autoMirror,
		MirroredCSS:            mirroredCSS,
		MirroredCSSSHA256:      mirroredSHA,
		FlippedPropertiesCount: flippedCount,
		MirroredColumns:        mirroredCols,
		DegradedMode:           degraded,
		LatencyMS:              float64(time.Since(start).Microseconds()) / 1000.0,
		CreatedAt:              now,
		UpdatedAt:              now,
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, rec)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = row.Version

	units := int64(rec.FlippedPropertiesCount)
	if units < 1 {
		units = 1
	}
	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "use-" + uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      units,
		CostMicros: units * 100,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"action":                   "bidi_mirror.created",
		"template_name":            rec.TemplateName,
		"target_locale":            rec.TargetLocale,
		"direction":                rec.Direction,
		"auto_mirror_rtl":          rec.AutoMirrorRTL,
		"flipped_properties_count": rec.FlippedPropertiesCount,
		"mirrored_css_sha256":      rec.MirroredCSSSHA256,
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "bidi mirror record not found")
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "bidi mirror record not found")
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

	nextLocale := rec.TargetLocale
	if req.TargetLocale != nil {
		trimmed := strings.TrimSpace(*req.TargetLocale)
		if trimmed == "" {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "target_locale cannot be empty")
			return
		}
		nextLocale = trimmed
	}

	nextAutoMirror := rec.AutoMirrorRTL
	if req.AutoMirrorRTL != nil {
		nextAutoMirror = *req.AutoMirrorRTL
	} else if req.TargetLocale != nil {
		nextAutoMirror = isRTLLocale(nextLocale)
	}

	// Recover unmirrored CSS when source_css is not provided in the update.
	baseCSS := recoverSourceCSS(rec)
	if req.SourceCSS != nil {
		trimmed := strings.TrimSpace(*req.SourceCSS)
		if trimmed == "" {
			prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", "source_css cannot be empty")
			return
		}
		baseCSS = trimmed
	}

	baseCols := recoverSourceColumns(rec)
	if req.TableColumns != nil {
		baseCols = req.TableColumns
	}

	direction, mirroredCSS, mirroredSHA, flippedCount, mirroredCols := transformBiDi(nextLocale, nextAutoMirror, baseCSS, baseCols)

	now := time.Now().UTC()
	rec.TargetLocale = nextLocale
	rec.Direction = direction
	rec.AutoMirrorRTL = nextAutoMirror
	rec.MirroredCSS = mirroredCSS
	rec.MirroredCSSSHA256 = mirroredSHA
	rec.FlippedPropertiesCount = flippedCount
	rec.MirroredColumns = mirroredCols
	rec.Version = req.ExpectedVersion + 1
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "bidi mirror record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": strings.TrimSpace(id), "deleted": true})
}

func isRTLLocale(locale string) bool {
	norm := strings.ToLower(strings.TrimSpace(locale))
	if norm == "" {
		return false
	}
	// Extract primary language subtag (handles "ar", "ar-SA", "he_IL", etc.).
	if idx := strings.IndexAny(norm, "-_"); idx != -1 {
		norm = norm[:idx]
	}
	return rtlLocalePrefixes[norm]
}

func transformBiDi(locale string, autoMirrorRTL bool, sourceCSS string, tableColumns []string) (direction, mirroredCSS, sha256Hex string, flippedCount int, mirroredColumns []string) {
	rtl := isRTLLocale(locale)
	direction = "ltr"
	if rtl {
		direction = "rtl"
	}

	cols := normalizeColumns(tableColumns)
	if rtl && autoMirrorRTL {
		flipped, count := flipCSSProperties(sourceCSS)
		mirroredCSS = rtlLogicalRule + "\n" + flipped
		flippedCount = count
		mirroredColumns = reverseColumns(cols)
	} else {
		mirroredCSS = sourceCSS
		flippedCount = 0
		mirroredColumns = cols
	}

	sum := sha256.Sum256([]byte(mirroredCSS))
	sha256Hex = hex.EncodeToString(sum[:])
	return direction, mirroredCSS, sha256Hex, flippedCount, mirroredColumns
}

func flipCSSProperties(css string) (string, int) {
	flipped := 0
	out := bidiPropRe.ReplaceAllStringFunc(css, func(match string) string {
		parts := bidiPropRe.FindStringSubmatch(match)
		if len(parts) != 3 {
			return match
		}
		prop := strings.ToLower(parts[1])
		sep := parts[2]
		switch prop {
		case "margin-left":
			flipped++
			return "margin-right" + sep
		case "margin-right":
			flipped++
			return "margin-left" + sep
		case "padding-left":
			flipped++
			return "padding-right" + sep
		case "padding-right":
			flipped++
			return "padding-left" + sep
		case "border-left":
			flipped++
			return "border-right" + sep
		case "border-right":
			flipped++
			return "border-left" + sep
		default:
			return match
		}
	})

	out = bidiValRe.ReplaceAllStringFunc(out, func(match string) string {
		parts := bidiValRe.FindStringSubmatch(match)
		if len(parts) != 4 {
			return match
		}
		prop := strings.ToLower(parts[1])
		sep := parts[2]
		val := strings.ToLower(parts[3])
		switch val {
		case "left":
			flipped++
			return prop + sep + "right"
		case "right":
			flipped++
			return prop + sep + "left"
		default:
			return match
		}
	})

	return out, flipped
}

func normalizeColumns(cols []string) []string {
	if len(cols) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(cols))
	for _, c := range cols {
		t := strings.TrimSpace(c)
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}

func reverseColumns(cols []string) []string {
	if len(cols) == 0 {
		return []string{}
	}
	out := make([]string, len(cols))
	for i := range cols {
		out[i] = cols[len(cols)-1-i]
	}
	return out
}

func recoverSourceCSS(rec Record) string {
	if rec.Direction == "rtl" && rec.AutoMirrorRTL {
		raw := strings.TrimPrefix(rec.MirroredCSS, rtlLogicalRule+"\n")
		unflipped, _ := flipCSSProperties(raw)
		return unflipped
	}
	return rec.MirroredCSS
}

func recoverSourceColumns(rec Record) []string {
	if rec.Direction == "rtl" && rec.AutoMirrorRTL {
		return reverseColumns(rec.MirroredColumns)
	}
	return normalizeColumns(rec.MirroredColumns)
}
