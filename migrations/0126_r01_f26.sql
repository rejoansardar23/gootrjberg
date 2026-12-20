-- Isolated DDL migration for R01-F26
CREATE TABLE IF NOT EXISTS gootrjberg_comms_delivery_log_f26 (
    tenant_id        TEXT        NOT NULL,
    id               TEXT        NOT NULL,
    version          BIGINT      NOT NULL DEFAULT 1,
    from_domain      TEXT        NOT NULL,
    recipient        TEXT        NOT NULL,
    subject          TEXT        NOT NULL,
    dkim_sig_hex     TEXT        NOT NULL,
    mta_sts_mode     TEXT        NOT NULL DEFAULT 'enforce',
    delivery_status  TEXT        NOT NULL DEFAULT 'enqueued',
    payload          JSONB       NOT NULL DEFAULT '{}'::jsonb,
    deleted_at       TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS idx_f26_tenant_domain
    ON gootrjberg_comms_delivery_log_f26 (tenant_id, from_domain, delivery_status)
    WHERE deleted_at IS NULL;
