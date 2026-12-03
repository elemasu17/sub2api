-- Existing sessions and older helpers are pinned to group 9.
ALTER TABLE codex_device_sessions ADD COLUMN group_id BIGINT NOT NULL DEFAULT 9
    CHECK (group_id IN (9, 11, 12));
