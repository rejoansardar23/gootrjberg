-- Isolated DDL migration for R01-F31
CREATE TABLE IF NOT EXISTS gootrjberg_deployment_release_meta_f31 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    release_version TEXT NOT NULL,
    cluster_profile TEXT NOT NULL,
    manifest_sha256 TEXT NOT NULL,
    attestation_hmac TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f31_sovereign_tenant_deleted
    ON gootrjberg_deployment_release_meta_f31 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f31_sovereign_tenant_release
    ON gootrjberg_deployment_release_meta_f31 (tenant_id, release_version);
