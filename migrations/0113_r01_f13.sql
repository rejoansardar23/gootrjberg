-- Isolated DDL migration for R01-F13
CREATE TABLE IF NOT EXISTS gootrjberg_cloudevents_outbox_f13 (
    id              TEXT NOT NULL,
    tenant_id       TEXT NOT NULL,
    event_type      TEXT NOT NULL,
    delivery_status TEXT NOT NULL,
    version         BIGINT NOT NULL DEFAULT 1,
    payload_json    TEXT NOT NULL,
    deleted_at      TIMESTAMP NULL,
    created_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS idx_f13_tenant_status
    ON gootrjberg_cloudevents_outbox_f13 (tenant_id, delivery_status, deleted_at);
