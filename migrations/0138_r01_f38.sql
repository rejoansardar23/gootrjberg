-- Isolated DDL migration for R01-F38
CREATE TABLE IF NOT EXISTS gootrjberg_standalone_web_workspaces_f38 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    workspace_name TEXT NOT NULL,
    wcag_profile TEXT NOT NULL,
    shell_manifest_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f38_web_tenant_deleted
    ON gootrjberg_standalone_web_workspaces_f38 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f38_web_tenant_name
    ON gootrjberg_standalone_web_workspaces_f38 (tenant_id, workspace_name);
