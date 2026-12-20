// Package f50 implements the production Gootrjberg feature module.
package f50

import (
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
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName implements the TableName contract for this production package.
	TableName = "gootrjberg_locale_sandboxes_f50"
	// EventType implements the EventType contract for this production package.
	EventType = "com.signet.r01.dynamic_multi_currency_locale_sandbox.v1"
	// EventSource implements the EventSource contract for this production package.
	EventSource = "/api/v2/gootrjberg/currency-locale"
	// FeatureID implements the FeatureID contract for this production package.
	FeatureID          = "R01-F50"
	defaultCLDRVersion = "46"
)

type localeFormatSpec struct {
	thousandsSep string
	decimalSep   string
	indianGroup  bool
	symbolAfter  bool
	symbolSpace  bool
}

var localeSpecs = map[string]localeFormatSpec{
	"en-US": {thousandsSep: ",", decimalSep: ".", indianGroup: false, symbolAfter: false, symbolSpace: false},
	"en-GB": {thousandsSep: ",", decimalSep: ".", indianGroup: false, symbolAfter: false, symbolSpace: false},
	"en-IN": {thousandsSep: ",", decimalSep: ".", indianGroup: true, symbolAfter: false, symbolSpace: false},
	"hi-IN": {thousandsSep: ",", decimalSep: ".", indianGroup: true, symbolAfter: false, symbolSpace: false},
	"de-DE": {thousandsSep: ".", decimalSep: ",", indianGroup: false, symbolAfter: true, symbolSpace: true},
	"fr-FR": {thousandsSep: "\u00a0", decimalSep: ",", indianGroup: false, symbolAfter: true, symbolSpace: true},
	"es-ES": {thousandsSep: ".", decimalSep: ",", indianGroup: false, symbolAfter: true, symbolSpace: true},
	"pt-BR": {thousandsSep: ".", decimalSep: ",", indianGroup: false, symbolAfter: false, symbolSpace: true},
	"ja-JP": {thousandsSep: ",", decimalSep: ".", indianGroup: false, symbolAfter: false, symbolSpace: false},
	"zh-CN": {thousandsSep: ",", decimalSep: ".", indianGroup: false, symbolAfter: false, symbolSpace: false},
	"ar-SA": {thousandsSep: ",", decimalSep: ".", indianGroup: false, symbolAfter: true, symbolSpace: true},
	"he-IL": {thousandsSep: ",", decimalSep: ".", indianGroup: false, symbolAfter: true, symbolSpace: true},
}

var allowedCurrencies = map[string]bool{
	"USD": true,
	"EUR": true,
	"GBP": true,
	"JPY": true,
	"INR": true,
	"SAR": true,
	"CHF": true,
	"ILS": true,
	"CNY": true,
	"BRL": true,
}

var currencySymbols = map[string]string{
	"USD": "$",
	"EUR": "€",
	"GBP": "£",
	"JPY": "¥",
	"INR": "₹",
	"SAR": "SAR",
	"CHF": "CHF",
	"ILS": "₪",
	"CNY": "¥",
	"BRL": "R$",
}

// CreateRequest defines the input payload for creating a multi-currency & locale sandbox record.
type CreateRequest struct {
	Locale       string `json:"locale"`
	CurrencyCode string `json:"currency_code"`
	AmountMinor  int64  `json:"amount_minor"`
	CLDRVersion  string `json:"cldr_version"`
	PluralCount  int    `json:"plural_count"`
}

// UpdateRequest updates a locale sandbox record with optimistic locking.
type UpdateRequest struct {
	ExpectedVersion int64  `json:"expected_version"`
	Locale          string `json:"locale,omitempty"`
	CurrencyCode    string `json:"currency_code,omitempty"`
	AmountMinor     *int64 `json:"amount_minor,omitempty"`
	PluralCount     *int   `json:"plural_count,omitempty"`
}

// Record persists a deterministic multi-currency and locale sandbox evaluation.
type Record struct {
	ID                string    `json:"id"`
	TenantID          string    `json:"tenant_id"`
	ActorID           string    `json:"actor_id"`
	Version           int64     `json:"version"`
	Locale            string    `json:"locale"`
	CurrencyCode      string    `json:"currency_code"`
	AmountMinor       int64     `json:"amount_minor"`
	CLDRVersion       string    `json:"cldr_version"`
	PluralCount       int       `json:"plural_count"`
	FormattedAmount   string    `json:"formatted_amount"`
	FormattedPreview  string    `json:"formatted_preview"`
	TextDirection     string    `json:"text_direction"`
	FallbackISOPrefix bool      `json:"fallback_iso_prefix"`
	PluralCategory    string    `json:"plural_category"`
	FormatSHA256      string    `json:"format_sha256"`
	DegradedMode      bool      `json:"degraded_mode"`
	LatencyMS         float64   `json:"latency_ms"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

// Handler serves R01-F50 Dynamic Multi-Currency & Locale Sandbox routes.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler wires R01-F50 with durable storage, auth guard, resilience, and CloudEvents.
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
	locale := strings.TrimSpace(req.Locale)
	currencyCode := strings.TrimSpace(req.CurrencyCode)
	cldrVersion := strings.TrimSpace(req.CLDRVersion)
	if cldrVersion == "" {
		cldrVersion = defaultCLDRVersion
	}
	if err := validateLocaleInput(locale, currencyCode, req.AmountMinor, req.PluralCount); err != nil {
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
	formatted, fallbackISOPrefix := formatCurrency(locale, currencyCode, req.AmountMinor, degraded)
	textDir := detectTextDirection(locale)
	pluralCategory := resolvePluralCategory(locale, req.PluralCount)
	digest := computeFormatSHA256(p.TenantID, locale, currencyCode, req.AmountMinor, cldrVersion, req.PluralCount, formatted, textDir, pluralCategory)

	now := time.Now().UTC()
	id := "f50-" + uuid.NewString()
	rec := Record{
		ID:                id,
		TenantID:          p.TenantID,
		ActorID:           p.ActorID,
		Version:           1,
		Locale:            locale,
		CurrencyCode:      currencyCode,
		AmountMinor:       req.AmountMinor,
		CLDRVersion:       cldrVersion,
		PluralCount:       req.PluralCount,
		FormattedAmount:   formatted,
		FormattedPreview:  formatted,
		TextDirection:     textDir,
		FallbackISOPrefix: fallbackISOPrefix,
		PluralCategory:    pluralCategory,
		FormatSHA256:      digest,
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
		Units:      1,
		CostMicros: 50,
		TraceID:    id,
		CreatedAt:  now,
	})

	h.events.Publish(p.TenantID, id, prodruntime.NewCloudEvent("ev-"+uuid.NewString(), EventSource, EventType, id, p.TenantID, map[string]any{
		"locale":              rec.Locale,
		"currency_code":       rec.CurrencyCode,
		"formatted_amount":    rec.FormattedAmount,
		"formatted_preview":   rec.FormattedPreview,
		"text_direction":      rec.TextDirection,
		"fallback_iso_prefix": rec.FallbackISOPrefix,
		"plural_category":     rec.PluralCategory,
		"format_sha256":       rec.FormatSHA256,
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "locale sandbox not found")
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "locale sandbox not found")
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
	if strings.TrimSpace(req.Locale) != "" {
		rec.Locale = strings.TrimSpace(req.Locale)
	}
	if strings.TrimSpace(req.CurrencyCode) != "" {
		rec.CurrencyCode = strings.TrimSpace(req.CurrencyCode)
	}
	if req.AmountMinor != nil {
		rec.AmountMinor = *req.AmountMinor
	}
	if req.PluralCount != nil {
		rec.PluralCount = *req.PluralCount
	}
	if err := validateLocaleInput(rec.Locale, rec.CurrencyCode, rec.AmountMinor, rec.PluralCount); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}
	degraded := h.res.IsDegraded(p.TenantID) || h.res.IsCircuitOpen(p.TenantID)
	rec.DegradedMode = degraded
	rec.FormattedAmount, rec.FallbackISOPrefix = formatCurrency(rec.Locale, rec.CurrencyCode, rec.AmountMinor, degraded)
	rec.FormattedPreview = rec.FormattedAmount
	rec.TextDirection = detectTextDirection(rec.Locale)
	rec.PluralCategory = resolvePluralCategory(rec.Locale, rec.PluralCount)
	rec.FormatSHA256 = computeFormatSHA256(p.TenantID, rec.Locale, rec.CurrencyCode, rec.AmountMinor, rec.CLDRVersion, rec.PluralCount, rec.FormattedAmount, rec.TextDirection, rec.PluralCategory)
	rec.LatencyMS = float64(time.Since(start).Microseconds()) / 1000.0
	rec.UpdatedAt = time.Now().UTC()
	rec.Version = req.ExpectedVersion + 1

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, rec)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", "optimistic lock conflict")
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "locale sandbox not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	rec.Version = updated.Version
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "locale sandbox not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", err.Error())
		return
	}
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func validateLocaleInput(locale, currencyCode string, amountMinor int64, pluralCount int) error {
	if _, ok := localeSpecs[locale]; !ok {
		return fmt.Errorf("unsupported locale %q", locale)
	}
	if !allowedCurrencies[currencyCode] {
		return fmt.Errorf("unsupported currency_code %q", currencyCode)
	}
	if amountMinor < 0 {
		return errors.New("amount_minor must be >= 0")
	}
	if pluralCount < 0 {
		return errors.New("plural_count must be >= 0")
	}
	return nil
}

func detectTextDirection(locale string) string {
	lang := primaryLanguageSubtag(locale)
	switch lang {
	case "ar", "he", "fa", "ur":
		return "rtl"
	default:
		return "ltr"
	}
}

func primaryLanguageSubtag(locale string) string {
	l := strings.ToLower(strings.TrimSpace(locale))
	if idx := strings.IndexAny(l, "-_"); idx >= 0 {
		return l[:idx]
	}
	return l
}

func formatGroupedInteger(n int64, sep string, indian bool) string {
	s := fmt.Sprintf("%d", n)
	if len(s) <= 3 {
		return s
	}
	if indian {
		tail := s[len(s)-3:]
		head := s[:len(s)-3]
		var groups []string
		for len(head) > 2 {
			groups = append([]string{head[len(head)-2:]}, groups...)
			head = head[:len(head)-2]
		}
		if len(head) > 0 {
			groups = append([]string{head}, groups...)
		}
		groups = append(groups, tail)
		return strings.Join(groups, sep)
	}
	var groups []string
	for len(s) > 3 {
		groups = append([]string{s[len(s)-3:]}, groups...)
		s = s[:len(s)-3]
	}
	if len(s) > 0 {
		groups = append([]string{s}, groups...)
	}
	return strings.Join(groups, sep)
}

func formatCurrency(locale, currencyCode string, amountMinor int64, degraded bool) (string, bool) {
	spec, ok := localeSpecs[locale]
	if !ok {
		spec = localeSpecs["en-US"]
	}
	var numeric string
	if currencyCode == "JPY" {
		numeric = formatGroupedInteger(amountMinor, spec.thousandsSep, spec.indianGroup)
	} else {
		whole := amountMinor / 100
		frac := amountMinor % 100
		numeric = fmt.Sprintf("%s%s%02d", formatGroupedInteger(whole, spec.thousandsSep, spec.indianGroup), spec.decimalSep, frac)
	}
	if degraded {
		return fmt.Sprintf("%s %s", currencyCode, numeric), true
	}
	symbol := currencySymbols[currencyCode]
	if symbol == "" {
		return fmt.Sprintf("%s %s", currencyCode, numeric), true
	}
	space := ""
	if spec.symbolSpace || len([]rune(symbol)) > 1 && symbol != "R$" {
		space = " "
	}
	if spec.symbolAfter {
		return numeric + space + symbol, false
	}
	return symbol + space + numeric, false
}

func resolvePluralCategory(locale string, count int) string {
	if count == 0 {
		return "zero"
	}
	lang := primaryLanguageSubtag(locale)
	switch lang {
	case "ar":
		switch count {
		case 1:
			return "one"
		case 2:
			return "two"
		}
		mod100 := count % 100
		if mod100 >= 3 && mod100 <= 10 {
			return "few"
		}
		if mod100 >= 11 && mod100 <= 99 {
			return "many"
		}
		return "other"
	case "he":
		switch count {
		case 1:
			return "one"
		case 2:
			return "two"
		}
		if count >= 20 && count%10 == 0 {
			return "many"
		}
		return "other"
	case "ja", "zh":
		return "other"
	default:
		if count == 1 {
			return "one"
		}
		return "other"
	}
}

func computeFormatSHA256(tenantID, locale, currencyCode string, amountMinor int64, cldrVersion string, pluralCount int, formattedAmount, textDir, pluralCategory string) string {
	raw := fmt.Sprintf("%s|%s|%s|%d|%s|%d|%s|%s|%s", tenantID, locale, currencyCode, amountMinor, cldrVersion, pluralCount, formattedAmount, textDir, pluralCategory)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}
