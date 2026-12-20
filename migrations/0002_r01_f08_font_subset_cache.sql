-- R01-F08: Font Subset Cache durable table DDL
CREATE TABLE IF NOT EXISTS prod_f08_font_subsets (
    tenant_id       TEXT        NOT NULL,
    id              TEXT        NOT NULL,
    version         BIGINT      NOT NULL DEFAULT 1,
    font_family     TEXT        NOT NULL,
    glyph_set       TEXT        NOT NULL,
    subset_sha256   TEXT        NOT NULL,
    original_bytes  BIGINT      NOT NULL,
    subset_bytes    BIGINT      NOT NULL,
    reduction_pct   DOUBLE PRECISION NOT NULL,
    cache_status    TEXT        NOT NULL DEFAULT 'WARM',
    artifact_id     TEXT        NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    deleted_at      TIMESTAMPTZ NULL,
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS idx_prod_f08_font_subsets_tenant_sha
    ON prod_f08_font_subsets (tenant_id, subset_sha256)
    WHERE deleted_at IS NULL;
