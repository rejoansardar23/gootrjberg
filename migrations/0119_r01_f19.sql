-- Isolated DDL migration for R01-F19
-- Batch 3 (R01-F19..R01-F23) Normalized Durable Schema
-- Part of #1 (R01-F19, R01-F20, R01-F21, R01-F22, R01-F23)

CREATE TABLE IF NOT EXISTS gootrjberg_onboarding_progress_f19 (
    tenant_id        TEXT        NOT NULL,
    id               TEXT        NOT NULL,
    version          BIGINT      NOT NULL DEFAULT 1,
    stage            TEXT        NOT NULL DEFAULT 'draft',
    template_id      TEXT        NOT NULL DEFAULT 'starter',
    completed_steps  JSONB       NOT NULL DEFAULT '[]'::jsonb,
    progress_pct     INTEGER     NOT NULL DEFAULT 0,
    payload          JSONB       NOT NULL DEFAULT '{}'::jsonb,
    deleted_at       TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS idx_f19_tenant_stage
    ON gootrjberg_onboarding_progress_f19 (tenant_id, stage)
    WHERE deleted_at IS NULL;
