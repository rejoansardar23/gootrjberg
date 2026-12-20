-- Isolated DDL migration for R01-F57
CREATE TABLE IF NOT EXISTS gootrjberg_preview_streams_f57 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    document_title TEXT NOT NULL,
    preview_format TEXT NOT NULL,
    page_count INTEGER NOT NULL DEFAULT 0,
    stream_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f57_preview_tenant_deleted
    ON gootrjberg_preview_streams_f57 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f57_preview_tenant_format
    ON gootrjberg_preview_streams_f57 (tenant_id, preview_format);
