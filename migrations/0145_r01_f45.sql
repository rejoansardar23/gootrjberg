-- Isolated DDL migration for R01-F45
CREATE TABLE IF NOT EXISTS gootrjberg_vector_barcodes_f45 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    symbology TEXT NOT NULL,
    target_page INTEGER NOT NULL,
    svg_path_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f45_barcode_tenant_deleted
    ON gootrjberg_vector_barcodes_f45 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f45_barcode_tenant_symbology
    ON gootrjberg_vector_barcodes_f45 (tenant_id, symbology);
