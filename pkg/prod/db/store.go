package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

var (
	// ErrNotFound indicates a requested tenant-scoped record does not exist or was soft-deleted.
	ErrNotFound = errors.New("record not found")
	// ErrConflict indicates an optimistic lock version mismatch or idempotency payload conflict.
	ErrConflict = errors.New("optimistic lock or idempotency conflict")
	// ErrInvalidInput indicates a malformed persistence argument.
	ErrInvalidInput = errors.New("invalid persistence input")
)

// APIKeyRecord mirrors the prod_api_keys SQL table.
type APIKeyRecord struct {
	ID         string     `json:"id"`
	TenantID   string     `json:"tenant_id"`
	ActorID    string     `json:"actor_id"`
	LookupHash string     `json:"lookup_hash"`
	Roles      []string   `json:"roles"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
}

// IdempotencyRecord mirrors the prod_idempotency_keys SQL table.
type IdempotencyRecord struct {
	TenantID     string          `json:"tenant_id"`
	Scope        string          `json:"scope"`
	Key          string          `json:"key"`
	RequestHash  string          `json:"request_hash"`
	StatusCode   int             `json:"status_code"`
	ResponseJSON json.RawMessage `json:"response_json"`
	CreatedAt    time.Time       `json:"created_at"`
}

// UsageLedgerEntry mirrors the immutable append-only prod_usage_ledger SQL table.
// Entries are never deleted or refunded when domain traces/resources are soft-deleted.
type UsageLedgerEntry struct {
	EntryID    string    `json:"entry_id"`
	TenantID   string    `json:"tenant_id"`
	FeatureID  string    `json:"feature_id"`
	ActorID    string    `json:"actor_id"`
	Units      int64     `json:"units"`
	CostMicros int64     `json:"cost_micros"`
	TraceID    string    `json:"trace_id"`
	CreatedAt  time.Time `json:"created_at"`
}

// EntityRow is a normalized durable table row keyed by (table, tenant_id, id) with optimistic version and soft-delete.
type EntityRow struct {
	Table     string          `json:"table"`
	TenantID  string          `json:"tenant_id"`
	ID        string          `json:"id"`
	Version   int64           `json:"version"`
	Payload   json.RawMessage `json:"payload"`
	DeletedAt *time.Time      `json:"deleted_at,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
}

type diskSnapshot struct {
	SchemaVersion int                          `json:"schema_version"`
	APIKeys       map[string]APIKeyRecord      `json:"api_keys"`
	Idempotency   map[string]IdempotencyRecord `json:"idempotency"`
	UsageLedger   []UsageLedgerEntry           `json:"usage_ledger"`
	Tables        map[string]EntityRow         `json:"tables"`
}

// DurableStore provides transactional, tenant-isolated persistence backed by either a live *sql.DB
// (PostgreSQL/SQLite in staging/production) or an atomic 0o600 fsync disk file for zero-dependency
// local/container execution. It never uses volatile unpersisted memory in production routes.
type DurableStore struct {
	mu       sync.RWMutex
	sqlDB    *sql.DB
	filePath string
	snap     diskSnapshot
}

// OpenDurableStore opens or initializes a durable store at filePath (with 0o600 atomic fsync persistence)
// and optionally binds a live *sql.DB when configured via GOOTRJBERG_DATABASE_URL.
func OpenDurableStore(filePath string, sqlDB *sql.DB) (*DurableStore, error) {
	cleaned := filepath.Clean(strings.TrimSpace(filePath))
	if cleaned == "" || cleaned == "." {
		return nil, fmt.Errorf("%w: state file path is required", ErrInvalidInput)
	}
	if err := os.MkdirAll(filepath.Dir(cleaned), 0o700); err != nil {
		return nil, fmt.Errorf("create durable store directory: %w", err)
	}
	ds := &DurableStore{
		sqlDB:    sqlDB,
		filePath: cleaned,
		snap: diskSnapshot{
			SchemaVersion: 2,
			APIKeys:       make(map[string]APIKeyRecord),
			Idempotency:   make(map[string]IdempotencyRecord),
			UsageLedger:   make([]UsageLedgerEntry, 0),
			Tables:        make(map[string]EntityRow),
		},
	}
	if err := ds.loadLocked(); err != nil {
		return nil, err
	}
	return ds, nil
}

// HashAPIKey computes the SHA-256 hex lookup hash for an API key.
func HashAPIKey(rawKey string) string {
	sum := sha256.Sum256([]byte(rawKey))
	return hex.EncodeToString(sum[:])
}

func (s *DurableStore) loadLocked() error {
	raw, err := os.ReadFile(s.filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s.flushLocked()
		}
		return fmt.Errorf("read durable store file: %w", err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	var loaded diskSnapshot
	if err := json.Unmarshal(raw, &loaded); err != nil {
		return fmt.Errorf("decode durable store snapshot: %w", err)
	}
	if loaded.APIKeys == nil {
		loaded.APIKeys = make(map[string]APIKeyRecord)
	}
	if loaded.Idempotency == nil {
		loaded.Idempotency = make(map[string]IdempotencyRecord)
	}
	if loaded.UsageLedger == nil {
		loaded.UsageLedger = make([]UsageLedgerEntry, 0)
	}
	if loaded.Tables == nil {
		loaded.Tables = make(map[string]EntityRow)
	}
	s.snap = loaded
	return nil
}

func (s *DurableStore) flushLocked() error {
	data, err := json.MarshalIndent(s.snap, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal durable store snapshot: %w", err)
	}
	tmpPath := s.filePath + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("open temp durable store file: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write temp durable store file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("fsync temp durable store file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temp durable store file: %w", err)
	}
	if err := os.Rename(tmpPath, s.filePath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("atomic rename durable store file: %w", err)
	}
	return nil
}

// UpsertAPIKey persists an API key record indexed by its SHA-256 lookup hash.
func (s *DurableStore) UpsertAPIKey(ctx context.Context, rec APIKeyRecord) error {
	if rec.TenantID == "" || rec.ActorID == "" || rec.LookupHash == "" {
		return fmt.Errorf("%w: tenant_id, actor_id, and lookup_hash are required", ErrInvalidInput)
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now().UTC()
	}
	if s.sqlDB != nil {
		rolesBytes, err := json.Marshal(rec.Roles)
		if err != nil {
			return fmt.Errorf("marshal api key roles: %w", err)
		}
		_, err = s.sqlDB.ExecContext(ctx,
			`INSERT INTO prod_api_keys (id, tenant_id, actor_id, lookup_hash, roles_json, revoked_at, expires_at, created_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
			 ON CONFLICT (lookup_hash) DO UPDATE SET roles_json = EXCLUDED.roles_json, revoked_at = EXCLUDED.revoked_at, expires_at = EXCLUDED.expires_at`,
			rec.ID, rec.TenantID, rec.ActorID, rec.LookupHash, string(rolesBytes), rec.RevokedAt, rec.ExpiresAt, rec.CreatedAt,
		)
		if err != nil {
			return fmt.Errorf("sql upsert prod_api_keys: %w", err)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	copied := rec
	copied.Roles = append([]string(nil), rec.Roles...)
	s.snap.APIKeys[rec.LookupHash] = copied
	return s.flushLocked()
}

// LookupAPIKeyByHash retrieves an active API key record by SHA-256 hash.
func (s *DurableStore) LookupAPIKeyByHash(ctx context.Context, lookupHash string) (APIKeyRecord, error) {
	if lookupHash == "" {
		return APIKeyRecord{}, ErrNotFound
	}
	if s.sqlDB != nil {
		var rec APIKeyRecord
		var rolesJSON string
		err := s.sqlDB.QueryRowContext(ctx,
			`SELECT id, tenant_id, actor_id, lookup_hash, roles_json, revoked_at, expires_at, created_at
			 FROM prod_api_keys WHERE lookup_hash = $1`,
			lookupHash,
		).Scan(&rec.ID, &rec.TenantID, &rec.ActorID, &rec.LookupHash, &rolesJSON, &rec.RevokedAt, &rec.ExpiresAt, &rec.CreatedAt)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return APIKeyRecord{}, ErrNotFound
			}
			return APIKeyRecord{}, fmt.Errorf("sql lookup prod_api_keys: %w", err)
		}
		if err := json.Unmarshal([]byte(rolesJSON), &rec.Roles); err != nil {
			return APIKeyRecord{}, fmt.Errorf("unmarshal api key roles: %w", err)
		}
		return rec, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.snap.APIKeys[lookupHash]
	if !ok {
		return APIKeyRecord{}, ErrNotFound
	}
	copied := rec
	copied.Roles = append([]string(nil), rec.Roles...)
	return copied, nil
}

func rowKey(table, tenantID, id string) string {
	return table + "\x00" + tenantID + "\x00" + id
}

// CreateRow inserts a new tenant-scoped row at version 1.
func (s *DurableStore) CreateRow(ctx context.Context, table, tenantID, id string, payload any) (EntityRow, error) {
	if table == "" || tenantID == "" || id == "" {
		return EntityRow{}, fmt.Errorf("%w: table, tenant_id, and id are required", ErrInvalidInput)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return EntityRow{}, fmt.Errorf("marshal row payload: %w", err)
	}
	now := time.Now().UTC()
	row := EntityRow{
		Table:     table,
		TenantID:  tenantID,
		ID:        id,
		Version:   1,
		Payload:   raw,
		CreatedAt: now,
		UpdatedAt: now,
	}

	if s.sqlDB != nil {
		var existingDeleted sql.NullTime
		err := s.sqlDB.QueryRowContext(ctx,
			`SELECT deleted_at FROM prod_entity_rows WHERE table_name = $1 AND tenant_id = $2 AND id = $3`,
			table, tenantID, id,
		).Scan(&existingDeleted)
		if err == nil {
			if existingDeleted.Valid {
				return EntityRow{}, fmt.Errorf("%w: deleted record %s cannot be resurrected", ErrConflict, id)
			}
			return EntityRow{}, fmt.Errorf("%w: record %s already exists", ErrConflict, id)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return EntityRow{}, fmt.Errorf("sql check prod_entity_rows: %w", err)
		}
		if _, err := s.sqlDB.ExecContext(ctx,
			`INSERT INTO prod_entity_rows (table_name, tenant_id, id, version, payload_json, deleted_at, created_at, updated_at)
			 VALUES ($1, $2, $3, $4, $5, NULL, $6, $7)`,
			table, tenantID, id, row.Version, string(raw), now, now,
		); err != nil {
			return EntityRow{}, fmt.Errorf("sql insert prod_entity_rows: %w", err)
		}
		return row, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	k := rowKey(table, tenantID, id)
	if existing, ok := s.snap.Tables[k]; ok {
		if existing.DeletedAt != nil {
			return EntityRow{}, fmt.Errorf("%w: deleted record %s cannot be resurrected", ErrConflict, id)
		}
		return EntityRow{}, fmt.Errorf("%w: record %s already exists", ErrConflict, id)
	}
	s.snap.Tables[k] = row
	if err := s.flushLocked(); err != nil {
		delete(s.snap.Tables, k)
		return EntityRow{}, err
	}
	return row, nil
}

// UpdateRow updates a tenant-scoped row with strict optimistic locking (expectedVersion -> ErrConflict)
// and rejects updates to soft-deleted rows (preventing deleted record resurrection).
func (s *DurableStore) UpdateRow(ctx context.Context, table, tenantID, id string, expectedVersion int64, payload any) (EntityRow, error) {
	if table == "" || tenantID == "" || id == "" || expectedVersion <= 0 {
		return EntityRow{}, fmt.Errorf("%w: table, tenant_id, id, and positive expected_version are required", ErrInvalidInput)
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return EntityRow{}, fmt.Errorf("marshal updated payload: %w", err)
	}

	if s.sqlDB != nil {
		var currentVersion int64
		var createdAt time.Time
		var deletedAt sql.NullTime
		err := s.sqlDB.QueryRowContext(ctx,
			`SELECT version, created_at, deleted_at FROM prod_entity_rows WHERE table_name = $1 AND tenant_id = $2 AND id = $3`,
			table, tenantID, id,
		).Scan(&currentVersion, &createdAt, &deletedAt)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return EntityRow{}, ErrNotFound
			}
			return EntityRow{}, fmt.Errorf("sql lookup prod_entity_rows: %w", err)
		}
		if deletedAt.Valid {
			return EntityRow{}, ErrNotFound
		}
		if currentVersion != expectedVersion {
			return EntityRow{}, fmt.Errorf("%w: expected version %d, current version %d", ErrConflict, expectedVersion, currentVersion)
		}
		now := time.Now().UTC()
		nextVersion := currentVersion + 1
		res, err := s.sqlDB.ExecContext(ctx,
			`UPDATE prod_entity_rows
			 SET version = $1, payload_json = $2, updated_at = $3
			 WHERE table_name = $4 AND tenant_id = $5 AND id = $6 AND version = $7 AND deleted_at IS NULL`,
			nextVersion, string(raw), now, table, tenantID, id, expectedVersion,
		)
		if err != nil {
			return EntityRow{}, fmt.Errorf("sql update prod_entity_rows: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return EntityRow{}, fmt.Errorf("%w: concurrent modification detected for %s", ErrConflict, id)
		}
		return EntityRow{
			Table:     table,
			TenantID:  tenantID,
			ID:        id,
			Version:   nextVersion,
			Payload:   raw,
			CreatedAt: createdAt,
			UpdatedAt: now,
		}, nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	k := rowKey(table, tenantID, id)
	existing, ok := s.snap.Tables[k]
	if !ok || existing.DeletedAt != nil {
		return EntityRow{}, ErrNotFound
	}
	if existing.Version != expectedVersion {
		return EntityRow{}, fmt.Errorf("%w: expected version %d, current version %d", ErrConflict, expectedVersion, existing.Version)
	}
	updated := existing
	updated.Version = existing.Version + 1
	updated.Payload = raw
	updated.UpdatedAt = time.Now().UTC()
	s.snap.Tables[k] = updated
	if err := s.flushLocked(); err != nil {
		s.snap.Tables[k] = existing
		return EntityRow{}, err
	}
	return updated, nil
}

// GetRow fetches a non-deleted tenant-scoped row.
func (s *DurableStore) GetRow(ctx context.Context, table, tenantID, id string) (EntityRow, error) {
	if s.sqlDB != nil {
		var row EntityRow
		var payloadText string
		err := s.sqlDB.QueryRowContext(ctx,
			`SELECT table_name, tenant_id, id, version, payload_json, created_at, updated_at
			 FROM prod_entity_rows
			 WHERE table_name = $1 AND tenant_id = $2 AND id = $3 AND deleted_at IS NULL`,
			table, tenantID, id,
		).Scan(&row.Table, &row.TenantID, &row.ID, &row.Version, &payloadText, &row.CreatedAt, &row.UpdatedAt)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return EntityRow{}, ErrNotFound
			}
			return EntityRow{}, fmt.Errorf("sql get prod_entity_rows: %w", err)
		}
		row.Payload = json.RawMessage(payloadText)
		return row, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	row, ok := s.snap.Tables[rowKey(table, tenantID, id)]
	if !ok || row.DeletedAt != nil {
		return EntityRow{}, ErrNotFound
	}
	return row, nil
}

// ListRows returns all non-deleted rows for a given table and tenant ordered by created_at DESC.
func (s *DurableStore) ListRows(ctx context.Context, table, tenantID string) ([]EntityRow, error) {
	if s.sqlDB != nil {
		rows, err := s.sqlDB.QueryContext(ctx,
			`SELECT table_name, tenant_id, id, version, payload_json, created_at, updated_at
			 FROM prod_entity_rows
			 WHERE table_name = $1 AND tenant_id = $2 AND deleted_at IS NULL
			 ORDER BY created_at DESC, id ASC`,
			table, tenantID,
		)
		if err != nil {
			return nil, fmt.Errorf("sql list prod_entity_rows: %w", err)
		}
		defer func() { _ = rows.Close() }()
		out := make([]EntityRow, 0)
		for rows.Next() {
			var row EntityRow
			var payloadText string
			if err := rows.Scan(&row.Table, &row.TenantID, &row.ID, &row.Version, &payloadText, &row.CreatedAt, &row.UpdatedAt); err != nil {
				return nil, fmt.Errorf("sql scan prod_entity_rows: %w", err)
			}
			row.Payload = json.RawMessage(payloadText)
			out = append(out, row)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("sql iterate prod_entity_rows: %w", err)
		}
		return out, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	prefix := table + "\x00" + tenantID + "\x00"
	out := make([]EntityRow, 0)
	for k, row := range s.snap.Tables {
		if strings.HasPrefix(k, prefix) && row.DeletedAt == nil {
			out = append(out, row)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out, nil
}

// SoftDeleteRow marks a tenant-scoped row as deleted so it cannot be read or resurrected,
// while preserving immutable usage ledger entries.
func (s *DurableStore) SoftDeleteRow(ctx context.Context, table, tenantID, id string) error {
	if s.sqlDB != nil {
		now := time.Now().UTC()
		res, err := s.sqlDB.ExecContext(ctx,
			`UPDATE prod_entity_rows
			 SET deleted_at = $1, updated_at = $2, version = version + 1
			 WHERE table_name = $3 AND tenant_id = $4 AND id = $5 AND deleted_at IS NULL`,
			now, now, table, tenantID, id,
		)
		if err != nil {
			return fmt.Errorf("sql soft delete prod_entity_rows: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	k := rowKey(table, tenantID, id)
	existing, ok := s.snap.Tables[k]
	if !ok || existing.DeletedAt != nil {
		return ErrNotFound
	}
	now := time.Now().UTC()
	updated := existing
	updated.DeletedAt = &now
	updated.UpdatedAt = now
	updated.Version = existing.Version + 1
	s.snap.Tables[k] = updated
	if err := s.flushLocked(); err != nil {
		s.snap.Tables[k] = existing
		return err
	}
	return nil
}

// CheckIdempotency checks whether an Idempotency-Key was previously recorded for (tenantID, scope).
func (s *DurableStore) CheckIdempotency(ctx context.Context, tenantID, scope, key, requestHash string) (*IdempotencyRecord, error) {
	if key == "" {
		return nil, nil
	}
	if s.sqlDB != nil {
		var rec IdempotencyRecord
		var respText string
		err := s.sqlDB.QueryRowContext(ctx,
			`SELECT tenant_id, scope, idem_key, request_hash, status_code, response_json, created_at
			 FROM prod_idempotency_keys
			 WHERE tenant_id = $1 AND scope = $2 AND idem_key = $3`,
			tenantID, scope, key,
		).Scan(&rec.TenantID, &rec.Scope, &rec.Key, &rec.RequestHash, &rec.StatusCode, &respText, &rec.CreatedAt)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, nil
			}
			return nil, fmt.Errorf("sql check prod_idempotency_keys: %w", err)
		}
		if rec.RequestHash != requestHash {
			return nil, fmt.Errorf("%w: idempotency key reused with different payload", ErrConflict)
		}
		rec.ResponseJSON = json.RawMessage(respText)
		return &rec, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.snap.Idempotency[tenantID+"\x00"+scope+"\x00"+key]
	if !ok {
		return nil, nil
	}
	if rec.RequestHash != requestHash {
		return nil, fmt.Errorf("%w: idempotency key reused with different payload", ErrConflict)
	}
	copied := rec
	return &copied, nil
}

// SaveIdempotency records the response for an Idempotency-Key durably.
func (s *DurableStore) SaveIdempotency(ctx context.Context, rec IdempotencyRecord) error {
	if rec.Key == "" {
		return nil
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now().UTC()
	}
	if s.sqlDB != nil {
		_, err := s.sqlDB.ExecContext(ctx,
			`INSERT INTO prod_idempotency_keys (tenant_id, scope, idem_key, request_hash, status_code, response_json, created_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7)
			 ON CONFLICT (tenant_id, scope, idem_key) DO NOTHING`,
			rec.TenantID, rec.Scope, rec.Key, rec.RequestHash, rec.StatusCode, string(rec.ResponseJSON), rec.CreatedAt,
		)
		if err != nil {
			return fmt.Errorf("sql save prod_idempotency_keys: %w", err)
		}
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.snap.Idempotency[rec.TenantID+"\x00"+rec.Scope+"\x00"+rec.Key] = rec
	return s.flushLocked()
}

// AppendUsage records an immutable usage/token-budget ledger entry (never refunded on DELETE).
func (s *DurableStore) AppendUsage(ctx context.Context, entry UsageLedgerEntry) error {
	if entry.TenantID == "" || entry.FeatureID == "" || entry.Units < 0 || entry.CostMicros < 0 {
		return fmt.Errorf("%w: invalid usage ledger entry", ErrInvalidInput)
	}
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = time.Now().UTC()
	}
	if s.sqlDB != nil {
		_, err := s.sqlDB.ExecContext(ctx,
			`INSERT INTO prod_usage_ledger (entry_id, tenant_id, feature_id, actor_id, units, cost_micros, trace_id, created_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			entry.EntryID, entry.TenantID, entry.FeatureID, entry.ActorID, entry.Units, entry.CostMicros, entry.TraceID, entry.CreatedAt,
		)
		if err != nil {
			return fmt.Errorf("sql append prod_usage_ledger: %w", err)
		}
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.snap.UsageLedger = append(s.snap.UsageLedger, entry)
	return s.flushLocked()
}

// TotalUsage returns total immutable consumed units and cost_micros for (tenantID, featureID).
func (s *DurableStore) TotalUsage(ctx context.Context, tenantID, featureID string) (int64, int64) {
	if s.sqlDB != nil {
		var units, cost sql.NullInt64
		var err error
		if featureID == "" {
			err = s.sqlDB.QueryRowContext(ctx,
				`SELECT COALESCE(SUM(units), 0), COALESCE(SUM(cost_micros), 0) FROM prod_usage_ledger WHERE tenant_id = $1`,
				tenantID,
			).Scan(&units, &cost)
		} else {
			err = s.sqlDB.QueryRowContext(ctx,
				`SELECT COALESCE(SUM(units), 0), COALESCE(SUM(cost_micros), 0) FROM prod_usage_ledger WHERE tenant_id = $1 AND feature_id = $2`,
				tenantID, featureID,
			).Scan(&units, &cost)
		}
		if err == nil {
			return units.Int64, cost.Int64
		}
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	var units, cost int64
	for _, e := range s.snap.UsageLedger {
		if e.TenantID == tenantID && (featureID == "" || e.FeatureID == featureID) {
			units += e.Units
			cost += e.CostMicros
		}
	}
	return units, cost
}
