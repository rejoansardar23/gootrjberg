-- Isolated DDL migration for R01-F68
CREATE TABLE IF NOT EXISTS gootrjberg_canary_diffs_f68 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    engine_name TEXT NOT NULL,
    canary_version TEXT NOT NULL,
    auto_halted BOOLEAN NOT NULL DEFAULT FALSE,
    diff_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f68_canary_tenant_deleted
    ON gootrjberg_canary_diffs_f68 (tenant_id, deleted_at, updated_at);
