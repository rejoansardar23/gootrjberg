-- Migration 0001: Centralized Production Auth, Tenant Memberships, Idempotency & Immutable Usage Ledger
-- Compatible with PostgreSQL 15+ and SQLite 3.35+

CREATE TABLE IF NOT EXISTS prod_api_keys (
    id              TEXT PRIMARY KEY,
    tenant_id       TEXT NOT NULL,
    actor_id        TEXT NOT NULL,
    lookup_hash     TEXT NOT NULL UNIQUE,
    roles_json      TEXT NOT NULL DEFAULT '[]',
    revoked_at      TIMESTAMP NULL,
    expires_at      TIMESTAMP NULL,
    created_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_prod_api_keys_tenant_lookup
    ON prod_api_keys (tenant_id, lookup_hash);

CREATE TABLE IF NOT EXISTS prod_tenant_memberships (
    tenant_id       TEXT NOT NULL,
    actor_id        TEXT NOT NULL,
    roles_json      TEXT NOT NULL DEFAULT '[]',
    version         BIGINT NOT NULL DEFAULT 1,
    deleted_at      TIMESTAMP NULL,
    updated_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (tenant_id, actor_id)
);

CREATE TABLE IF NOT EXISTS prod_idempotency_keys (
    tenant_id       TEXT NOT NULL,
    scope           TEXT NOT NULL,
    idem_key        TEXT NOT NULL,
    request_hash    TEXT NOT NULL,
    status_code     INTEGER NOT NULL,
    response_json   TEXT NOT NULL,
    created_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (tenant_id, scope, idem_key)
);

CREATE TABLE IF NOT EXISTS prod_usage_ledger (
    entry_id        TEXT PRIMARY KEY,
    tenant_id       TEXT NOT NULL,
    feature_id      TEXT NOT NULL,
    actor_id        TEXT NOT NULL,
    units           BIGINT NOT NULL CHECK (units >= 0),
    cost_micros     BIGINT NOT NULL DEFAULT 0 CHECK (cost_micros >= 0),
    trace_id        TEXT NOT NULL,
    created_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX IF NOT EXISTS idx_prod_usage_ledger_tenant_feature
    ON prod_usage_ledger (tenant_id, feature_id, created_at);
