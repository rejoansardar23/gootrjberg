-- Isolated DDL migration for R01-F39
-- Migration 0008: R01 Batch 7 (R01-F39..R01-F43)
-- Strictly additive, idempotent, tenant-isolated with optimistic locking (version) and soft-delete (deleted_at).

CREATE TABLE IF NOT EXISTS gootrjberg_desktop_agents_f39 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    os_target TEXT NOT NULL,
    arch TEXT NOT NULL,
    air_gapped BOOLEAN NOT NULL DEFAULT FALSE,
    manifest_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f39_desktop_tenant_deleted
    ON gootrjberg_desktop_agents_f39 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f39_desktop_tenant_os
    ON gootrjberg_desktop_agents_f39 (tenant_id, os_target);
