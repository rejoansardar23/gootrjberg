-- Isolated DDL migration for R01-F28
CREATE TABLE IF NOT EXISTS gootrjberg_graph_sync_entities_f28 (
    tenant_id        TEXT        NOT NULL,
    id               TEXT        NOT NULL,
    version          BIGINT      NOT NULL DEFAULT 1,
    graph_name       TEXT        NOT NULL,
    seed_entity      TEXT        NOT NULL,
    max_hops         INTEGER     NOT NULL DEFAULT 2,
    reached_count    INTEGER     NOT NULL DEFAULT 0,
    graph_sha256     TEXT        NOT NULL,
    payload          JSONB       NOT NULL DEFAULT '{}'::jsonb,
    deleted_at       TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS idx_f28_tenant_graph
    ON gootrjberg_graph_sync_entities_f28 (tenant_id, graph_name, seed_entity)
    WHERE deleted_at IS NULL;
