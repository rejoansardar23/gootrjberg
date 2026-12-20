-- Isolated DDL migration for R01-F21
CREATE TABLE IF NOT EXISTS gootrjberg_perf_benchmark_runs_f21 (
    tenant_id         TEXT        NOT NULL,
    id                TEXT        NOT NULL,
    version           BIGINT      NOT NULL DEFAULT 1,
    route_key         TEXT        NOT NULL,
    baseline_p95_ms   DOUBLE PRECISION NOT NULL,
    optimized_p95_ms  DOUBLE PRECISION NOT NULL,
    reduction_pct     DOUBLE PRECISION NOT NULL,
    cache_hit_rate    DOUBLE PRECISION NOT NULL DEFAULT 0,
    payload           JSONB       NOT NULL DEFAULT '{}'::jsonb,
    deleted_at        TIMESTAMPTZ,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS idx_f21_tenant_route
    ON gootrjberg_perf_benchmark_runs_f21 (tenant_id, route_key)
    WHERE deleted_at IS NULL;
