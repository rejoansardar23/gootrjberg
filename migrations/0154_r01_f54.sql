-- Isolated DDL migration for R01-F54
-- Migration 0012: R01 Batch 10 (R01-F54..R01-F58)
-- Strictly additive, idempotent, tenant-isolated with optimistic locking (version) and soft-delete (deleted_at).

CREATE TABLE IF NOT EXISTS gootrjberg_epub_publications_f54 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    title TEXT NOT NULL,
    layout_mode TEXT NOT NULL,
    epub_sha256 TEXT NOT NULL,
    pdf_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f54_epub_tenant_deleted
    ON gootrjberg_epub_publications_f54 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f54_epub_tenant_layout
    ON gootrjberg_epub_publications_f54 (tenant_id, layout_mode);
