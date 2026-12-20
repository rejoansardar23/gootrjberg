-- Isolated DDL migration for R01-F70
CREATE TABLE IF NOT EXISTS gootrjberg_pdf_seals_f70 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    document_title TEXT NOT NULL,
    kms_key_id TEXT NOT NULL,
    ciphertext_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f70_seal_tenant_deleted
    ON gootrjberg_pdf_seals_f70 (tenant_id, deleted_at, updated_at);
