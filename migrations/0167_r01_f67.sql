-- Isolated DDL migration for R01-F67
CREATE TABLE IF NOT EXISTS gootrjberg_glyph_audits_f67 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    document_ref TEXT NOT NULL,
    passed BOOLEAN NOT NULL DEFAULT TRUE,
    audit_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f67_glyph_tenant_deleted
    ON gootrjberg_glyph_audits_f67 (tenant_id, deleted_at, updated_at);
