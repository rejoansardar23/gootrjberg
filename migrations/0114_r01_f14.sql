-- Isolated DDL migration for R01-F14
-- Migration 0003: R01 Batch 2 (R01-F14, R01-F15, R01-F16, R01-F17, R01-F18)
-- Compatible with PostgreSQL 15+ and SQLite 3.35+

CREATE TABLE IF NOT EXISTS gootrjberg_search_sync_checkpoints_f14 (
    id              TEXT NOT NULL,
    tenant_id       TEXT NOT NULL,
    index_name      TEXT NOT NULL,
    checkpoint_seq  BIGINT NOT NULL DEFAULT 0,
    doc_count       INTEGER NOT NULL DEFAULT 0,
    rrf_k           INTEGER NOT NULL DEFAULT 60,
    version         BIGINT NOT NULL DEFAULT 1,
    payload_json    TEXT NOT NULL,
    deleted_at      TIMESTAMP NULL,
    created_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS idx_f14_tenant_index
    ON gootrjberg_search_sync_checkpoints_f14 (tenant_id, index_name, deleted_at);
