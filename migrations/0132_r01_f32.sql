-- Isolated DDL migration for R01-F32
CREATE TABLE IF NOT EXISTS gootrjberg_installed_extensions_f32 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    plugin_id TEXT NOT NULL,
    plugin_version TEXT NOT NULL,
    hook_stage TEXT NOT NULL,
    manifest_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f32_plugins_tenant_deleted
    ON gootrjberg_installed_extensions_f32 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f32_plugins_tenant_hook
    ON gootrjberg_installed_extensions_f32 (tenant_id, hook_stage);
