-- Isolated DDL migration for R01-F56
CREATE TABLE IF NOT EXISTS gootrjberg_wcag_proofs_f56 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    document_ref TEXT NOT NULL,
    conformance_level TEXT NOT NULL,
    passed BOOLEAN NOT NULL DEFAULT FALSE,
    proof_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f56_wcag_tenant_deleted
    ON gootrjberg_wcag_proofs_f56 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f56_wcag_tenant_passed
    ON gootrjberg_wcag_proofs_f56 (tenant_id, passed);
