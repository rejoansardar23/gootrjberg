-- Isolated DDL migration for R01-F69
-- Migration 0015: R01 Batch 13 (R01-F69..R01-F73)
-- Strictly additive, idempotent, tenant-isolated with optimistic locking (version) and soft-delete (deleted_at).

CREATE TABLE IF NOT EXISTS gootrjberg_edge_pops_f69 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    service_name TEXT NOT NULL,
    data_region TEXT NOT NULL,
    assigned_pop TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f69_edge_tenant_deleted
    ON gootrjberg_edge_pops_f69 (tenant_id, deleted_at, updated_at);
