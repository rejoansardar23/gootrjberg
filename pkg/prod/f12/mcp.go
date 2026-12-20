// Package f12 implements the production Gootrjberg feature module.
package f12

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName is the durable table identifier for R01-F12 MCP tool invocations.
	TableName = "gootrjberg_mcp_tool_invocations_f12"
	// EventType is the CloudEvents v1.0 type emitted for R01-F12 tool contract transitions.
	EventType = "com.signet.r01.typed_mcp_server_tool_schema_contract.v1"
	// FeatureID identifies Feature 12 in usage ledgers and responses.
	FeatureID = "R01-F12"

	eventSource        = "/prod/f12/mcp"
	maxRequestBodySize = 1 << 20

	// StatePendingApproval indicates an invocation is awaiting human-in-the-loop review.
	StatePendingApproval = "pending_approval"
	// StateApproved indicates an operator approved the invocation for execution.
	StateApproved = "approved"
	// StateRejected indicates an operator rejected the invocation.
	StateRejected = "rejected"
	// StateExecuted indicates the tool invocation completed execution.
	StateExecuted = "executed"
)

var disallowedCapabilities = map[string]struct{}{
	"fs:write":  {},
	"net:raw":   {},
	"proc:exec": {},
}

// ParamSchema defines the strict JSON-Schema type contract for a single tool parameter.
type ParamSchema struct {
	Type        string `json:"type"`
	Description string `json:"description"`
	Required    bool   `json:"required"`
}

// ToolSchema defines a registered MCP tool's strict JSON-Schema contract and approval policy.
type ToolSchema struct {
	Name             string                 `json:"name"`
	Version          string                 `json:"version"`
	Description      string                 `json:"description"`
	Required         []string               `json:"required"`
	Properties       map[string]ParamSchema `json:"properties"`
	AllowedScopes    []string               `json:"allowed_scopes"`
	RequiresApproval bool                   `json:"requires_approval"`
	CostMicros       int64                  `json:"cost_micros"`
}

// CreateInvocationRequest is the strict JSON payload accepted by ServeCreate.
type CreateInvocationRequest struct {
	ToolName        string         `json:"tool_name"`
	Arguments       map[string]any `json:"arguments"`
	Capabilities    []string       `json:"capabilities,omitempty"`
	RequireApproval bool           `json:"require_approval,omitempty"`
}

// UpdateInvocationRequest is the strict JSON payload accepted by ServeUpdate.
type UpdateInvocationRequest struct {
	ExpectedVersion int64  `json:"expected_version"`
	ApprovalState   string `json:"approval_state"`
	Reason          string `json:"reason,omitempty"`
}

type invocationPayload struct {
	ID               string         `json:"id"`
	TenantID         string         `json:"tenant_id"`
	ActorID          string         `json:"actor_id"`
	FeatureID        string         `json:"feature_id"`
	ToolName         string         `json:"tool_name"`
	SchemaVersion    string         `json:"schema_version"`
	Arguments        map[string]any `json:"arguments"`
	Capabilities     []string       `json:"capabilities"`
	RequiresApproval bool           `json:"requires_approval"`
	ApprovalState    string         `json:"approval_state"`
	ApprovedBy       string         `json:"approved_by,omitempty"`
	ApprovalReason   string         `json:"approval_reason,omitempty"`
	ApprovedAt       *time.Time     `json:"approved_at,omitempty"`
	ExecutedAt       *time.Time     `json:"executed_at,omitempty"`
	ProxyOverheadMS  float64        `json:"proxy_overhead_ms"`
}

// InvocationRecord is the HTTP response representation of a persisted MCP tool invocation.
type InvocationRecord struct {
	ID               string         `json:"id"`
	TenantID         string         `json:"tenant_id"`
	ActorID          string         `json:"actor_id"`
	FeatureID        string         `json:"feature_id"`
	Version          int64          `json:"version"`
	ToolName         string         `json:"tool_name"`
	SchemaVersion    string         `json:"schema_version"`
	Arguments        map[string]any `json:"arguments"`
	Capabilities     []string       `json:"capabilities"`
	RequiresApproval bool           `json:"requires_approval"`
	ApprovalState    string         `json:"approval_state"`
	ApprovedBy       string         `json:"approved_by,omitempty"`
	ApprovalReason   string         `json:"approval_reason,omitempty"`
	ApprovedAt       *time.Time     `json:"approved_at,omitempty"`
	ExecutedAt       *time.Time     `json:"executed_at,omitempty"`
	ProxyOverheadMS  float64        `json:"proxy_overhead_ms"`
	CreatedAt        time.Time      `json:"created_at"`
	UpdatedAt        time.Time      `json:"updated_at"`
}

// ListInvocationsResponse is returned by ServeList with tenant-scoped rows and the tool schema catalog.
type ListInvocationsResponse struct {
	FeatureID   string             `json:"feature_id"`
	TenantID    string             `json:"tenant_id"`
	Items       []InvocationRecord `json:"items"`
	Count       int                `json:"count"`
	ToolSchemas []ToolSchema       `json:"tool_schemas"`
}

// DeleteInvocationResponse is returned by ServeDelete confirming soft-delete and immutable ledger preservation.
type DeleteInvocationResponse struct {
	ID                   string `json:"id"`
	TenantID             string `json:"tenant_id"`
	Deleted              bool   `json:"deleted"`
	UsageLedgerPreserved bool   `json:"usage_ledger_preserved"`
}

// Handler serves R01-F12 Typed MCP Server & Tool-Schema Contract endpoints.
type Handler struct {
	store   *db.DurableStore
	guard   *auth.Guard
	res     *prodruntime.TenantResilience
	events  *prodruntime.EventRing
	schemas map[string]ToolSchema
}

// NewHandler constructs an R01-F12 Handler with the built-in strict JSON-Schema tool registry.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{
		store:   store,
		guard:   guard,
		res:     res,
		events:  events,
		schemas: defaultToolSchemas(),
	}
}

func defaultToolSchemas() map[string]ToolSchema {
	return map[string]ToolSchema{
		"pdf.render": {
			Name:        "pdf.render",
			Version:     "1.0.0",
			Description: "Render structured document input into a deterministic PDF artifact.",
			Required:    []string{"template_id", "payload"},
			Properties: map[string]ParamSchema{
				"template_id": {Type: "string", Description: "Registered template identifier", Required: true},
				"payload":     {Type: "object", Description: "Template data payload", Required: true},
				"paper_size":  {Type: "string", Description: "Paper size such as A4 or Letter", Required: false},
				"landscape":   {Type: "boolean", Description: "Render page in landscape orientation", Required: false},
				"dpi":         {Type: "number", Description: "Target rasterization DPI", Required: false},
			},
			AllowedScopes:    []string{"pdf:render"},
			RequiresApproval: false,
			CostMicros:       2500,
		},
		"pdf.merge": {
			Name:        "pdf.merge",
			Version:     "1.0.0",
			Description: "Merge multiple PDF document identifiers into a single ordered PDF.",
			Required:    []string{"document_ids"},
			Properties: map[string]ParamSchema{
				"document_ids":  {Type: "array", Description: "Ordered list of PDF document IDs", Required: true},
				"output_name":   {Type: "string", Description: "Desired merged filename", Required: false},
				"flatten_forms": {Type: "boolean", Description: "Flatten interactive AcroForm fields", Required: false},
			},
			AllowedScopes:    []string{"pdf:merge", "pdf:read"},
			RequiresApproval: false,
			CostMicros:       1500,
		},
		"font.subset": {
			Name:        "font.subset",
			Version:     "1.0.0",
			Description: "Subset font glyphs for deterministic archival PDF embedding.",
			Required:    []string{"font_family", "glyph_ranges"},
			Properties: map[string]ParamSchema{
				"font_family":   {Type: "string", Description: "Canonical font family name", Required: true},
				"glyph_ranges":  {Type: "array", Description: "Unicode glyph ranges to retain", Required: true},
				"embed_license": {Type: "boolean", Description: "Include font license metadata", Required: false},
			},
			AllowedScopes:    []string{"font:subset"},
			RequiresApproval: true,
			CostMicros:       2000,
		},
		"webhook.dispatch": {
			Name:        "webhook.dispatch",
			Version:     "1.0.0",
			Description: "Dispatch a signed outbound webhook event to an allowlisted tenant endpoint.",
			Required:    []string{"target_url", "event_payload"},
			Properties: map[string]ParamSchema{
				"target_url":    {Type: "string", Description: "Allowlisted HTTPS webhook destination", Required: true},
				"event_payload": {Type: "object", Description: "Signed JSON event body", Required: true},
				"timeout_ms":    {Type: "number", Description: "Delivery timeout in milliseconds", Required: false},
				"retry_count":   {Type: "number", Description: "Maximum delivery retry attempts", Required: false},
			},
			AllowedScopes:    []string{"webhook:dispatch"},
			RequiresApproval: true,
			CostMicros:       3000,
		},
	}
}

// ServeCreate validates a typed MCP tool invocation, enforces capability and schema contracts,
// records immutable usage, publishes a CloudEvent, and persists the invocation durably.
func (h *Handler) ServeCreate(w http.ResponseWriter, r *http.Request) {
	start := time.Now()

	principal, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}

	if h.res != nil && !h.res.AllowRate(principal.TenantID) {
		prodruntime.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "tenant rate limit exceeded")
		return
	}

	var req CreateInvocationRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, maxRequestBodySize, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	reqHash := prodruntime.ComputeRequestHash(rawBody)
	if idemKey != "" {
		rec, idemErr := h.store.CheckIdempotency(r.Context(), principal.TenantID, TableName+":create", idemKey, reqHash)
		if idemErr != nil {
			if errors.Is(idemErr, db.ErrConflict) {
				prodruntime.WriteError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", idemErr.Error())
				return
			}
			prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to check idempotency key")
			return
		}
		if rec != nil {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Idempotency-Replayed", "true")
			w.WriteHeader(http.StatusOK)
			prodruntime.WriteJSONReplay(w, http.StatusOK, rec.ResponseJSON)
			return
		}
	}

	capabilities, deniedScope := normalizeAndCheckCapabilities(req.Capabilities)
	if deniedScope != "" {
		prodruntime.WriteError(
			w,
			http.StatusForbidden,
			"CAPABILITY_DENIED",
			fmt.Sprintf("disallowed capability scope %q is forbidden by MCP policy", deniedScope),
		)
		return
	}

	toolName := strings.TrimSpace(req.ToolName)
	schema, ok := h.schemas[toolName]
	if !ok {
		prodruntime.WriteError(
			w,
			http.StatusBadRequest,
			"UNKNOWN_TOOL",
			fmt.Sprintf("tool %q is not registered in the MCP tool schema contract", toolName),
		)
		return
	}

	if err := validateArguments(schema, req.Arguments); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "SCHEMA_VALIDATION_FAILED", err.Error())
		return
	}

	now := time.Now().UTC()
	id := "mcp_" + uuid.NewString()
	requiresApproval := schema.RequiresApproval || req.RequireApproval
	initialState := StateExecuted
	var executedAt *time.Time
	if requiresApproval {
		initialState = StatePendingApproval
	} else {
		executedAt = &now
	}

	overheadMS := float64(time.Since(start).Microseconds()) / 1000.0

	payload := invocationPayload{
		ID:               id,
		TenantID:         principal.TenantID,
		ActorID:          principal.ActorID,
		FeatureID:        FeatureID,
		ToolName:         schema.Name,
		SchemaVersion:    schema.Version,
		Arguments:        req.Arguments,
		Capabilities:     capabilities,
		RequiresApproval: requiresApproval,
		ApprovalState:    initialState,
		ExecutedAt:       executedAt,
		ProxyOverheadMS:  overheadMS,
	}

	row, err := h.store.CreateRow(r.Context(), TableName, principal.TenantID, id, payload)
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "CONFLICT", err.Error())
			return
		}
		if errors.Is(err, db.ErrInvalidInput) {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to persist tool invocation")
		return
	}

	if err := h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "usg_" + uuid.NewString(),
		TenantID:   principal.TenantID,
		FeatureID:  FeatureID,
		ActorID:    principal.ActorID,
		Units:      1,
		CostMicros: schema.CostMicros,
		TraceID:    id,
		CreatedAt:  now,
	}); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to record usage ledger entry")
		return
	}

	h.publishEvent(principal.TenantID, id, map[string]any{
		"action":            "created",
		"invocation_id":     id,
		"tool_name":         schema.Name,
		"approval_state":    initialState,
		"requires_approval": requiresApproval,
		"proxy_overhead_ms": overheadMS,
		"version":           row.Version,
	})

	resp := toInvocationRecord(row, payload)
	if idemKey != "" {
		respBytes, marshalErr := json.Marshal(resp)
		if marshalErr == nil {
			_ = h.store.SaveIdempotency(r.Context(), db.IdempotencyRecord{
				TenantID:     principal.TenantID,
				Scope:        TableName + ":create",
				Key:          idemKey,
				RequestHash:  reqHash,
				StatusCode:   http.StatusCreated,
				ResponseJSON: respBytes,
				CreatedAt:    now,
			})
		}
	}

	prodruntime.WriteJSON(w, http.StatusCreated, resp)
}

// ServeList returns all tenant-scoped MCP tool invocations alongside the registered tool schema catalog.
func (h *Handler) ServeList(w http.ResponseWriter, r *http.Request) {
	principal, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}

	rows, err := h.store.ListRows(r.Context(), TableName, principal.TenantID)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to list tool invocations")
		return
	}

	items := make([]InvocationRecord, 0, len(rows))
	for _, row := range rows {
		var payload invocationPayload
		if unmarshalErr := json.Unmarshal(row.Payload, &payload); unmarshalErr != nil {
			continue
		}
		items = append(items, toInvocationRecord(row, payload))
	}

	prodruntime.WriteJSON(w, http.StatusOK, ListInvocationsResponse{
		FeatureID:   FeatureID,
		TenantID:    principal.TenantID,
		Items:       items,
		Count:       len(items),
		ToolSchemas: h.catalog(),
	})
}

// ServeGet fetches a single tenant-scoped MCP tool invocation by ID.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request, id string) {
	principal, gErr := h.guard.Authenticate(r.Context(), r, "viewer", "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}

	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_ID", "invocation id is required")
		return
	}

	row, err := h.store.GetRow(r.Context(), TableName, principal.TenantID, cleanID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "tool invocation not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to fetch tool invocation")
		return
	}

	var payload invocationPayload
	if err := json.Unmarshal(row.Payload, &payload); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to decode tool invocation")
		return
	}

	prodruntime.WriteJSON(w, http.StatusOK, toInvocationRecord(row, payload))
}

// ServeUpdate advances the human-in-the-loop approval state machine with strict optimistic locking.
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request, id string) {
	principal, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}

	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_ID", "invocation id is required")
		return
	}

	var req UpdateInvocationRequest
	if _, err := prodruntime.DecodeStrictJSON(r.Body, maxRequestBodySize, &req); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	if req.ExpectedVersion <= 0 {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", "expected_version must be greater than 0")
		return
	}

	nextState := strings.ToLower(strings.TrimSpace(req.ApprovalState))
	if nextState == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", "approval_state is required")
		return
	}

	existingRow, err := h.store.GetRow(r.Context(), TableName, principal.TenantID, cleanID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "tool invocation not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to load tool invocation")
		return
	}

	if existingRow.Version != req.ExpectedVersion {
		prodruntime.WriteError(
			w,
			http.StatusConflict,
			"CONFLICT",
			fmt.Sprintf("optimistic lock mismatch: expected version %d, current version %d", req.ExpectedVersion, existingRow.Version),
		)
		return
	}

	var payload invocationPayload
	if err := json.Unmarshal(existingRow.Payload, &payload); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to decode tool invocation")
		return
	}

	if !isValidTransition(payload.ApprovalState, nextState) {
		prodruntime.WriteError(
			w,
			http.StatusBadRequest,
			"INVALID_STATE_TRANSITION",
			fmt.Sprintf("invalid approval state transition from %q to %q", payload.ApprovalState, nextState),
		)
		return
	}

	now := time.Now().UTC()
	prevState := payload.ApprovalState
	payload.ApprovalState = nextState
	switch nextState {
	case StateApproved, StateRejected:
		payload.ApprovedBy = principal.ActorID
		payload.ApprovalReason = strings.TrimSpace(req.Reason)
		payload.ApprovedAt = &now
	case StateExecuted:
		payload.ExecutedAt = &now
	}

	updatedRow, err := h.store.UpdateRow(r.Context(), TableName, principal.TenantID, cleanID, req.ExpectedVersion, payload)
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "CONFLICT", err.Error())
			return
		}
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "tool invocation not found")
			return
		}
		if errors.Is(err, db.ErrInvalidInput) {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to update tool invocation")
		return
	}

	h.publishEvent(principal.TenantID, cleanID, map[string]any{
		"action":         "state_transition",
		"invocation_id":  cleanID,
		"tool_name":      payload.ToolName,
		"previous_state": prevState,
		"approval_state": nextState,
		"actor_id":       principal.ActorID,
		"version":        updatedRow.Version,
	})

	prodruntime.WriteJSON(w, http.StatusOK, toInvocationRecord(updatedRow, payload))
}

// ServeDelete soft-deletes a tenant-scoped MCP tool invocation while preserving immutable usage ledger entries.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request, id string) {
	principal, gErr := h.guard.Authenticate(r.Context(), r, "operator")
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return
	}

	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_ID", "invocation id is required")
		return
	}

	if err := h.store.SoftDeleteRow(r.Context(), TableName, principal.TenantID, cleanID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "tool invocation not found")
			return
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to delete tool invocation")
		return
	}

	h.publishEvent(principal.TenantID, cleanID, map[string]any{
		"action":        "deleted",
		"invocation_id": cleanID,
		"actor_id":      principal.ActorID,
	})

	prodruntime.WriteJSON(w, http.StatusOK, DeleteInvocationResponse{
		ID:                   cleanID,
		TenantID:             principal.TenantID,
		Deleted:              true,
		UsageLedgerPreserved: true,
	})
}

func (h *Handler) catalog() []ToolSchema {
	out := make([]ToolSchema, 0, len(h.schemas))
	for _, s := range h.schemas {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

func (h *Handler) publishEvent(tenantID, subject string, data map[string]any) {
	if h.events == nil {
		return
	}
	ev := prodruntime.NewCloudEvent(
		"evt_"+uuid.NewString(),
		eventSource,
		EventType,
		subject,
		tenantID,
		data,
	)
	h.events.Publish(tenantID, TableName, ev)
}

func normalizeAndCheckCapabilities(raw []string) ([]string, string) {
	out := make([]string, 0, len(raw))
	for _, capScope := range raw {
		norm := strings.ToLower(strings.TrimSpace(capScope))
		if norm == "" {
			continue
		}
		if _, denied := disallowedCapabilities[norm]; denied {
			return nil, norm
		}
		out = append(out, norm)
	}
	return out, ""
}

func validateArguments(schema ToolSchema, args map[string]any) error {
	if args == nil {
		return errors.New("arguments object is required")
	}
	for _, reqField := range schema.Required {
		val, exists := args[reqField]
		if !exists || val == nil {
			return fmt.Errorf("missing required parameter %q for tool %q", reqField, schema.Name)
		}
	}
	for paramName, val := range args {
		prop, allowed := schema.Properties[paramName]
		if !allowed {
			return fmt.Errorf("unknown parameter %q for tool %q", paramName, schema.Name)
		}
		if err := validateParamType(paramName, prop.Type, prop.Required, val); err != nil {
			return err
		}
	}
	return nil
}

func validateParamType(name, expectedType string, required bool, val any) error {
	if val == nil {
		if required {
			return fmt.Errorf("parameter %q cannot be null", name)
		}
		return nil
	}
	switch expectedType {
	case "string":
		s, ok := val.(string)
		if !ok {
			return fmt.Errorf("parameter %q must be of type string", name)
		}
		if required && strings.TrimSpace(s) == "" {
			return fmt.Errorf("required parameter %q cannot be empty", name)
		}
	case "number":
		if _, ok := val.(float64); !ok {
			return fmt.Errorf("parameter %q must be of type number", name)
		}
	case "boolean":
		if _, ok := val.(bool); !ok {
			return fmt.Errorf("parameter %q must be of type boolean", name)
		}
	case "object":
		if _, ok := val.(map[string]any); !ok {
			return fmt.Errorf("parameter %q must be of type object", name)
		}
	case "array":
		arr, ok := val.([]any)
		if !ok {
			return fmt.Errorf("parameter %q must be of type array", name)
		}
		if required && len(arr) == 0 {
			return fmt.Errorf("required parameter %q cannot be empty", name)
		}
	default:
		return fmt.Errorf("unsupported schema type %q for parameter %q", expectedType, name)
	}
	return nil
}

func isValidTransition(from, to string) bool {
	switch from {
	case StatePendingApproval:
		return to == StateApproved || to == StateRejected
	case StateApproved:
		return to == StateExecuted
	default:
		return false
	}
}

func toInvocationRecord(row db.EntityRow, p invocationPayload) InvocationRecord {
	caps := p.Capabilities
	if caps == nil {
		caps = make([]string, 0)
	}
	return InvocationRecord{
		ID:               row.ID,
		TenantID:         row.TenantID,
		ActorID:          p.ActorID,
		FeatureID:        p.FeatureID,
		Version:          row.Version,
		ToolName:         p.ToolName,
		SchemaVersion:    p.SchemaVersion,
		Arguments:        p.Arguments,
		Capabilities:     caps,
		RequiresApproval: p.RequiresApproval,
		ApprovalState:    p.ApprovalState,
		ApprovedBy:       p.ApprovedBy,
		ApprovalReason:   p.ApprovalReason,
		ApprovedAt:       p.ApprovedAt,
		ExecutedAt:       p.ExecutedAt,
		ProxyOverheadMS:  p.ProxyOverheadMS,
		CreatedAt:        row.CreatedAt,
		UpdatedAt:        row.UpdatedAt,
	}
}
