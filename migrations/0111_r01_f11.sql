-- Isolated DDL migration for R01-F11
CREATE TABLE IF NOT EXISTS gootrjberg_telemetry_slo_windows_f11 (
    id              TEXT NOT NULL,
    tenant_id       TEXT NOT NULL,
    service_name    TEXT NOT NULL,
    sampled         BOOLEAN NOT NULL DEFAULT TRUE,
    error_rate      DOUBLE PRECISION NOT NULL DEFAULT 0,
    p99_latency_ms  DOUBLE PRECISION NOT NULL DEFAULT 0,
    version         BIGINT NOT NULL DEFAULT 1,
    payload_json    TEXT NOT NULL,
    deleted_at      TIMESTAMP NULL,
    created_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS idx_f11_tenant_service
    ON gootrjberg_telemetry_slo_windows_f11 (tenant_id, service_name, deleted_at);
