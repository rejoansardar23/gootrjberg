-- Migration 0011: Schema Migration Ledger & Unified Tenant-Isolated Entity Table
-- Compatible with PostgreSQL 15+ and SQLite 3.35+

CREATE TABLE IF NOT EXISTS prod_schema_migrations (
    version         TEXT PRIMARY KEY,
    checksum_sha256 TEXT NOT NULL,
    applied_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS prod_entity_rows (
    table_name      TEXT NOT NULL,
    tenant_id       TEXT NOT NULL,
    id              TEXT NOT NULL,
    version         BIGINT NOT NULL DEFAULT 1,
    payload_json    TEXT NOT NULL,
    deleted_at      TIMESTAMP NULL,
    created_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (table_name, tenant_id, id)
);

CREATE INDEX IF NOT EXISTS idx_prod_entity_rows_tenant_active
    ON prod_entity_rows (table_name, tenant_id, deleted_at, created_at);
