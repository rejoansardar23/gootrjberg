package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	"github.com/rejoansardar23/gootrjberg/v9/migrations"
)

// AppliedMigration describes a single embedded SQL migration file applied to *sql.DB.
type AppliedMigration struct {
	Version        string
	ChecksumSHA256 string
	StatementCount int
}

// ListEmbeddedMigrations returns all embedded SQL migration filenames in deterministic lexical order.
func ListEmbeddedMigrations() ([]string, error) {
	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		return nil, fmt.Errorf("read embedded migrations: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return names, nil
}

// RunMigrations applies all embedded SQL migrations idempotently to sqlDB and records
// their SHA-256 checksums in prod_schema_migrations.
func RunMigrations(ctx context.Context, sqlDB *sql.DB) ([]AppliedMigration, error) {
	if sqlDB == nil {
		return nil, fmt.Errorf("%w: sqlDB is required to run migrations", ErrInvalidInput)
	}

	const bootstrapDDL = `CREATE TABLE IF NOT EXISTS prod_schema_migrations (
		version TEXT PRIMARY KEY,
		checksum_sha256 TEXT NOT NULL,
		applied_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
	)`
	if _, err := sqlDB.ExecContext(ctx, bootstrapDDL); err != nil {
		return nil, fmt.Errorf("bootstrap prod_schema_migrations: %w", err)
	}

	names, err := ListEmbeddedMigrations()
	if err != nil {
		return nil, err
	}

	applied := make([]AppliedMigration, 0, len(names))
	for _, name := range names {
		raw, err := fs.ReadFile(migrations.FS, name)
		if err != nil {
			return nil, fmt.Errorf("read migration %s: %w", name, err)
		}
		sum := sha256.Sum256(raw)
		checksum := hex.EncodeToString(sum[:])

		var existingChecksum string
		err = sqlDB.QueryRowContext(ctx,
			`SELECT checksum_sha256 FROM prod_schema_migrations WHERE version = $1`,
			name,
		).Scan(&existingChecksum)
		if err == nil {
			if existingChecksum != checksum {
				return nil, fmt.Errorf("%w: migration %s checksum drift (recorded=%s current=%s)", ErrConflict, name, existingChecksum, checksum)
			}
			continue
		}
		if err != sql.ErrNoRows {
			return nil, fmt.Errorf("check migration %s: %w", name, err)
		}

		stmts := splitSQLStatements(string(raw))
		tx, err := sqlDB.BeginTx(ctx, nil)
		if err != nil {
			return nil, fmt.Errorf("begin migration %s: %w", name, err)
		}
		for idx, stmt := range stmts {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				_ = tx.Rollback()
				return nil, fmt.Errorf("execute migration %s statement %d: %w", name, idx+1, err)
			}
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO prod_schema_migrations (version, checksum_sha256, applied_at) VALUES ($1, $2, $3)`,
			name, checksum, time.Now().UTC(),
		); err != nil {
			_ = tx.Rollback()
			return nil, fmt.Errorf("record migration %s: %w", name, err)
		}
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("commit migration %s: %w", name, err)
		}
		applied = append(applied, AppliedMigration{
			Version:        name,
			ChecksumSHA256: checksum,
			StatementCount: len(stmts),
		})
	}
	return applied, nil
}

func splitSQLStatements(sqlText string) []string {
	lines := strings.Split(sqlText, "\n")
	cleaned := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "--") {
			continue
		}
		cleaned = append(cleaned, line)
	}
	joined := strings.Join(cleaned, "\n")
	parts := strings.Split(joined, ";")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		stmt := strings.TrimSpace(part)
		if stmt != "" {
			out = append(out, stmt)
		}
	}
	return out
}
