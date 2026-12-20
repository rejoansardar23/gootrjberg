-- Isolated DDL migration for R01-F55
CREATE TABLE IF NOT EXISTS gootrjberg_microprint_layers_f55 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    document_id TEXT NOT NULL,
    pattern_style TEXT NOT NULL,
    microprint_token TEXT NOT NULL,
    pdf_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f55_microprint_tenant_deleted
    ON gootrjberg_microprint_layers_f55 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f55_microprint_tenant_doc
    ON gootrjberg_microprint_layers_f55 (tenant_id, document_id);
