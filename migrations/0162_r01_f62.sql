-- Isolated DDL migration for R01-F62
CREATE TABLE IF NOT EXISTS gootrjberg_design_frames_f62 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    design_tool TEXT NOT NULL,
    frame_name TEXT NOT NULL,
    pdf_sha256 TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f62_frame_tenant_deleted
    ON gootrjberg_design_frames_f62 (tenant_id, deleted_at, updated_at);
