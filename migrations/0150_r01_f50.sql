-- Isolated DDL migration for R01-F50
CREATE TABLE IF NOT EXISTS gootrjberg_locale_sandboxes_f50 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    locale TEXT NOT NULL,
    currency_code TEXT NOT NULL,
    format_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f50_locale_tenant_deleted
    ON gootrjberg_locale_sandboxes_f50 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f50_locale_tenant_currency
    ON gootrjberg_locale_sandboxes_f50 (tenant_id, currency_code);
