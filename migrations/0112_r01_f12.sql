-- Isolated DDL migration for R01-F12
CREATE TABLE IF NOT EXISTS gootrjberg_mcp_tool_invocations_f12 (
    id              TEXT NOT NULL,
    tenant_id       TEXT NOT NULL,
    tool_name       TEXT NOT NULL,
    approval_state  TEXT NOT NULL,
    version         BIGINT NOT NULL DEFAULT 1,
    payload_json    TEXT NOT NULL,
    deleted_at      TIMESTAMP NULL,
    created_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at      TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS idx_f12_tenant_tool_state
    ON gootrjberg_mcp_tool_invocations_f12 (tenant_id, tool_name, approval_state, deleted_at);
