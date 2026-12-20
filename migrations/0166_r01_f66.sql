-- Isolated DDL migration for R01-F66
CREATE TABLE IF NOT EXISTS gootrjberg_ocg_layers_f66 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    document_title TEXT NOT NULL,
    layer_count INTEGER NOT NULL DEFAULT 0,
    pdf_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f66_ocg_tenant_deleted
    ON gootrjberg_ocg_layers_f66 (tenant_id, deleted_at, updated_at);
