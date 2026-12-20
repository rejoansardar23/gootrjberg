-- Isolated DDL migration for R01-F43
CREATE TABLE IF NOT EXISTS gootrjberg_typst_compile_jobs_f43 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    pdf_standard TEXT NOT NULL,
    build_sha256 TEXT NOT NULL,
    estimated_pages INTEGER NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f43_typst_tenant_deleted
    ON gootrjberg_typst_compile_jobs_f43 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f43_typst_tenant_standard
    ON gootrjberg_typst_compile_jobs_f43 (tenant_id, pdf_standard);
