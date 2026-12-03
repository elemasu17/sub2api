CREATE TABLE codex_local_authorizations (
    user_code_hash BYTEA PRIMARY KEY,
    group_id BIGINT NOT NULL CHECK (group_id IN (9, 11, 12)),
    redirect_uri TEXT NOT NULL,
    client_state TEXT NOT NULL,
    pkce_challenge TEXT NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    code_hash BYTEA UNIQUE,
    user_id BIGINT REFERENCES users(id) ON DELETE CASCADE,
    token_version BIGINT,
    CHECK ((code_hash IS NULL AND user_id IS NULL AND token_version IS NULL)
        OR (code_hash IS NOT NULL AND user_id IS NOT NULL AND token_version IS NOT NULL))
);
CREATE INDEX codex_local_authorizations_expiry ON codex_local_authorizations(expires_at);
