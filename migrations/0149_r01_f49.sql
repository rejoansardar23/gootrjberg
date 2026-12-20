-- Isolated DDL migration for R01-F49
-- Migration 0010: R01 Batch 9 (R01-F49..R01-F53)
-- Strictly additive, idempotent, tenant-isolated with optimistic locking (version) and soft-delete (deleted_at).

CREATE TABLE IF NOT EXISTS gootrjberg_fhir_packets_f49 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    clinical_standard TEXT NOT NULL,
    packet_type TEXT NOT NULL,
    patient_ref_sha256 TEXT NOT NULL,
    packet_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f49_fhir_tenant_deleted
    ON gootrjberg_fhir_packets_f49 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f49_fhir_tenant_standard
    ON gootrjberg_fhir_packets_f49 (tenant_id, clinical_standard);
