-- Isolated DDL migration for R01-F35
CREATE TABLE IF NOT EXISTS gootrjberg_autonomous_agent_runs_f35 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    objective TEXT NOT NULL,
    max_steps INTEGER NOT NULL,
    budget_micros INTEGER NOT NULL,
    plan_sha256 TEXT NOT NULL,
    status TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f35_agent_tenant_deleted
    ON gootrjberg_autonomous_agent_runs_f35 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f35_agent_tenant_status
    ON gootrjberg_autonomous_agent_runs_f35 (tenant_id, status);
