-- Isolated DDL migration for R01-F17
CREATE TABLE IF NOT EXISTS gootrjberg_storage_partition_catalog_f17 (
    id              TEXT NOT NULL,
    tenant_id       TEXT NOT NULL,
    partition_key   TEXT NOT NULL,
    bucket_name     TEXT NOT NULL,
    time_range      TEXT NOT NULL,
    backup_sha256   TEXT NOT NULL,
    version         BIGINT NOT NULL DEFAULT 1,
    payload_json    TEXT NOT NULL,
    deleted_at      TIMESTAMP NULL,
    created_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS idx_f17_tenant_bucket
    ON gootrjberg_storage_partition_catalog_f17 (tenant_id, bucket_name, deleted_at);
