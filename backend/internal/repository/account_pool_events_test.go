//go:build unit

package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestPoolEventCoverage(t *testing.T) {
	t.Setenv("SUB2API_CODEX_POOL_EVENTS_EXCLUSIVE_SCOPE", poolEventScope)
	end := time.Now().UTC().Truncate(time.Second)
	start := end.Add(-10 * time.Minute)
	r := new(usageLogRepository)
	r.poolEvents.enabled = true
	r.BeginPoolAttempt(1, "a", start.Add(-time.Minute))
	r.BeginPoolAttempt(1, "a", start)
	check := func(gen string, n int64, want bool) service.PoolRateWindow {
		w := service.PoolRateWindow{Generation: gen, Start: start, End: end}
		r.poolEvents.coverage(1, &w, n, false)
		require.Equal(t, want, w.Complete)
		require.Equal(t, !want, w.Gap)
		return w
	}
	check("a", 1, true)
	check("b", 1, false)
	check("", 1, false)
	check("a", 2, false)
	require.EqualValues(t, 1, check("a", 0, false).Pending)
	r.EnqueuePoolEvent(service.PoolSample{AccountID: 1, AttemptedAt: &start, PoolIncident: service.PoolIncident{Generation: "a"}})
	require.EqualValues(t, 1, check("a", 0, false).Dropped)
	r.BeginPoolAttempt(1, "b", end.Add(-time.Second))
	check("b", 1, false)
	check("a", 1, false)
}

func TestPoolEventsPostgres(t *testing.T) {
	socket := os.Getenv("POOL_EVENTS_TEST_SOCKET")
	if !filepath.IsAbs(socket) {
		t.Skip("requires disposable PostgreSQL Unix socket")
	}
	t.Setenv("SUB2API_CODEX_POOL_EVENTS_EXCLUSIVE_SCOPE", poolEventScope)
	t.Setenv("PGPASSFILE", filepath.Join(socket, "unused"))
	t.Setenv("PGPASSWORD", "")
	db, err := sql.Open("postgres", "postgres://postgres@/postgres?sslmode=disable&host="+url.QueryEscape(socket))
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	var private bool
	require.NoError(t, db.QueryRow("SELECT inet_server_addr() IS NULL AND current_setting('listen_addresses')=''").Scan(&private))
	require.True(t, private)
	at := time.Now().UTC().Truncate(time.Minute)
	_, err = db.Exec(`SET search_path=pg_temp;
 CREATE TEMP TABLE accounts(id bigint,platform text DEFAULT 'openai',type text DEFAULT 'oauth',updated_at timestamptz,deleted_at timestamptz,
 parent_account_id bigint, credentials jsonb DEFAULT '{"access_token":"synthetic","chatgpt_account_id":"synthetic"}');
 CREATE TEMP TABLE account_groups(account_id bigint,group_id bigint);
 INSERT INTO account_groups VALUES (1,1),(2,2);`)
	require.NoError(t, err)
	_, err = db.Exec("INSERT INTO accounts(id,updated_at) VALUES (1,$1),(2,$1)", at)
	require.NoError(t, err)
	t.Setenv("SUB2API_CODEX_POOL_EVENTS_ENABLED", "true")
	require.False(t, poolEventsReady(db))
	migration, err := os.ReadFile("../../migrations/257_pool_events.sql")
	require.NoError(t, err)
	for range 2 {
		_, err = db.Exec(string(migration))
		require.NoError(t, err)
	}
	gen := service.CodexPoolGeneration(&service.Account{ID: 1, Platform: "openai", Type: "oauth", Credentials: map[string]any{"access_token": "synthetic", "chatgpt_account_id": "synthetic"}})
	t.Setenv("SUB2API_CODEX_POOL_EVENTS_ENABLED", "")
	off := NewUsageLogRepository(nil, db).(*usageLogRepository)
	require.False(t, off.PoolEventsEnabled())
	off.BeginPoolAttempt(1, gen, at)
	off.EnqueuePoolEvent(service.PoolSample{})
	require.Nil(t, off.poolEvents.ch)
	require.Nil(t, off.poolEvents.accounts)
	t.Setenv("SUB2API_CODEX_POOL_EVENTS_ENABLED", "true")
	client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	r := NewUsageLogRepository(client, db).(*usageLogRepository)
	require.True(t, r.PoolEventsEnabled())
	r.BeginPoolAttempt(1, gen, at.Add(-11*time.Minute))
	scope := t.Context()
	var samples []service.PoolSample
	var downgradeID string
	for i := range 12 {
		entry := uuid.NewString()
		if i >= 10 {
			entry = samples[0].EntryID
		}
		ts := at.Add(-10*time.Minute + time.Duration(i)*40*time.Second)
		ms := int64(100 + i)
		row := service.PoolSample{AccountID: 1, EntryID: entry, EnteredAt: ts, AttemptedAt: &ts, Protocol: "responses_http", Stream: true, Outcome: "success", CompletionMS: 200, FirstTextMS: &ms}
		row.GroupID = new(int64(1))
		row.Terminal = true
		row.ID = uuid.NewString()
		row.Generation = gen
		row.Sent = "gpt-6-astra"
		row.Requested = row.Sent
		row.Response = row.Sent
		row.OccurredAt = ts.Add(time.Second)
		if i < 3 || i >= 10 {
			row.Kind = "account_rate"
			row.Outcome = "failed"
			row.Terminal = false
			row.FirstTextMS = nil
		}
		if i == 4 {
			row.Kind = "astra_to_luna"
			row.Outcome = "mismatch"
			row.Terminal = true
			row.Response = "gpt-6-luna"
			downgradeID = row.ID
		}
		r.BeginPoolAttempt(1, gen, ts)
		samples = append(samples, row)
	}
	other := samples[4]
	other.ID = uuid.NewString()
	other.Generation = strings.Repeat("b", 64)
	other.OccurredAt = at.Add(-time.Second)
	samples = append(samples, other)
	for _, row := range samples {
		r.EnqueuePoolEvent(row)
	}
	require.Eventually(t, func() bool {
		var n int
		return db.QueryRow("SELECT count(*) FROM pool_events").Scan(&n) == nil && n == len(samples)
	}, 4*time.Second, 20*time.Millisecond)
	fetch := func(s context.Context) service.AccountPoolEvents {
		rows, err := r.ReadPoolEvents(s, []int64{1}, at)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		return rows[0]
	}
	a := fetch(scope)
	require.True(t, a.Complete, "%+v", a)
	require.False(t, a.Gap)
	require.EqualValues(t, 10, a.Rate.Entries)
	require.EqualValues(t, 3, a.Rate.Hits)
	require.EqualValues(t, 2, a.Rate.HitMinutes)
	require.EqualValues(t, 12, a.Delivery.Attempts)
	require.EqualValues(t, 6, a.Delivery.Success)
	require.EqualValues(t, 1, a.Delivery.Mismatch)
	require.EqualValues(t, 109, *a.Delivery.FirstTextP95)
	require.Len(t, a.Events, 2)
	require.Equal(t, downgradeID, a.Events[1].ID)
	require.NotNil(t, a.Watermark)
	require.Equal(t, a, fetch(scope))
	redacted := adminaccess.WithPrincipal(scope, &adminaccess.Principal{Policy: adminaccess.Policy{Rules: []adminaccess.Rule{
		{GroupIDs: []int64{1}, AccountTypes: []string{"oauth"}, Permissions: []string{"accounts.stats.read"}},
	}}})
	view := fetch(redacted)
	data, _ := json.Marshal(view)
	require.NotContains(t, string(data), gen)
	require.NotContains(t, string(data), "astra_to_luna")
	require.NotContains(t, string(data), samples[0].EntryID)
	require.False(t, view.Complete)
	require.Empty(t, view.Events)
	require.Nil(t, view.Watermark)
	require.Equal(t, a.Delivery, view.Delivery)
	// Earlier attempts cannot be hidden by the last outcome of an entry.
	for _, change := range []string{"outcome='unknown'", "conflict=true", "terminal=false,outcome='success'", "occurred_at=attempted_at-interval '1 second'", "catalog_version=2", "kind='network'", "kind='unrecognized'", "occurred_at=attempted_at+interval '13 minutes'"} {
		_, err = db.Exec("UPDATE pool_events SET "+change+" WHERE event_id=$1", samples[0].ID)
		require.NoError(t, err)
		invalid := fetch(scope)
		require.True(t, invalid.Gap, change)
		require.False(t, invalid.Complete)
		require.Zero(t, invalid.Delivery.Unknown)
		_, err = db.Exec("UPDATE pool_events SET kind='account_rate',outcome='failed',terminal=false,conflict=false,occurred_at=attempted_at+interval '1 second',catalog_version=1 WHERE event_id=$1", samples[0].ID)
		require.NoError(t, err)
	}
	require.True(t, fetch(scope).Complete)
	_, err = db.Exec("UPDATE pool_events SET kind='unknown_429' WHERE event_id=$1", samples[1].ID)
	require.NoError(t, err)
	require.False(t, fetch(scope).Complete)
	_, err = db.Exec("DELETE FROM pool_events WHERE event_id=$1", samples[1].ID)
	require.NoError(t, err)
	require.EqualValues(t, 1, fetch(scope).Rate.Pending)
	// With the only connection occupied, an attempt stays pending and
	// eventually becomes an explicit write drop. Neither is a good window.
	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	defer conn.Close()
	failed := samples[4]
	failed.ID = uuid.NewString()
	r.BeginPoolAttempt(1, gen, *failed.AttemptedAt)
	r.EnqueuePoolEvent(failed)
	w := service.PoolRateWindow{Generation: gen, Start: at.Add(-10 * time.Minute), End: at}
	r.poolEvents.coverage(1, &w, 11, false)
	require.True(t, w.Gap)
	require.EqualValues(t, 2, w.Pending)
	require.Eventually(t, func() bool {
		r.poolEvents.coverage(1, &w, 11, false)
		return w.Dropped == 1
	}, 4*time.Second, 25*time.Millisecond)
	require.NoError(t, conn.Close())
	lost := fetch(scope)
	require.True(t, lost.Gap)
	require.False(t, lost.Complete)
	require.EqualValues(t, 1, lost.Rate.Dropped)
	require.EqualValues(t, 1, lost.Rate.Pending)
	require.False(t, lost.HistoryComplete)
	_, err = db.Exec("UPDATE accounts SET deleted_at=now() WHERE id=1")
	require.NoError(t, err)
	_, err = r.ReadPoolEvents(scope, []int64{1}, at)
	require.ErrorIs(t, err, service.ErrPoolEventsHidden)
}

func TestPoolEventExclusiveScope(t *testing.T) {
	end := time.Now().UTC().Truncate(time.Second)
	start := end.Add(-10 * time.Minute)
	for _, scope := range []string{"", "true", "openai_http_native_v1 ", "openai_http_native_v2", poolEventScope} {
		t.Setenv("SUB2API_CODEX_POOL_EVENTS_EXCLUSIVE_SCOPE", scope)
		r := new(usageLogRepository)
		r.poolEvents.enabled = true
		r.BeginPoolAttempt(1, "g", start)
		t.Setenv("SUB2API_CODEX_POOL_EVENTS_EXCLUSIVE_SCOPE", poolEventScope)
		w := service.PoolRateWindow{Generation: "g", Start: start, End: end}
		r.poolEvents.coverage(1, &w, 1, false)
		require.Equal(t, scope == poolEventScope, w.Complete, scope)
		require.Equal(t, !w.Complete, w.Gap)
		r.poolEvents.coverage(1, &w, 1, true)
		require.True(t, w.Gap)
		require.False(t, w.Complete)
	}
}

func TestPoolEventCoverageRingLoss(t *testing.T) {
	t.Setenv("SUB2API_CODEX_POOL_EVENTS_EXCLUSIVE_SCOPE", poolEventScope)
	start := time.Unix(400, 0)
	end := start.Add(600 * time.Second)
	r := new(usageLogRepository)
	r.poolEvents.enabled = true
	r.BeginPoolAttempt(1, "g", start.Add(-time.Second))
	r.BeginPoolAttempt(1, "g", start)
	// Force the non-blocking queue rejection without a writer.
	r.db = &sql.DB{}
	r.poolEvents.ch = make(chan service.PoolSample, 1)
	r.poolEvents.ch <- service.PoolSample{}
	r.EnqueuePoolEvent(service.PoolSample{AccountID: 1, AttemptedAt: &start, PoolIncident: service.PoolIncident{Generation: "g", Kind: "astra_to_luna"}})
	for range 10 {
		r.BeginPoolAttempt(1, "g", start.Add(100*time.Second))
	}
	w := service.PoolRateWindow{Generation: "g", Start: start, End: end}
	for _, at := range []time.Time{end.Add(2 * time.Second), end.Add(service.PoolEventSealDelay + 5*time.Second)} {
		r.BeginPoolAttempt(1, "g", at)
		r.poolEvents.coverage(1, &w, 10, false)
		require.EqualValues(t, 11, w.Expected)
		require.EqualValues(t, 1, w.Dropped)
		require.True(t, w.Gap)
	}
	// Beyond retention even matching remaining counts cannot prove coverage.
	r.BeginPoolAttempt(1, "g", start.Add(time.Duration(poolWindowSeconds)*time.Second))
	r.poolEvents.coverage(1, &w, 10, false)
	require.EqualValues(t, 10, w.Expected)
	require.Zero(t, w.Dropped)
	require.False(t, w.Complete)
	require.True(t, w.Gap)
	// A late registration must not erase the live second.
	r.BeginPoolAttempt(1, "g", start)
	w.Start = start.Add(time.Duration(poolWindowSeconds) * time.Second)
	w.End = w.Start.Add(time.Minute * 10)
	r.poolEvents.coverage(1, &w, 1, false)
	require.EqualValues(t, 1, w.Expected)
}
