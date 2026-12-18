package repository

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

const (
	poolMetricsMaxRows       = 100000
	poolMetricsMaxAggregates = 4096
	poolMetricsMaxGroups     = 1024
	poolStatsPermission      = "accounts.stats.read"
)

type poolMetricAccount struct {
	resource adminaccess.Account
	created  time.Time
	runtime  *service.PoolMetricsRuntime
}

// The authorization query intentionally excludes credentials, extra, and
// free-form error fields. Freeze group membership and usage in one snapshot.
func loadPoolMetricAccounts(ctx context.Context, tx *sql.Tx, ids []int64) (map[int64]poolMetricAccount, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT a.id, a.platform, a.type, a.created_at,
		       ARRAY(SELECT group_id FROM account_groups WHERE account_id = a.id LIMIT $2),
		       a.rate_limited_at, a.rate_limit_reset_at, a.overload_until, transaction_timestamp()
		FROM accounts a WHERE a.id = ANY($1::bigint[]) AND a.deleted_at IS NULL`,
		pq.Array(ids), poolMetricsMaxGroups+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	accounts := make(map[int64]poolMetricAccount, len(ids))
	for rows.Next() {
		var a poolMetricAccount
		var state service.PoolMetricsRuntime
		if err := rows.Scan(&a.resource.ID, &a.resource.Platform, &a.resource.Type, &a.created,
			pq.Array(&a.resource.GroupIDs), &state.RateLimitedAt, &state.RateLimitResetAt,
			&state.OverloadUntil, &state.ObservedAt); err != nil {
			return nil, err
		}
		if state.RateLimitResetAt == nil || !state.RateLimitResetAt.After(state.ObservedAt) {
			state.RateLimitedAt, state.RateLimitResetAt = nil, nil
		} else if state.RateLimitedAt != nil && state.RateLimitedAt.After(state.ObservedAt) {
			state.RateLimitedAt = nil
		}
		if state.OverloadUntil != nil && !state.OverloadUntil.After(state.ObservedAt) {
			state.OverloadUntil = nil
		}
		if state.OverloadUntil != nil || state.RateLimitResetAt != nil {
			a.runtime = &state
		}
		accounts[a.resource.ID] = a
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	principal := adminaccess.RestrictedFromContext(ctx)
	for _, id := range ids {
		a, found := accounts[id]
		if !found || len(a.resource.GroupIDs) > poolMetricsMaxGroups || (principal != nil && !principal.Policy.AllowsAccount(poolStatsPermission, a.resource)) {
			return nil, service.ErrPoolMetricsHidden
		}
	}
	return accounts, nil
}

// Bound source rows before expanding overlapping windows. The extra row
// detects overflow; no partial aggregate is ever returned. Both grouping
// levels use the original samples (percentiles cannot be averaged).
const poolMetricsSQL = `
WITH samples AS MATERIALIZED (
	SELECT account_id, created_at, group_id, stream, first_token_ms,
	       CASE WHEN stream AND first_token_ms > 0 THEN first_token_ms END AS ttft,
	       COALESCE(account_stats_cost,total_cost) * COALESCE(account_rate_multiplier,1) AS cost,
	       CASE WHEN requested = ANY($3::text[]) THEN requested ELSE 'unknown' END AS requested,
	       CASE WHEN sent = ANY($3::text[]) THEN sent ELSE 'unknown' END AS sent,
	       CASE WHEN upstream_response_model = ANY($3::text[]) THEN upstream_response_model ELSE 'unknown' END AS reported,
	       CASE WHEN openai_ws_mode OR request_type = 3 THEN 'ws_v2'
	            WHEN request_type = 5 THEN 'live'
	            WHEN inbound_endpoint = '/v1/responses' THEN 'responses_http'
	            WHEN inbound_endpoint = '/v1/chat/completions' THEN 'chat_completions'
	            WHEN inbound_endpoint = '/v1/messages' THEN 'messages'
	            ELSE 'unknown' END AS protocol
	FROM unnest($1::bigint[]) ids(id)
	CROSS JOIN LATERAL (
		SELECT account_id, created_at, group_id, stream, first_token_ms,
		       account_stats_cost, total_cost, account_rate_multiplier,
		       COALESCE(NULLIF(requested_model,''),model) AS requested,
		       COALESCE(NULLIF(upstream_model,''),model) AS sent,
		       upstream_response_model, openai_ws_mode, request_type, inbound_endpoint
		FROM usage_logs
		WHERE account_id = ids.id
		  AND created_at >= $2::timestamptz - interval '24 hours' AND created_at < $2
		LIMIT $4
	) logs
	LIMIT $4
)
SELECT account_id, minutes, GROUPING(stream) = 1,
       group_id, COALESCE(requested,''), COALESCE(sent,''), COALESCE(reported,''), COALESCE(protocol,''), COALESCE(stream,false),
       COUNT(*), COUNT(*) FILTER (WHERE stream), COUNT(ttft), COALESCE(SUM(ttft),0),
       COUNT(*) FILTER (WHERE stream AND first_token_ms IS NULL),
       COUNT(*) FILTER (WHERE stream AND first_token_ms = 0),
       COUNT(*) FILTER (WHERE stream AND first_token_ms < 0),
       AVG(ttft), percentile_cont(0.50) WITHIN GROUP (ORDER BY ttft),
       percentile_cont(0.95) WITHIN GROUP (ORDER BY ttft),
       ARRAY[COUNT(*) FILTER (WHERE ttft <= 100), COUNT(*) FILTER (WHERE ttft BETWEEN 101 AND 500),
             COUNT(*) FILTER (WHERE ttft BETWEEN 501 AND 1000), COUNT(*) FILTER (WHERE ttft BETWEEN 1001 AND 2000),
             COUNT(*) FILTER (WHERE ttft BETWEEN 2001 AND 5000), COUNT(*) FILTER (WHERE ttft BETWEEN 5001 AND 10000),
             COUNT(*) FILTER (WHERE ttft > 10000)],
       SUM(cost)::text, date_trunc('minute', MAX(created_at))
FROM samples CROSS JOIN unnest($5::int[]) windows(minutes)
WHERE created_at >= $2::timestamptz - minutes * interval '1 minute'
GROUP BY account_id, minutes, GROUPING SETS ((), (group_id, requested, sent, reported, protocol, stream))
ORDER BY account_id, minutes, group_id, requested, sent, reported, protocol, stream
LIMIT $6`

func (r *usageLogRepository) ReadPoolMetrics(ctx context.Context, ids []int64, asOf time.Time) ([]service.AccountPoolMetrics, error) {
	if r.db == nil {
		return nil, errors.New("pool metrics require a database snapshot")
	}
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "SET LOCAL statement_timeout = '4s'"); err != nil {
		return nil, err
	}
	accounts, err := loadPoolMetricAccounts(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	if err := r.poolMetricIncidents(ctx, tx, accounts, asOf); err != nil {
		return nil, err
	}
	result, err := aggregatePoolMetrics(ctx, tx, ids, asOf, accounts)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return result, nil
}

func aggregatePoolMetrics(ctx context.Context, tx *sql.Tx, ids []int64, asOf time.Time, accounts map[int64]poolMetricAccount) ([]service.AccountPoolMetrics, error) {
	minutes := []int{15, 60, 360, 1440}
	result := make([]service.AccountPoolMetrics, len(ids))
	type windowKey struct {
		id      int64
		minutes int
	}
	windows := make(map[windowKey]*service.PoolMetricsWindow, len(ids)*len(minutes))
	for i, id := range ids {
		result[i] = service.AccountPoolMetrics{AccountID: id, Runtime: accounts[id].runtime, Windows: make([]service.PoolMetricsWindow, len(minutes))}
		for j, m := range minutes {
			w := &result[i].Windows[j]
			w.Minutes, w.CostUSD, w.StrataComplete = m, "0", true
			w.Strata = []service.PoolMetricsStratum{}
			windows[windowKey{id, m}] = w
		}
	}
	rows, err := tx.QueryContext(ctx, poolMetricsSQL, pq.Array(ids), asOf, pq.Array(openai.DefaultModelIDs()),
		poolMetricsMaxRows+1, pq.Array(minutes), poolMetricsMaxAggregates+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	principal := adminaccess.RestrictedFromContext(ctx)
	var sourceRows int64
	for n := 1; rows.Next(); n++ {
		if n > poolMetricsMaxAggregates {
			return nil, service.ErrPoolMetricsBudget
		}
		var key windowKey
		var total bool
		var latest time.Time
		var s service.PoolMetricsStratum
		if err := rows.Scan(&key.id, &key.minutes, &total, &s.GroupID, &s.RequestedModel, &s.SentModel, &s.ResponseModel, &s.Protocol, &s.Stream,
			&s.Rows, &s.StreamRows, &s.TTFTCount, &s.TTFTSumMS, &s.TTFTMissing, &s.TTFTZero, &s.TTFTNegative,
			&s.TTFTMeanMS, &s.TTFTP50MS, &s.TTFTP95MS, pq.Array(&s.TTFTHistogram), &s.CostUSD, &latest); err != nil {
			return nil, err
		}
		w := windows[key]
		if w == nil {
			return nil, errors.New("unexpected pool metrics window")
		}
		a := accounts[key.id]
		if total {
			if key.minutes == 1440 {
				sourceRows += s.Rows
				if sourceRows > poolMetricsMaxRows {
					return nil, service.ErrPoolMetricsBudget
				}
			}
			w.PoolUsage = s.PoolUsage
			latest = latest.UTC()
			w.LatestMinute = &latest
			w.Complete = !a.created.After(asOf.Add(-time.Duration(key.minutes) * time.Minute))
			continue
		}
		// Account-level billing includes all groups, just like /stats. Never
		// disclose a historical group breakdown outside the matching rule.
		if principal != nil && s.GroupID != nil && !principal.Policy.AllowsGroup(poolStatsPermission, a.resource, *s.GroupID) {
			w.StrataComplete = false
			continue
		}
		s.TTFTMode = "unknown"
		w.Strata = append(w.Strata, s)
	}
	return result, rows.Err()
}

// Historical alerts only. No credential lookup and no inference from usage.
// Require both a witness from this process and the exact account revision
// seen at the attempt. A changed account, restart or eviction hides the hint.
// Only the dedicated event API can verify the current generation for action.
func (r *usageLogRepository) poolMetricIncidents(ctx context.Context, tx *sql.Tx, accounts map[int64]poolMetricAccount, asOf time.Time) error {
	if !r.PoolEventsEnabled() {
		return nil
	}
	ids := make([]int64, 0, len(accounts))
	generations := make([]string, 0, len(accounts))
	for id, a := range accounts {
		if a.resource.Platform != service.PlatformOpenAI || a.resource.Type != "oauth" || !service.CanReadPoolGeneration(ctx, a.resource) {
			continue
		}
		q := &r.poolEvents
		q.mu.Lock()
		if b := q.accounts[id]; b != nil && b.generation != "" {
			ids = append(ids, id)
			generations = append(generations, b.generation)
		}
		q.mu.Unlock()
	}
	if len(ids) == 0 {
		return nil
	}
	// At most two index probes per authorized account. Filter weak evidence
	// after LIMIT so a later ambiguous record never revives an older signal.
	rows, err := tx.QueryContext(ctx, `
		SELECT a.id, transaction_timestamp(), e.kind, e.occurred_at, e.requested_model,
		       e.mapped_model, e.sent_model, e.response_model
		FROM unnest($1::bigint[], $2::text[]) s(id,gen)
		JOIN accounts a ON a.id=s.id
		CROSS JOIN (VALUES ('quota'),('astra_to_luna')) k(kind)
		CROSS JOIN LATERAL (
			SELECT kind, account_revision, attempted_at, occurred_at, requested_model,
			       mapped_model, sent_model, response_model, terminal, conflict, outcome, catalog_version
			FROM pool_events
			WHERE account_id=s.id AND credential_generation=s.gen AND kind<>'' AND kind=k.kind
			  AND occurred_at >= $3::timestamptz - interval '24 hours' AND occurred_at < $3
			ORDER BY occurred_at DESC, seq DESC LIMIT 1
		) e
		WHERE e.account_revision=a.updated_at AND e.attempted_at <= e.occurred_at
		  AND e.catalog_version=1 AND NOT e.conflict
		  AND ((e.kind='quota' AND e.outcome='failed') OR
		       (e.kind='astra_to_luna' AND e.terminal AND e.outcome='mismatch'))`, pq.Array(ids), pq.Array(generations), asOf)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var observed, at time.Time
		var kind, requested, mapped, sent, reported string
		if err := rows.Scan(&id, &observed, &kind, &at, &requested, &mapped, &sent, &reported); err != nil {
			return err
		}
		a, ok := accounts[id]
		if !ok {
			return service.ErrPoolMetricsHidden
		}
		if kind == "astra_to_luna" && (service.CodexPoolModelFamily(requested) != "astra" ||
			service.CodexPoolModelFamily(mapped) != "astra" || service.CodexPoolModelFamily(sent) != "astra" ||
			service.CodexPoolModelFamily(reported) != "luna") {
			continue
		}
		if a.runtime == nil {
			a.runtime = &service.PoolMetricsRuntime{ObservedAt: observed.UTC()}
		}
		at = at.UTC()
		if kind == "quota" {
			a.runtime.LastQuotaEventAt = &at
		} else {
			a.runtime.LastAstraToLunaAt = &at
		}
		accounts[id] = a
	}
	return rows.Err()
}
