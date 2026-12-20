-- Isolated DDL migration for R01-F18
CREATE TABLE IF NOT EXISTS gootrjberg_security_audit_ledger_f18 (
    id              TEXT NOT NULL,
    tenant_id       TEXT NOT NULL,
    vault_label     TEXT NOT NULL,
    prev_hash       TEXT NOT NULL,
    entry_hash      TEXT NOT NULL,
    cipher_alg      TEXT NOT NULL DEFAULT 'AES-256-GCM',
    version         BIGINT NOT NULL DEFAULT 1,
    payload_json    TEXT NOT NULL,
    deleted_at      TIMESTAMP NULL,
    created_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS idx_f18_tenant_vault
    ON gootrjberg_security_audit_ledger_f18 (tenant_id, vault_label, deleted_at);
