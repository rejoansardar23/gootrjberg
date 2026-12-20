// Package f17 implements the production Gootrjberg feature module.
package f17

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/auth"
	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
	prodruntime "github.com/rejoansardar23/gootrjberg/v9/pkg/prod/runtime"
)

const (
	// TableName is the durable catalog table for R01-F17 storage partitions.
	TableName = "gootrjberg_storage_partition_catalog_f17"
	// EventType is the CloudEvents v1.0 type emitted for R01-F17 partition catalog changes.
	EventType = "com.signet.r01.postgres_object_store_partitioning_backup.v1"
	// FeatureID identifies the R01-F17 feature in usage ledgers and event streams.
	FeatureID = "R01-F17"

	// DefaultShardCount is the default SHA-256 tenant hash shard count.
	DefaultShardCount = 16
	// MaxShardCount caps the number of shards per partition catalog entry.
	MaxShardCount = 4096
	// DefaultRetentionDays is the default backup retention window in days.
	DefaultRetentionDays = 30

	maxRequestBodyBytes = 1 << 20
	eventSource         = "/pkg/prod/f17"
	createUsageUnits    = 1
	createCostMicros    = 100
	updateUsageUnits    = 1
	updateCostMicros    = 50
)

var (
	readRoles   = []string{"admin", "operator", "editor", "writer", "viewer", "reader", "member"}
	writeRoles  = []string{"admin", "operator", "editor", "writer"}
	deleteRoles = []string{"admin", "operator", "editor"}
)

// PartitionCatalog represents a tenant-isolated Postgres/object-store partition and backup catalog entry.
type PartitionCatalog struct {
	ID             string    `json:"id"`
	TenantID       string    `json:"tenant_id"`
	FeatureID      string    `json:"feature_id"`
	PartitionKey   string    `json:"partition_key"`
	ShardIndex     int       `json:"shard_index"`
	ShardCount     int       `json:"shard_count"`
	TimeRange      string    `json:"time_range"`
	BucketName     string    `json:"bucket_name"`
	ObjectPrefix   string    `json:"object_prefix,omitempty"`
	StorageClass   string    `json:"storage_class"`
	RetentionDays  int       `json:"retention_days"`
	BackupSchedule string    `json:"backup_schedule"`
	BackupSHA256   string    `json:"backup_sha256"`
	Status         string    `json:"status"`
	Version        int64     `json:"version"`
	CreatedBy      string    `json:"created_by"`
	UpdatedBy      string    `json:"updated_by"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// CreatePartitionRequest is the strict JSON payload for creating a storage partition catalog entry.
type CreatePartitionRequest struct {
	ID             string `json:"id,omitempty"`
	BucketName     string `json:"bucket_name"`
	TimeRange      string `json:"time_range"`
	ShardCount     int    `json:"shard_count,omitempty"`
	ObjectPrefix   string `json:"object_prefix,omitempty"`
	StorageClass   string `json:"storage_class,omitempty"`
	RetentionDays  int    `json:"retention_days,omitempty"`
	BackupSchedule string `json:"backup_schedule,omitempty"`
	Status         string `json:"status,omitempty"`
}

// UpdatePartitionRequest is the strict JSON payload for updating a storage partition catalog entry.
type UpdatePartitionRequest struct {
	Version         int64  `json:"version,omitempty"`
	ExpectedVersion int64  `json:"expected_version,omitempty"`
	BucketName      string `json:"bucket_name,omitempty"`
	TimeRange       string `json:"time_range,omitempty"`
	ShardCount      int    `json:"shard_count,omitempty"`
	ObjectPrefix    string `json:"object_prefix,omitempty"`
	StorageClass    string `json:"storage_class,omitempty"`
	RetentionDays   int    `json:"retention_days,omitempty"`
	BackupSchedule  string `json:"backup_schedule,omitempty"`
	Status          string `json:"status,omitempty"`
}

// ListPartitionsResponse wraps tenant-scoped storage partition catalog entries.
type ListPartitionsResponse struct {
	FeatureID string             `json:"feature_id"`
	TenantID  string             `json:"tenant_id"`
	Items     []PartitionCatalog `json:"items"`
	Total     int                `json:"total"`
}

type backupDescriptor struct {
	TenantID       string `json:"tenant_id"`
	PartitionKey   string `json:"partition_key"`
	ShardIndex     int    `json:"shard_index"`
	ShardCount     int    `json:"shard_count"`
	TimeRange      string `json:"time_range"`
	BucketName     string `json:"bucket_name"`
	ObjectPrefix   string `json:"object_prefix"`
	StorageClass   string `json:"storage_class"`
	RetentionDays  int    `json:"retention_days"`
	BackupSchedule string `json:"backup_schedule"`
	Status         string `json:"status"`
}

// Handler serves CRUD endpoints for R01-F17 Postgres/Object-Store Partitioning & Backup.
type Handler struct {
	store  *db.DurableStore
	guard  *auth.Guard
	res    *prodruntime.TenantResilience
	events *prodruntime.EventRing
}

// NewHandler constructs a production R01-F17 storage partitioning handler.
func NewHandler(store *db.DurableStore, guard *auth.Guard, res *prodruntime.TenantResilience, events *prodruntime.EventRing) *Handler {
	return &Handler{
		store:  store,
		guard:  guard,
		res:    res,
		events: events,
	}
}

// ComputeTenantShard deterministically maps tenantID to [0, shardCount-1] using SHA-256.
func ComputeTenantShard(tenantID string, shardCount int) int {
	if shardCount <= 0 {
		shardCount = DefaultShardCount
	}
	sum := sha256.Sum256([]byte(tenantID))
	val := binary.BigEndian.Uint64(sum[:8])
	return int(val % uint64(shardCount)) //#nosec G115 -- shardCount is bounded <= 1024
}

// BuildPartitionKey constructs the canonical partition key "p_<shard>_<time_range>".
func BuildPartitionKey(shard int, timeRange string) string {
	return fmt.Sprintf("p_%d_%s", shard, timeRange)
}

// ComputeBackupSHA256 computes a deterministic SHA-256 hex digest over the partition catalog descriptor.
func ComputeBackupSHA256(p PartitionCatalog) string {
	desc := backupDescriptor{
		TenantID:       p.TenantID,
		PartitionKey:   p.PartitionKey,
		ShardIndex:     p.ShardIndex,
		ShardCount:     p.ShardCount,
		TimeRange:      p.TimeRange,
		BucketName:     p.BucketName,
		ObjectPrefix:   p.ObjectPrefix,
		StorageClass:   p.StorageClass,
		RetentionDays:  p.RetentionDays,
		BackupSchedule: p.BackupSchedule,
		Status:         p.Status,
	}
	raw, _ := json.Marshal(desc)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ServeCreate handles POST requests to register a new storage partition and backup descriptor.
func (h *Handler) ServeCreate(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.authorizeAndLimit(w, r, writeRoles...)
	if !ok {
		return
	}

	var req CreatePartitionRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, maxRequestBodyBytes, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	reqHash := prodruntime.ComputeRequestHash(rawBody)
	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	idemScope := FeatureID + ":create"
	if idemKey != "" {
		cached, checkErr := h.store.CheckIdempotency(r.Context(), principal.TenantID, idemScope, idemKey, reqHash)
		if checkErr != nil {
			if errors.Is(checkErr, db.ErrConflict) {
				prodruntime.WriteError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", checkErr.Error())
				return
			}
			h.recordFailure(principal.TenantID)
			prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to check idempotency key")
			return
		}
		if cached != nil {
			writeCachedResponse(w, cached.StatusCode, cached.ResponseJSON)
			return
		}
	}

	bucketName := strings.TrimSpace(req.BucketName)
	if err := validateBucketName(bucketName); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
		return
	}
	timeRange := strings.TrimSpace(req.TimeRange)
	if err := validateTimeRange(timeRange); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
		return
	}
	objectPrefix := strings.TrimSpace(req.ObjectPrefix)
	if objectPrefix != "" {
		if err := validateObjectPrefix(objectPrefix); err != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
			return
		}
	}

	shardCount := req.ShardCount
	if shardCount == 0 {
		shardCount = DefaultShardCount
	}
	if shardCount < 1 || shardCount > MaxShardCount {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", fmt.Sprintf("shard_count must be between 1 and %d", MaxShardCount))
		return
	}

	retentionDays := req.RetentionDays
	if retentionDays == 0 {
		retentionDays = DefaultRetentionDays
	}
	if retentionDays < 1 {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", "retention_days must be positive")
		return
	}

	storageClass := strings.TrimSpace(req.StorageClass)
	if storageClass == "" {
		storageClass = "STANDARD"
	}
	backupSchedule := strings.TrimSpace(req.BackupSchedule)
	if backupSchedule == "" {
		backupSchedule = "0 2 * * *"
	}
	status := strings.TrimSpace(req.Status)
	if status == "" {
		status = "active"
	}

	id := strings.TrimSpace(req.ID)
	if id == "" {
		id = uuid.NewString()
	} else if err := validateResourceID(id); err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
		return
	}

	shardIndex := ComputeTenantShard(principal.TenantID, shardCount)
	partitionKey := BuildPartitionKey(shardIndex, timeRange)

	record := PartitionCatalog{
		ID:             id,
		TenantID:       principal.TenantID,
		FeatureID:      FeatureID,
		PartitionKey:   partitionKey,
		ShardIndex:     shardIndex,
		ShardCount:     shardCount,
		TimeRange:      timeRange,
		BucketName:     bucketName,
		ObjectPrefix:   objectPrefix,
		StorageClass:   storageClass,
		RetentionDays:  retentionDays,
		BackupSchedule: backupSchedule,
		Status:         status,
		Version:        1,
		CreatedBy:      principal.ActorID,
		UpdatedBy:      principal.ActorID,
	}
	record.BackupSHA256 = ComputeBackupSHA256(record)

	row, err := h.store.CreateRow(r.Context(), TableName, principal.TenantID, id, record)
	if err != nil {
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "CONFLICT", err.Error())
			return
		}
		if errors.Is(err, db.ErrInvalidInput) {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
			return
		}
		h.recordFailure(principal.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to create partition catalog entry")
		return
	}

	record.Version = row.Version
	record.CreatedAt = row.CreatedAt
	record.UpdatedAt = row.UpdatedAt

	traceID := requestTraceID(r, id)
	if err := h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    uuid.NewString(),
		TenantID:   principal.TenantID,
		FeatureID:  FeatureID,
		ActorID:    principal.ActorID,
		Units:      createUsageUnits,
		CostMicros: createCostMicros,
		TraceID:    traceID,
		CreatedAt:  time.Now().UTC(),
	}); err != nil {
		h.recordFailure(principal.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to append usage ledger entry")
		return
	}

	respBytes, err := json.Marshal(record)
	if err != nil {
		h.recordFailure(principal.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to encode partition catalog response")
		return
	}

	if idemKey != "" {
		if err := h.store.SaveIdempotency(r.Context(), db.IdempotencyRecord{
			TenantID:     principal.TenantID,
			Scope:        idemScope,
			Key:          idemKey,
			RequestHash:  reqHash,
			StatusCode:   http.StatusCreated,
			ResponseJSON: respBytes,
			CreatedAt:    time.Now().UTC(),
		}); err != nil {
			h.recordFailure(principal.TenantID)
			prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to persist idempotency record")
			return
		}
	}

	h.publishEvent(principal, "created", record)
	h.recordSuccess(principal.TenantID)
	prodruntime.WriteJSON(w, http.StatusCreated, record)
}

// ServeList handles GET requests to list all non-deleted storage partition catalog entries for the tenant.
func (h *Handler) ServeList(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.authorizeAndLimit(w, r, readRoles...)
	if !ok {
		return
	}

	rows, err := h.store.ListRows(r.Context(), TableName, principal.TenantID)
	if err != nil {
		h.recordFailure(principal.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to list partition catalog entries")
		return
	}

	items := make([]PartitionCatalog, 0, len(rows))
	for _, row := range rows {
		item, decodeErr := decodeRow(row)
		if decodeErr != nil {
			h.recordFailure(principal.TenantID)
			prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to decode partition catalog entry")
			return
		}
		items = append(items, item)
	}

	h.recordSuccess(principal.TenantID)
	prodruntime.WriteJSON(w, http.StatusOK, ListPartitionsResponse{
		FeatureID: FeatureID,
		TenantID:  principal.TenantID,
		Items:     items,
		Total:     len(items),
	})
}

// ServeGet handles GET requests to retrieve a single tenant-scoped storage partition catalog entry.
func (h *Handler) ServeGet(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.authorizeAndLimit(w, r, readRoles...)
	if !ok {
		return
	}

	id := extractResourceID(r)
	if id == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", "partition id is required")
		return
	}

	row, err := h.store.GetRow(r.Context(), TableName, principal.TenantID, id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "partition catalog entry not found")
			return
		}
		h.recordFailure(principal.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to fetch partition catalog entry")
		return
	}

	item, err := decodeRow(row)
	if err != nil {
		h.recordFailure(principal.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to decode partition catalog entry")
		return
	}

	h.recordSuccess(principal.TenantID)
	prodruntime.WriteJSON(w, http.StatusOK, item)
}

// ServeUpdate handles PUT/PATCH requests with strict optimistic locking and backup checksum recomputation.
func (h *Handler) ServeUpdate(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.authorizeAndLimit(w, r, writeRoles...)
	if !ok {
		return
	}

	id := extractResourceID(r)
	if id == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", "partition id is required")
		return
	}

	var req UpdatePartitionRequest
	rawBody, err := prodruntime.DecodeStrictJSON(r.Body, maxRequestBodyBytes, &req)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_JSON", err.Error())
		return
	}

	reqHash := prodruntime.ComputeRequestHash(rawBody)
	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	idemScope := FeatureID + ":update:" + id
	if idemKey != "" {
		cached, checkErr := h.store.CheckIdempotency(r.Context(), principal.TenantID, idemScope, idemKey, reqHash)
		if checkErr != nil {
			if errors.Is(checkErr, db.ErrConflict) {
				prodruntime.WriteError(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT", checkErr.Error())
				return
			}
			h.recordFailure(principal.TenantID)
			prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to check idempotency key")
			return
		}
		if cached != nil {
			writeCachedResponse(w, cached.StatusCode, cached.ResponseJSON)
			return
		}
	}

	expectedVersion, err := resolveExpectedVersion(r, req.Version, req.ExpectedVersion)
	if err != nil {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
		return
	}

	existingRow, err := h.store.GetRow(r.Context(), TableName, principal.TenantID, id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "partition catalog entry not found")
			return
		}
		h.recordFailure(principal.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to load partition catalog entry")
		return
	}

	current, err := decodeRow(existingRow)
	if err != nil {
		h.recordFailure(principal.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to decode partition catalog entry")
		return
	}

	if req.BucketName != "" {
		bucketName := strings.TrimSpace(req.BucketName)
		if err := validateBucketName(bucketName); err != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
			return
		}
		current.BucketName = bucketName
	}

	if req.TimeRange != "" {
		timeRange := strings.TrimSpace(req.TimeRange)
		if err := validateTimeRange(timeRange); err != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
			return
		}
		current.TimeRange = timeRange
	}

	if req.ShardCount != 0 {
		if req.ShardCount < 1 || req.ShardCount > MaxShardCount {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", fmt.Sprintf("shard_count must be between 1 and %d", MaxShardCount))
			return
		}
		current.ShardCount = req.ShardCount
	}

	if req.ObjectPrefix != "" {
		objectPrefix := strings.TrimSpace(req.ObjectPrefix)
		if err := validateObjectPrefix(objectPrefix); err != nil {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
			return
		}
		current.ObjectPrefix = objectPrefix
	}

	if req.StorageClass != "" {
		current.StorageClass = strings.TrimSpace(req.StorageClass)
	}

	if req.RetentionDays != 0 {
		if req.RetentionDays < 1 {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", "retention_days must be positive")
			return
		}
		current.RetentionDays = req.RetentionDays
	}

	if req.BackupSchedule != "" {
		current.BackupSchedule = strings.TrimSpace(req.BackupSchedule)
	}

	if req.Status != "" {
		current.Status = strings.TrimSpace(req.Status)
	}

	current.ShardIndex = ComputeTenantShard(principal.TenantID, current.ShardCount)
	current.PartitionKey = BuildPartitionKey(current.ShardIndex, current.TimeRange)
	current.BackupSHA256 = ComputeBackupSHA256(current)
	current.UpdatedBy = principal.ActorID

	updatedRow, err := h.store.UpdateRow(r.Context(), TableName, principal.TenantID, id, expectedVersion, current)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "partition catalog entry not found")
			return
		}
		if errors.Is(err, db.ErrConflict) {
			prodruntime.WriteError(w, http.StatusConflict, "VERSION_CONFLICT", err.Error())
			return
		}
		if errors.Is(err, db.ErrInvalidInput) {
			prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", err.Error())
			return
		}
		h.recordFailure(principal.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to update partition catalog entry")
		return
	}

	current.Version = updatedRow.Version
	current.CreatedAt = updatedRow.CreatedAt
	current.UpdatedAt = updatedRow.UpdatedAt

	traceID := requestTraceID(r, id)
	if err := h.store.AppendUsage(r.Context(), db.UsageLedgerEntry{
		EntryID:    uuid.NewString(),
		TenantID:   principal.TenantID,
		FeatureID:  FeatureID,
		ActorID:    principal.ActorID,
		Units:      updateUsageUnits,
		CostMicros: updateCostMicros,
		TraceID:    traceID,
		CreatedAt:  time.Now().UTC(),
	}); err != nil {
		h.recordFailure(principal.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to append usage ledger entry")
		return
	}

	respBytes, err := json.Marshal(current)
	if err != nil {
		h.recordFailure(principal.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to encode partition catalog response")
		return
	}

	if idemKey != "" {
		if err := h.store.SaveIdempotency(r.Context(), db.IdempotencyRecord{
			TenantID:     principal.TenantID,
			Scope:        idemScope,
			Key:          idemKey,
			RequestHash:  reqHash,
			StatusCode:   http.StatusOK,
			ResponseJSON: respBytes,
			CreatedAt:    time.Now().UTC(),
		}); err != nil {
			h.recordFailure(principal.TenantID)
			prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to persist idempotency record")
			return
		}
	}

	h.publishEvent(principal, "updated", current)
	h.recordSuccess(principal.TenantID)
	prodruntime.WriteJSON(w, http.StatusOK, current)
}

// ServeDelete handles DELETE requests by soft-deleting the catalog entry while preserving the usage ledger.
func (h *Handler) ServeDelete(w http.ResponseWriter, r *http.Request) {
	principal, ok := h.authorizeAndLimit(w, r, deleteRoles...)
	if !ok {
		return
	}

	id := extractResourceID(r)
	if id == "" {
		prodruntime.WriteError(w, http.StatusBadRequest, "INVALID_INPUT", "partition id is required")
		return
	}

	existingRow, err := h.store.GetRow(r.Context(), TableName, principal.TenantID, id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "partition catalog entry not found")
			return
		}
		h.recordFailure(principal.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to fetch partition catalog entry")
		return
	}

	item, err := decodeRow(existingRow)
	if err != nil {
		h.recordFailure(principal.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to decode partition catalog entry")
		return
	}

	if err := h.store.SoftDeleteRow(r.Context(), TableName, principal.TenantID, id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			prodruntime.WriteError(w, http.StatusNotFound, "NOT_FOUND", "partition catalog entry not found")
			return
		}
		h.recordFailure(principal.TenantID)
		prodruntime.WriteError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "failed to delete partition catalog entry")
		return
	}

	item.Status = "deleted"
	item.Version = existingRow.Version + 1
	h.publishEvent(principal, "deleted", item)
	h.recordSuccess(principal.TenantID)
	prodruntime.WriteJSON(w, http.StatusOK, map[string]any{
		"id":            id,
		"tenant_id":     principal.TenantID,
		"feature_id":    FeatureID,
		"partition_key": item.PartitionKey,
		"deleted":       true,
		"status":        "deleted",
	})
}

func (h *Handler) authorizeAndLimit(w http.ResponseWriter, r *http.Request, requiredRoles ...string) (auth.Principal, bool) {
	if h.store == nil || h.guard == nil {
		prodruntime.WriteError(w, http.StatusInternalServerError, "HANDLER_MISCONFIGURED", "handler store and auth guard are required")
		return auth.Principal{}, false
	}

	principal, gErr := h.guard.Authenticate(r.Context(), r, requiredRoles...)
	if gErr != nil {
		auth.WriteGuardError(w, gErr)
		return auth.Principal{}, false
	}

	if h.res != nil {
		if !h.res.AllowRate(principal.TenantID) {
			w.Header().Set("Retry-After", "1")
			prodruntime.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", "tenant rate limit exceeded")
			return auth.Principal{}, false
		}
		if h.res.IsCircuitOpen(principal.TenantID) {
			prodruntime.WriteError(w, http.StatusServiceUnavailable, "CIRCUIT_OPEN", "tenant circuit breaker is open")
			return auth.Principal{}, false
		}
	}

	return principal, true
}

func (h *Handler) recordFailure(tenantID string) {
	if h.res != nil {
		h.res.RecordFailure(tenantID)
	}
}

func (h *Handler) recordSuccess(tenantID string) {
	if h.res != nil {
		h.res.RecordSuccess(tenantID)
	}
}

func (h *Handler) publishEvent(principal auth.Principal, action string, item PartitionCatalog) {
	if h.events == nil {
		return
	}
	ev := prodruntime.NewCloudEvent(
		uuid.NewString(),
		eventSource,
		EventType,
		item.ID,
		principal.TenantID,
		map[string]any{
			"action":        action,
			"feature_id":    FeatureID,
			"table":         TableName,
			"actor_id":      principal.ActorID,
			"partition_id":  item.ID,
			"partition_key": item.PartitionKey,
			"shard_index":   item.ShardIndex,
			"shard_count":   item.ShardCount,
			"time_range":    item.TimeRange,
			"bucket_name":   item.BucketName,
			"backup_sha256": item.BackupSHA256,
			"version":       item.Version,
			"status":        item.Status,
		},
	)
	h.events.Publish(principal.TenantID, FeatureID, ev)
}

func decodeRow(row db.EntityRow) (PartitionCatalog, error) {
	var item PartitionCatalog
	if err := json.Unmarshal(row.Payload, &item); err != nil {
		return PartitionCatalog{}, fmt.Errorf("unmarshal partition catalog payload: %w", err)
	}
	item.ID = row.ID
	item.TenantID = row.TenantID
	item.FeatureID = FeatureID
	item.Version = row.Version
	item.CreatedAt = row.CreatedAt
	item.UpdatedAt = row.UpdatedAt
	return item, nil
}

func extractResourceID(r *http.Request) string {
	if id := strings.TrimSpace(r.PathValue("id")); id != "" {
		return id
	}
	if id := strings.TrimSpace(r.URL.Query().Get("id")); id != "" {
		return id
	}
	trimmed := strings.TrimRight(r.URL.Path, "/")
	if idx := strings.LastIndex(trimmed, "/"); idx >= 0 && idx+1 < len(trimmed) {
		return strings.TrimSpace(trimmed[idx+1:])
	}
	return ""
}

func resolveExpectedVersion(r *http.Request, version, expectedVersion int64) (int64, error) {
	if version > 0 && expectedVersion > 0 && version != expectedVersion {
		return 0, errors.New("version and expected_version must match when both are provided")
	}
	if expectedVersion > 0 {
		return expectedVersion, nil
	}
	if version > 0 {
		return version, nil
	}
	if ifMatch := strings.TrimSpace(r.Header.Get("If-Match")); ifMatch != "" {
		cleaned := strings.TrimPrefix(ifMatch, "W/")
		cleaned = strings.Trim(cleaned, "\"")
		parsed, err := strconv.ParseInt(cleaned, 10, 64)
		if err != nil || parsed <= 0 {
			return 0, errors.New("If-Match header must contain a positive integer version")
		}
		return parsed, nil
	}
	return 0, errors.New("positive version or expected_version is required for optimistic locking")
}

func validateBucketName(bucketName string) error {
	if bucketName == "" {
		return errors.New("bucket_name is required")
	}
	if strings.Contains(bucketName, "..") || strings.HasPrefix(bucketName, "/") {
		return errors.New("bucket_name must not contain path traversal sequences")
	}
	if strings.ContainsAny(bucketName, "\\\x00\r\n\t ") {
		return errors.New("bucket_name contains forbidden characters")
	}
	return nil
}

func validateTimeRange(timeRange string) error {
	if timeRange == "" {
		return errors.New("time_range is required")
	}
	if strings.Contains(timeRange, "..") || strings.ContainsAny(timeRange, "/\\\x00\r\n\t ") {
		return errors.New("time_range must not contain path traversal or separator characters")
	}
	return nil
}

func validateObjectPrefix(prefix string) error {
	if strings.Contains(prefix, "..") || strings.HasPrefix(prefix, "/") {
		return errors.New("object_prefix must not contain path traversal sequences")
	}
	if strings.ContainsAny(prefix, "\\\x00\r\n\t") {
		return errors.New("object_prefix contains forbidden characters")
	}
	return nil
}

func validateResourceID(id string) error {
	if strings.Contains(id, "..") || strings.ContainsAny(id, "/\\\x00\r\n\t ") {
		return errors.New("id contains forbidden characters")
	}
	return nil
}

func requestTraceID(r *http.Request, fallback string) string {
	if traceID := strings.TrimSpace(r.Header.Get("X-Trace-ID")); traceID != "" {
		return traceID
	}
	if reqID := strings.TrimSpace(r.Header.Get("X-Request-ID")); reqID != "" {
		return reqID
	}
	return fallback
}

func writeCachedResponse(w http.ResponseWriter, statusCode int, body json.RawMessage) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Idempotent-Replay", "true")
	prodruntime.WriteJSONReplay(w, statusCode, body)
}
