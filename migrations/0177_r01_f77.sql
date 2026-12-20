-- Isolated DDL migration for R01-F77
CREATE TABLE IF NOT EXISTS gootrjberg_sovereign_einvoices_f77 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    regime TEXT NOT NULL,
    invoice_number TEXT NOT NULL,
    pdf_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f77_einvoice_tenant_deleted
    ON gootrjberg_sovereign_einvoices_f77 (tenant_id, deleted_at, updated_at);
