-- Isolated DDL migration for R01-F15
CREATE TABLE IF NOT EXISTS gootrjberg_ci_quality_snapshots_f15 (
    id              TEXT NOT NULL,
    tenant_id       TEXT NOT NULL,
    suite_name      TEXT NOT NULL,
    contract_ref    TEXT NOT NULL,
    drift_count     INTEGER NOT NULL DEFAULT 0,
    verdict         TEXT NOT NULL,
    version         BIGINT NOT NULL DEFAULT 1,
    payload_json    TEXT NOT NULL,
    deleted_at      TIMESTAMP NULL,
    created_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS idx_f15_tenant_suite
    ON gootrjberg_ci_quality_snapshots_f15 (tenant_id, suite_name, deleted_at);
