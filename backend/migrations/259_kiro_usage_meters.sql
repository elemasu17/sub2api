-- Per-attempt Kiro metering evidence: locally counted tokens, the cache split
-- that was billed, and the credit Kiro actually charged. Used to audit the
-- token estimate against upstream credits and to fit the k / c0 parameters in
-- the kiro_usage_config setting. Rows are written even when the customer is
-- not billed (filtered / empty replies), because the upstream still charged.
CREATE TABLE IF NOT EXISTS kiro_usage_meters (
    id                      BIGSERIAL PRIMARY KEY,
    created_at              TIMESTAMPTZ   NOT NULL DEFAULT NOW(),
    request_id              VARCHAR(128)  NOT NULL DEFAULT '',
    account_id              BIGINT        NOT NULL,
    api_key_id              BIGINT,
    group_id                BIGINT,
    model                   VARCHAR(100)  NOT NULL,
    stop_reason             VARCHAR(64)   NOT NULL DEFAULT '',
    billed                  BOOLEAN       NOT NULL DEFAULT FALSE,
    -- Locally counted (tiktoken cl100k) on the client's original request.
    uncached_input_tokens   INTEGER       NOT NULL DEFAULT 0,
    cacheable_input_tokens  INTEGER       NOT NULL DEFAULT 0,
    output_tokens           INTEGER       NOT NULL DEFAULT 0,
    -- Split of the cacheable part as billed (read 0.1x, write 1.25x).
    cache_read_tokens       INTEGER       NOT NULL DEFAULT 0,
    cache_write_tokens      INTEGER       NOT NULL DEFAULT 0,
    -- 'credit' = derived from upstream credit; 'simulated' = local cache
    -- simulation (no credit or no parameters); 'none' = nothing cacheable.
    cache_source            VARCHAR(16)   NOT NULL DEFAULT 'none',
    simulated_read_tokens   INTEGER       NOT NULL DEFAULT 0,
    hit_ratio               NUMERIC(6,4),
    param_k                 DOUBLE PRECISION,
    param_c0                DOUBLE PRECISION,
    -- NULL means Kiro sent no meteringEvent for this attempt.
    credit                  NUMERIC(20,10),
    context_usage_pct       DOUBLE PRECISION
);

CREATE INDEX IF NOT EXISTS idx_kiro_usage_meters_model_created
    ON kiro_usage_meters (model, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_kiro_usage_meters_account_created
    ON kiro_usage_meters (account_id, created_at DESC);
