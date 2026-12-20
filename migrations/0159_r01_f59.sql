-- Isolated DDL migration for R01-F59
-- Migration 0013: R01 Batch 11 (R01-F59..R01-F63)
-- Strictly additive, idempotent, tenant-isolated with optimistic locking (version) and soft-delete (deleted_at).

CREATE TABLE IF NOT EXISTS gootrjberg_master_toc_binders_f59 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    binder_title TEXT NOT NULL,
    total_pages INTEGER NOT NULL DEFAULT 0,
    pdf_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f59_toc_tenant_deleted
    ON gootrjberg_master_toc_binders_f59 (tenant_id, deleted_at, updated_at);
