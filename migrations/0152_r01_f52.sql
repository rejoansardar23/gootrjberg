-- Isolated DDL migration for R01-F52
CREATE TABLE IF NOT EXISTS gootrjberg_stem_jobs_f52 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    notation_engine TEXT NOT NULL,
    equation_count INTEGER NOT NULL DEFAULT 0,
    molecule_count INTEGER NOT NULL DEFAULT 0,
    svg_bundle_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f52_stem_tenant_deleted
    ON gootrjberg_stem_jobs_f52 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f52_stem_tenant_engine
    ON gootrjberg_stem_jobs_f52 (tenant_id, notation_engine);
