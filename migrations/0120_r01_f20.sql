-- Isolated DDL migration for R01-F20
CREATE TABLE IF NOT EXISTS gootrjberg_billing_entitlements_f20 (
    tenant_id        TEXT        NOT NULL,
    id               TEXT        NOT NULL,
    version          BIGINT      NOT NULL DEFAULT 1,
    plan_tier        TEXT        NOT NULL DEFAULT 'free',
    monthly_quota    BIGINT      NOT NULL DEFAULT 1000,
    billing_window   TEXT        NOT NULL,
    status           TEXT        NOT NULL DEFAULT 'active',
    payload          JSONB       NOT NULL DEFAULT '{}'::jsonb,
    deleted_at       TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS idx_f20_tenant_window
    ON gootrjberg_billing_entitlements_f20 (tenant_id, billing_window, status)
    WHERE deleted_at IS NULL;
