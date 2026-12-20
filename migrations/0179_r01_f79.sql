-- Isolated DDL migration for R01-F79
-- Migration 0017: Batch 15 (R01-F79..R01-F80)
-- Shared Centralized GPU Baseline & Open-Weight AI Model Research + Autonomous Natural-Language AI Execution

CREATE TABLE IF NOT EXISTS prod_f79_gpu_baselines (
    id TEXT NOT NULL,
    tenant_id TEXT NOT NULL,
    workload_name TEXT NOT NULL,
    model_id TEXT NOT NULL,
    combination_tier TEXT NOT NULL,
    recommended_gpu TEXT NOT NULL,
    training_vram_gb DOUBLE PRECISION NOT NULL DEFAULT 0,
    cost_per_1k_pdfs_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
    gross_margin_pct DOUBLE PRECISION NOT NULL DEFAULT 0,
    artifact_sha256 TEXT NOT NULL DEFAULT '',
    payload_json TEXT NOT NULL,
    version BIGINT NOT NULL DEFAULT 1,
    deleted_at TIMESTAMP NULL,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS idx_prod_f79_gpu_baselines_tenant_model
    ON prod_f79_gpu_baselines (tenant_id, model_id, created_at);

CREATE TABLE IF NOT EXISTS prod_f80_nl_executions (
    id TEXT NOT NULL,
    tenant_id TEXT NOT NULL,
    brief_title TEXT NOT NULL,
    execution_status TEXT NOT NULL,
    hitl_approved BOOLEAN NOT NULL DEFAULT FALSE,
    repair_iterations INT NOT NULL DEFAULT 0,
    estimated_cost_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
    artifact_sha256 TEXT NOT NULL DEFAULT '',
    payload_json TEXT NOT NULL,
    version BIGINT NOT NULL DEFAULT 1,
    deleted_at TIMESTAMP NULL,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS idx_prod_f80_nl_executions_tenant_status
    ON prod_f80_nl_executions (tenant_id, execution_status, created_at);
