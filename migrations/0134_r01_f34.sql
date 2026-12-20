-- Isolated DDL migration for R01-F34
-- Migration 0007: R01 Batch 6 (R01-F34..R01-F38)
-- Strictly additive, idempotent, tenant-isolated with optimistic locking (version) and soft-delete (deleted_at).

CREATE TABLE IF NOT EXISTS gootrjberg_mobile_sync_cursors_f34 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    device_id TEXT NOT NULL,
    sync_cursor INTEGER NOT NULL DEFAULT 0,
    next_cursor INTEGER NOT NULL DEFAULT 0,
    push_channel TEXT NOT NULL,
    cursor_checksum TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f34_pwa_tenant_deleted
    ON gootrjberg_mobile_sync_cursors_f34 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f34_pwa_tenant_device
    ON gootrjberg_mobile_sync_cursors_f34 (tenant_id, device_id);
