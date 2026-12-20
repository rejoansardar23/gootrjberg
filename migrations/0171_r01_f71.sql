-- Isolated DDL migration for R01-F71
CREATE TABLE IF NOT EXISTS gootrjberg_xjdf_tickets_f71 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    job_name TEXT NOT NULL,
    press_vendor TEXT NOT NULL,
    xjdf_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f71_xjdf_tenant_deleted
    ON gootrjberg_xjdf_tickets_f71 (tenant_id, deleted_at, updated_at);
