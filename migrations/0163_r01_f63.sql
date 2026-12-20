-- Isolated DDL migration for R01-F63
CREATE TABLE IF NOT EXISTS gootrjberg_legal_pleadings_f63 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    case_caption TEXT NOT NULL,
    jurisdiction TEXT NOT NULL,
    pdf_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f63_pleading_tenant_deleted
    ON gootrjberg_legal_pleadings_f63 (tenant_id, deleted_at, updated_at);
