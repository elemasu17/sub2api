CREATE TABLE IF NOT EXISTS codex_device_sessions (
    device_hash BYTEA PRIMARY KEY,
    user_code_hash BYTEA NOT NULL UNIQUE,
    expires_at TIMESTAMPTZ NOT NULL,
    user_id BIGINT REFERENCES users(id) ON DELETE CASCADE,
    token_version BIGINT,
    api_key_id BIGINT REFERENCES api_keys(id) ON DELETE CASCADE,
    acknowledged BOOLEAN NOT NULL DEFAULT FALSE,
    CHECK (api_key_id IS NULL OR user_id IS NOT NULL),
    CHECK (NOT acknowledged OR api_key_id IS NOT NULL)
);
CREATE INDEX IF NOT EXISTS codex_device_sessions_expiry ON codex_device_sessions(expires_at);
