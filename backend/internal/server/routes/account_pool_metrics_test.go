//go:build unit

package routes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func poolMetricsRoute(t *testing.T, db *sql.DB, permission string) func(string) *httptest.ResponseRecorder {
	t.Helper()
	return poolMetricsWithLogs(t, repository.NewUsageLogRepository(nil, db), permission)
}

func poolMetricsWithLogs(t *testing.T, logs service.UsageLogRepository, permissions ...string) func(string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	settings := service.NewSettingService(nil, nil)
	settings.SetScopedAdminKeyRepository(&scopedRouteKeys{})
	policy := adminaccess.Policy{Rules: []adminaccess.Rule{{
		Permissions: permissions, GroupIDs: []int64{1}, Platforms: []string{"openai"}, AccountTypes: []string{"oauth"},
	}}}
	key, _, err := settings.CreateScopedAdminKey(context.Background(), service.ScopedAdminKeyInput{
		Name: "pool statistics test", Enabled: true, Policy: policy,
	}, 9)
	require.NoError(t, err)
	auth := middleware.NewAdminAuthMiddleware(nil, service.NewUserService(&scopedRouteUsers{}, nil, nil, nil), settings, nil)
	usage := service.NewAccountUsageService(nil, logs, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	h := adminhandler.NewAccountHandler(nil, nil, nil, nil, nil, nil, nil, usage, nil, nil, nil, nil, nil, nil)
	router := gin.New()
	RegisterAdminRoutes(router.Group("/api/v1"), &handler.Handlers{Admin: &handler.AdminHandlers{Account: h}},
		auth, middleware.AuditLogMiddleware(func(c *gin.Context) { c.Next() }), middleware.StepUpAuthMiddleware(func(c *gin.Context) { c.Next() }), nil, nil)
	return func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/api/v1/admin/accounts/pool-metrics/batch", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("x-api-key", key)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
}

func TestPoolMetricsRoute(t *testing.T) {
	t.Setenv("SUB2API_CODEX_POOL_EVENTS_ENABLED", "false")
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	const body = `{"account_ids":[1,2]}`
	for _, permission := range []string{"accounts.usage.read", "accounts.read", "openai.quota.read"} {
		w := poolMetricsRoute(t, db, permission)(body)
		require.Equal(t, 403, w.Code, w.Body.String())
	}
	post := poolMetricsRoute(t, db, "accounts.stats.read")
	for _, invalid := range []string{
		"{}", `{"account_ids":[]}`, `{"account_ids":[-1]}`, `{"account_ids":[1,0]}`, `{"account_ids":[1.2]}`,
		`{"account_ids":[` + strings.Repeat("1,", 100) + `1]}`, body + "{}", body + strings.Repeat(" ", 4096),
		`{"account_ids":[1],"as_of":"bad"}`, `{"account_ids":[1],"as_of":"2099-01-01T00:00:00Z"}`,
		`{"account_ids":[1],"as_of":"2000-01-01T00:00:00Z"}`, `{"account_ids":[1],"minutes":9999}`,
	} {
		w := post(invalid)
		require.Equal(t, 400, w.Code, w.Body.String())
	}
	now := time.Now().UTC()
	expectScope := func() *sqlmock.Rows {
		mock.ExpectBegin()
		mock.ExpectExec("SET LOCAL statement_timeout").WillReturnResult(sqlmock.NewResult(0, 0))
		rows := sqlmock.NewRows([]string{"id", "platform", "type", "created", "groups", "limited", "reset", "overload", "now"}).
			AddRow(1, "openai", "oauth", now.Add(-48*time.Hour), "{1,2}", nil, nil, nil, now)
		mock.ExpectQuery("FROM accounts").WillReturnRows(rows)
		return rows
	}
	for _, denied := range [][]string{nil, {"anthropic", "oauth", "{1}"}, {"openai", "apikey", "{1}"}, {"openai", "oauth", "{2}"}, {"openai", "oauth", "{}"}} {
		rows := expectScope()
		if denied != nil {
			rows.AddRow(2, denied[0], denied[1], now, denied[2], nil, nil, nil, now)
		}
		mock.ExpectRollback()
		w := post(body)
		require.Equal(t, 404, w.Code, w.Body.String())
		require.NotContains(t, w.Body.String(), "account_id")
	}
	expectScope()
	mock.ExpectQuery("FROM usage_logs").WillReturnError(errors.New("PRIVATE_QUERY_FAILURE"))
	mock.ExpectRollback()
	w := post(`{"account_ids":[1]}`)
	require.Equal(t, 503, w.Code, w.Body.String())
	require.NotContains(t, w.Body.String(), "PRIVATE")
	require.NotContains(t, w.Body.String(), "accounts")
	expectScope()
	mock.ExpectQuery("FROM usage_logs").WillReturnRows(sqlmock.NewRows([]string{"account_id"}))
	mock.ExpectCommit()
	w = post(`{"account_ids":[` + strings.Repeat("1,", 99) + `1]}`)
	require.Equal(t, 200, w.Code, w.Body.String())
	require.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))
	require.Equal(t, 1, strings.Count(w.Body.String(), `"account_id":`))
	require.Equal(t, 4, strings.Count(w.Body.String(), `"complete":false`))
	require.Equal(t, 4, strings.Count(w.Body.String(), `"ttft_p95_ms":null`))
	require.NoError(t, mock.ExpectationsWereMet())
}

// Opt-in end-to-end PostgreSQL check. One connection, temporary tables only,
// and a local Unix socket so there is no dependency on a running API or secrets.
func TestPoolMetricsPostgres(t *testing.T) {
	socket := os.Getenv("POOL_METRICS_TEST_SOCKET")
	if socket == "" {
		t.Skip("set POOL_METRICS_TEST_SOCKET to an isolated PostgreSQL socket directory")
	}
	require.True(t, filepath.IsAbs(socket))
	t.Setenv("PGPASSFILE", filepath.Join(socket, "unused"))
	t.Setenv("PGPASSWORD", "")
	db, err := sql.Open("postgres", "postgres://postgres@/postgres?port=5432&sslmode=disable&host="+url.QueryEscape(socket))
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	var private bool
	require.NoError(t, db.QueryRow("SELECT inet_server_addr() IS NULL AND current_setting('listen_addresses')=''").Scan(&private))
	require.True(t, private)
	_, err = db.Exec(`
		SET search_path = pg_temp;
		CREATE TEMP TABLE accounts(id bigint primary key, platform text default 'openai', type text default 'oauth',
			created_at timestamptz default now() - interval '3 days', deleted_at timestamptz,
			rate_limited_at timestamptz, rate_limit_reset_at timestamptz, overload_until timestamptz);
		CREATE TEMP TABLE account_groups(account_id bigint, group_id bigint, primary key(account_id,group_id));
		CREATE TEMP TABLE usage_logs(account_id bigint, created_at timestamptz, group_id bigint default 1,
			model text default 'gpt-6-astra', requested_model text, upstream_model text, upstream_response_model text,
			upstream_model_mismatch boolean, stream boolean default true, first_token_ms int, openai_ws_mode boolean default false,
			request_type smallint default 2, inbound_endpoint text default '/v1/responses', total_cost numeric(20,10) default 2,
			account_stats_cost numeric(20,10), account_rate_multiplier numeric(10,4), actual_cost numeric default 88,
			request_id text default 'PRIVATE_REQUEST',user_id bigint default 987654321);
		CREATE INDEX ON usage_logs(account_id,created_at);
		INSERT INTO accounts(id) VALUES (1),(2),(3),(4),(5);
		UPDATE accounts SET rate_limited_at=now()-interval '2 min', rate_limit_reset_at=now()+interval '1 hour',
			overload_until=now()+interval '15 min' WHERE id=1;
		UPDATE accounts SET deleted_at=now() WHERE id=4;
		UPDATE accounts SET rate_limit_reset_at=now()-interval '1 hour' WHERE id=2;
		INSERT INTO account_groups VALUES (1,1),(1,2),(2,1),(3,2),(4,1),(5,1);`)
	require.NoError(t, err)
	asOf := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	_, err = db.Exec(`
		INSERT INTO usage_logs(account_id,created_at,stream,first_token_ms,account_stats_cost,account_rate_multiplier,
			requested_model,upstream_model,upstream_response_model,upstream_model_mismatch)
		SELECT 1,$1::timestamptz - interval '15 minutes',stream,ttft,3,0.5,'gpt-6-astra','gpt-6-luna','gpt-6-luna',false
		FROM (VALUES(true,100),(true,300),(true,NULL),(true,0),(false,9000)) v(stream,ttft)`, asOf)
	require.NoError(t, err)
	_, err = db.Exec(`
		INSERT INTO usage_logs(account_id,created_at,group_id,first_token_ms,account_rate_multiplier,openai_ws_mode,requested_model,upstream_response_model)
		VALUES (1,$1::timestamptz,1,9000,1,false,NULL,NULL),
		       (1,$1 - interval '60 minutes',1,-1,0,true,'PRIVATE_MODEL',NULL),
		       (1,$1 - interval '360 minutes',2,500,NULL,false,NULL,'gpt-6-luna'),
		       (1,$1 - interval '1440 minutes',1,200,NULL,false,NULL,NULL),
		       (1,$1 - interval '1440 minutes 1 microsecond',1,9000,1,false,NULL,NULL),
		       (3,$1 - interval '1 minute',1,9999,1,false,NULL,NULL)`, asOf)
	require.NoError(t, err)
	post := poolMetricsRoute(t, db, "accounts.stats.read")
	for _, id := range []int{3, 4, 6} {
		w := post(fmt.Sprintf(`{"account_ids":[1,%d]}`, id))
		require.Equal(t, 404, w.Code, w.Body.String())
	}
	body := fmt.Sprintf(`{"account_ids":[2,1,2],"as_of":%q}`, asOf.Format(time.RFC3339))
	read := func() service.PoolMetricsBatch {
		w := post(body)
		require.Equal(t, 200, w.Code, w.Body.String())
		for _, field := range []string{"PRIVATE", "request_id", "user_id", "actual_cost", "downgrade", "quota_exhausted", "987654321"} {
			require.NotContains(t, w.Body.String(), field)
		}
		var result struct {
			Data service.PoolMetricsBatch `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		require.Equal(t, asOf, result.Data.AsOf)
		require.Len(t, result.Data.Accounts, 2)
		return result.Data
	}
	data := read()
	require.EqualValues(t, 2, data.Accounts[0].AccountID)
	require.Nil(t, data.Accounts[0].Runtime)
	require.False(t, data.Accounts[0].Windows[0].Complete)
	a := data.Accounts[1]
	require.EqualValues(t, 1, a.AccountID)
	require.NotEmpty(t, a.Revision)
	require.Equal(t, a.Revision, read().Accounts[1].Revision)
	require.NotNil(t, a.Runtime)
	require.NotNil(t, a.Runtime.RateLimitResetAt)
	require.NotNil(t, a.Runtime.OverloadUntil)
	require.Len(t, a.Windows, 4)
	for i, m := range []int{15, 60, 360, 1440} {
		win := a.Windows[i]
		require.Equal(t, m, win.Minutes)
		require.True(t, win.Complete)
		require.EqualValues(t, 5+i, win.Rows)
		require.Equal(t, []string{"7.50000000000000", "7.50000000000000", "9.50000000000000", "11.50000000000000"}[i], win.CostUSD)
		require.Equal(t, i < 2, win.StrataComplete)
		for _, s := range win.Strata {
			require.EqualValues(t, 1, *s.GroupID)
		}
	}
	w := a.Windows[0]
	require.True(t, w.LatestMinute.Equal(asOf.Add(-15*time.Minute).Truncate(time.Minute)))
	require.EqualValues(t, 4, w.StreamRows)
	require.EqualValues(t, 2, w.TTFTCount)
	require.EqualValues(t, 400, w.TTFTSumMS)
	require.EqualValues(t, 1, w.TTFTMissing)
	require.EqualValues(t, 1, w.TTFTZero)
	require.EqualValues(t, 200, *w.TTFTMeanMS)
	require.EqualValues(t, 200, *w.TTFTP50MS)
	require.EqualValues(t, 290, *w.TTFTP95MS)
	require.Equal(t, []int64{1, 1, 0, 0, 0, 0, 0}, w.TTFTHistogram)
	require.Len(t, w.Strata, 2)
	require.Equal(t, "gpt-6-astra", w.Strata[0].RequestedModel)
	require.Equal(t, "gpt-6-luna", w.Strata[0].SentModel)
	require.Equal(t, "gpt-6-luna", w.Strata[0].ResponseModel)
	require.Equal(t, "responses_http", w.Strata[0].Protocol)
	require.Equal(t, "unknown", w.Strata[0].TTFTMode)
	require.EqualValues(t, 1, a.Windows[1].TTFTNegative)
	require.Len(t, a.Windows[1].Strata, 3)
	require.Equal(t, "ws_v2", a.Windows[1].Strata[2].Protocol)
	_, err = db.Exec(`INSERT INTO usage_logs(account_id,created_at,total_cost,actual_cost) VALUES (1,$1,0.0000000001,0)`, asOf.Add(-time.Second))
	require.NoError(t, err)
	revised := read().Accounts[1]
	require.NotEqual(t, a.Revision, revised.Revision)
	require.Equal(t, "7.50000000010000", revised.Windows[0].CostUSD)
	// A real row mismatch still cannot prove unique, successful delivery.
	_, err = db.Exec(`UPDATE usage_logs SET upstream_model='gpt-6-astra',upstream_model_mismatch=true
		WHERE account_id=1 AND upstream_response_model='gpt-6-luna'`)
	require.NoError(t, err)
	mismatch := read().Accounts[1]
	require.NotEqual(t, revised.Revision, mismatch.Revision)
	require.Equal(t, "gpt-6-astra", mismatch.Windows[0].Strata[0].SentModel)
	require.Equal(t, revised.Windows[0].CostUSD, mismatch.Windows[0].CostUSD)
	t.Run("evidence", func(t *testing.T) { testPoolMetricsEvidence(t, db, asOf, body) })
	_, err = db.Exec(`INSERT INTO usage_logs(account_id,created_at,requested_model,upstream_response_model,request_type,stream,first_token_ms)
		SELECT 2,now() - interval '12 hours',a,b,t,stream,300 FROM unnest($1::text[]) a,
		unnest($1::text[]) b, (VALUES(2,true),(3,true),(5,true),(2,false),(3,false)) k(t,stream)`, pq.Array(openai.DefaultModelIDs()))
	require.NoError(t, err)
	large := post(`{"account_ids":[2]}`)
	require.Equal(t, 422, large.Code, large.Body.String())
	require.NotContains(t, large.Body.String(), "cost_usd")
	_, err = db.Exec(`INSERT INTO usage_logs(account_id,created_at) SELECT 5, now()-interval '12 hours' FROM generate_series(1,100001)`)
	require.NoError(t, err)
	over := post(`{"account_ids":[5]}`)
	require.Equal(t, 422, over.Code, over.Body.String())
	require.NotContains(t, over.Body.String(), "cost_usd")
}

func testPoolMetricsEvidence(t *testing.T, db *sql.DB, asOf time.Time, body string) {
	t.Setenv("SUB2API_CODEX_POOL_EVENTS_ENABLED", "true")
	_, err := db.Exec(`
		CREATE TEMP SEQUENCE pool_event_seq;
		ALTER TABLE accounts ADD COLUMN updated_at timestamptz DEFAULT now() - interval '1 day';
		CREATE TEMP TABLE pool_events (seq bigserial, account_id bigint, credential_generation text,
			kind text, account_revision timestamptz, attempted_at timestamptz, occurred_at timestamptz,
			requested_model text default 'gpt-6-astra',mapped_model text default 'gpt-6-astra',
			sent_model text default 'gpt-6-astra',response_model text default 'gpt-6-luna',
			terminal boolean, conflict boolean default false, outcome text, catalog_version int default 1);`)
	require.NoError(t, err)
	gen := strings.Repeat("a", 64)
	_, err = db.Exec(`INSERT INTO pool_events (account_id,credential_generation,kind,account_revision,attempted_at,occurred_at,terminal,outcome)
		SELECT id,$1,kind,updated_at,$2::timestamptz - interval '3 min',$2 - interval '2 min',terminal,outcome FROM accounts,
		(VALUES ('quota',false,'failed'),('astra_to_luna',true,'mismatch')) v(kind,terminal,outcome) WHERE id=1`, gen, asOf)
	require.NoError(t, err)
	logs := repository.NewUsageLogRepository(nil, db)
	permissions := []string{"accounts.stats.read", "accounts.read", "accounts.identity.read", "openai.quota.read"}
	read := poolMetricsWithLogs(t, logs, permissions...)
	check := func(post func(string) *httptest.ResponseRecorder, quota, downgrade bool) {
		t.Helper()
		w := post(body)
		require.Equal(t, 200, w.Code, w.Body.String())
		require.NotContains(t, w.Body.String(), gen)
		require.NotContains(t, w.Body.String(), "credential_generation")
		require.NotContains(t, w.Body.String(), "event_id")
		require.Equal(t, quota, strings.Contains(w.Body.String(), "last_quota_event_at"))
		require.Equal(t, downgrade, strings.Contains(w.Body.String(), "last_astra_to_luna_at"))
	}
	check(read, false, false)
	sink := logs.(interface {
		BeginPoolAttempt(int64, string, time.Time)
	})
	sink.BeginPoolAttempt(1, strings.Repeat("b", 64), asOf.Add(-3*time.Minute))
	check(read, false, false)
	sink.BeginPoolAttempt(1, gen, asOf.Add(-3*time.Minute))
	check(poolMetricsWithLogs(t, logs, "accounts.stats.read"), false, false)
	check(read, true, true)
	for _, change := range []string{"conflict=true", "terminal=false", "sent_model='gpt-6-luna'", "mapped_model='gpt-6-luna'", "response_model=''"} {
		_, err = db.Exec(`UPDATE pool_events SET conflict=false,terminal=true,sent_model='gpt-6-astra',mapped_model='gpt-6-astra',response_model='gpt-6-luna' WHERE kind='astra_to_luna';
			UPDATE pool_events SET ` + change + ` WHERE kind='astra_to_luna'`)
		require.NoError(t, err)
		check(read, true, false)
	}
	_, err = db.Exec(`UPDATE accounts SET updated_at=now() WHERE id=1`)
	require.NoError(t, err)
	check(read, false, false)
}
