package db_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rejoansardar23/gootrjberg/v9/pkg/prod/db"
)

// recordingDriver is a lightweight in-process database/sql/driver used to verify
// that RunMigrations and all DurableStore methods issue real parameterized SQL.
type recordingDriver struct {
	mu           sync.Mutex
	execQueries  []string
	queryQueries []string
	migrations   map[string]string
	rows         map[string]*memRow
	idem         map[string]memIdem
	usage        []memUsage
}

type memRow struct {
	table     string
	tenantID  string
	id        string
	version   int64
	payload   string
	deletedAt *time.Time
	createdAt time.Time
	updatedAt time.Time
}

type memIdem struct {
	tenantID string
	scope    string
	key      string
	reqHash  string
	status   int64
	resp     string
	created  time.Time
}

type memUsage struct {
	tenantID   string
	featureID  string
	units      int64
	costMicros int64
}

func newRecordingDriver() *recordingDriver {
	return &recordingDriver{
		migrations: make(map[string]string),
		rows:       make(map[string]*memRow),
		idem:       make(map[string]memIdem),
	}
}

func (d *recordingDriver) Open(_ string) (driver.Conn, error) {
	return &recConn{d: d}, nil
}

type (
	recConn struct{ d *recordingDriver }
	recTx   struct{}
)

func (t *recTx) Commit() error   { return nil }
func (t *recTx) Rollback() error { return nil }

func (c *recConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (c *recConn) Close() error                        { return nil }
func (c *recConn) Begin() (driver.Tx, error)           { return &recTx{}, nil }

func (c *recConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.d.mu.Lock()
	defer c.d.mu.Unlock()
	q := strings.TrimSpace(query)
	c.d.execQueries = append(c.d.execQueries, q)

	switch {
	case strings.Contains(q, "INSERT INTO prod_schema_migrations"):
		c.d.migrations[args[0].Value.(string)] = args[1].Value.(string)
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT INTO prod_entity_rows"):
		k := args[0].Value.(string) + "|" + args[1].Value.(string) + "|" + args[2].Value.(string)
		c.d.rows[k] = &memRow{
			table:     args[0].Value.(string),
			tenantID:  args[1].Value.(string),
			id:        args[2].Value.(string),
			version:   args[3].Value.(int64),
			payload:   args[4].Value.(string),
			createdAt: args[5].Value.(time.Time),
			updatedAt: args[6].Value.(time.Time),
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE prod_entity_rows") && strings.Contains(q, "SET deleted_at"):
		k := args[2].Value.(string) + "|" + args[3].Value.(string) + "|" + args[4].Value.(string)
		row, ok := c.d.rows[k]
		if !ok || row.deletedAt != nil {
			return driver.RowsAffected(0), nil
		}
		now := args[0].Value.(time.Time)
		row.deletedAt = &now
		row.updatedAt = args[1].Value.(time.Time)
		row.version++
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "UPDATE prod_entity_rows"):
		k := args[3].Value.(string) + "|" + args[4].Value.(string) + "|" + args[5].Value.(string)
		row, ok := c.d.rows[k]
		if !ok || row.deletedAt != nil || row.version != args[6].Value.(int64) {
			return driver.RowsAffected(0), nil
		}
		row.version = args[0].Value.(int64)
		row.payload = args[1].Value.(string)
		row.updatedAt = args[2].Value.(time.Time)
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT INTO prod_idempotency_keys"):
		k := args[0].Value.(string) + "|" + args[1].Value.(string) + "|" + args[2].Value.(string)
		if _, exists := c.d.idem[k]; !exists {
			c.d.idem[k] = memIdem{
				tenantID: args[0].Value.(string),
				scope:    args[1].Value.(string),
				key:      args[2].Value.(string),
				reqHash:  args[3].Value.(string),
				status:   args[4].Value.(int64),
				resp:     args[5].Value.(string),
				created:  args[6].Value.(time.Time),
			}
		}
		return driver.RowsAffected(1), nil
	case strings.Contains(q, "INSERT INTO prod_usage_ledger"):
		c.d.usage = append(c.d.usage, memUsage{
			tenantID:   args[1].Value.(string),
			featureID:  args[2].Value.(string),
			units:      args[4].Value.(int64),
			costMicros: args[5].Value.(int64),
		})
		return driver.RowsAffected(1), nil
	default:
		return driver.RowsAffected(1), nil
	}
}

func (c *recConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.d.mu.Lock()
	defer c.d.mu.Unlock()
	q := strings.TrimSpace(query)
	c.d.queryQueries = append(c.d.queryQueries, q)

	switch {
	case strings.Contains(q, "FROM prod_schema_migrations"):
		if sum, ok := c.d.migrations[args[0].Value.(string)]; ok {
			return &staticRows{cols: []string{"checksum_sha256"}, data: [][]driver.Value{{sum}}}, nil
		}
		return &staticRows{cols: []string{"checksum_sha256"}}, nil
	case strings.Contains(q, "SELECT deleted_at FROM prod_entity_rows"):
		k := args[0].Value.(string) + "|" + args[1].Value.(string) + "|" + args[2].Value.(string)
		if row, ok := c.d.rows[k]; ok {
			var del any
			if row.deletedAt != nil {
				del = *row.deletedAt
			}
			return &staticRows{cols: []string{"deleted_at"}, data: [][]driver.Value{{del}}}, nil
		}
		return &staticRows{cols: []string{"deleted_at"}}, nil
	case strings.Contains(q, "SELECT version, created_at, deleted_at FROM prod_entity_rows"):
		k := args[0].Value.(string) + "|" + args[1].Value.(string) + "|" + args[2].Value.(string)
		if row, ok := c.d.rows[k]; ok {
			var del any
			if row.deletedAt != nil {
				del = *row.deletedAt
			}
			return &staticRows{cols: []string{"version", "created_at", "deleted_at"}, data: [][]driver.Value{{row.version, row.createdAt, del}}}, nil
		}
		return &staticRows{cols: []string{"version", "created_at", "deleted_at"}}, nil
	case strings.Contains(q, "FROM prod_entity_rows") && strings.Contains(q, "AND id = $3"):
		k := args[0].Value.(string) + "|" + args[1].Value.(string) + "|" + args[2].Value.(string)
		if row, ok := c.d.rows[k]; ok && row.deletedAt == nil {
			return &staticRows{
				cols: []string{"table_name", "tenant_id", "id", "version", "payload_json", "created_at", "updated_at"},
				data: [][]driver.Value{{row.table, row.tenantID, row.id, row.version, row.payload, row.createdAt, row.updatedAt}},
			}, nil
		}
		return &staticRows{cols: []string{"table_name", "tenant_id", "id", "version", "payload_json", "created_at", "updated_at"}}, nil
	case strings.Contains(q, "FROM prod_entity_rows"):
		table := args[0].Value.(string)
		tenant := args[1].Value.(string)
		var out [][]driver.Value
		for _, row := range c.d.rows {
			if row.table == table && row.tenantID == tenant && row.deletedAt == nil {
				out = append(out, []driver.Value{row.table, row.tenantID, row.id, row.version, row.payload, row.createdAt, row.updatedAt})
			}
		}
		return &staticRows{cols: []string{"table_name", "tenant_id", "id", "version", "payload_json", "created_at", "updated_at"}, data: out}, nil
	case strings.Contains(q, "FROM prod_idempotency_keys"):
		k := args[0].Value.(string) + "|" + args[1].Value.(string) + "|" + args[2].Value.(string)
		if rec, ok := c.d.idem[k]; ok {
			return &staticRows{
				cols: []string{"tenant_id", "scope", "idem_key", "request_hash", "status_code", "response_json", "created_at"},
				data: [][]driver.Value{{rec.tenantID, rec.scope, rec.key, rec.reqHash, rec.status, rec.resp, rec.created}},
			}, nil
		}
		return &staticRows{cols: []string{"tenant_id", "scope", "idem_key", "request_hash", "status_code", "response_json", "created_at"}}, nil
	case strings.Contains(q, "FROM prod_usage_ledger"):
		tenant := args[0].Value.(string)
		feature := ""
		if len(args) > 1 {
			feature = args[1].Value.(string)
		}
		var units, cost int64
		for _, u := range c.d.usage {
			if u.tenantID == tenant && (feature == "" || u.featureID == feature) {
				units += u.units
				cost += u.costMicros
			}
		}
		return &staticRows{cols: []string{"units", "cost"}, data: [][]driver.Value{{units, cost}}}, nil
	default:
		return &staticRows{cols: []string{"ok"}}, nil
	}
}

type staticRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *staticRows) Columns() []string { return r.cols }
func (r *staticRows) Close() error      { return nil }
func (r *staticRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

func TestEmbeddedMigrationsAndSQLDurableStore(t *testing.T) {
	drv := newRecordingDriver()
	driverName := "gootrjberg_rec_sql_test"
	sql.Register(driverName, drv)

	sqlDB, err := sql.Open(driverName, "mem://test")
	if err != nil {
		t.Fatalf("open recording sql db: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()

	names, err := db.ListEmbeddedMigrations()
	if err != nil {
		t.Fatalf("list embedded migrations: %v", err)
	}
	if len(names) < 2 {
		t.Fatalf("expected at least 2 embedded base migrations, got %d: %v", len(names), names)
	}

	applied, err := db.RunMigrations(context.Background(), sqlDB)
	if err != nil {
		t.Fatalf("run migrations: %v", err)
	}
	if len(applied) != len(names) {
		t.Fatalf("expected %d applied migrations, got %d", len(names), len(applied))
	}

	// Second run must be idempotent (0 newly applied).
	second, err := db.RunMigrations(context.Background(), sqlDB)
	if err != nil {
		t.Fatalf("re-run migrations idempotently: %v", err)
	}
	if len(second) != 0 {
		t.Fatalf("expected 0 migrations on second run, got %d", len(second))
	}

	store, err := db.OpenDurableStore(filepath.Join(t.TempDir(), "state.json"), sqlDB)
	if err != nil {
		t.Fatalf("open sql-backed durable store: %v", err)
	}

	ctx := context.Background()
	row, err := store.CreateRow(ctx, "test_tbl", "tenant-sql", "row-1", map[string]string{"k": "v1"})
	if err != nil || row.Version != 1 {
		t.Fatalf("sql CreateRow failed: row=%+v err=%v", row, err)
	}
	fetched, err := store.GetRow(ctx, "test_tbl", "tenant-sql", "row-1")
	if err != nil || fetched.ID != "row-1" {
		t.Fatalf("sql GetRow failed: %+v err=%v", fetched, err)
	}
	updated, err := store.UpdateRow(ctx, "test_tbl", "tenant-sql", "row-1", 1, map[string]string{"k": "v2"})
	if err != nil || updated.Version != 2 {
		t.Fatalf("sql UpdateRow failed: %+v err=%v", updated, err)
	}
	if _, err := store.UpdateRow(ctx, "test_tbl", "tenant-sql", "row-1", 1, map[string]string{"k": "stale"}); err == nil {
		t.Fatalf("expected optimistic lock conflict on stale version 1")
	}
	listed, err := store.ListRows(ctx, "test_tbl", "tenant-sql")
	if err != nil || len(listed) != 1 {
		t.Fatalf("sql ListRows failed: len=%d err=%v", len(listed), err)
	}

	if err := store.SaveIdempotency(ctx, db.IdempotencyRecord{
		TenantID: "tenant-sql", Scope: "F41", Key: "ik-1", RequestHash: "h1", StatusCode: 201, ResponseJSON: []byte(`{"ok":true}`),
	}); err != nil {
		t.Fatalf("sql SaveIdempotency failed: %v", err)
	}
	idem, err := store.CheckIdempotency(ctx, "tenant-sql", "F41", "ik-1", "h1")
	if err != nil || idem == nil || idem.StatusCode != 201 {
		t.Fatalf("sql CheckIdempotency failed: %+v err=%v", idem, err)
	}

	if err := store.AppendUsage(ctx, db.UsageLedgerEntry{
		EntryID: "u-1", TenantID: "tenant-sql", FeatureID: "R01-F41", ActorID: "act-1", Units: 7, CostMicros: 700, TraceID: "tr-1",
	}); err != nil {
		t.Fatalf("sql AppendUsage failed: %v", err)
	}
	if err := store.SoftDeleteRow(ctx, "test_tbl", "tenant-sql", "row-1"); err != nil {
		t.Fatalf("sql SoftDeleteRow failed: %v", err)
	}
	if _, err := store.GetRow(ctx, "test_tbl", "tenant-sql", "row-1"); err == nil {
		t.Fatalf("expected deleted row to return ErrNotFound")
	}
	units, cost := store.TotalUsage(ctx, "tenant-sql", "R01-F41")
	if units != 7 || cost != 700 {
		t.Fatalf("expected immutable SQL usage 7/700 after delete, got %d/%d", units, cost)
	}
	if len(drv.execQueries) < 5 {
		t.Fatalf("expected real SQL exec queries, got only %d", len(drv.execQueries))
	}
}
