-- Isolated DDL migration for R01-F75
CREATE TABLE IF NOT EXISTS gootrjberg_bidi_mirrors_f75 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    template_name TEXT NOT NULL,
    target_locale TEXT NOT NULL,
    mirrored_css_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f75_bidi_tenant_deleted
    ON gootrjberg_bidi_mirrors_f75 (tenant_id, deleted_at, updated_at);
