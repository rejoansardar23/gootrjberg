-- Isolated DDL migration for R01-F30
CREATE TABLE IF NOT EXISTS gootrjberg_ocr_extraction_jobs_f30 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    attachment_name TEXT NOT NULL,
    mime_type TEXT NOT NULL,
    pages INTEGER NOT NULL,
    routed_engine TEXT NOT NULL,
    content_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f30_ocr_tenant_deleted
    ON gootrjberg_ocr_extraction_jobs_f30 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f30_ocr_tenant_engine
    ON gootrjberg_ocr_extraction_jobs_f30 (tenant_id, routed_engine);
