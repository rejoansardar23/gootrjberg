-- Isolated DDL migration for R01-F23
CREATE TABLE IF NOT EXISTS gootrjberg_report_schedules_f23 (
    tenant_id        TEXT        NOT NULL,
    id               TEXT        NOT NULL,
    version          BIGINT      NOT NULL DEFAULT 1,
    dashboard_id     TEXT        NOT NULL,
    cadence          TEXT        NOT NULL DEFAULT 'weekly',
    token_ttl_sec    INTEGER     NOT NULL DEFAULT 900,
    allowed_widgets  JSONB       NOT NULL DEFAULT '[]'::jsonb,
    status           TEXT        NOT NULL DEFAULT 'active',
    payload          JSONB       NOT NULL DEFAULT '{}'::jsonb,
    deleted_at       TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS idx_f23_tenant_dashboard
    ON gootrjberg_report_schedules_f23 (tenant_id, dashboard_id, status)
    WHERE deleted_at IS NULL;
