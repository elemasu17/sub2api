package repository

import (
	"context"
	"errors"

	"github.com/lib/pq"
)

// A non-empty, malformed policy cannot prove that the account is unrestricted.
func (r *accountRepository) PoolAstraRestrictionsExist(ctx context.Context) (bool, error) {
	rows, err := r.sql.QueryContext(ctx, `SELECT EXISTS(SELECT 1 FROM accounts WHERE codex_pool_policy IS NOT NULL
 AND (codex_pool_policy->'astra_denied') IS DISTINCT FROM 'false'::jsonb)`)
	if err != nil {
		return true, err
	}
	defer rows.Close()
	if !rows.Next() {
		return true, errors.New("pool policy probe unavailable")
	}
	var found bool
	if err := rows.Scan(&found); err != nil {
		return true, err
	}
	return found, rows.Err()
}

// Narrow final read for long-lived sessions and stale scheduler snapshots.
func (r *accountRepository) PoolAstraDenied(ctx context.Context, id int64) (bool, error) {
	rows, err := r.sql.QueryContext(ctx, `SELECT codex_pool_policy IS NOT NULL AND (codex_pool_policy->'astra_denied') IS DISTINCT FROM 'false'::jsonb
 FROM accounts WHERE id=$1 AND deleted_at IS NULL AND platform='openai' AND type='oauth'`, id)
	if err != nil {
		return true, err
	}
	defer rows.Close()
	if !rows.Next() {
		return true, errors.New("pool policy unavailable")
	}
	var denied bool
	if err := rows.Scan(&denied); err != nil {
		return true, err
	}
	return denied, rows.Err()
}

func (r *accountRepository) PoolHintsCurrent(ctx context.Context, group int64, ids, versions, priorities []int64) (bool, error) {
	rows, err := r.sql.QueryContext(ctx, `SELECT count(*) FROM unnest($1::bigint[],$2::bigint[],$3::bigint[]) AS v(id,version,priority)
 JOIN accounts a ON a.id=v.id AND a.priority=v.priority
 JOIN account_groups g ON g.account_id=a.id AND g.group_id=$4
 WHERE a.deleted_at IS NULL AND a.platform='openai' AND a.type='oauth' AND a.schedulable AND a.status='active'
 AND (a.codex_pool_policy->>'version')::bigint=v.version
 AND (a.codex_pool_policy->>'hint_until')::timestamptz>now()
 AND (a.rate_limit_reset_at IS NULL OR a.rate_limit_reset_at<=now())
 AND (a.overload_until IS NULL OR a.overload_until<=now())
 AND (a.temp_unschedulable_until IS NULL OR a.temp_unschedulable_until<=now())`, pq.Array(ids), pq.Array(versions), pq.Array(priorities), group)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return false, rows.Err()
	}
	var count int
	if err := rows.Scan(&count); err != nil {
		return false, err
	}
	return count == len(ids), rows.Err()
}
