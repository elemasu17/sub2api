-- A fixed-size ring. No user, client request ID, upstream ID, payload or error
-- columns. Unassigned admissions are deliberately invisible to account reads.
CREATE SEQUENCE IF NOT EXISTS pool_event_seq;
CREATE TABLE IF NOT EXISTS pool_events (
    seq bigint NOT NULL DEFAULT nextval('pool_event_seq'),
    slot integer GENERATED ALWAYS AS ((seq % 500000)::integer) STORED PRIMARY KEY,
    event_id uuid UNIQUE NOT NULL,
    entry_id uuid NOT NULL,
    account_id bigint,
    account_revision timestamptz,
    credential_generation text NOT NULL CHECK (credential_generation = '' OR credential_generation ~ '^[a-f0-9]{64}$'),
    entered_at timestamptz NOT NULL,
    attempted_at timestamptz,
    occurred_at timestamptz NOT NULL,
    recorded_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    kind varchar(24) NOT NULL,
    requested_model varchar(80) NOT NULL,
    mapped_model varchar(80) NOT NULL,
    sent_model varchar(80) NOT NULL,
    response_model varchar(80) NOT NULL,
    catalog_version smallint NOT NULL DEFAULT 1,
    terminal boolean NOT NULL,
    conflict boolean NOT NULL,
    protocol varchar(16) NOT NULL,
    group_id bigint,
    stream boolean NOT NULL,
    outcome varchar(24) NOT NULL,
    first_text_ms bigint,
    queue_ms bigint NOT NULL,
    completion_ms bigint NOT NULL,
    CHECK (kind <> 'astra_to_luna' OR (account_id IS NOT NULL AND
        credential_generation <> '' AND terminal AND NOT conflict AND
        attempted_at IS NOT NULL AND outcome = 'mismatch'))
);
CREATE INDEX IF NOT EXISTS pool_events_window_idx ON pool_events(account_id,credential_generation,attempted_at DESC);
CREATE INDEX IF NOT EXISTS pool_events_incident_idx ON pool_events(account_id,credential_generation,kind,occurred_at DESC,seq DESC) WHERE kind <> '';
CREATE INDEX IF NOT EXISTS pool_events_retention_idx ON pool_events(recorded_at);
