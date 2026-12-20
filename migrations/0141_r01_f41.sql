-- Isolated DDL migration for R01-F41
CREATE TABLE IF NOT EXISTS gootrjberg_pdfx6_preflight_jobs_f41 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    document_ref TEXT NOT NULL,
    output_intent_icc TEXT NOT NULL,
    ghent_2026_compliant BOOLEAN NOT NULL DEFAULT FALSE,
    certificate_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f41_pdfx6_tenant_deleted
    ON gootrjberg_pdfx6_preflight_jobs_f41 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f41_pdfx6_tenant_compliant
    ON gootrjberg_pdfx6_preflight_jobs_f41 (tenant_id, ghent_2026_compliant);
