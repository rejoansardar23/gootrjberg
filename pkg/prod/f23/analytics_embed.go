// Package f23 implements R01-F23 (R37 Embedded Analytics & Executive Dashboards).
package f23

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName is the durable SQL table for embedded analytics report schedules.
	TableName = "gootrjberg_report_schedules_f23"
	// EventType is the CloudEvents 1.0 type emitted on mutations.
	EventType = "com.signet.r01.r37_embedded_analytics_executive_dashboards.v1"
	// FeatureID identifies this feature in audit and usage ledgers.
	FeatureID = "R01-F23"

	defaultTokenTTLSec = 900
	minTokenTTLSec     = 60
	maxTokenTTLSec     = 3600
	maxRequestBytes    = 64 * 1024
)

var validCadences = map[string]bool{
	"daily":   true,
	"weekly":  true,
	"monthly": true,
}

// ReportSchedule represents a tenant-scoped embedded analytics dashboard schedule.
// Embed tokens are never stored on this struct or persisted in storage.
type ReportSchedule struct {
	ID             string    `json:"id"`
	TenantID       string    `json:"tenant_id"`
	DashboardID    string    `json:"dashboard_id"`
	Cadence        string    `json:"cadence"`
	TokenTTLSec    int       `json:"token_ttl_sec"`
	AllowedWidgets []string  `json:"allowed_widgets"`
	Status         string    `json:"status"`
	Degraded       bool      `json:"degraded"`
	LatencyMS      float64   `json:"latency_ms"`
	Version        int64     `json:"version"`
	CreatedBy      string    `json:"created_by"`
	UpdatedAt      time.Time `json:"updated_at"`
}

type createScheduleRequest struct {
	ID             string   `json:"id,omitempty"`
	DashboardID    string   `json:"dashboard_id"`
	Cadence        string   `json:"cadence"`
	TokenTTLSec    int      `json:"token_ttl_sec,omitempty"`
	AllowedWidgets []string `json:"allowed_widgets"`
	Status         string   `json:"status,omitempty"`
}

type createScheduleResponse struct {
	ReportSchedule
	EmbedTokenOnce string `json:"embed_token_once"`
}

type updateScheduleRequest struct {
	ExpectedVersion int64    `json:"expected_version"`
	DashboardID     string   `json:"dashboard_id,omitempty"`
	Cadence         string   `json:"cadence,omitempty"`
	TokenTTLSec     int      `json:"token_ttl_sec,omitempty"`
	AllowedWidgets  []string `json:"allowed_widgets,omitempty"`
	Status          string   `json:"status,omitempty"`
}

// Handler serves R01-F23 CRUD endpoints and one-time signed embed token minting.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler constructs a production-wired R01-F23 handler.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{store: store, guard: guard, res: res, events: events}
}

func validateWidgets(widgets []string) ([]string, error) {
	if len(widgets) == 0 {
		return nil, errors.New("allowed_widgets must be a non-empty string slice")
	}
	cleaned := make([]string, 0, len(widgets))
	for _, w := range widgets {
		trimmed := strings.TrimSpace(w)
		if trimmed == "" || strings.Contains(trimmed, "..") {
			return nil, errors.New("allowed_widgets entries must be non-empty and must not contain parent traversal")
		}
		cleaned = append(cleaned, trimmed)
	}
	return cleaned, nil
}

func mintEmbedToken(secret, scheduleID, tenantID, dashboardID string, widgets []string, ttlSec int) (string, error) {
	if secret == "" {
		return "", errors.New("GOOTRJBERG_PROD_SIGNING_SECRET is not configured")
	}
	claims := map[string]any{
		"sub":             scheduleID,
		"tenant_id":       tenantID,
		"dashboard_id":    dashboardID,
		"allowed_widgets": widgets,
		"exp":             time.Now().UTC().Add(time.Duration(ttlSec) * time.Second).Unix(),
	}
	claimsBytes, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("marshal embed token claims: %w", err)
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(claimsBytes)
	sig := prodruntime.SignHMACSHA256([]byte(secret), []byte(payloadB64))
	return payloadB64 + "." + sig, nil
}

func (h *Handler) publishEvent(tenantID, subject string, data map[string]any) {
	if h.events == nil {
		return
	}
	ev := prodruntime.NewCloudEvent(
		fmt.Sprintf("evt_%d", time.Now().UnixNano()),
		"/gootrjberg/f23",
		EventType,
		subject,
		tenantID,
		data,
	)
	h.events.Publish(tenantID, FeatureID, ev)
}

// ServeCreate creates a report schedule and returns a one-time signed embed token.
func (h *Handler) ServeCreate(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if !h.res.AllowRate(p.TenantID) {
		prodruntime.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "tenant rate limit exceeded")
		return
	}
	if h.res.IsCircuitOpen(p.TenantID) {
		prodruntime.WriteError(w, http.StatusServiceUnavailable, "CIRCUIT_OPEN", "tenant analytics circuit breaker open")
		return
	}

	var req createScheduleRequest
	raw, err := prodruntime.DecodeStrictJSON(r.Body, maxRequestBytes, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	dashboardID := strings.TrimSpace(req.DashboardID)
	if dashboardID == "" || strings.Contains(dashboardID, "..") {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_DASHBOARD_ID", "dashboard_id is required and must not contain ..")
		return
	}

	cadence := strings.ToLower(strings.TrimSpace(req.Cadence))
	if !validCadences[cadence] {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_CADENCE", "cadence must be daily, weekly, or monthly")
		return
	}

	ttlSec := req.TokenTTLSec
	if ttlSec == 0 {
		ttlSec = defaultTokenTTLSec
	}
	if ttlSec < minTokenTTLSec || ttlSec > maxTokenTTLSec {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_TOKEN_TTL", "token_ttl_sec must be between 60 and 3600")
		return
	}

	widgets, err := validateWidgets(req.AllowedWidgets)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_ALLOWED_WIDGETS", err.Error())
		return
	}

	status := strings.ToLower(strings.TrimSpace(req.Status))
	if status == "" {
		status = "active"
	}
	if status != "active" && status != "paused" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_STATUS", "status must be active or paused")
		return
	}

	reqHash := prodruntime.ComputeRequestHash(raw)
	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if idemKey != "" {
		saved, err := h.store.CheckIdempotency(r.Context(), p.TenantID, FeatureID, idemKey, reqHash)
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", err.Error())
			return
		}
		if err != nil {
			prodruntime.WriteError(w, http.StatusInternalServerError, "STORAGE_ERROR", err.Error())
			return
		}
		if saved != nil {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			code := saved.StatusCode
			if code == 0 {
				code = http.StatusOK
			}
			prodruntime.WriteJSONReplay(w, code, saved.ResponseJSON)
			return
		}
	}

	id := strings.TrimSpace(req.ID)
	if id == "" {
		id = fmt.Sprintf("anl_%d", time.Now().UnixNano())
	}
	if strings.Contains(id, "..") {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_ID", "id must not contain ..")
		return
	}

	signingSecret := strings.TrimSpace(os.Getenv("GOOTRJBERG_PROD_SIGNING_SECRET"))
	embedToken, err := mintEmbedToken(signingSecret, id, p.TenantID, dashboardID, widgets, ttlSec)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "SIGNING_SECRET_UNCONFIGURED", err.Error())
		return
	}

	sched := ReportSchedule{
		ID:             id,
		TenantID:       p.TenantID,
		DashboardID:    dashboardID,
		Cadence:        cadence,
		TokenTTLSec:    ttlSec,
		AllowedWidgets: widgets,
		Status:         status,
		Degraded:       h.res.IsDegraded(p.TenantID),
		LatencyMS:      float64(time.Since(started).Microseconds()) / 1000.0,
		Version:        1,
		CreatedBy:      p.ActorID,
		UpdatedAt:      time.Now().UTC(),
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, sched)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "DUPLICATE_ID", err.Error())
		return
	}
	if err != nil {
		h.res.RecordFailure(p.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORAGE_ERROR", err.Error())
		return
	}
	sched.Version = row.Version

	_ = h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    fmt.Sprintf("usg_%d", time.Now().UnixNano()),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      1,
		CostMicros: 25,
		TraceID:    id,
	})

	if idemKey != "" {
		if schedBytes, mErr := json.Marshal(sched); mErr == nil {
			_ = h.store.SaveIdempotency(r.Context(), db.IdempotencyRecord{
				TenantID:     p.TenantID,
				Scope:        FeatureID,
				Key:          idemKey,
				RequestHash:  reqHash,
				StatusCode:   http.StatusOK,
				ResponseJSON: schedBytes,
			})
		}
	}

	h.publishEvent(p.TenantID, id, map[string]any{
		"id":           sched.ID,
		"dashboard_id": sched.DashboardID,
		"cadence":      sched.Cadence,
		"status":       sched.Status,
		"version":      sched.Version,
	})
	h.res.RecordSuccess(p.TenantID)

	prodruntime.WriteJSON(w, http.StatusCreated, createScheduleResponse{
		ReportSchedule: sched,
		EmbedTokenOnce: embedToken,
	})
}

// ServeList lists all non-deleted report schedules for the authenticated tenant.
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
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORAGE_ERROR", err.Error())
		return
	}
	items := make([]ReportSchedule, 0, len(rows))
	for _, row := range rows {
		var sched ReportSchedule
		if json.Unmarshal(row.Payload, &sched) == nil {
			sched.Version = row.Version
			items = append(items, sched)
		}
	}

	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"feature_id": FeatureID,
		"tenant_id":  p.TenantID,
		"count":      len(items),
		"items":      items,
	})
}

// ServeGet fetches a single tenant-scoped report schedule by ID.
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
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "report schedule not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORAGE_ERROR", err.Error())
		return
	}

	var sched ReportSchedule
	_ = json.Unmarshal(row.Payload, &sched)
	sched.Version = row.Version
	prodruntime.WriteJSON(w, http.StatusOK, sched)
}

// ServeUpdate updates an existing report schedule using optimistic locking.
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request, id string) {
	started := time.Now()
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}
	if !h.res.AllowRate(p.TenantID) {
		prodruntime.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "tenant rate limit exceeded")
		return
	}
	if h.res.IsCircuitOpen(p.TenantID) {
		prodruntime.WriteError(w, http.StatusServiceUnavailable, "CIRCUIT_OPEN", "tenant analytics circuit breaker open")
		return
	}

	var req updateScheduleRequest
	if _, err := prodruntime.DecodeStrictJSON(r.Body, maxRequestBytes, &req); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	if req.ExpectedVersion < 1 {
		prodruntime.WriteError(w, http.StatusBadRequest, "MISSING_VERSION", "expected_version must be >= 1")
		return
	}

	existing, err := h.store.GetRow(r.Context(), TableName, p.TenantID, id)
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "report schedule not found")
		return
	}
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORAGE_ERROR", err.Error())
		return
	}

	var sched ReportSchedule
	_ = json.Unmarshal(existing.Payload, &sched)

	if req.DashboardID != "" {
		dashboardID := strings.TrimSpace(req.DashboardID)
		if dashboardID == "" || strings.Contains(dashboardID, "..") {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_DASHBOARD_ID", "dashboard_id must be non-empty and must not contain ..")
			return
		}
		sched.DashboardID = dashboardID
	}
	if req.Cadence != "" {
		cadence := strings.ToLower(strings.TrimSpace(req.Cadence))
		if !validCadences[cadence] {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_CADENCE", "cadence must be daily, weekly, or monthly")
			return
		}
		sched.Cadence = cadence
	}
	if req.TokenTTLSec != 0 {
		if req.TokenTTLSec < minTokenTTLSec || req.TokenTTLSec > maxTokenTTLSec {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_TOKEN_TTL", "token_ttl_sec must be between 60 and 3600")
			return
		}
		sched.TokenTTLSec = req.TokenTTLSec
	}
	if req.AllowedWidgets != nil {
		widgets, wErr := validateWidgets(req.AllowedWidgets)
		if wErr != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_ALLOWED_WIDGETS", wErr.Error())
			return
		}
		sched.AllowedWidgets = widgets
	}
	if req.Status != "" {
		status := strings.ToLower(strings.TrimSpace(req.Status))
		if status != "active" && status != "paused" {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_STATUS", "status must be active or paused")
			return
		}
		sched.Status = status
	}

	sched.Degraded = h.res.IsDegraded(p.TenantID)
	sched.LatencyMS = float64(time.Since(started).Microseconds()) / 1000.0
	sched.UpdatedAt = time.Now().UTC()

	updated, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, id, req.ExpectedVersion, sched)
	if errors.Is(err, db.ErrConflict) {
		prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
		return
	}
	if errors.Is(err, db.ErrNotFound) {
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "report schedule not found")
		return
	}
	if err != nil {
		h.res.RecordFailure(p.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORAGE_ERROR", err.Error())
		return
	}

	sched.Version = updated.Version
	h.publishEvent(p.TenantID, id, map[string]any{
		"id":           sched.ID,
		"dashboard_id": sched.DashboardID,
		"cadence":      sched.Cadence,
		"status":       sched.Status,
		"version":      sched.Version,
	})
	h.res.RecordSuccess(p.TenantID)
	prodruntime.WriteJSON(w, http.StatusOK, sched)
}

// ServeDelete soft-deletes a tenant-scoped report schedule without refunding immutable usage ledger entries.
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
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "report schedule not found")
			return
		}
		h.res.RecordFailure(p.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORAGE_ERROR", err.Error())
		return
	}

	// Usage ledger is immutable: deleting a report schedule never refunds consumed units.
	h.publishEvent(p.TenantID, id, map[string]any{"id": id, "deleted": true})
	h.res.RecordSuccess(p.TenantID)
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{"id": id, "deleted": true})
}
