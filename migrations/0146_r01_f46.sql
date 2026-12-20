-- Isolated DDL migration for R01-F46
CREATE TABLE IF NOT EXISTS gootrjberg_spot_color_jobs_f46 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    document_ref TEXT NOT NULL,
    overprint_ink_count INTEGER NOT NULL DEFAULT 0,
    separation_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f46_spot_tenant_deleted
    ON gootrjberg_spot_color_jobs_f46 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f46_spot_tenant_doc
    ON gootrjberg_spot_color_jobs_f46 (tenant_id, document_ref);
