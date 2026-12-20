-- Isolated DDL migration for R01-F24
-- Batch 4 (R01-F24..R01-F28) Normalized Durable Schema
-- Part of #1 (R01-F24, R01-F25, R01-F26, R01-F27, R01-F28)

CREATE TABLE IF NOT EXISTS gootrjberg_document_export_jobs_f24 (
    tenant_id        TEXT        NOT NULL,
    id               TEXT        NOT NULL,
    version          BIGINT      NOT NULL DEFAULT 1,
    template_ref     TEXT        NOT NULL,
    pdf_profile      TEXT        NOT NULL DEFAULT 'PDF/A-2b',
    render_engine    TEXT        NOT NULL DEFAULT 'chromium',
    output_sha256    TEXT        NOT NULL,
    status           TEXT        NOT NULL DEFAULT 'completed',
    payload          JSONB       NOT NULL DEFAULT '{}'::jsonb,
    deleted_at       TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS idx_f24_tenant_template
    ON gootrjberg_document_export_jobs_f24 (tenant_id, template_ref, status)
    WHERE deleted_at IS NULL;
