-- Isolated DDL migration for R01-F73
CREATE TABLE IF NOT EXISTS gootrjberg_pdf3d_embeds_f73 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    manual_title TEXT NOT NULL,
    model_name TEXT NOT NULL,
    pdf_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f73_pdf3d_tenant_deleted
    ON gootrjberg_pdf3d_embeds_f73 (tenant_id, deleted_at, updated_at);
