-- Isolated DDL migration for R01-F61
CREATE TABLE IF NOT EXISTS gootrjberg_manifest_runs_f61 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    manifest_name TEXT NOT NULL,
    template_id TEXT NOT NULL,
    pdf_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f61_manifest_tenant_deleted
    ON gootrjberg_manifest_runs_f61 (tenant_id, deleted_at, updated_at);
