-- Isolated DDL migration for R01-F78
CREATE TABLE IF NOT EXISTS gootrjberg_sign_ready_f78 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    document_title TEXT NOT NULL,
    page_size TEXT NOT NULL,
    pdf_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f78_signready_tenant_deleted
    ON gootrjberg_sign_ready_f78 (tenant_id, deleted_at, updated_at);
