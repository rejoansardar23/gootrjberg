-- Isolated DDL migration for R01-F29
-- Migration 0006: R01 Batch 5 (R01-F29..R01-F33)
-- Strictly additive, idempotent, tenant-isolated with optimistic locking (version) and soft-delete (deleted_at).

CREATE TABLE IF NOT EXISTS gootrjberg_audio_media_sessions_f29 (
    id TEXT PRIMARY KEY,
    tenant_id TEXT NOT NULL,
    actor_id TEXT NOT NULL,
    version INTEGER NOT NULL DEFAULT 1,
    locale TEXT NOT NULL,
    codec TEXT NOT NULL,
    voice_command TEXT NOT NULL DEFAULT '',
    vad_segments INTEGER NOT NULL DEFAULT 1,
    status TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    created_at TIMESTAMP NOT NULL,
    updated_at TIMESTAMP NOT NULL,
    deleted_at TIMESTAMP NULL
);

CREATE INDEX IF NOT EXISTS idx_f29_audio_tenant_deleted
    ON gootrjberg_audio_media_sessions_f29 (tenant_id, deleted_at, updated_at);
CREATE INDEX IF NOT EXISTS idx_f29_audio_tenant_locale
    ON gootrjberg_audio_media_sessions_f29 (tenant_id, locale);
