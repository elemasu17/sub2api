-- No backfill from error_message, extra or event history. Only the authenticated
-- upstream 401 writer may start a chain. Keep opaque witnesses outside the DTO.
CREATE SEQUENCE IF NOT EXISTS codex_auth_revision_seq;
CREATE TABLE IF NOT EXISTS codex_auth_recoveries (
    account_id bigint PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE,
    revision bigint NOT NULL DEFAULT nextval('codex_auth_revision_seq'),
    failed_generation text NOT NULL CHECK (failed_generation ~ '^[0-9a-f]{64}$'),
    blocked_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    scope_hash text,
    failed_nonce uuid,
    failed_at timestamptz,
    rotated_at timestamptz,
    accepted_nonce uuid,
    accepted_at timestamptz,
    CHECK ((failed_at IS NULL) = (failed_nonce IS NULL)),
    CHECK ((failed_at IS NULL) = (scope_hash IS NULL)),
    CHECK (failed_at IS NULL OR failed_at >= blocked_at),
    CHECK (rotated_at IS NULL OR (failed_at IS NOT NULL AND rotated_at >= failed_at)),
    CHECK ((accepted_at IS NULL) = (accepted_nonce IS NULL)),
    CHECK (accepted_at IS NULL OR (rotated_at IS NOT NULL AND accepted_at >= rotated_at AND accepted_nonce <> failed_nonce))
);

-- Reserve UUIDs only for attempts against a live recovery chain. Reuse across
-- accounts or after a successful transition cannot issue a second witness.
CREATE TABLE IF NOT EXISTS codex_auth_observation_ids (
    nonce uuid PRIMARY KEY,
    account_id bigint NOT NULL,
    scope_hash text NOT NULL,
    generation text NOT NULL,
    attempted_revision bigint NOT NULL,
    outcome text CHECK (outcome IN ('upstream_unauthorized','upstream_accepted')),
    observed_at timestamptz,
    consumed_revision bigint,
    CHECK ((observed_at IS NULL) = (outcome IS NULL))
);

-- Also covers background refreshes, non-scoped edits and ABA changes. An
-- authorized replacement takes the old witness out under the account lock and
-- reinserts it in the rotated phase in the same transaction.
CREATE OR REPLACE FUNCTION fence_codex_auth_recovery() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_ARGV[0] = 'error_write' OR NEW.status <> 'error' OR NEW.schedulable OR NEW.deleted_at IS NOT NULL
       OR NEW.error_message IS DISTINCT FROM OLD.error_message
       OR NEW.type IS DISTINCT FROM OLD.type OR NEW.platform IS DISTINCT FROM OLD.platform
       OR NEW.parent_account_id IS DISTINCT FROM OLD.parent_account_id
       OR (NEW.credentials - 'model_mapping') IS DISTINCT FROM (OLD.credentials - 'model_mapping') THEN
        DELETE FROM codex_auth_recoveries WHERE account_id = OLD.id;
    ELSE
        UPDATE codex_auth_recoveries SET revision = nextval('codex_auth_revision_seq') WHERE account_id = OLD.id;
    END IF;
    RETURN NEW;
END;
$$;
DROP TRIGGER IF EXISTS trg_codex_auth_recovery ON accounts;
CREATE TRIGGER trg_codex_auth_recovery AFTER UPDATE ON accounts FOR EACH ROW
WHEN (OLD.status = 'error' AND OLD.platform = 'openai' AND OLD.type = 'oauth')
EXECUTE FUNCTION fence_codex_auth_recovery();

-- An independent SetError may repeat the very same text. Revoke by write
-- intent as well as by value. Scoped edits never own the error_message column.
DROP TRIGGER IF EXISTS trg_codex_auth_error_write ON accounts;
CREATE TRIGGER trg_codex_auth_error_write AFTER UPDATE OF error_message ON accounts FOR EACH ROW
WHEN (OLD.status = 'error' AND OLD.platform = 'openai' AND OLD.type = 'oauth')
EXECUTE FUNCTION fence_codex_auth_recovery('error_write');

CREATE OR REPLACE FUNCTION fence_codex_auth_groups() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    UPDATE codex_auth_recoveries SET revision = nextval('codex_auth_revision_seq')
    WHERE account_id IN (OLD.account_id, NEW.account_id);
    RETURN NULL;
END;
$$;
DROP TRIGGER IF EXISTS trg_codex_auth_groups ON account_groups;
CREATE TRIGGER trg_codex_auth_groups AFTER INSERT OR UPDATE OR DELETE ON account_groups
FOR EACH ROW EXECUTE FUNCTION fence_codex_auth_groups();
