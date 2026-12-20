-- Isolated DDL migration for R01-F27
CREATE TABLE IF NOT EXISTS gootrjberg_enterprise_scim_sync_f27 (
    tenant_id        TEXT        NOT NULL,
    id               TEXT        NOT NULL,
    version          BIGINT      NOT NULL DEFAULT 1,
    protocol         TEXT        NOT NULL DEFAULT 'oidc',
    scim_group       TEXT        NOT NULL,
    rebac_relation   TEXT        NOT NULL,
    member_count     INTEGER     NOT NULL DEFAULT 0,
    prev_hash        TEXT        NOT NULL,
    entry_hash       TEXT        NOT NULL,
    payload          JSONB       NOT NULL DEFAULT '{}'::jsonb,
    deleted_at       TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS idx_f27_tenant_group
    ON gootrjberg_enterprise_scim_sync_f27 (tenant_id, scim_group, protocol)
    WHERE deleted_at IS NULL;
