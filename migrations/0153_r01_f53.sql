-- Isolated DDL migration for R01-F53
CREATE TABLE IF NOT EXISTS gootrjberg_cad_blueprints_f53 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    cad_source_ref TEXT NOT NULL,
    sheet_format TEXT NOT NULL,
    scale_ratio TEXT NOT NULL,
    blueprint_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f53_cad_tenant_deleted
    ON gootrjberg_cad_blueprints_f53 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f53_cad_tenant_format
    ON gootrjberg_cad_blueprints_f53 (tenant_id, sheet_format);
