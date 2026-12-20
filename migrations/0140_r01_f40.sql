-- Isolated DDL migration for R01-F40
CREATE TABLE IF NOT EXISTS gootrjberg_platform_integrations_f40 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    platform_id TEXT NOT NULL,
    sdk_version TEXT NOT NULL,
    contract_sha256 TEXT NOT NULL,
    standalone_verified BOOLEAN NOT NULL DEFAULT TRUE,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f40_platform_tenant_deleted
    ON gootrjberg_platform_integrations_f40 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f40_platform_tenant_sdk
    ON gootrjberg_platform_integrations_f40 (tenant_id, sdk_version);
