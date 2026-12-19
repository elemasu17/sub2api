package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// Retain the delayed window plus the five-second read deadline and one
// boundary bucket. A stalled reader must still check the eviction floor.
const poolWindowSeconds = 600 + int(service.PoolEventSealDelay/time.Second) + 6
const poolEventScope = "openai_http_native_v1"

// The in-memory denominator is independent of database writes. The generation
// witness already changes at process restart. Clearing/evicting counters or
// rotating the witness starts a fresh warm-up, never a synthetic empty window.
type poolSecond struct {
	unix              int64
	attempts, dropped int64
}
type poolCoverage struct {
	since      time.Time
	generation string
	buckets    [poolWindowSeconds]poolSecond
}

// Off means no readiness probe, writer, ticker or tracking allocation.
func poolEventsReady(db *sql.DB) bool {
	if db == nil || os.Getenv("SUB2API_CODEX_POOL_EVENTS_ENABLED") != "true" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var ready bool
	return db.QueryRowContext(ctx, "SELECT to_regclass('pool_events') IS NOT NULL AND to_regclass('pool_event_seq') IS NOT NULL").Scan(&ready) == nil && ready
}
func (r *usageLogRepository) PoolEventsEnabled() bool { return r != nil && r.poolEvents.enabled }

type poolEventQueue struct {
	enabled   bool
	exclusive bool
	mu        sync.Mutex
	accounts  map[int64]*poolCoverage
	ch        chan service.PoolSample
	running   bool
	drops     uint64
}

func (r *usageLogRepository) BeginPoolAttempt(id int64, gen string, at time.Time) {
	if !r.PoolEventsEnabled() {
		return
	}
	q := &r.poolEvents
	q.mu.Lock()
	defer q.mu.Unlock()
	state := q.accounts[id]
	if state == nil || state.generation != gen {
		if q.accounts == nil {
			// This is an operator attestation, not topology discovery. Freeze
			// it before any denominator is collected, never at read time.
			q.exclusive = os.Getenv("SUB2API_CODEX_POOL_EVENTS_EXCLUSIVE_SCOPE") == poolEventScope
			q.accounts = make(map[int64]*poolCoverage)
		} else if state == nil && len(q.accounts) >= 2048 {
			// Only the evicted account must warm up again.
			for old := range q.accounts {
				delete(q.accounts, old)
				break
			}
		}
		state = &poolCoverage{since: at, generation: gen}
		q.accounts[id] = state
	}
	b := &state.buckets[at.Unix()%int64(len(state.buckets))]
	if b.unix != at.Unix() {
		// Never let a late registration erase a newer second. Once either
		// second is lost, windows containing it are no longer provable.
		if b.attempts != 0 {
			floor := time.Unix(min(b.unix, at.Unix())+1, 0)
			if floor.After(state.since) {
				state.since = floor
			}
			if b.unix > at.Unix() {
				return
			}
		}
		*b = poolSecond{unix: at.Unix()}
	}
	b.attempts++
}

func (q *poolEventQueue) coverage(id int64, window *service.PoolRateWindow, stored int64, ambiguous bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	window.Gap, window.Complete = true, false
	window.Expected, window.Pending, window.Dropped = 0, 0, 0
	state := q.accounts[id]
	if state == nil || window.Generation == "" || state.generation != window.Generation {
		return
	}
	for _, b := range state.buckets {
		if b.unix >= window.Start.Unix() && b.unix < window.End.Unix() {
			window.Expected += b.attempts
			window.Dropped += b.dropped
		}
	}
	missing := window.Expected - stored
	window.Pending = max(0, missing-window.Dropped)

	window.Complete = q.enabled && q.exclusive && !state.since.After(window.Start) && !ambiguous && stored > 0 && stored == window.Expected && window.Dropped == 0
	window.Gap = !window.Complete
}

func (q *poolEventQueue) droppedLocked(row service.PoolSample) {
	q.drops++
	state := q.accounts[row.AccountID]
	if state == nil || row.AttemptedAt == nil || state.generation != row.Generation {
		return
	}
	b := &state.buckets[row.AttemptedAt.Unix()%int64(len(state.buckets))]
	if b.unix == row.AttemptedAt.Unix() {
		b.dropped++
	}
}

func (r *usageLogRepository) EnqueuePoolEvent(row service.PoolSample) {
	if !r.PoolEventsEnabled() {
		return
	}
	q := &r.poolEvents
	q.mu.Lock()
	defer q.mu.Unlock()
	if r.db == nil {
		q.droppedLocked(row)
		return
	}
	if q.ch == nil {
		q.ch = make(chan service.PoolSample, 2048)
	}
	select {
	case q.ch <- row:
		if !q.running {
			q.running = true
			go q.drain(r.db)
		}
	default:
		q.droppedLocked(row)
	}
}

func (q *poolEventQueue) drain(db *sql.DB) {
	for {
		time.Sleep(25 * time.Millisecond)
		q.mu.Lock()
		n := min(128, len(q.ch))
		if n == 0 {
			q.running = false
			q.mu.Unlock()
			return
		}
		q.mu.Unlock()
		batch := make([]service.PoolSample, n)
		for i := range batch {
			batch[i] = <-q.ch
		}
		if writePoolEvents(db, batch) != nil {
			q.mu.Lock()
			for _, row := range batch {
				q.droppedLocked(row)
			}
			q.mu.Unlock()
			time.Sleep(250 * time.Millisecond)
		}
	}
}

// Fixed slots bound disk independently of cleanup. No shared sequence or
// other account's volume is exposed to restricted readers.
const insertPoolEvents = `
WITH expired AS (
 DELETE FROM pool_events WHERE slot IN
 (SELECT slot FROM pool_events WHERE recorded_at < now()-interval '24 hours' ORDER BY recorded_at LIMIT 256)
)
INSERT INTO pool_events (event_id,entry_id,account_id,account_revision,credential_generation,
 entered_at,attempted_at,occurred_at,kind,requested_model,mapped_model,sent_model,response_model,
 terminal,conflict,protocol,group_id,stream,outcome,first_text_ms,queue_ms,completion_ms)
SELECT event_id,entry_id,nullif(account_id,0),account_revision,coalesce(credential_generation,''),
 entered_at,attempted_at,occurred_at,kind,requested_model,mapped_model,sent_model,response_model,
 terminal,conflict,protocol,group_id,stream,outcome,first_text_ms,queue_ms,completion_ms
FROM jsonb_to_recordset($1::jsonb) AS x(event_id uuid,entry_id uuid,account_id bigint,account_revision timestamptz,
 credential_generation text,entered_at timestamptz,attempted_at timestamptz,occurred_at timestamptz,kind text,
 requested_model text,mapped_model text,sent_model text,response_model text,terminal boolean,conflict boolean,
 protocol text,group_id bigint,stream boolean,outcome text,first_text_ms bigint,queue_ms bigint,completion_ms bigint)
ON CONFLICT (slot) DO UPDATE SET
 (seq,event_id,entry_id,account_id,account_revision,credential_generation,entered_at,attempted_at,occurred_at,recorded_at,kind,
 requested_model,mapped_model,sent_model,response_model,terminal,conflict,protocol,group_id,stream,outcome,first_text_ms,queue_ms,completion_ms) =
 (excluded.seq,excluded.event_id,excluded.entry_id,excluded.account_id,excluded.account_revision,excluded.credential_generation,
 excluded.entered_at,excluded.attempted_at,excluded.occurred_at,excluded.recorded_at,excluded.kind,excluded.requested_model,excluded.mapped_model,
 excluded.sent_model,excluded.response_model,excluded.terminal,excluded.conflict,excluded.protocol,excluded.group_id,excluded.stream,
 excluded.outcome,excluded.first_text_ms,excluded.queue_ms,excluded.completion_ms)
WHERE excluded.seq>pool_events.seq`

func writePoolEvents(db *sql.DB, batch []service.PoolSample) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	data, err := json.Marshal(batch)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, insertPoolEvents, string(data))
	return err
}
