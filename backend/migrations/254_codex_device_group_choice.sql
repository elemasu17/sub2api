-- Older helpers can only accept group 9. New helpers start unbound until approval.
ALTER TABLE codex_device_sessions ADD COLUMN group_id BIGINT DEFAULT 9
    CHECK (group_id IN (9, 11, 12)),
    ADD CONSTRAINT codex_approved_group_required CHECK (user_id IS NULL OR group_id IS NOT NULL);
