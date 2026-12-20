-- Isolated DDL migration for R01-F80
CREATE TABLE IF NOT EXISTS prod_f80_records (
    tenant_id   TEXT NOT NULL,
    id          TEXT NOT NULL,
    version     BIGINT NOT NULL DEFAULT 1,
    payload     JSONB NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deleted_at  TIMESTAMPTZ NULL,
    PRIMARY KEY (tenant_id, id)
);
