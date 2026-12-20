-- Isolated DDL migration for R01-F72
CREATE TABLE IF NOT EXISTS gootrjberg_table_ledgers_f72 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    ledger_title TEXT NOT NULL,
    grand_total_cents BIGINT NOT NULL DEFAULT 0,
    pdf_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f72_ledger_tenant_deleted
    ON gootrjberg_table_ledgers_f72 (tenant_id, deleted_at, updated_at);
