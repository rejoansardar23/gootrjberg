-- Isolated DDL migration for R01-F76
CREATE TABLE IF NOT EXISTS gootrjberg_image_upscales_f76 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    asset_name TEXT NOT NULL,
    output_dpi INTEGER NOT NULL,
    sample_png_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f76_upscale_tenant_deleted
    ON gootrjberg_image_upscales_f76 (tenant_id, deleted_at, updated_at);
