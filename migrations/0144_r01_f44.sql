-- Isolated DDL migration for R01-F44
-- Migration 0009: R01 Batch 8 (R01-F44..R01-F48)
-- Strictly additive, idempotent, tenant-isolated with optimistic locking (version) and soft-delete (deleted_at).

CREATE TABLE IF NOT EXISTS gootrjberg_ixbrl_filings_f44 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    filing_authority TEXT NOT NULL,
    taxonomy_version TEXT NOT NULL,
    tag_parity_verified BOOLEAN NOT NULL DEFAULT FALSE,
    filing_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f44_ixbrl_tenant_deleted
    ON gootrjberg_ixbrl_filings_f44 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f44_ixbrl_tenant_authority
    ON gootrjberg_ixbrl_filings_f44 (tenant_id, filing_authority);
