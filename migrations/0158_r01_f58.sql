-- Isolated DDL migration for R01-F58
CREATE TABLE IF NOT EXISTS gootrjberg_ink_optimizations_f58 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    document_ref TEXT NOT NULL,
    eco_mode TEXT NOT NULL,
    max_tac_percent DOUBLE PRECISION NOT NULL DEFAULT 300.0,
    optimized_pdf_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f58_ink_tenant_deleted
    ON gootrjberg_ink_optimizations_f58 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f58_ink_tenant_eco
    ON gootrjberg_ink_optimizations_f58 (tenant_id, eco_mode);
