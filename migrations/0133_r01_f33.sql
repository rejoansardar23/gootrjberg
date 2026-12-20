-- Isolated DDL migration for R01-F33
CREATE TABLE IF NOT EXISTS gootrjberg_i18n_override_bundles_f33 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    locale TEXT NOT NULL,
    direction TEXT NOT NULL,
    compliance_region TEXT NOT NULL,
    gzip_bytes INTEGER NOT NULL,
    bundle_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f33_i18n_tenant_deleted
    ON gootrjberg_i18n_override_bundles_f33 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f33_i18n_tenant_locale
    ON gootrjberg_i18n_override_bundles_f33 (tenant_id, locale);
