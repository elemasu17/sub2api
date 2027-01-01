-- Unique local accounts, anonymous delivery IDs. Independent of invitations, grants and payments.
CREATE TABLE IF NOT EXISTS promotion_registrations (
    user_id bigint PRIMARY KEY,
    event_id uuid UNIQUE NOT NULL DEFAULT gen_random_uuid(),
    action_id uuid NOT NULL,
    registered bigint NOT NULL,
    next_attempt timestamptz NOT NULL DEFAULT now(),
    delivered_at timestamptz
);
CREATE INDEX IF NOT EXISTS promotion_registrations_due
    ON promotion_registrations(next_attempt) WHERE delivered_at IS NULL;
