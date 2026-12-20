-- Isolated DDL migration for R01-F16
CREATE TABLE IF NOT EXISTS gootrjberg_api_key_grants_f16 (
    id              TEXT NOT NULL,
    tenant_id       TEXT NOT NULL,
    key_label       TEXT NOT NULL,
    sdk_target      TEXT NOT NULL,
    lookup_hash     TEXT NOT NULL,
    status          TEXT NOT NULL,
    version         BIGINT NOT NULL DEFAULT 1,
    payload_json    TEXT NOT NULL,
    deleted_at      TIMESTAMP NULL,
    created_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS idx_f16_tenant_hash
    ON gootrjberg_api_key_grants_f16 (tenant_id, lookup_hash, deleted_at);
