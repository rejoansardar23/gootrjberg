-- Isolated DDL migration for R01-F09
-- Migration 0002: R01 Batch 1 (R01-F09, R01-F10, R01-F11, R01-F12, R01-F13)
-- Compatible with PostgreSQL 15+ and SQLite 3.35+

CREATE TABLE IF NOT EXISTS gootrjberg_reliability_incidents_f09 (
    id              TEXT NOT NULL,
    tenant_id       TEXT NOT NULL,
    subject         TEXT NOT NULL,
    relation        TEXT NOT NULL,
    object_ref      TEXT NOT NULL,
    decision        TEXT NOT NULL,
    version         BIGINT NOT NULL DEFAULT 1,
    payload_json    TEXT NOT NULL,
    deleted_at      TIMESTAMP NULL,
    created_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS idx_f09_tenant_object
    ON gootrjberg_reliability_incidents_f09 (tenant_id, object_ref, deleted_at);
