-- Isolated DDL migration for R01-F74
-- Migration 0016: R01 Batch 14 (R01-F74..R01-F78)
-- Strictly additive, idempotent, tenant-isolated with optimistic locking (version) and soft-delete (deleted_at).

CREATE TABLE IF NOT EXISTS gootrjberg_sla_preemptions_f74 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    pool_name TEXT NOT NULL,
    predicted_p99_ms DOUBLE PRECISION NOT NULL DEFAULT 0,
    congestion_detected BOOLEAN NOT NULL DEFAULT FALSE,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f74_sla_tenant_deleted
    ON gootrjberg_sla_preemptions_f74 (tenant_id, deleted_at, updated_at);
