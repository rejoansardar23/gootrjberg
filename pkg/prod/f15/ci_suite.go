// Package f15 implements the R01-F15 Automated Contract, Load & Regression CI Suite HTTP handler.
package f15

import (
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

// DriftReport summarizes the deterministic comparison between expected and observed API routes.
type DriftReport struct {
	ExpectedRoutes   []string `json:"expected_routes"`
	ObservedRoutes   []string `json:"observed_routes"`
	MissingRoutes    []string `json:"missing_routes"`
	UnexpectedRoutes []string `json:"unexpected_routes"`
	DriftCount       int      `json:"drift_count"`
	Verdict          string   `json:"verdict"`
}

// Snapshot represents a persisted CI contract, load, and regression quality snapshot.
type Snapshot struct {
	ID               string            `json:"id"`
	TenantID         string            `json:"tenant_id"`
	FeatureID        string            `json:"feature_id"`
	Version          int64             `json:"version"`
	SuiteName        string            `json:"suite_name"`
	CommitSHA        string            `json:"commit_sha,omitempty"`
	Branch           string            `json:"branch,omitempty"`
	Environment      string            `json:"environment,omitempty"`
	ExpectedRoutes   []string          `json:"expected_routes"`
	ObservedRoutes   []string          `json:"observed_routes"`
	MissingRoutes    []string          `json:"missing_routes"`
	UnexpectedRoutes []string          `json:"unexpected_routes"`
	DriftCount       int               `json:"drift_count"`
	PassedTests      int               `json:"passed_tests"`
	FailedTests      int               `json:"failed_tests"`
	SkippedTests     int               `json:"skipped_tests"`
	P95LatencyMS     float64           `json:"p95_latency_ms,omitempty"`
	Verdict          string            `json:"verdict"`
	Metadata         map[string]string `json:"metadata,omitempty"`
	CreatedBy        string            `json:"created_by"`
	UpdatedBy        string            `json:"updated_by"`
	CreatedAt        time.Time         `json:"created_at"`
	UpdatedAt        time.Time         `json:"updated_at"`
}

// CreateSnapshotRequest defines the strict JSON payload for creating a CI quality snapshot.
type CreateSnapshotRequest struct {
	ID             string            `json:"id,omitempty"`
	SuiteName      string            `json:"suite_name"`
	CommitSHA      string            `json:"commit_sha,omitempty"`
	Branch         string            `json:"branch,omitempty"`
	Environment    string            `json:"environment,omitempty"`
	ExpectedRoutes []string          `json:"expected_routes"`
	ObservedRoutes []string          `json:"observed_routes"`
	PassedTests    int               `json:"passed_tests"`
	FailedTests    int               `json:"failed_tests"`
	SkippedTests   int               `json:"skipped_tests"`
	P95LatencyMS   float64           `json:"p95_latency_ms,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
}

// UpdateSnapshotRequest defines the strict JSON payload for updating a CI quality snapshot.
type UpdateSnapshotRequest struct {
	ExpectedVersion int64             `json:"expected_version"`
	SuiteName       *string           `json:"suite_name,omitempty"`
	CommitSHA       *string           `json:"commit_sha,omitempty"`
	Branch          *string           `json:"branch,omitempty"`
	Environment     *string           `json:"environment,omitempty"`
	ExpectedRoutes  *[]string         `json:"expected_routes,omitempty"`
	ObservedRoutes  *[]string         `json:"observed_routes,omitempty"`
	PassedTests     *int              `json:"passed_tests,omitempty"`
	FailedTests     *int              `json:"failed_tests,omitempty"`
	SkippedTests    *int              `json:"skipped_tests,omitempty"`
	P95LatencyMS    *float64          `json:"p95_latency_ms,omitempty"`
	Metadata        map[string]string `json:"metadata,omitempty"`
}

// ListSnapshotsResponse wraps tenant-scoped CI quality snapshots returned by ServeList.
type ListSnapshotsResponse struct {
	FeatureID string     `json:"feature_id"`
	Items     []Snapshot `json:"items"`
	Count     int        `json:"count"`
}

// DeleteSnapshotResponse confirms a soft-deleted CI quality snapshot.
type DeleteSnapshotResponse struct {
	ID        string `json:"id"`
	FeatureID string `json:"feature_id"`
	Deleted   bool   `json:"deleted"`
}

// Handler serves CRUD endpoints for R01-F15 CI quality snapshots.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

const (
	// TableName is the durable table storing R01-F15 CI quality snapshots.
	TableName = "gootrjberg_ci_quality_snapshots_f15"
	// EventType is the CloudEvents v1.0 type emitted for R01-F15 lifecycle changes.
	EventType = "com.signet.r01.automated_contract_load_regression_ci_suite.v1"
	// FeatureID uniquely identifies Feature 15 across usage ledgers and event streams.
	FeatureID = "R01-F15"

	eventSource         = "/pkg/prod/f15"
	maxRequestBodyBytes = 1 << 20
	createUsageUnits    = 1
	createUsageMicros   = 1000
	updateUsageUnits    = 1
	updateUsageMicros   = 500
)

// NewHandler constructs a Handler wired to durable storage, auth guard, tenant resilience, and event ring.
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

// ComputeSchemaDrift compares expectedRoutes against observedRoutes and returns a fail-closed DriftReport.
func ComputeSchemaDrift(expectedRoutes, observedRoutes []string, failedTests, skippedTests int) DriftReport {
	expectedNorm, expectedSet := normalizeRoutes(expectedRoutes)
	observedNorm, observedSet := normalizeRoutes(observedRoutes)

	missing := make([]string, 0)
	for _, route := range expectedNorm {
		if _, ok := observedSet[route]; !ok {
			missing = append(missing, route)
		}
	}

	unexpected := make([]string, 0)
	for _, route := range observedNorm {
		if _, ok := expectedSet[route]; !ok {
			unexpected = append(unexpected, route)
		}
	}

	driftCount := len(missing) + len(unexpected)
	verdict := "fail"
	if driftCount == 0 && failedTests == 0 && skippedTests == 0 {
		verdict = "pass"
	}

	return DriftReport{
		ExpectedRoutes:   expectedNorm,
		ObservedRoutes:   observedNorm,
		MissingRoutes:    missing,
		UnexpectedRoutes: unexpected,
		DriftCount:       driftCount,
		Verdict:          verdict,
	}
}

// ServeCreate handles POST requests to create a CI quality snapshot with schema-drift evaluation.
func (h *Handler) ServeCreate(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.authorizeAndLimit(w, r, "operator")
	if !ok {
		return
	}

	var req CreateSnapshotRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, maxRequestBodyBytes, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	suiteName := strings.TrimSpace(req.SuiteName)
	if suiteName == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", "suite_name is required")
		return
	}
	if req.PassedTests < 0 || req.FailedTests < 0 || req.SkippedTests < 0 || req.P95LatencyMS < 0 {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", "test counts and p95_latency_ms must be non-negative")
		return
	}

	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	reqHash := prodruntime.ComputeRequestHash(rawBody)
	if idemKey != "" {
		replayed, handled := h.checkIdempotency(w, r, principal.TenantID, "f15:create", idemKey, reqHash)
		if replayed || handled {
			return
		}
	}

	snapshotID := strings.TrimSpace(req.ID)
	if snapshotID == "" {
		snapshotID = "f15_" + uuid.NewString()
	}

	drift := ComputeSchemaDrift(req.ExpectedRoutes, req.ObservedRoutes, req.FailedTests, req.SkippedTests)
	snap := Snapshot{
		ID:               snapshotID,
		TenantID:         principal.TenantID,
		FeatureID:        FeatureID,
		Version:          1,
		SuiteName:        suiteName,
		CommitSHA:        strings.TrimSpace(req.CommitSHA),
		Branch:           strings.TrimSpace(req.Branch),
		Environment:      strings.TrimSpace(req.Environment),
		ExpectedRoutes:   drift.ExpectedRoutes,
		ObservedRoutes:   drift.ObservedRoutes,
		MissingRoutes:    drift.MissingRoutes,
		UnexpectedRoutes: drift.UnexpectedRoutes,
		DriftCount:       drift.DriftCount,
		PassedTests:      req.PassedTests,
		FailedTests:      req.FailedTests,
		SkippedTests:     req.SkippedTests,
		P95LatencyMS:     req.P95LatencyMS,
		Verdict:          drift.Verdict,
		Metadata:         cloneMetadata(req.Metadata),
		CreatedBy:        principal.ActorID,
		UpdatedBy:        principal.ActorID,
	}

	row, err := h.store.CreateRow(r.Context(), TableName, principal.TenantID, snapshotID, snap)
	if err != nil {
		h.writeStoreError(w, err)
		return
	}
	snap.Version = row.Version
	snap.CreatedAt = row.CreatedAt
	snap.UpdatedAt = row.UpdatedAt

	if err := h.recordUsage(r, principal, createUsageUnits, createUsageMicros); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "USAGE_LEDGER_ERROR", "failed to record usage ledger entry")
		return
	}

	h.publishEvent(principal, "created", snap)
	h.saveIdempotency(r, principal.TenantID, "f15:create", idemKey, reqHash, http.StatusCreated, snap)
	prodruntime.WriteJSON(w, http.StatusCreated, snap)
}

// ServeList handles GET requests to list all non-deleted CI quality snapshots for the authenticated tenant.
func (h *Handler) ServeList(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.authorizeAndLimit(w, r, "viewer", "operator")
	if !ok {
		return
	}

	rows, err := h.store.ListRows(r.Context(), TableName, principal.TenantID)
	if err != nil {
		h.writeStoreError(w, err)
		return
	}

	items := make([]Snapshot, 0, len(rows))
	for _, row := range rows {
		snap, decErr := decodeRowSnapshot(row)
		if decErr != nil {
			prodruntime.WriteError(w, http.StatusInternalServerError, "DECODE_ERROR", "failed to decode stored snapshot")
			return
		}
		items = append(items, snap)
	}

	prodruntime.WriteJSON(w, http.StatusOK, ListSnapshotsResponse{
		FeatureID: FeatureID,
		Items:     items,
		Count:     len(items),
	})
}

// ServeGet handles GET requests to retrieve a single tenant-scoped CI quality snapshot by ID.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.authorizeAndLimit(w, r, "viewer", "operator")
	if !ok {
		return
	}

	id := extractResourceID(r)
	if id == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_ID", "snapshot id is required")
		return
	}

	row, err := h.store.GetRow(r.Context(), TableName, principal.TenantID, id)
	if err != nil {
		h.writeStoreError(w, err)
		return
	}

	snap, err := decodeRowSnapshot(row)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "DECODE_ERROR", "failed to decode stored snapshot")
		return
	}

	prodruntime.WriteJSON(w, http.StatusOK, snap)
}

// ServeUpdate handles PUT/PATCH requests to update a CI quality snapshot with optimistic locking.
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.authorizeAndLimit(w, r, "operator")
	if !ok {
		return
	}

	id := extractResourceID(r)
	if id == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_ID", "snapshot id is required")
		return
	}

	var req UpdateSnapshotRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, maxRequestBodyBytes, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}
	if req.ExpectedVersion <= 0 {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", "positive expected_version is required")
		return
	}

	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	reqHash := prodruntime.ComputeRequestHash(rawBody)
	scope := "f15:update:" + id
	if idemKey != "" {
		replayed, handled := h.checkIdempotency(w, r, principal.TenantID, scope, idemKey, reqHash)
		if replayed || handled {
			return
		}
	}

	existingRow, err := h.store.GetRow(r.Context(), TableName, principal.TenantID, id)
	if err != nil {
		h.writeStoreError(w, err)
		return
	}
	snap, err := decodeRowSnapshot(existingRow)
	if err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "DECODE_ERROR", "failed to decode stored snapshot")
		return
	}

	if err := applyUpdate(&snap, req); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
		return
	}

	drift := ComputeSchemaDrift(snap.ExpectedRoutes, snap.ObservedRoutes, snap.FailedTests, snap.SkippedTests)
	snap.ExpectedRoutes = drift.ExpectedRoutes
	snap.ObservedRoutes = drift.ObservedRoutes
	snap.MissingRoutes = drift.MissingRoutes
	snap.UnexpectedRoutes = drift.UnexpectedRoutes
	snap.DriftCount = drift.DriftCount
	snap.Verdict = drift.Verdict
	snap.UpdatedBy = principal.ActorID

	updatedRow, err := h.store.UpdateRow(r.Context(), TableName, principal.TenantID, id, req.ExpectedVersion, snap)
	if err != nil {
		h.writeStoreError(w, err)
		return
	}
	snap.Version = updatedRow.Version
	snap.CreatedAt = updatedRow.CreatedAt
	snap.UpdatedAt = updatedRow.UpdatedAt

	if err := h.recordUsage(r, principal, updateUsageUnits, updateUsageMicros); err != nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "USAGE_LEDGER_ERROR", "failed to record usage ledger entry")
		return
	}

	h.publishEvent(principal, "updated", snap)
	h.saveIdempotency(r, principal.TenantID, scope, idemKey, reqHash, http.StatusOK, snap)
	prodruntime.WriteJSON(w, http.StatusOK, snap)
}

// ServeDelete handles DELETE requests to soft-delete a CI quality snapshot without refunding usage.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.authorizeAndLimit(w, r, "operator")
	if !ok {
		return
	}

	id := extractResourceID(r)
	if id == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_ID", "snapshot id is required")
		return
	}

	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	reqHash := prodruntime.ComputeRequestHash([]byte(r.Method + ":" + id))
	scope := "f15:delete:" + id
	if idemKey != "" {
		replayed, handled := h.checkIdempotency(w, r, principal.TenantID, scope, idemKey, reqHash)
		if replayed || handled {
			return
		}
	}

	if err := h.store.SoftDeleteRow(r.Context(), TableName, principal.TenantID, id); err != nil {
		h.writeStoreError(w, err)
		return
	}

	if h.events != nil {
		ev := prodruntime.NewCloudEvent(
			"evt_"+uuid.NewString(),
			eventSource,
			EventType,
			id,
			principal.TenantID,
			map[string]any{
				"feature_id":  FeatureID,
				"action":      "deleted",
				"snapshot_id": id,
				"actor_id":    principal.ActorID,
			},
		)
		h.events.Publish(principal.TenantID, FeatureID, ev)
	}

	resp := DeleteSnapshotResponse{
		ID:        id,
		FeatureID: FeatureID,
		Deleted:   true,
	}
	h.saveIdempotency(r, principal.TenantID, scope, idemKey, reqHash, http.StatusOK, resp)
	prodruntime.WriteJSON(w, http.StatusOK, resp)
}

func (h *Handler) authorizeAndLimit(w http.ResponseWriter, r *http.Request, roles ...string) (auth.Principal, bool) {
	if h == nil || h.store == nil || h.guard == nil {
		prodruntime.WriteError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "handler dependencies are not initialized")
		return auth.Principal{}, false
	}

	principal, guardErr := h.guard.Authenticate(r.Context(), r, roles...)
	if guardErr != nil {
		auth.WriteGuardError(w, guardErr)
		return auth.Principal{}, false
	}

	if h.res != nil {
		if h.res.IsCircuitOpen(principal.TenantID) {
			prodruntime.WriteError(w, http.StatusServiceUnavailable, "CIRCUIT_OPEN", "tenant circuit breaker is open")
			return auth.Principal{}, false
		}
		if !h.res.AllowRate(principal.TenantID) {
			prodruntime.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "tenant rate limit exceeded")
			return auth.Principal{}, false
		}
	}

	return principal, true
}

func (h *Handler) checkIdempotency(
	w http.ResponseWriter,
	r *http.Request,
	tenantID, scope, key, reqHash string,
) (bool, bool) {
	prev, err := h.store.CheckIdempotency(r.Context(), tenantID, scope, key, reqHash)
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", err.Error())
			return false, true
		}
		prodruntime.WriteError(w, http.StatusInternalServerError, "IDEMPOTENCY_ERROR", "failed to check idempotency key")
		return false, true
	}
	if prev == nil {
		return false, false
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Idempotency-Replayed", "true")
	prodruntime.WriteJSONReplay(w, http.StatusOK, prev.ResponseJSON)
	return true, true
}

func (h *Handler) saveIdempotency(
	r *http.Request,
	tenantID, scope, key, reqHash string,
	statusCode int,
	payload any,
) {
	if key == "" {
		return
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	_ = h.store.SaveIdempotency(r.Context(), db.IdempotencyRecord{
		TenantID:     tenantID,
		Scope:        scope,
		Key:          key,
		RequestHash:  reqHash,
		StatusCode:   statusCode,
		ResponseJSON: raw,
	})
}

func (h *Handler) recordUsage(r *http.Request, principal auth.Principal, units, costMicros int64) error {
	traceID := strings.TrimSpace(r.Header.Get("X-Trace-ID"))
	if traceID == "" {
		traceID = "tr_" + uuid.NewString()
	}
	return h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    "usage_" + uuid.NewString(),
		TenantID:   principal.TenantID,
		FeatureID:  FeatureID,
		ActorID:    principal.ActorID,
		Units:      units,
		CostMicros: costMicros,
		TraceID:    traceID,
	})
}

func (h *Handler) publishEvent(principal auth.Principal, action string, snap Snapshot) {
	if h.events == nil {
		return
	}
	ev := prodruntime.NewCloudEvent(
		"evt_"+uuid.NewString(),
		eventSource,
		EventType,
		snap.ID,
		principal.TenantID,
		map[string]any{
			"feature_id":  FeatureID,
			"action":      action,
			"snapshot_id": snap.ID,
			"actor_id":    principal.ActorID,
			"version":     snap.Version,
			"suite_name":  snap.SuiteName,
			"drift_count": snap.DriftCount,
			"verdict":     snap.Verdict,
		},
	)
	h.events.Publish(principal.TenantID, FeatureID, ev)
}

func (h *Handler) writeStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, db.ErrNotFound):
		prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "snapshot not found")
	case errors.Is(err, db.ErrConflict):
		prodruntime.WriteError(w, http.StatusConflict, "CONFLICT", err.Error())
	case errors.Is(err, db.ErrInvalidInput):
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
	default:
		prodruntime.WriteError(w, http.StatusInternalServerError, "STORE_ERROR", "durable store operation failed")
	}
}

func applyUpdate(snap *Snapshot, req UpdateSnapshotRequest) error {
	if req.SuiteName != nil {
		trimmed := strings.TrimSpace(*req.SuiteName)
		if trimmed == "" {
			return errors.New("suite_name cannot be empty")
		}
		snap.SuiteName = trimmed
	}
	if req.CommitSHA != nil {
		snap.CommitSHA = strings.TrimSpace(*req.CommitSHA)
	}
	if req.Branch != nil {
		snap.Branch = strings.TrimSpace(*req.Branch)
	}
	if req.Environment != nil {
		snap.Environment = strings.TrimSpace(*req.Environment)
	}
	if req.ExpectedRoutes != nil {
		snap.ExpectedRoutes = append([]string(nil), (*req.ExpectedRoutes)...)
	}
	if req.ObservedRoutes != nil {
		snap.ObservedRoutes = append([]string(nil), (*req.ObservedRoutes)...)
	}
	if req.PassedTests != nil {
		if *req.PassedTests < 0 {
			return errors.New("passed_tests must be non-negative")
		}
		snap.PassedTests = *req.PassedTests
	}
	if req.FailedTests != nil {
		if *req.FailedTests < 0 {
			return errors.New("failed_tests must be non-negative")
		}
		snap.FailedTests = *req.FailedTests
	}
	if req.SkippedTests != nil {
		if *req.SkippedTests < 0 {
			return errors.New("skipped_tests must be non-negative")
		}
		snap.SkippedTests = *req.SkippedTests
	}
	if req.P95LatencyMS != nil {
		if *req.P95LatencyMS < 0 {
			return errors.New("p95_latency_ms must be non-negative")
		}
		snap.P95LatencyMS = *req.P95LatencyMS
	}
	if req.Metadata != nil {
		snap.Metadata = cloneMetadata(req.Metadata)
	}
	return nil
}

func decodeRowSnapshot(row db.EntityRow) (Snapshot, error) {
	var snap Snapshot
	if err := json.Unmarshal(row.Payload, &snap); err != nil {
		return Snapshot{}, err
	}
	snap.ID = row.ID
	snap.TenantID = row.TenantID
	snap.FeatureID = FeatureID
	snap.Version = row.Version
	snap.CreatedAt = row.CreatedAt
	snap.UpdatedAt = row.UpdatedAt
	if snap.ExpectedRoutes == nil {
		snap.ExpectedRoutes = make([]string, 0)
	}
	if snap.ObservedRoutes == nil {
		snap.ObservedRoutes = make([]string, 0)
	}
	if snap.MissingRoutes == nil {
		snap.MissingRoutes = make([]string, 0)
	}
	if snap.UnexpectedRoutes == nil {
		snap.UnexpectedRoutes = make([]string, 0)
	}
	return snap, nil
}

func normalizeRoutes(routes []string) ([]string, map[string]struct{}) {
	set := make(map[string]struct{}, len(routes))
	norm := make([]string, 0, len(routes))
	for _, r := range routes {
		cleaned := strings.TrimSpace(r)
		if cleaned == "" {
			continue
		}
		if _, exists := set[cleaned]; exists {
			continue
		}
		set[cleaned] = struct{}{}
		norm = append(norm, cleaned)
	}
	sort.Strings(norm)
	return norm, set
}

func cloneMetadata(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func extractResourceID(r *http.Request) string {
	if id := strings.TrimSpace(r.PathValue("id")); id != "" {
		return id
	}
	if id := strings.TrimSpace(r.URL.Query().Get("id")); id != "" {
		return id
	}
	trimmedPath := strings.Trim(r.URL.Path, "/")
	if trimmedPath == "" {
		return ""
	}
	parts := strings.Split(trimmedPath, "/")
	return strings.TrimSpace(parts[len(parts)-1])
}
