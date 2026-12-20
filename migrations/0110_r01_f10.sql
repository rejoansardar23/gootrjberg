-- Isolated DDL migration for R01-F10
CREATE TABLE IF NOT EXISTS gootrjberg_ai_routing_traces_f10 (
    id              TEXT NOT NULL,
    tenant_id       TEXT NOT NULL,
    model_selected  TEXT NOT NULL,
    dlp_redactions  INTEGER NOT NULL DEFAULT 0,
    tokens_used     BIGINT NOT NULL DEFAULT 0,
    latency_ms      DOUBLE PRECISION NOT NULL DEFAULT 0,
    version         BIGINT NOT NULL DEFAULT 1,
    payload_json    TEXT NOT NULL,
    deleted_at      TIMESTAMP NULL,
    created_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS idx_f10_tenant_created
    ON gootrjberg_ai_routing_traces_f10 (tenant_id, created_at, deleted_at);
