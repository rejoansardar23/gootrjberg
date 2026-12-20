-- Isolated DDL migration for R01-F37
CREATE TABLE IF NOT EXISTS gootrjberg_ecosystem_federation_links_f37 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    partner_org_id TEXT NOT NULL,
    dataset_ref TEXT NOT NULL,
    handshake_sha256 TEXT NOT NULL,
    ttl_seconds INTEGER NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f37_fed_tenant_deleted
    ON gootrjberg_ecosystem_federation_links_f37 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f37_fed_tenant_partner
    ON gootrjberg_ecosystem_federation_links_f37 (tenant_id, partner_org_id);
