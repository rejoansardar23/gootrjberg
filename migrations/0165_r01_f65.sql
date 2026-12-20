-- Isolated DDL migration for R01-F65
CREATE TABLE IF NOT EXISTS gootrjberg_deterministic_sandboxes_f65 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    document_ref TEXT NOT NULL,
    rng_seed BIGINT NOT NULL,
    pdf_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f65_sandbox_tenant_deleted
    ON gootrjberg_deterministic_sandboxes_f65 (tenant_id, deleted_at, updated_at);
