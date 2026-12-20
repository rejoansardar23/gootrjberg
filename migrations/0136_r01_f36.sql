-- Isolated DDL migration for R01-F36
CREATE TABLE IF NOT EXISTS gootrjberg_regional_shard_directory_f36 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    home_region TEXT NOT NULL,
    residency_policy TEXT NOT NULL,
    conflict_strategy TEXT NOT NULL,
    routing_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f36_geo_tenant_deleted
    ON gootrjberg_regional_shard_directory_f36 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f36_geo_tenant_region
    ON gootrjberg_regional_shard_directory_f36 (tenant_id, home_region);
