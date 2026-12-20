-- Isolated DDL migration for R01-F60
CREATE TABLE IF NOT EXISTS gootrjberg_chart_tables_f60 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    chart_title TEXT NOT NULL,
    chart_type TEXT NOT NULL,
    pdf_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f60_chart_tenant_deleted
    ON gootrjberg_chart_tables_f60 (tenant_id, deleted_at, updated_at);
