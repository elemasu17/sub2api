-- Let the desktop helper pair Claude Desktop with group 18 (正价Kiro-Claude).
-- Both tables only hold short-lived pairing rows, so re-checking is cheap.
ALTER TABLE codex_device_sessions DROP CONSTRAINT IF EXISTS codex_device_sessions_group_id_check;
ALTER TABLE codex_device_sessions ADD CONSTRAINT codex_device_sessions_group_id_check
    CHECK (group_id IN (9, 11, 12, 18));
ALTER TABLE codex_local_authorizations DROP CONSTRAINT IF EXISTS codex_local_authorizations_group_id_check;
ALTER TABLE codex_local_authorizations ADD CONSTRAINT codex_local_authorizations_group_id_check
    CHECK (group_id IN (9, 11, 12, 18));
