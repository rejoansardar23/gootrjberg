-- Isolated DDL migration for R01-F51
CREATE TABLE IF NOT EXISTS gootrjberg_page_budgets_f51 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    document_ref TEXT NOT NULL,
    target_pages INTEGER NOT NULL,
    solved BOOLEAN NOT NULL DEFAULT FALSE,
    solver_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f51_budget_tenant_deleted
    ON gootrjberg_page_budgets_f51 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f51_budget_tenant_solved
    ON gootrjberg_page_budgets_f51 (tenant_id, solved);
