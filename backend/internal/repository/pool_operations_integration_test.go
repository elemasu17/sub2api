//go:build poolpg

package repository_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	_ "github.com/Wei-Shaw/sub2api/ent/runtime"
	"github.com/Wei-Shaw/sub2api/internal/config"
	admin "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/migrations"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	_ "github.com/lib/pq"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

// From backend, with initdb and postgres from the same installation on PATH:
// GOMAXPROCS=3 go test -tags=poolpg -count=1 -run '^TestPoolOperationsPostgres$' ./internal/repository
// Use a short TMPDIR for the private Unix socket. No DSN, Docker or Redis.
func poolPostgres(t *testing.T) *sql.DB {
	t.Helper()
	dir, err := os.MkdirTemp("", "poolpg-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	require.True(t, filepath.IsAbs(dir), "set TMPDIR to an absolute directory containing the private socket")
	require.Less(t, len(filepath.Join(dir, ".s.PGSQL.5432")), 104, "use a shorter TMPDIR")
	data := filepath.Join(dir, "data")
	command := func(name string, args ...string) *exec.Cmd {
		c := exec.Command(name, args...)
		c.Env = []string{"HOME=" + dir, "LC_ALL=C", "PATH=" + os.Getenv("PATH")}
		return c
	}
	initDB := command("initdb", "-D", data, "-U", "pooltest", "--no-sync", "--encoding=UTF8", "--locale=C", "--auth-local=trust", "--auth-host=reject")
	out, err := initDB.CombinedOutput()
	require.NoError(t, err, "%s", out)
	server := command("postgres", "-D", data, "-h", "", "-k", dir, "-p", "5432", "-c", "unix_socket_permissions=0700")
	server.Stderr = os.Stderr
	require.NoError(t, server.Start())
	t.Cleanup(func() {
		if err := server.Process.Signal(os.Interrupt); err != nil {
			t.Errorf("stop postgres: %v", err)
		}
		require.NoError(t, server.Wait())
	})
	// lib/pq reads the process environment even with an explicit DSN.
	t.Setenv("PGPASSFILE", filepath.Join(dir, "unused"))
	t.Setenv("PGPASSWORD", "")
	dsn := "postgres://pooltest@/postgres?sslmode=disable&TimeZone=UTC&port=5432&host=" + url.QueryEscape(dir)
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	require.Eventually(t, func() bool { return db.Ping() == nil }, 10*time.Second, 25*time.Millisecond)
	var private bool
	var version string
	require.NoError(t, db.QueryRow(`
 SELECT inet_server_addr() IS NULL AND current_setting('listen_addresses')=''
        AND current_setting('data_directory')=$1, current_setting('server_version')`, data).Scan(&private, &version))
	require.True(t, private)
	t.Logf("PostgreSQL %s, private Unix socket only", version)
	return db
}

func poolExec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	_, err := db.Exec(q, args...)
	require.NoError(t, err)
}

var poolMigrations = []string{"256_codex_pool_policy.sql", "257_pool_events.sql", "258_codex_auth_recovery.sql"}

func TestPoolOperationsPostgres(t *testing.T) {
	t.Setenv("SUB2API_CODEX_POOL_EVENTS_ENABLED", "true")
	t.Setenv("SUB2API_CODEX_POOL_EVENTS_EXCLUSIVE_SCOPE", "openai_http_native_v1")
	t.Setenv("SUB2API_CODEX_POOL_POLICY_ENABLED", "true")
	db := poolPostgres(t)
	require.NoError(t, repository.ApplyMigrations(t.Context(), db))
	require.NoError(t, repository.ApplyMigrations(t.Context(), db))
	for _, name := range poolMigrations {
		var n int
		require.NoError(t, db.QueryRow("SELECT count(*) FROM schema_migrations WHERE filename=$1", name).Scan(&n))
		require.Equal(t, 1, n)
		t.Logf("%s recorded once", name)
	}
	poolExec(t, db, `
 INSERT INTO groups (id,name,platform) SELECT i,'pool-'||i,'openai' FROM unnest(ARRAY[2,5,6,12,14]) i;
 INSERT INTO accounts (id,name,platform,type,credentials,schedulable,priority,created_at)
 SELECT i,'synthetic-'||i,'openai','oauth',
 '{"plan_type":"self_serve_business_prolite","chatgpt_account_id":"synthetic-workspace","access_token":"synthetic-one"}',
 false,4,now()-interval '2 days' FROM generate_series(1,5) i;
 INSERT INTO account_groups (account_id,group_id) SELECT i,g FROM generate_series(1,4) i CROSS JOIN unnest(ARRAY[2,12,14]) g;
 INSERT INTO account_groups (account_id,group_id) VALUES (5,6);
 UPDATE accounts SET deleted_at=now() WHERE id=4;
 INSERT INTO users(id,email,password_hash) VALUES (1,'test@example.invalid','unused');
 INSERT INTO api_keys(id,user_id,key,name) VALUES (1,1,'unused','fixture');`)

	client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	accounts := repository.NewAdminAccountRepository(client, db, nil)
	groups := repository.NewAdminGroupRepository(client, db)
	logs := repository.NewUsageLogRepository(client, db)
	usage := service.NewAccountUsageService(accounts, logs, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	router := func() http.Handler {
		svc := service.NewAdminService(&config.Config{}, nil, groups, accounts, nil, nil, nil, nil, nil, nil, nil, nil, nil, client, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
		h := admin.NewAccountHandler(svc, nil, nil, nil, nil, nil, nil, usage, nil, nil, nil, nil, nil, nil)
		r := gin.New()
		r.Use(h.ScopedAdminKeyAccounts)
		r.GET(poolPath+"/:id/pool-policy", h.CodexPoolPolicy)
		r.PUT(poolPath+"/:id/pool-policy", h.CodexPoolPolicy)
		r.POST(poolPath+"/pool-metrics/batch", h.GetBatchPoolMetrics)
		r.POST(poolPath+"/pool-events/batch", h.GetBatchPoolEvents)
		return r
	}
	r := router()
	stats := poolGrant(t, "accounts.stats.read")
	t.Run("policyDisabled", func(t *testing.T) {
		// Construct the disabled services once. Switching the environment back
		// must not change the policy captured by either instance.
		t.Setenv("SUB2API_CODEX_POOL_POLICY_ENABLED", "")
		off := router()
		t.Setenv("SUB2API_CODEX_POOL_POLICY_ENABLED", "TRUE")
		upper := router()
		t.Setenv("SUB2API_CODEX_POOL_POLICY_ENABLED", "true")
		testDisabledPoolPolicy(t, db, r, off, upper)
	})
	t.Run("scope", func(t *testing.T) {
		for _, path := range []string{"/pool-events/batch", "/pool-metrics/batch"} {
			require.True(t, adminaccess.RouteAllowed(stats.Policy, "POST", poolPath+path))
			require.False(t, adminaccess.RouteAllowed(poolGrant(t, "accounts.read").Policy, "POST", poolPath+path))
			for _, id := range []int{4, 5, 999} {
				poolRequest(t, r, stats, "POST", path, gin.H{"account_ids": []int{1, id}}, 404, nil)
			}
		}
		poolRequest(t, r, stats, "GET", "/3/pool-policy", nil, 403, nil)
	})
	t.Run("hint", func(t *testing.T) {
		const path = "/2/pool-policy"
		p := poolOperator(t, "accounts.models.write")
		poolExec(t, db, "UPDATE accounts SET schedulable=true WHERE id=2")
		var v service.PoolPolicyView
		poolRequest(t, r, p, "GET", path, nil, 200, &v)
		require.True(t, v.Schedulable)
		cmd := service.PoolPolicyCommand{ExpectedGeneration: v.CredentialGeneration, ExpectedRevision: v.Revision, Team5XConfirmed: true, Action: "demote"}
		poolRequest(t, r, p, "PUT", path, cmd, 409, nil)
		cmd.Action = "hint"
		now := time.Now().UTC().Truncate(time.Second)
		cmd.KickAt = new(now.Add(time.Hour))
		cmd.HintUntil = new(now.Add(20 * time.Minute))
		poolRequest(t, r, p, "PUT", path, cmd, 409, nil)
		cmd.HintUntil = new(now.Add(5 * time.Minute))
		var hinted service.PoolPolicyView
		poolRequest(t, r, p, "PUT", path, cmd, 200, &hinted)
		require.Equal(t, cmd.HintUntil, hinted.HintUntil)
		require.Equal(t, cmd.KickAt, hinted.KickAt)
		var persisted service.PoolPolicyView
		poolRequest(t, r, p, "GET", path, nil, 200, &persisted)
		require.Equal(t, hinted, persisted)
		cmd.ExpectedRevision = hinted.Revision
		cmd.Action, cmd.KickAt, cmd.HintUntil = "withdraw_hint", nil, nil
		var cleared service.PoolPolicyView
		poolRequest(t, r, p, "PUT", path, cmd, 200, &cleared)
		require.Nil(t, cleared.HintUntil)
		require.Nil(t, cleared.KickAt)
		require.True(t, cleared.Schedulable)
	})
	t.Run("eventsAndPolicy", func(t *testing.T) { testPoolEvents(t, db, r, logs, stats) })
	t.Run("metrics", func(t *testing.T) { testPoolMetrics(t, db, r, logs, usage, stats) })
	t.Run("historicalDowngrade", func(t *testing.T) {
		other := repository.NewUsageLogRepository(client, db)
		testHistoricalDowngrade(t, db, r, logs.(poolSampleSink), other.(poolSampleSink))
	})
	t.Run("sealedEvents", func(t *testing.T) { testSealedPoolEvents(t, db, r, logs) })
	t.Run("eventsBudget", func(t *testing.T) { testPoolEventsBudget(t, db, r) })
}

const poolPath = "/api/v1/admin/accounts"

func poolGrant(t *testing.T, permissions ...string) *adminaccess.Principal {
	t.Helper()
	rule := adminaccess.Rule{
		Permissions: permissions, Platforms: []string{"openai"}, AccountTypes: []string{"oauth"},
		GroupIDs: []int64{2, 5, 12, 14},
	}
	p := &adminaccess.Principal{KeyID: "pool-test", Policy: adminaccess.Policy{Rules: []adminaccess.Rule{rule}}}
	require.NoError(t, adminaccess.ValidatePolicy(p.Policy))
	return p
}

func poolRequest(t *testing.T, r http.Handler, p *adminaccess.Principal, method, path string, body any, status int, data any) {
	t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(adminaccess.WithPrincipal(t.Context(), p), method, poolPath+path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, status, w.Code, w.Body.String())
	for _, field := range []string{"synthetic-", "access_token", "entry_id", "request_id"} {
		require.NotContains(t, w.Body.String(), field)
	}
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &envelope))
	if status != 200 {
		require.True(t, len(envelope.Data) == 0 || string(envelope.Data) == "null", w.Body.String())
		return
	}
	require.NoError(t, json.Unmarshal(envelope.Data, data))
}

func testPoolMetrics(t *testing.T, db *sql.DB, r http.Handler, logs service.UsageLogRepository, usage *service.AccountUsageService, p *adminaccess.Principal) {
	asOf := time.Now().UTC().Truncate(time.Minute)
	ctx := adminaccess.WithPrincipal(t.Context(), p)
	read := func() service.AccountPoolMetrics {
		t.Helper()
		var batch service.PoolMetricsBatch
		poolRequest(t, r, p, "POST", "/pool-metrics/batch", gin.H{"account_ids": []int{2, 1, 1}, "as_of": asOf}, 200, &batch)
		require.Len(t, batch.Accounts, 2)
		require.EqualValues(t, 2, batch.Accounts[0].AccountID)
		require.Len(t, batch.Accounts[0].Windows, 4)
		for _, w := range batch.Accounts[0].Windows {
			require.Zero(t, w.Rows)
			require.False(t, w.Complete)
			require.Nil(t, w.TTFTMeanMS)
			require.Nil(t, w.TTFTP50MS)
			require.Nil(t, w.TTFTP95MS)
		}
		a := batch.Accounts[1]
		require.EqualValues(t, 1, a.AccountID)
		require.Len(t, a.Windows, 4)
		require.NotEmpty(t, a.Revision)
		return a
	}
	post := func(name string, age time.Duration, stream bool, ttft *int, group int64, price, mult *float64, wantInsert bool) {
		t.Helper()
		sent, response, endpoint := "gpt-6-astra", "gpt-6-luna", "/v1/responses"
		inserted, err := logs.Create(ctx, &service.UsageLog{AccountID: 1, UserID: 1, APIKeyID: 1, GroupID: &group, RequestID: name,
			Model: "gpt-6", RequestedModel: "gpt-6", UpstreamModel: &sent, UpstreamResponseModel: &response, InboundEndpoint: &endpoint,
			Stream: stream, FirstTokenMs: ttft, CreatedAt: asOf.Add(-age), TotalCost: 2, ActualCost: 0, AccountStatsCost: price, AccountRateMultiplier: mult})
		require.NoError(t, err)
		require.Equal(t, wantInsert, inserted)
	}
	lifetime := func(want float64) {
		t.Helper()
		u, err := usage.GetAccountLifetimeUsage(ctx, 1, "accounts.stats.read")
		require.NoError(t, err)
		require.Equal(t, want, u.TotalAccountCost)
	}
	price, half, free := 3.0, 0.5, 0.0
	low, high, zero, negative := 100, 900, 0, -1
	post("left", 15*time.Minute, true, &low, 2, &price, &half, true)
	post("left", 15*time.Minute, true, &low, 2, &price, &half, false)
	lifetime(1.5)
	post("right", 0, true, &high, 2, nil, nil, true)
	post("old", 24*time.Hour+time.Microsecond, true, &high, 2, nil, nil, true)
	post("hour", time.Hour, false, nil, 2, nil, nil, true)
	post("six", 6*time.Hour, false, nil, 2, nil, nil, true)
	post("day", 24*time.Hour, false, nil, 2, nil, nil, true)
	post("zero", time.Minute, true, &zero, 2, nil, &free, true)
	post("negative", time.Minute, true, &negative, 2, nil, &free, true)
	post("missing", time.Minute, true, nil, 2, nil, &free, true)
	post("sync", time.Minute, false, &high, 2, nil, &free, true)
	before := read()
	require.Equal(t, before.Revision, read().Revision)
	post("late", time.Microsecond, true, &high, 6, nil, nil, true)
	a := read()
	require.NotEqual(t, before.Revision, a.Revision)
	for i, w := range a.Windows {
		require.Equal(t, []int{15, 60, 360, 1440}[i], w.Minutes)
		require.True(t, w.Complete)
		require.EqualValues(t, 6+i, w.Rows)
		require.EqualValues(t, 5, w.StreamRows)
		cost, err := decimal.NewFromString(w.CostUSD)
		require.NoError(t, err)
		require.Equal(t, []string{"3.5", "5.5", "7.5", "9.5"}[i], cost.String())
		require.False(t, w.StrataComplete)
		require.Len(t, w.Strata, 2)
		for _, s := range w.Strata {
			require.NotNil(t, s.GroupID)
			require.EqualValues(t, 2, *s.GroupID)
			require.Equal(t, "responses_http", s.Protocol)
			require.Equal(t, "gpt-6", s.RequestedModel)
			require.Equal(t, "gpt-6-astra", s.SentModel)
			require.Equal(t, "gpt-6-luna", s.ResponseModel)
		}
		require.EqualValues(t, 2, w.TTFTCount)
		require.EqualValues(t, 1000, w.TTFTSumMS)
		require.EqualValues(t, 1, w.TTFTZero)
		require.EqualValues(t, 1, w.TTFTNegative)
		require.EqualValues(t, 1, w.TTFTMissing)
		require.Equal(t, []int64{1, 0, 1, 0, 0, 0, 0}, w.TTFTHistogram)
		require.Equal(t, new(500.0), w.TTFTMeanMS)
		require.Equal(t, new(500.0), w.TTFTP50MS)
		require.NotNil(t, w.TTFTP95MS)
		require.InDelta(t, 860, *w.TTFTP95MS, 1e-9)
	}
	lifetime(13.5)
	poolExec(t, db, `UPDATE accounts SET credentials=credentials||'{"access_token":"synthetic-next"}'::jsonb,updated_at=clock_timestamp(),
 rate_limited_at=now(),rate_limit_reset_at=now()+interval '1 hour',overload_until=now()-interval '1 hour' WHERE id=1`)
	// The billing scope survives generation changes. Live cooldown must
	// not change the revision of a fixed accounting window.
	changed := read()
	require.Equal(t, a.Revision, changed.Revision)
	require.NotNil(t, changed.Runtime)
	require.NotNil(t, changed.Runtime.RateLimitResetAt)
	require.Nil(t, changed.Runtime.OverloadUntil)
	lifetime(13.5)
	poolExec(t, db, "DELETE FROM usage_logs WHERE account_id=1")
	lifetime(13.5)
	require.Zero(t, read().Windows[0].Rows)
}

func poolOperator(t *testing.T, additional ...string) *adminaccess.Principal {
	t.Helper()
	permissions := []string{
		"accounts.stats.read", "accounts.read", "accounts.identity.read", "openai.quota.read",
		"accounts.pool-policy", "accounts.status", "accounts.usage.read", "accounts.schedule",
		"accounts.groups", "accounts.recover", "accounts.delete", "accounts.credentials",
	}
	return poolGrant(t, append(permissions, additional...)...)
}

// Restrict one grant independently so all other prerequisites still hold.
func poolLimitedOperator(t *testing.T, permission string, groups ...int64) *adminaccess.Principal {
	t.Helper()
	p := poolOperator(t, "accounts.models.write", "accounts.pool-review")
	rule := &p.Policy.Rules[0]
	require.Contains(t, rule.Permissions, permission)
	rule.Permissions = slices.DeleteFunc(rule.Permissions, func(v string) bool { return v == permission })
	if len(groups) != 0 {
		limited := *rule
		limited.Permissions = []string{permission}
		limited.GroupIDs = groups
		p.Policy.Rules = append(p.Policy.Rules, limited)
	}
	require.NoError(t, adminaccess.ValidatePolicy(p.Policy))
	return p
}

func testDisabledPoolPolicy(t *testing.T, db *sql.DB, enabled, off, upper http.Handler) {
	const path = "/9/pool-policy"
	createEventAccounts(t, db, enabled, 9)
	poolExec(t, db, "UPDATE accounts SET schedulable=false WHERE id=9")
	operator := poolOperator(t, "accounts.models.write", "accounts.pool-review")
	get := func(router http.Handler) service.PoolPolicyView {
		t.Helper()
		var view service.PoolPolicyView
		poolRequest(t, router, operator, "GET", path, nil, 200, &view)
		return view
	}
	check := func(want service.PoolPolicyView, reviews int) {
		t.Helper()
		require.Equal(t, want, get(off))
		require.Equal(t, want, get(enabled))
		var durable, projected bool
		var count int
		require.NoError(t, db.QueryRow(`SELECT coalesce((codex_pool_policy->>'astra_denied')::boolean,false),
 coalesce((extra->'codex_pool_policy'->>'astra_denied')::boolean,false),
 (SELECT count(*) FROM codex_pool_reviews WHERE account_id=9) FROM accounts WHERE id=9`).Scan(&durable, &projected, &count))
		require.Equal(t, want.AstraDenied, durable)
		require.Equal(t, want.AstraDenied, projected)
		require.Equal(t, reviews, count)
	}
	before := get(enabled)
	require.False(t, before.AstraDenied)
	deny := service.PoolPolicyCommand{Action: "deny_astra", Team5XConfirmed: true, ExpectedGeneration: before.CredentialGeneration, ExpectedRevision: before.Revision}
	for _, router := range []http.Handler{off, upper} {
		poolRequest(t, router, operator, "PUT", path, deny, 409, nil)
		check(before, 0)
	}

	// The exact same request succeeds on the enabled instance. A rollback
	// must still support reasserting and reviewing that durable restriction.
	var denied, renewed, released service.PoolPolicyView
	poolRequest(t, enabled, operator, "PUT", path, deny, 200, &denied)
	require.True(t, denied.AstraDenied)
	check(denied, 0)
	deny.ExpectedRevision = denied.Revision
	poolRequest(t, off, operator, "PUT", path, deny, 200, &renewed)
	require.True(t, renewed.AstraDenied)
	check(renewed, 0)
	review := service.PoolPolicyCommand{Action: "allow_astra", Team5XConfirmed: true, ExpectedGeneration: renewed.CredentialGeneration, ExpectedRevision: renewed.Revision, OperatorReviewed: true, ReviewID: "offline-review"}
	poolRequest(t, off, poolLimitedOperator(t, "accounts.pool-review"), "PUT", path, review, 403, nil)
	check(renewed, 0)
	// Fail after the review and policy UPDATE. Both must roll back, and
	// the same reviewed command must still be usable once the outbox recovers.
	poolExec(t, db, "ALTER TABLE scheduler_outbox ADD CONSTRAINT pool_test_outbox CHECK (account_id <> 9) NOT VALID")
	poolRequest(t, off, operator, "PUT", path, review, 503, nil)
	poolExec(t, db, "ALTER TABLE scheduler_outbox DROP CONSTRAINT pool_test_outbox")
	check(renewed, 0)
	poolRequest(t, off, operator, "PUT", path, review, 200, &released)
	require.False(t, released.AstraDenied)
	deny.ExpectedRevision = released.Revision
	poolRequest(t, off, operator, "PUT", path, deny, 409, nil)
	check(released, 1)
}

type poolSampleSink interface {
	BeginPoolAttempt(int64, string, time.Time)
	EnqueuePoolEvent(service.PoolSample)
}

func testPoolEvents(t *testing.T, db *sql.DB, r http.Handler, logs service.UsageLogRepository, stats *adminaccess.Principal) {
	full := poolOperator(t, "accounts.models.write", "accounts.pool-review")
	const path = "/3/pool-policy"
	policy := func() service.PoolPolicyView {
		t.Helper()
		var v service.PoolPolicyView
		poolRequest(t, r, full, "GET", path, nil, 200, &v)
		require.EqualValues(t, 3, v.AccountID)
		require.Len(t, v.CredentialGeneration, 64)
		require.False(t, v.Schedulable)
		return v
	}
	read := func(p *adminaccess.Principal) service.AccountPoolEvents {
		t.Helper()
		var b service.PoolEventsBatch
		poolRequest(t, r, p, "POST", "/pool-events/batch", gin.H{"account_ids": []int{3, 3, 2}}, 200, &b)
		require.Len(t, b.Accounts, 2)
		require.EqualValues(t, 3, b.Accounts[0].AccountID)
		require.EqualValues(t, 2, b.Accounts[1].AccountID)
		require.Empty(t, b.Accounts[1].Events)
		require.Zero(t, b.Accounts[1].Delivery.Attempts)
		return b.Accounts[0]
	}
	initial := policy()
	require.Nil(t, initial.LastDowngrade)
	sink := logs.(poolSampleSink)
	now := time.Now().UTC().Add(-service.PoolEventSealDelay).Truncate(time.Second)
	gen := initial.CredentialGeneration
	// A completed pre-window attempt starts coverage without waiting ten minutes.
	sample := func(entry, kind, outcome string, age time.Duration) service.PoolSample {
		at := now.Add(-age)
		row := service.PoolSample{PoolIncident: service.PoolIncident{
			ID: uuid.NewString(), Generation: gen, Kind: kind, Requested: "gpt-6-astra", Mapped: "gpt-6-astra", Sent: "gpt-6-astra",
			OccurredAt: at.Add(400 * time.Millisecond), Terminal: outcome != "failed"},
			EntryID: entry, AccountID: 3, GroupID: new(int64(2)), EnteredAt: at.Add(-10 * time.Millisecond), AttemptedAt: &at,
			Outcome: outcome, QueueMS: 10, CompletionMS: 410, Stream: true, Protocol: "responses_http"}
		if outcome == "success" {
			row.Response = row.Sent
			row.FirstTextMS = new(int64(120))
		}
		if kind == "astra_to_luna" {
			row.Response = "gpt-6-luna"
		}
		sink.BeginPoolAttempt(3, gen, at)
		sink.EnqueuePoolEvent(row)
		return row
	}
	waitStored := func(id string) {
		t.Helper()
		require.Eventually(t, func() bool {
			var found bool
			err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM pool_events WHERE event_id=$1)", id).Scan(&found)
			return err == nil && found
		}, 4*time.Second, 20*time.Millisecond)
	}
	sample(uuid.NewString(), "", "success", 11*time.Minute)
	retry := uuid.NewString()
	sample(retry, "account_rate", "failed", 5*time.Minute)
	sample(retry, "account_rate", "failed", 4*time.Minute)
	sample(retry, "", "success", 3*time.Minute)
	sample(uuid.NewString(), "account_rate", "failed", 2*time.Minute)
	strong := sample(uuid.NewString(), "astra_to_luna", "mismatch", time.Minute)
	waitStored(strong.ID)
	events := read(full)
	require.True(t, events.Complete)
	require.False(t, events.Gap)
	require.NotNil(t, events.Watermark)
	require.Equal(t, gen, events.Generation)
	require.Equal(t, gen, events.Rate.Generation)
	require.Equal(t, "openai_http_native_v1", events.Rate.Scope)
	require.Equal(t, 10*time.Minute, events.Rate.End.Sub(events.Rate.Start))
	require.EqualValues(t, 3, events.Rate.Entries)
	require.EqualValues(t, 2, events.Rate.Hits)
	require.EqualValues(t, 2, events.Rate.HitMinutes)
	require.EqualValues(t, 5, events.Delivery.Attempts)
	require.EqualValues(t, 1, events.Delivery.Success)
	require.EqualValues(t, 1, events.Delivery.Failed)
	require.EqualValues(t, 1, events.Delivery.Mismatch)
	require.EqualValues(t, 1, events.Delivery.FirstTextCount)
	require.Equal(t, new(int64(120)), events.Delivery.FirstTextP95)
	require.Equal(t, new(int64(10)), events.Delivery.QueueP95)
	require.Equal(t, new(int64(410)), events.Delivery.CompletionP95)
	require.Len(t, events.Events, 2)
	require.Equal(t, strong.ID, events.Events[0].ID)
	require.Equal(t, gen, events.Events[0].Generation)
	pendingAt := now.Add(-15 * time.Second)
	sink.BeginPoolAttempt(3, gen, pendingAt)
	incomplete := read(full)
	require.EqualValues(t, 1, incomplete.Rate.Pending)
	require.True(t, incomplete.Gap)
	require.False(t, incomplete.Complete)

	hidden := read(stats)
	require.Empty(t, hidden.Generation)
	require.Empty(t, hidden.Rate.Generation)
	require.Empty(t, hidden.Events)
	require.Nil(t, hidden.Watermark)
	require.True(t, hidden.Gap)
	v := policy()
	require.NotNil(t, v.LastDowngrade)
	require.Equal(t, strong.ID, v.LastDowngrade.EventID)
	require.Equal(t, gen, v.LastDowngrade.CredentialGeneration)
	action := func(view service.PoolPolicyView, name string) service.PoolPolicyCommand {
		return service.PoolPolicyCommand{ExpectedGeneration: view.CredentialGeneration, ExpectedRevision: view.Revision, Action: name, Team5XConfirmed: true}
	}
	apply := func(cmd service.PoolPolicyCommand) service.PoolPolicyView {
		t.Helper()
		var result service.PoolPolicyView
		poolRequest(t, r, full, "PUT", path, cmd, 200, &result)
		require.Equal(t, result, policy())
		return result
	}
	poolRequest(t, r, full, "PUT", path, action(initial, "deny_astra"), 409, nil)
	poolRequest(t, r, poolOperator(t), "PUT", path, action(v, "deny_astra"), 403, nil)
	require.Equal(t, v, policy())
	denied := apply(action(v, "deny_astra"))
	require.True(t, denied.AstraDenied)
	// Replacing extra must not undo restrictions. The same account now has
	// another synthetic generation, so old event evidence cannot be reused.
	poolExec(t, db, `UPDATE accounts SET extra='{}', updated_at=clock_timestamp(),
 credentials=credentials||'{"access_token":"synthetic-two"}'::jsonb WHERE id=3`)
	current := policy()
	require.NotEqual(t, gen, current.CredentialGeneration)
	require.Nil(t, current.LastDowngrade)
	require.True(t, current.AstraDenied)
	poolRequest(t, r, full, "PUT", path, action(denied, "demote"), 409, nil)
	stale := action(current, "demote")
	stale.ExpectedGeneration = gen
	poolRequest(t, r, full, "PUT", path, stale, 409, nil)
	fresh := read(full)
	require.Equal(t, current.CredentialGeneration, fresh.Generation)
	require.Empty(t, fresh.Events)
	require.Nil(t, fresh.Watermark)
	require.Zero(t, fresh.Delivery.Attempts)
	require.True(t, fresh.Gap)
	gen = current.CredentialGeneration
	next := sample(uuid.NewString(), "account_rate", "failed", time.Minute)
	waitStored(next.ID)
	fresh = read(full)
	require.Len(t, fresh.Events, 1)
	require.Equal(t, next.ID, fresh.Events[0].ID)
	require.EqualValues(t, 1, fresh.Rate.Hits)
	require.EqualValues(t, 1, fresh.Delivery.Attempts)
	require.False(t, fresh.Complete)
	require.True(t, fresh.Gap)
	require.Nil(t, policy().LastDowngrade)

	// The pending attempt from the old generation finishes after a newer
	// sample. It must be stored without becoming current evidence.
	late := strong
	late.ID, late.EntryID = uuid.NewString(), uuid.NewString()
	late.EnteredAt = pendingAt.Add(-10 * time.Millisecond)
	late.AttemptedAt = &pendingAt
	late.OccurredAt = pendingAt.Add(400 * time.Millisecond)
	sink.EnqueuePoolEvent(late)
	waitStored(late.ID)
	afterLate := read(full)
	require.Equal(t, fresh.Watermark, afterLate.Watermark)
	require.Equal(t, fresh.Events, afterLate.Events)
	require.Equal(t, fresh.Delivery, afterLate.Delivery)
	require.Equal(t, fresh.Rate.Hits, afterLate.Rate.Hits)
	require.Equal(t, current, policy())

	checkGroupDenials := func(before service.PoolPolicyView, cmd service.PoolPolicyCommand) {
		t.Helper()
		for _, limited := range []*adminaccess.Principal{
			poolLimitedOperator(t, "accounts.credentials"),
			poolLimitedOperator(t, "accounts.credentials", 2, 12, 14),
			poolLimitedOperator(t, "accounts.credentials", 5),
			poolLimitedOperator(t, "accounts.groups", 2, 5, 12), // missing VIP 14
		} {
			var view service.PoolPolicyView
			poolRequest(t, r, limited, "GET", path, nil, 200, &view)
			require.False(t, view.CanDemote)
			require.Equal(t, before.Revision, view.Revision)
			poolRequest(t, r, limited, "PUT", path, cmd, 403, nil)
			require.Equal(t, before, policy())
		}
	}
	require.True(t, current.CanDemote)
	checkGroupDenials(current, action(current, "demote"))
	demoted := apply(action(current, "demote"))
	require.Equal(t, []int64{5}, demoted.Groups)
	require.Equal(t, 14, demoted.Priority)
	require.True(t, demoted.Demoted)
	require.Equal(t, new(initial.Priority), demoted.BasePriority)
	restore := action(demoted, "restore")
	restore.Groups = initial.Groups
	checkGroupDenials(demoted, restore)
	restored := apply(restore)
	require.Equal(t, initial.Groups, restored.Groups)
	require.Equal(t, initial.Priority, restored.Priority)
	require.False(t, restored.Demoted)
	require.True(t, restored.AstraDenied)
	review := action(restored, "allow_astra")
	review.OperatorReviewed = true
	review.ReviewID = "case-01"
	poolRequest(t, r, poolOperator(t, "accounts.models.write"), "PUT", path, review, 403, nil)
	released := apply(review)
	require.False(t, released.AstraDenied)
	again := apply(action(released, "deny_astra"))
	review.ExpectedRevision = again.Revision
	poolRequest(t, r, full, "PUT", path, review, 409, nil)
	require.Equal(t, again, policy())

	// Run the raw migrations against a populated schema, independently
	// of the runner skipping already recorded checksums.
	for _, name := range poolMigrations {
		ddl, err := migrations.FS.ReadFile(name)
		require.NoError(t, err)
		poolExec(t, db, string(ddl))
	}
	require.Equal(t, again, policy())
	require.Equal(t, fresh.Events, read(full).Events)
	poolRequest(t, r, full, "PUT", path, review, 409, nil)

	// Force a real conflict on the generated slot without loading 500k rows.
	poolExec(t, db, "SELECT setval('pool_event_seq',seq+500000,false) FROM pool_events WHERE event_id=$1", strong.ID)
	replaced := sample(uuid.NewString(), "model_rate", "failed", 30*time.Second)
	waitStored(replaced.ID)
	var count int
	require.NoError(t, db.QueryRow("SELECT count(*) FROM pool_events WHERE event_id=$1", strong.ID).Scan(&count))
	require.Zero(t, count)
	afterWrap := read(full)
	require.EqualValues(t, 2, afterWrap.Delivery.Attempts)
	require.EqualValues(t, 1, afterWrap.Rate.Hits)
	require.Len(t, afterWrap.Events, 2)
	require.Equal(t, replaced.ID, afterWrap.Events[0].ID)
}

func createEventAccounts(t *testing.T, db *sql.DB, r http.Handler, ids ...int64) []service.AccountPoolEvents {
	t.Helper()
	for _, id := range ids {
		poolExec(t, db, `INSERT INTO accounts(id,name,platform,type,credentials,created_at)
 SELECT $1,'synthetic-'||$1::bigint,'openai','oauth',credentials,now()-interval '1 day' FROM accounts WHERE id=2`, id)
		poolExec(t, db, "INSERT INTO account_groups(account_id,group_id) VALUES ($1,5)", id)
	}
	var b service.PoolEventsBatch
	poolRequest(t, r, poolOperator(t), "POST", "/pool-events/batch", gin.H{"account_ids": ids}, 200, &b)
	require.Len(t, b.Accounts, len(ids))
	for i, a := range b.Accounts {
		require.Equal(t, ids[i], a.AccountID)
		require.True(t, a.Gap)
		require.False(t, a.HistoryComplete)
		require.Len(t, a.Generation, 64)
	}
	return b.Accounts
}

// Arrivals can be out of order. The visible incident is chosen by occurrence,
// while the watermark also covers later writes to the visible window.
func testHistoricalDowngrade(t *testing.T, db *sql.DB, r http.Handler, sink, other poolSampleSink) {
	const id = 10
	const path = "/10/pool-policy"
	gen := createEventAccounts(t, db, r, id)[0].Generation
	poolExec(t, db, "UPDATE accounts SET schedulable=false WHERE id=10")
	full := poolOperator(t, "accounts.models.write", "accounts.pool-review")
	read := func(p *adminaccess.Principal) (service.PoolPolicyView, service.AccountPoolEvents) {
		t.Helper()
		var v service.PoolPolicyView
		var b service.PoolEventsBatch
		poolRequest(t, r, p, "GET", path, nil, 200, &v)
		poolRequest(t, r, p, "POST", "/pool-events/batch", gin.H{"account_ids": []int{id}}, 200, &b)
		require.Len(t, b.Accounts, 1)
		require.Equal(t, gen, v.CredentialGeneration)
		require.Equal(t, gen, b.Accounts[0].Generation)
		return v, b.Accounts[0]
	}

	end := time.Now().UTC().Add(-service.PoolEventSealDelay).Truncate(time.Second)
	sample := func(group int64, at time.Time) service.PoolSample {
		sink.BeginPoolAttempt(id, gen, at)
		return service.PoolSample{AccountID: id, EntryID: uuid.NewString(), GroupID: &group, Protocol: "responses_http",
			EnteredAt: at, AttemptedAt: &at, Outcome: "mismatch", CompletionMS: 500,
			PoolIncident: service.PoolIncident{ID: uuid.NewString(), Generation: gen, OccurredAt: at.Add(500 * time.Millisecond),
				Requested: "gpt-6-astra", Mapped: "gpt-6-astra", Sent: "gpt-6-astra", Response: "gpt-6-luna", Terminal: true, Kind: "astra_to_luna"}}
	}
	store := func(row service.PoolSample) time.Time {
		t.Helper()
		sink.EnqueuePoolEvent(row)
		var stamp time.Time
		require.Eventually(t, func() bool {
			return db.QueryRow("SELECT recorded_at FROM pool_events WHERE event_id=$1", row.ID).Scan(&stamp) == nil
		}, 4*time.Second, 20*time.Millisecond)
		return stamp
	}
	// Account now belongs to 5. Its newest incident belongs to the old
	// group 2, and an earlier authorized incident finishes persisting last.
	warmup := end.Add(-11 * time.Minute)
	store(sample(5, warmup))
	older := sample(5, end.Add(-4*time.Minute))
	newer := sample(2, end.Add(-time.Minute))
	first := store(newer)
	before, pending := read(full)
	require.EqualValues(t, 1, pending.Rate.Pending)
	require.True(t, pending.Gap)
	last := store(older)
	require.True(t, last.After(first))
	view, settled := read(full)
	require.Equal(t, before, view)
	require.NotNil(t, view.LastDowngrade)
	require.Equal(t, newer.ID, view.LastDowngrade.EventID)
	require.Len(t, settled.Events, 1)
	require.Equal(t, newer.ID, settled.Events[0].ID)
	require.Equal(t, view.LastDowngrade.ObservedAt, settled.Events[0].OccurredAt)
	require.Equal(t, gen, settled.Events[0].Generation)
	require.True(t, settled.Complete)
	require.Zero(t, settled.Rate.Pending)
	require.EqualValues(t, 2, settled.Delivery.Mismatch)
	require.Equal(t, new(strconv.FormatInt(last.UnixMicro(), 10)), settled.Watermark)
	require.True(t, last.After(settled.Rate.End))

	// A second reader sees identical rows and counters. Declaring exclusive
	// ownership after its first attempt cannot retroactively seal the window.
	t.Run("noExclusiveScope", func(t *testing.T) {
		t.Setenv("SUB2API_CODEX_POOL_EVENTS_EXCLUSIVE_SCOPE", "")
		other.BeginPoolAttempt(id, gen, warmup)
		t.Setenv("SUB2API_CODEX_POOL_EVENTS_EXCLUSIVE_SCOPE", "openai_http_native_v1")
		other.BeginPoolAttempt(id, gen, *older.AttemptedAt)
		other.BeginPoolAttempt(id, gen, *newer.AttemptedAt)
		reader := other.(interface {
			ReadPoolEvents(context.Context, []int64, time.Time) ([]service.AccountPoolEvents, error)
		})
		rows, err := reader.ReadPoolEvents(adminaccess.WithPrincipal(t.Context(), full), []int64{id}, settled.Rate.End)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, settled.Delivery, rows[0].Delivery)
		require.Equal(t, settled.Rate.Expected, rows[0].Rate.Expected)
		require.Equal(t, settled.Watermark, rows[0].Watermark)
		require.False(t, rows[0].Complete)
		require.True(t, rows[0].Rate.Gap)
	})

	deny := service.PoolPolicyCommand{ExpectedGeneration: gen, ExpectedRevision: view.Revision, Team5XConfirmed: true, Action: "deny_astra"}
	var denied service.PoolPolicyView
	poolRequest(t, r, full, "PUT", path, deny, 200, &denied)
	review := service.PoolPolicyCommand{ExpectedGeneration: gen, Team5XConfirmed: true, Action: "allow_astra", OperatorReviewed: true, ReviewID: "history-review"}
	for _, perm := range []string{"accounts.stats.read", "accounts.read", "accounts.identity.read", "openai.quota.read"} {
		limited := poolLimitedOperator(t, perm, 5)
		hidden, events := read(limited)
		require.Nil(t, hidden.LastDowngrade, perm)
		require.Empty(t, events.Events, perm)
		require.Nil(t, events.Watermark, perm)
		require.True(t, events.Gap)
		require.False(t, events.Complete)
		if perm == "accounts.stats.read" {
			require.Zero(t, events.Delivery)
			require.Zero(t, events.Rate.Expected)
		} else {
			require.Equal(t, settled.Delivery, events.Delivery)
		}
		review.ExpectedRevision = hidden.Revision
		poolRequest(t, r, limited, "PUT", path, review, 403, nil)
	}
	// Reuse the review ID to prove the rejected reviews consumed nothing.
	visible, _ := read(full)
	require.Equal(t, denied, visible)
	review.ExpectedRevision = visible.Revision
	var released service.PoolPolicyView
	poolRequest(t, r, full, "PUT", path, review, 200, &released)
	require.False(t, released.AstraDenied)

	// No witness: neither API may reuse the old generation's evidence.
	poolExec(t, db, "UPDATE accounts SET credentials='{}' WHERE id=10")
	poolRequest(t, r, full, "GET", path, nil, 409, nil)
	var missing service.PoolEventsBatch
	poolRequest(t, r, full, "POST", "/pool-events/batch", gin.H{"account_ids": []int{id}}, 200, &missing)
	require.Len(t, missing.Accounts, 1)
	a := missing.Accounts[0]
	require.Empty(t, a.Generation)
	require.Empty(t, a.Rate.Generation)
	require.Empty(t, a.Events)
	require.Nil(t, a.Watermark)
	require.Zero(t, a.Delivery)
	require.True(t, a.Gap)
}

func testSealedPoolEvents(t *testing.T, db *sql.DB, r http.Handler, logs service.UsageLogRepository) {
	const id = 6
	gen := createEventAccounts(t, db, r, id)[0].Generation
	sink := logs.(poolSampleSink)
	now := time.Now().UTC().Truncate(time.Second)
	end := now.Add(-service.PoolEventSealDelay)
	full := poolOperator(t)
	full.Policy.Rules[0].GroupIDs = []int64{5}
	read := func(t *testing.T, p *adminaccess.Principal) service.AccountPoolEvents {
		t.Helper()
		var batch service.PoolEventsBatch
		poolRequest(t, r, p, "POST", "/pool-events/batch", gin.H{"account_ids": []int{id}}, 200, &batch)
		a := batch.Accounts[0]
		require.Equal(t, batch.AsOf, a.Rate.End)
		require.Equal(t, batch.AsOf.Add(-10*time.Minute), a.Rate.Start)
		require.WithinDuration(t, time.Now().UTC().Add(-service.PoolEventSealDelay), batch.AsOf, 2*time.Second)
		require.False(t, a.HistoryComplete)
		return a
	}
	// A ten-second stream every two seconds, including active requests at
	// read time, and completed requests spanning the right-hand boundary.
	var stored int
	var incident string
	for at := end.Add(-11 * time.Minute); at.Before(now); at = at.Add(2 * time.Second) {
		sink.BeginPoolAttempt(id, gen, at)
		if at.Add(10 * time.Second).After(now) {
			continue
		}
		start := at
		row := service.PoolSample{AccountID: id, GroupID: new(int64(5)), Protocol: "responses_http", EntryID: uuid.NewString(),
			EnteredAt: start, AttemptedAt: &start, Stream: true, Outcome: "success", CompletionMS: 10000,
			PoolIncident: service.PoolIncident{ID: uuid.NewString(), Generation: gen, OccurredAt: start.Add(10 * time.Second), Terminal: true}}
		if start.Equal(end.Add(-time.Minute)) || start.Equal(end.Add(-2*time.Minute)) {
			row.Kind, row.Outcome, row.Terminal = "account_rate", "failed", false
			incident = row.ID
		}
		sink.EnqueuePoolEvent(row)
		stored++
	}
	require.Eventually(t, func() bool {
		var n int
		return db.QueryRow("SELECT count(*) FROM pool_events WHERE account_id=6").Scan(&n) == nil && n == stored
	}, 5*time.Second, 20*time.Millisecond)
	check := func(t *testing.T) {
		t.Helper()
		a := read(t, full)
		require.True(t, a.Complete, "%+v", a)
		require.False(t, a.Gap)
		require.EqualValues(t, 300, a.Rate.Expected)
		require.EqualValues(t, 300, a.Delivery.Attempts)
		require.EqualValues(t, 2, a.Rate.Hits)
		require.Equal(t, gen, a.Generation)
		require.Len(t, a.Events, 1)
		require.Equal(t, incident, a.Events[0].ID)
	}
	check(t)
	// Exercise the revision race during real HTTP reads. Use a bounded
	// worker and wait for its exit even when a check fails.
	t.Run("lastUsed", func(t *testing.T) {
		done := make(chan error, 1)
		started := make(chan struct{})
		go func() {
			defer close(done)
			for i := range 80 {
				_, err := db.Exec("UPDATE accounts SET last_used_at=clock_timestamp(),updated_at=clock_timestamp() WHERE id=6")
				if i == 0 {
					close(started)
				}
				if err != nil {
					done <- err
					return
				}
				time.Sleep(time.Millisecond)
			}
		}()
		defer func() { require.NoError(t, <-done) }()
		<-started
		for range 10 {
			check(t)
		}
	})
	stats := poolGrant(t, "accounts.stats.read")
	stats.Policy.Rules[0].GroupIDs = []int64{5}
	limited := read(t, stats)
	require.True(t, limited.Gap)
	require.Empty(t, limited.Events)
	require.Empty(t, limited.Generation)
	require.Nil(t, limited.Watermark)
	require.EqualValues(t, 300, limited.Delivery.Attempts)
	for _, group := range []any{2, nil} {
		poolExec(t, db, "UPDATE pool_events SET group_id=$1 WHERE event_id=$2", group, incident)
		for _, p := range []*adminaccess.Principal{stats, full} {
			hidden := read(t, p)
			require.Empty(t, hidden.Events)
			require.Nil(t, hidden.Watermark)
			require.True(t, hidden.Gap)
			require.False(t, hidden.Complete)
			require.Zero(t, hidden.Rate.Expected)
			require.Zero(t, hidden.Delivery)
		}
	}
	poolExec(t, db, "UPDATE pool_events SET group_id=2 WHERE event_id=$1", incident)
	split := poolOperator(t)
	split.Policy.Rules[0].GroupIDs = []int64{5}
	split.Policy.Rules = append(split.Policy.Rules, poolGrant(t, "accounts.stats.read").Policy.Rules[0])
	partial := read(t, split)
	require.Empty(t, partial.Events)
	require.Nil(t, partial.Watermark)
	require.True(t, partial.Gap)
	require.EqualValues(t, 300, partial.Delivery.Attempts)
	poolExec(t, db, "UPDATE pool_events SET group_id=5 WHERE event_id=$1", incident)
	check(t)
	// Even a retained receipt may have an uncertain outcome.
	// Matching the denominator alone must not make the window complete.
	poolExec(t, db, "UPDATE pool_events SET outcome='unknown' WHERE event_id=$1", incident)
	uncertain := read(t, full)
	require.Equal(t, uncertain.Rate.Expected, uncertain.Delivery.Attempts)
	require.EqualValues(t, 1, uncertain.Delivery.Unknown)
	require.False(t, uncertain.Complete)
	require.True(t, uncertain.Rate.Gap)
	poolExec(t, db, "UPDATE pool_events SET outcome='failed' WHERE event_id=$1", incident)
	check(t)
	// Overwrite one retained attempt with an unrelated event. No local
	// drop was observed, but the storage mismatch still blocks recovery.
	poolExec(t, db, "UPDATE pool_events SET account_id=NULL WHERE event_id=$1", incident)
	a := read(t, full)
	require.False(t, a.Complete)
	require.True(t, a.Gap)
	require.EqualValues(t, 1, a.Rate.Pending)
	require.Zero(t, a.Rate.Dropped)
	sink.BeginPoolAttempt(id, gen, end.Add(-time.Minute))
	require.EqualValues(t, 2, read(t, full).Rate.Pending)
	// Keep updated_at unchanged. Only the new generation may be queried.
	poolExec(t, db, `UPDATE accounts SET credentials=credentials||'{"access_token":"synthetic-changed"}'::jsonb WHERE id=6`)
	changed := read(t, full)
	require.NotEmpty(t, changed.Generation)
	require.NotEqual(t, gen, changed.Generation)
	require.Empty(t, changed.Events)
	require.Nil(t, changed.Watermark)
	require.Zero(t, changed.Delivery)
	require.True(t, changed.Gap)
	poolExec(t, db, "UPDATE account_groups SET group_id=2 WHERE account_id=6")
	poolRequest(t, r, full, "POST", "/pool-events/batch", gin.H{"account_ids": []int{id}}, 404, nil)
}

func testPoolEventsBudget(t *testing.T, db *sql.DB, r http.Handler) {
	a := createEventAccounts(t, db, r, 7, 8)
	insert := func(i, n int) {
		t.Helper()
		poolExec(t, db, `INSERT INTO pool_events(event_id,entry_id,account_id,group_id,credential_generation,entered_at,
 attempted_at,occurred_at,kind,requested_model,mapped_model,sent_model,response_model,terminal,conflict,protocol,stream,outcome,queue_ms,completion_ms)
 SELECT gen_random_uuid(),gen_random_uuid(),$1,5,$2,stamp,stamp,stamp,'','','','','',true,false,'responses_http',true,'success',0,0
 FROM generate_series(1,$3::int), (SELECT now()-interval '5 minutes' AS stamp) ts`, a[i].AccountID, a[i].Generation, n)
	}
	read := func(status int, ids ...int64) []service.AccountPoolEvents {
		t.Helper()
		var result service.PoolEventsBatch
		poolRequest(t, r, poolOperator(t), "POST", "/pool-events/batch", gin.H{"account_ids": ids}, status, &result)
		return result.Accounts
	}
	insert(0, 25000)
	insert(1, 25000)
	require.Len(t, read(200, 7, 8), 2)
	insert(0, 1)
	insert(1, 1)
	require.Empty(t, read(422, 7, 8))
	for _, id := range []int64{7, 8} {
		one := read(200, id)[0]
		require.EqualValues(t, 25001, one.Delivery.Attempts)
		require.True(t, one.Gap)
	}
	insert(0, 25000)
	require.Empty(t, read(422, 7))
	require.Empty(t, read(404, 7, 5))
}
