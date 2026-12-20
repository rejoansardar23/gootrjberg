-- Isolated DDL migration for R01-F42
CREATE TABLE IF NOT EXISTS gootrjberg_pdfvt3_stream_jobs_f42 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    template_ref TEXT NOT NULL,
    data_format TEXT NOT NULL,
    record_count INTEGER NOT NULL,
    xobject_manifest_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f42_pdfvt3_tenant_deleted
    ON gootrjberg_pdfvt3_stream_jobs_f42 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f42_pdfvt3_tenant_template
    ON gootrjberg_pdfvt3_stream_jobs_f42 (tenant_id, template_ref);
