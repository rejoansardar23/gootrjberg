-- Isolated DDL migration for R01-F64
-- Migration 0014: R01 Batch 12 (R01-F64..R01-F68)
-- Strictly additive, idempotent, tenant-isolated with optimistic locking (version) and soft-delete (deleted_at).

CREATE TABLE IF NOT EXISTS gootrjberg_thermal_labels_f64 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    label_title TEXT NOT NULL,
    printer_dpi INTEGER NOT NULL DEFAULT 203,
    output_format TEXT NOT NULL,
    zpl_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f64_thermal_tenant_deleted
    ON gootrjberg_thermal_labels_f64 (tenant_id, deleted_at, updated_at);
