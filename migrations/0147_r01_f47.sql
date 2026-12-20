-- Isolated DDL migration for R01-F47
CREATE TABLE IF NOT EXISTS gootrjberg_imposition_jobs_f47 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    document_ref TEXT NOT NULL,
    layout_mode TEXT NOT NULL,
    signature_pages INTEGER NOT NULL,
    imposition_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f47_imposition_tenant_deleted
    ON gootrjberg_imposition_jobs_f47 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f47_imposition_tenant_layout
    ON gootrjberg_imposition_jobs_f47 (tenant_id, layout_mode);
