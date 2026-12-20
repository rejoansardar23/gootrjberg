-- Isolated DDL migration for R01-F25
CREATE TABLE IF NOT EXISTS gootrjberg_experiment_assignments_f25 (
    tenant_id        TEXT        NOT NULL,
    id               TEXT        NOT NULL,
    version          BIGINT      NOT NULL DEFAULT 1,
    flag_key         TEXT        NOT NULL,
    subject_key      TEXT        NOT NULL,
    rollout_pct      INTEGER     NOT NULL DEFAULT 0,
    bucket           INTEGER     NOT NULL DEFAULT 0,
    enabled          BOOLEAN     NOT NULL DEFAULT FALSE,
    variant          TEXT        NOT NULL DEFAULT 'control',
    payload          JSONB       NOT NULL DEFAULT '{}'::jsonb,
    deleted_at       TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS idx_f25_tenant_flag
    ON gootrjberg_experiment_assignments_f25 (tenant_id, flag_key, subject_key)
    WHERE deleted_at IS NULL;
