package repository

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	dbaccount "github.com/Wei-Shaw/sub2api/ent/account"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
)

const poolEventsMaxRows = 50000

// Check all scopes before deriving opaque witnesses. The projection and the
// event queries share the authorization snapshot. In particular, last-used
// updates change updated_at but cannot change which generation is queried.
func authorizePoolEvents(ctx context.Context, tx *dbent.Tx, ids []int64) (map[int64]adminaccess.Account, error) {
	rows, err := tx.QueryContext(ctx, `SELECT a.id,a.platform,a.type,
 ARRAY(SELECT group_id FROM account_groups WHERE account_id=a.id LIMIT $2)
 FROM accounts a WHERE a.id=ANY($1::bigint[]) AND a.deleted_at IS NULL`, pq.Array(ids), poolMetricsMaxGroups+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	resources := make(map[int64]adminaccess.Account, len(ids))
	for rows.Next() {
		var a adminaccess.Account
		if err := rows.Scan(&a.ID, &a.Platform, &a.Type, pq.Array(&a.GroupIDs)); err != nil {
			return nil, err
		}
		if len(a.GroupIDs) > poolMetricsMaxGroups || !service.CanReadPoolEvents(ctx, a) {
			return nil, service.ErrPoolEventsHidden
		}
		resources[a.ID] = a
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(resources) != len(ids) {
		return nil, service.ErrPoolEventsHidden
	}
	return resources, nil
}

func poolEventGenerations(ctx context.Context, tx *dbent.Tx, ids []int64) (map[int64]string, error) {
	accounts, err := tx.Account.Query().Where(dbaccount.IDIn(ids...), dbaccount.DeletedAtIsNil()).
		Select(dbaccount.FieldID, dbaccount.FieldPlatform, dbaccount.FieldType,
			dbaccount.FieldParentAccountID, dbaccount.FieldCredentials).All(ctx)
	if err != nil {
		return nil, err
	}
	if len(accounts) != len(ids) {
		return nil, errors.New("incomplete pool generation snapshot")
	}
	generations := make(map[int64]string, len(ids))
	for _, a := range accounts {
		generations[a.ID] = service.CodexPoolGeneration(accountEntityToService(a))
	}
	return generations, nil
}

// A current account grant alone does not authorize its previous groups.
// A null group has no proven attribution. Never substitute a current group.
func poolEventGroupAllowed(p *adminaccess.Principal, a adminaccess.Account, group int64, detail bool) bool {
	if p == nil {
		return true
	}
	if !p.Policy.AllowsGroup(poolStatsPermission, a, group) {
		return false
	}
	return !detail || (p.Policy.AllowsGroup("accounts.read", a, group) &&
		p.Policy.AllowsGroup("accounts.identity.read", a, group) &&
		p.Policy.AllowsGroup("openai.quota.read", a, group))
}

const poolEventsWindows = `
WITH attempts AS MATERIALIZED (
 SELECT e.* FROM unnest($1::bigint[],$2::text[]) s(id,gen)
 CROSS JOIN LATERAL (
  SELECT account_id,entry_id,group_id,attempted_at,kind,outcome,first_text_ms,queue_ms,completion_ms,recorded_at,seq,occurred_at,conflict,terminal,catalog_version
  FROM pool_events WHERE s.gen<>'' AND account_id=s.id AND credential_generation=s.gen
   AND protocol IN ('responses_http','chat_completions','messages')
   AND attempted_at >= $3::timestamptz - interval '10 minutes' AND attempted_at < $3
   LIMIT $4
 ) e LIMIT $4
), groups_seen AS (
 SELECT account_id, array_agg(DISTINCT coalesce(group_id,0)) ids FROM attempts GROUP BY account_id
), entries AS (
 SELECT account_id,entry_id,count(*) n,
 min(attempted_at) FILTER(WHERE kind='account_rate') hit,
 -- Inspect every attempt, including retries hidden by the final outcome.
 -- A stream may cross the start-time cutoff. Its receipt must be settled
 -- by the seal, and an incident hidden beyond as_of cannot clear a gap.
 bool_or(kind NOT IN ('','account_rate','model_hint','astra_to_luna','unauthorized','forbidden',
                      'quota','model_rate','concurrency','billing','overload','upstream_5xx')
  OR conflict OR catalog_version<>1
  OR outcome NOT IN ('success','failed','mismatch')
  OR (outcome='failed' AND kind IN ('','model_hint')) OR (outcome<>'failed' AND NOT terminal)
  OR (kind='account_rate' AND outcome<>'failed')
  OR occurred_at < attempted_at OR occurred_at >= $5::timestamptz
  OR (occurred_at >= $3 AND kind NOT IN ('','account_rate'))) ambiguous,
 (array_agg(outcome ORDER BY attempted_at DESC,seq DESC))[1] outcome,
 min(first_text_ms) FILTER(WHERE first_text_ms>0) first_text,
 max(queue_ms) queued,max(completion_ms) elapsed,max(recorded_at) recorded_at
 FROM attempts GROUP BY account_id,entry_id
)
SELECT account_id,count(*),sum(n),count(hit),count(DISTINCT date_trunc('minute',hit AT TIME ZONE 'UTC')),
 count(*) FILTER(WHERE outcome='success'), count(*) FILTER(WHERE outcome='unknown'),
 count(*) FILTER(WHERE outcome='failed'),count(*) FILTER(WHERE outcome='mismatch'),
 count(first_text),percentile_disc(0.95) WITHIN GROUP (ORDER BY first_text),
 percentile_disc(0.95) WITHIN GROUP (ORDER BY queued),percentile_disc(0.95) WITHIN GROUP (ORDER BY elapsed),
 bool_or(ambiguous),max(recorded_at),
 (SELECT ids FROM groups_seen g WHERE g.account_id=entries.account_id)
 FROM entries GROUP BY account_id`

const poolEventsIncidents = `
SELECT s.id,e.event_id::text,e.occurred_at,e.kind,e.requested_model,e.mapped_model,e.sent_model,
 e.response_model,e.terminal,e.conflict,e.account_revision,e.recorded_at,coalesce(e.group_id,0)
FROM unnest($1::bigint[],$2::text[]) s(id,gen)
CROSS JOIN unnest(ARRAY['astra_to_luna','model_hint','unauthorized','forbidden','quota','account_rate','model_rate',
 'concurrency','billing','overload','unknown_429','upstream_5xx','network']) k(kind)
CROSS JOIN LATERAL (
 SELECT * FROM pool_events WHERE s.gen<>'' AND account_id=s.id AND credential_generation=s.gen AND kind<>'' AND kind=k.kind
 AND occurred_at >= $3::timestamptz - interval '24 hours' AND occurred_at < $3 AND catalog_version=1
 ORDER BY occurred_at DESC,seq DESC LIMIT 1
) e ORDER BY s.id,e.occurred_at DESC,e.seq DESC`

func poolWatermark(row *service.AccountPoolEvents, at time.Time) {
	val := strconv.FormatInt(at.UnixMicro(), 10)
	if row.Watermark == nil || val > *row.Watermark {
		row.Watermark = &val
	}
}

func (r *usageLogRepository) ReadPoolEvents(ctx context.Context, ids []int64, at time.Time) ([]service.AccountPoolEvents, error) {
	if r.client == nil || len(ids) < 1 || len(ids) > 100 {
		return nil, errors.New("invalid pool event query")
	}
	tx, err := r.client.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "SET LOCAL statement_timeout='4s'"); err != nil {
		return nil, err
	}
	resources, err := authorizePoolEvents(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	current, err := poolEventGenerations(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	result := make([]service.AccountPoolEvents, len(ids))
	byID := make(map[int64]*service.AccountPoolEvents, len(ids))
	generations := make([]string, len(ids))
	for i, id := range ids {
		generations[i] = current[id]
		a := &result[i]
		a.AccountID = id
		a.Events = []service.PoolIncident{}
		a.Gap = true
		a.Rate = service.PoolRateWindow{Minutes: 10, Scope: poolEventScope, Protocols: []string{"responses_http", "chat_completions", "messages"}, Start: at.Add(-10 * time.Minute), End: at, Gap: true}
		if service.CanReadPoolGeneration(ctx, resources[id]) {
			a.Generation = generations[i]
			a.Rate.Generation = generations[i]
		}
		byID[id] = a
	}
	rows, err := tx.QueryContext(ctx, poolEventsWindows, pq.Array(ids), pq.Array(generations), at, poolEventsMaxRows+1, at.Add(service.PoolEventSealDelay))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	principal := adminaccess.RestrictedFromContext(ctx)
	var scanned int64
	hiddenWindow := map[int64]bool{}
	ambiguous := map[int64]bool{}
	for rows.Next() {
		var id, hits, minutes int64
		var d service.PoolDelivery
		var groups []int64
		var uncertain bool
		var recorded time.Time
		if err = rows.Scan(&id, &d.Entries, &d.Attempts, &hits, &minutes, &d.Success, &d.Unknown, &d.Failed, &d.Mismatch, &d.FirstTextCount, &d.FirstTextP95, &d.QueueP95, &d.CompletionP95, &uncertain, &recorded, pq.Array(&groups)); err != nil {
			return nil, err
		}
		scanned += d.Attempts
		a := byID[id]
		if a == nil {
			return nil, errors.New("unexpected pool event aggregate")
		}
		if scanned > poolEventsMaxRows {
			return nil, service.ErrPoolMetricsBudget
		}
		detail := a.Generation != ""
		for _, group := range groups {
			if !poolEventGroupAllowed(principal, resources[id], group, false) {
				hiddenWindow[id] = true
				break
			}
			detail = detail && poolEventGroupAllowed(principal, resources[id], group, true)
		}
		// Never expose a cross-group subtotal, even via expected or pending.
		if hiddenWindow[id] {
			continue
		}
		a.Delivery = d
		a.Rate.Entries, a.Rate.Hits, a.Rate.HitMinutes = d.Entries, hits, minutes
		ambiguous[id] = uncertain || !detail
		if detail {
			poolWatermark(a, recorded)
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	// Do not fetch per-event fields for aggregate-only readers.
	for i := range result {
		generations[i] = result[i].Generation
	}
	rows, err = tx.QueryContext(ctx, poolEventsIncidents, pq.Array(ids), pq.Array(generations), at)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var e service.PoolIncident
		var group int64
		var recorded time.Time
		if err = rows.Scan(&id, &e.ID, &e.OccurredAt, &e.Kind, &e.Requested, &e.Mapped, &e.Sent, &e.Response, &e.Terminal, &e.Conflict, &e.Revision, &recorded, &group); err != nil {
			return nil, err
		}
		a := byID[id]
		if a == nil {
			return nil, service.ErrPoolEventsHidden
		}
		// Filter after LIMIT: never resurrect a superseded incident.
		if a.Generation == "" || !poolEventGroupAllowed(principal, resources[id], group, true) {
			if !e.OccurredAt.Before(a.Rate.Start) {
				ambiguous[id] = true
			}
			continue
		}
		e.Generation = a.Generation
		e.OccurredAt = e.OccurredAt.UTC()
		if e.Revision != nil {
			revision := e.Revision.UTC()
			e.Revision = &revision
		}
		a.Events = append(a.Events, e)
		poolWatermark(a, recorded)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	for _, a := range byID {
		if hiddenWindow[a.AccountID] {
			continue
		}
		r.poolEvents.coverage(a.AccountID, &a.Rate, a.Delivery.Attempts, ambiguous[a.AccountID])
		a.Gap, a.Complete = a.Rate.Gap, a.Rate.Complete
	}
	return result, nil
}
