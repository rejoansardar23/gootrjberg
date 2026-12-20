-- Isolated DDL migration for R01-F48
CREATE TABLE IF NOT EXISTS gootrjberg_braille_exports_f48 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    braille_table TEXT NOT NULL,
    output_format TEXT NOT NULL,
    emboss_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f48_braille_tenant_deleted
    ON gootrjberg_braille_exports_f48 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f48_braille_tenant_table
    ON gootrjberg_braille_exports_f48 (tenant_id, braille_table);
