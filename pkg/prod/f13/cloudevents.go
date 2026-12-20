// Package f13 implements the production Gootrjberg feature module.
package f13

import (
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
	// TableName is the tenant-scoped durable outbox table for Feature 13.
	TableName = "gootrjberg_cloudevents_outbox_f13"
	// EventType is the canonical CloudEvents v1.0 type for the R03 durable workflow bridge.
	EventType = "com.signet.r01.r03_cloudevents_durable_workflow_bridge.v1"
	// FeatureID identifies Feature 13 in immutable usage ledger entries and responses.
	FeatureID = "R01-F13"

	// DeliveryStatusPending marks a newly enqueued outbox event awaiting dispatch.
	DeliveryStatusPending = "pending"
	// DeliveryStatusDispatched marks an outbox event sent to the downstream workflow runtime.
	DeliveryStatusDispatched = "dispatched"
	// DeliveryStatusAcknowledged marks an outbox event acknowledged by the target workflow.
	DeliveryStatusAcknowledged = "acknowledged"
	// DeliveryStatusDeadLetter marks an outbox event moved to dead-letter storage after failure.
	DeliveryStatusDeadLetter = "dead_letter"

	eventSource  = "/signet/r01/f13/cloudevents"
	maxBodyBytes = int64(1 << 20)
)

// CreateOutboxRequest defines the strict JSON payload for enqueuing a CloudEvents workflow bridge item.
type CreateOutboxRequest struct {
	EventType      string              `json:"event_type"`
	TargetWorkflow string              `json:"target_workflow"`
	Subject        string              `json:"subject,omitempty"`
	CorrelationID  string              `json:"correlation_id,omitempty"`
	DAGEdges       map[string][]string `json:"dag_edges,omitempty"`
	Data           map[string]any      `json:"data,omitempty"`
}

// UpdateOutboxRequest defines the strict JSON payload for optimistic delivery-status transitions.
type UpdateOutboxRequest struct {
	ExpectedVersion int64  `json:"expected_version"`
	DeliveryStatus  string `json:"delivery_status"`
	Reason          string `json:"reason,omitempty"`
}

// OutboxRecord is the durable payload persisted in gootrjberg_cloudevents_outbox_f13.
type OutboxRecord struct {
	ID               string                 `json:"id"`
	TenantID         string                 `json:"tenant_id"`
	FeatureID        string                 `json:"feature_id"`
	ActorID          string                 `json:"actor_id"`
	EventType        string                 `json:"event_type"`
	TargetWorkflow   string                 `json:"target_workflow"`
	Subject          string                 `json:"subject"`
	CorrelationID    string                 `json:"correlation_id,omitempty"`
	DAGEdges         map[string][]string    `json:"dag_edges,omitempty"`
	TopologicalOrder []string               `json:"topological_order"`
	DeliveryStatus   string                 `json:"delivery_status"`
	DeliveryAttempts int                    `json:"delivery_attempts"`
	Reason           string                 `json:"reason,omitempty"`
	EnqueueLatencyMS float64                `json:"enqueue_latency_ms"`
	CloudEvent       prodruntime.CloudEvent `json:"cloud_event"`
	Data             map[string]any         `json:"data,omitempty"`
}

// OutboxResponse is the HTTP API representation of a durable outbox record.
type OutboxResponse struct {
	ID               string                 `json:"id"`
	TenantID         string                 `json:"tenant_id"`
	FeatureID        string                 `json:"feature_id"`
	ActorID          string                 `json:"actor_id"`
	Version          int64                  `json:"version"`
	EventType        string                 `json:"event_type"`
	TargetWorkflow   string                 `json:"target_workflow"`
	Subject          string                 `json:"subject"`
	CorrelationID    string                 `json:"correlation_id,omitempty"`
	DAGEdges         map[string][]string    `json:"dag_edges,omitempty"`
	TopologicalOrder []string               `json:"topological_order"`
	DeliveryStatus   string                 `json:"delivery_status"`
	DeliveryAttempts int                    `json:"delivery_attempts"`
	Reason           string                 `json:"reason,omitempty"`
	EnqueueLatencyMS float64                `json:"enqueue_latency_ms"`
	CloudEvent       prodruntime.CloudEvent `json:"cloud_event"`
	Data             map[string]any         `json:"data,omitempty"`
	CreatedAt        time.Time              `json:"created_at"`
	UpdatedAt        time.Time              `json:"updated_at"`
}

// Handler implements the R01-F13 CloudEvents transactional outbox and DAG workflow bridge HTTP endpoints.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler constructs a production Handler for Feature 13.
func NewHandler(
	store *db.DurableStore,
	guard *auth.Guard,
	res *prodruntime.TenantResilience,
	events *prodruntime.EventRing,
) *Handler {
	return &Handler{
		store:  store,
		guard:  guard,
		res:    res,
		events: events,
	}
}

// ServeCreate validates a workflow DAG, persists a CloudEvents v1.0 outbox record,
// appends immutable usage, publishes to the tenant SSE ring, and returns 201 Created.
func (h *Handler) ServeCreate(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}

	if h.res != nil && !h.res.AllowRate(p.TenantID) {
		prodruntime.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "tenant rate limit exceeded")
		return
	}

	var req CreateOutboxRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, maxBodyBytes, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	reqHash := prodruntime.ComputeRequestHash(rawBody)
	if idemKey != "" {
		existing, err := h.store.CheckIdempotency(r.Context(), p.TenantID, TableName+":create", idemKey, reqHash)
		if err != nil {
			if errors.Is(err, db.ErrConflict) {
				prodruntime.WriteError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", err.Error())
				return
			}
			prodruntime.WriteError(w, http.StatusInternalServerError, "IDEMPOTENCY_ERROR", "failed to check idempotency key")
			return
		}
		if existing != nil {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Idempotent-Replay", "true")
			w.WriteHeader(http.StatusOK)
			prodruntime.WriteJSONReplay(w, http.StatusOK, existing.ResponseJSON)
			return
		}
	}

	eventType := strings.TrimSpace(req.EventType)
	if eventType == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", "event_type is required")
		return
	}
	targetWorkflow := strings.TrimSpace(req.TargetWorkflow)
	if targetWorkflow == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", "target_workflow is required")
		return
	}

	topoOrder, err := prodruntime.ValidateDAG(req.DAGEdges)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "CYCLIC_WORKFLOW_DAG", err.Error())
		return
	}

	id := uuid.NewString()
	subject := strings.TrimSpace(req.Subject)
	if subject == "" {
		subject = targetWorkflow
	}
	correlationID := strings.TrimSpace(req.CorrelationID)

	eventData := make(map[string]any, len(req.Data)+6)
	for k, v := range req.Data {
		eventData[k] = v
	}
	eventData["outbox_id"] = id
	eventData["feature_id"] = FeatureID
	eventData["bridge_event_type"] = EventType
	eventData["target_workflow"] = targetWorkflow
	eventData["delivery_status"] = DeliveryStatusPending
	eventData["topological_order"] = topoOrder

	ev := prodruntime.NewCloudEvent(
		uuid.NewString(),
		eventSource,
		eventType,
		subject,
		p.TenantID,
		eventData,
	)

	enqueueLatencyMS := float64(time.Since(start).Microseconds()) / 1000.0
	record := OutboxRecord{
		ID:               id,
		TenantID:         p.TenantID,
		FeatureID:        FeatureID,
		ActorID:          p.ActorID,
		EventType:        eventType,
		TargetWorkflow:   targetWorkflow,
		Subject:          subject,
		CorrelationID:    correlationID,
		DAGEdges:         req.DAGEdges,
		TopologicalOrder: topoOrder,
		DeliveryStatus:   DeliveryStatusPending,
		DeliveryAttempts: 0,
		EnqueueLatencyMS: enqueueLatencyMS,
		CloudEvent:       ev,
		Data:             req.Data,
	}

	row, err := h.store.CreateRow(r.Context(), TableName, p.TenantID, id, record)
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "CONFLICT", err.Error())
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORAGE_ERROR", "failed to persist outbox record")
		return
	}

	units := int64(1 + len(topoOrder))
	if err := h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    uuid.NewString(),
		TenantID:   p.TenantID,
		FeatureID:  FeatureID,
		ActorID:    p.ActorID,
		Units:      units,
		CostMicros: units * 100,
		TraceID:    id,
		CreatedAt:  time.Now().UTC(),
	}); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "USAGE_LEDGER_ERROR", "failed to append immutable usage entry")
		return
	}

	if h.events != nil {
		h.events.Publish(p.TenantID, id, ev)
	}

	resp := buildResponse(row, record)
	if idemKey != "" {
		respBytes, marshalErr := json.Marshal(resp)
		if marshalErr == nil {
			_ = h.store.SaveIdempotency(r.Context(), db.IdempotencyRecord{
				TenantID:     p.TenantID,
				Scope:        TableName + ":create",
				Key:          idemKey,
				RequestHash:  reqHash,
				StatusCode:   http.StatusCreated,
				ResponseJSON: respBytes,
				CreatedAt:    time.Now().UTC(),
			})
		}
	}

	prodruntime.WriteJSON(w, http.StatusCreated, resp)
}

// ServeList returns all active tenant-scoped CloudEvents outbox records.
func (h *Handler) ServeList(w http.ResponseWriter, r *http.Request) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}

	rows, err := h.store.ListRows(r.Context(), TableName, p.TenantID)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORAGE_ERROR", "failed to list outbox records")
		return
	}

	items := make([]OutboxResponse, 0, len(rows))
	for _, row := range rows {
		resp, err := rowToResponse(row)
		if err != nil {
			prodruntime.WriteError(w, http.StatusInternalServerError, "DECODE_ERROR", "failed to decode outbox record")
			return
		}
		items = append(items, resp)
	}

	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"feature_id": FeatureID,
		"table":      TableName,
		"count":      len(items),
		"items":      items,
	})
}

// ServeGet returns a single tenant-scoped CloudEvents outbox record by ID.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}

	trimmedID := strings.TrimSpace(id)
	if trimmedID == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_ID", "outbox record id is required")
		return
	}

	row, err := h.store.GetRow(r.Context(), TableName, p.TenantID, trimmedID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "outbox record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORAGE_ERROR", "failed to fetch outbox record")
		return
	}

	resp, err := rowToResponse(row)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "DECODE_ERROR", "failed to decode outbox record")
		return
	}

	prodruntime.WriteJSON(w, http.StatusOK, resp)
}

// ServeUpdate transitions an outbox record's delivery_status with optimistic version locking
// and publishes a status-transition CloudEvent to the tenant stream.
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}

	trimmedID := strings.TrimSpace(id)
	if trimmedID == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_ID", "outbox record id is required")
		return
	}

	var req UpdateOutboxRequest
	if _, err := prodruntime.DecodeStrictJSON(r.Body, maxBodyBytes, &req); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	if req.ExpectedVersion <= 0 {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_VERSION", "expected_version must be greater than 0")
		return
	}

	deliveryStatus := strings.TrimSpace(req.DeliveryStatus)
	if !isValidUpdateDeliveryStatus(deliveryStatus) {
		prodruntime.WriteError(
			w,
			http.StatusBadRequest,
			"INVALID_DELIVERY_STATUS",
			"delivery_status must be one of dispatched, acknowledged, or dead_letter",
		)
		return
	}

	existingRow, err := h.store.GetRow(r.Context(), TableName, p.TenantID, trimmedID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "outbox record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORAGE_ERROR", "failed to fetch outbox record")
		return
	}

	var record OutboxRecord
	if err := json.Unmarshal(existingRow.Payload, &record); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "DECODE_ERROR", "failed to decode outbox record")
		return
	}

	prevStatus := record.DeliveryStatus
	record.DeliveryStatus = deliveryStatus
	if deliveryStatus == DeliveryStatusDispatched || deliveryStatus == DeliveryStatusDeadLetter {
		record.DeliveryAttempts++
	}
	if reason := strings.TrimSpace(req.Reason); reason != "" {
		record.Reason = reason
	}

	transitionData := map[string]any{
		"outbox_id":         trimmedID,
		"feature_id":        FeatureID,
		"target_workflow":   record.TargetWorkflow,
		"previous_status":   prevStatus,
		"delivery_status":   deliveryStatus,
		"delivery_attempts": record.DeliveryAttempts,
		"actor_id":          p.ActorID,
	}
	if record.Reason != "" {
		transitionData["reason"] = record.Reason
	}

	ev := prodruntime.NewCloudEvent(
		uuid.NewString(),
		eventSource,
		EventType,
		record.Subject,
		p.TenantID,
		transitionData,
	)
	record.CloudEvent = ev

	updatedRow, err := h.store.UpdateRow(r.Context(), TableName, p.TenantID, trimmedID, req.ExpectedVersion, record)
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
			return
		}
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "outbox record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORAGE_ERROR", "failed to update outbox record")
		return
	}

	if h.events != nil {
		h.events.Publish(p.TenantID, trimmedID, ev)
	}

	prodruntime.WriteJSON(w, http.StatusOK, buildResponse(updatedRow, record))
}

// ServeDelete soft-deletes a tenant-scoped CloudEvents outbox record while preserving immutable usage.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}

	trimmedID := strings.TrimSpace(id)
	if trimmedID == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_ID", "outbox record id is required")
		return
	}

	if err := h.store.SoftDeleteRow(r.Context(), TableName, p.TenantID, trimmedID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "outbox record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORAGE_ERROR", "failed to delete outbox record")
		return
	}

	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"id":         trimmedID,
		"tenant_id":  p.TenantID,
		"feature_id": FeatureID,
		"deleted":    true,
	})
}

// ServeEvents streams tenant-scoped CloudEvents v1.0 frames over text/event-stream with Last-Event-ID replay.
func (h *Handler) ServeEvents(w http.ResponseWriter, r *http.Request, id string) {
	p, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}

	trimmedID := strings.TrimSpace(id)
	if trimmedID == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_ID", "outbox record id is required")
		return
	}

	if _, err := h.store.GetRow(r.Context(), TableName, p.TenantID, trimmedID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "outbox record not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORAGE_ERROR", "failed to verify outbox record")
		return
	}

	lastEventID := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	var stream []prodruntime.CloudEvent
	if h.events != nil {
		stream = h.events.List(p.TenantID, trimmedID, lastEventID)
	}
	prodruntime.WriteSSE(w, stream)
}

func isValidUpdateDeliveryStatus(status string) bool {
	switch status {
	case DeliveryStatusDispatched, DeliveryStatusAcknowledged, DeliveryStatusDeadLetter:
		return true
	default:
		return false
	}
}

func rowToResponse(row db.EntityRow) (OutboxResponse, error) {
	var record OutboxRecord
	if err := json.Unmarshal(row.Payload, &record); err != nil {
		return OutboxResponse{}, fmt.Errorf("decode outbox row %s: %w", row.ID, err)
	}
	return buildResponse(row, record), nil
}

func buildResponse(row db.EntityRow, record OutboxRecord) OutboxResponse {
	return OutboxResponse{
		ID:               row.ID,
		TenantID:         row.TenantID,
		FeatureID:        record.FeatureID,
		ActorID:          record.ActorID,
		Version:          row.Version,
		EventType:        record.EventType,
		TargetWorkflow:   record.TargetWorkflow,
		Subject:          record.Subject,
		CorrelationID:    record.CorrelationID,
		DAGEdges:         record.DAGEdges,
		TopologicalOrder: record.TopologicalOrder,
		DeliveryStatus:   record.DeliveryStatus,
		DeliveryAttempts: record.DeliveryAttempts,
		Reason:           record.Reason,
		EnqueueLatencyMS: record.EnqueueLatencyMS,
		CloudEvent:       record.CloudEvent,
		Data:             record.Data,
		CreatedAt:        row.CreatedAt,
		UpdatedAt:        row.UpdatedAt,
	}
}
