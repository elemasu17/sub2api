-- GW owns policy. Import and generic account updates only own their existing
-- columns. Rebuild the scheduler projection even on wholesale extra replacement.
ALTER TABLE accounts ADD COLUMN IF NOT EXISTS codex_pool_policy jsonb;
CREATE OR REPLACE FUNCTION project_codex_pool_policy() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    -- Imports invalidate transient ordering evidence. They do not clear
    -- durable restrictions. No credential values are read or copied.
    IF TG_ARGV[0]='invalidate_hint' AND NEW.codex_pool_policy->>'hint_until' IS NOT NULL THEN
        NEW.codex_pool_policy := NEW.codex_pool_policy - 'kick_at' - 'hint_until';
    END IF;
    IF NEW.codex_pool_policy IS NOT NULL THEN
        NEW.extra := jsonb_set(COALESCE(NULLIF(NEW.extra, 'null'::jsonb), '{}'::jsonb),
                              '{codex_pool_policy}', NEW.codex_pool_policy);
    ELSIF NEW.extra ? 'codex_pool_policy' THEN
        NEW.extra := NEW.extra - 'codex_pool_policy';
    END IF;
    RETURN NEW;
END;
$$;
DROP TRIGGER IF EXISTS trg_codex_pool_policy ON accounts;
CREATE TRIGGER trg_codex_pool_policy BEFORE INSERT OR UPDATE OF extra, codex_pool_policy
ON accounts FOR EACH ROW EXECUTE FUNCTION project_codex_pool_policy();

DROP TRIGGER IF EXISTS trg_codex_pool_hint ON accounts;
CREATE TRIGGER trg_codex_pool_hint BEFORE UPDATE OF credentials, schedulable, status
ON accounts FOR EACH ROW WHEN (OLD.codex_pool_policy->>'hint_until' IS NOT NULL)
EXECUTE FUNCTION project_codex_pool_policy('invalidate_hint');

CREATE TABLE IF NOT EXISTS codex_pool_reviews (
    account_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    review_id text NOT NULL,
    reviewed_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (account_id, review_id)
);

-- A last_used_at flush always rewrites updated_at. Keep an independent
-- monotonic version for policy CAS, including changes reverted before PUT.
ALTER TABLE accounts ADD COLUMN IF NOT EXISTS codex_pool_revision bigint NOT NULL DEFAULT 0;
CREATE OR REPLACE FUNCTION advance_codex_pool_revision() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    NEW.codex_pool_revision := OLD.codex_pool_revision + 1;
    RETURN NEW;
END;
$$;
DROP TRIGGER IF EXISTS trg_codex_pool_revision ON accounts;
CREATE TRIGGER trg_codex_pool_revision BEFORE UPDATE OF
    platform, type, credentials, extra, codex_pool_policy, deleted_at,
    proxy_id, concurrency, priority, rate_multiplier, status, error_message,
    expires_at, auto_pause_on_expired, schedulable, rate_limited_at,
    rate_limit_reset_at, overload_until, temp_unschedulable_until,
    temp_unschedulable_reason, parent_account_id, quota_dimension, load_factor
ON accounts FOR EACH ROW EXECUTE FUNCTION advance_codex_pool_revision();
