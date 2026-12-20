-- Isolated DDL migration for R01-F22
CREATE TABLE IF NOT EXISTS gootrjberg_collab_crdt_snapshots_f22 (
    tenant_id        TEXT        NOT NULL,
    id               TEXT        NOT NULL,
    version          BIGINT      NOT NULL DEFAULT 1,
    doc_key          TEXT        NOT NULL,
    state_vector     JSONB       NOT NULL DEFAULT '{}'::jsonb,
    snapshot_sha256  TEXT        NOT NULL,
    active_editors   INTEGER     NOT NULL DEFAULT 1,
    payload          JSONB       NOT NULL DEFAULT '{}'::jsonb,
    deleted_at       TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS idx_f22_tenant_doc
    ON gootrjberg_collab_crdt_snapshots_f22 (tenant_id, doc_key)
    WHERE deleted_at IS NULL;
