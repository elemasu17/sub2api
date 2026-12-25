package admin

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	_ "github.com/Wei-Shaw/sub2api/ent/runtime"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/migrations"
	"github.com/gin-gonic/gin"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

// A synthetic local DB and injected scoped principal exercise the actual Gin
// route, transaction, projection trigger, event lookup and scheduler outbox.
func TestCodexPoolPolicyPostgres(t *testing.T) {
	dsn := os.Getenv("SCOPED_ADMIN_TEST_DSN")
	if dsn == "" {
		t.Skip("requires independent SCOPED_ADMIN_TEST_DSN")
	}
	ctx := context.Background()
	base, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	schema := fmt.Sprintf("pool_policy_%d", time.Now().UnixNano())
	_, err = base.Exec("CREATE SCHEMA " + schema)
	require.NoError(t, err)
	db, err := sql.Open("postgres", dsn+" search_path="+schema)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close(); _, _ = base.Exec("DROP SCHEMA " + schema + " CASCADE"); _ = base.Close() })
	client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	require.NoError(t, client.Schema.Create(ctx))
	exec := func(q string, args ...any) { t.Helper(); _, err := db.Exec(q, args...); require.NoError(t, err) }
	for _, name := range []string{"036_scheduler_outbox.sql", "152_scheduler_outbox_dedup_key.sql", "153_scheduler_outbox_pending_dedup_key_index_notx.sql", "256_codex_pool_policy.sql", "257_pool_events.sql"} {
		ddl, err := migrations.FS.ReadFile(name)
		require.NoError(t, err)
		exec(string(ddl))
	}
	groups := repository.NewAdminGroupRepository(client, db)
	accounts := repository.NewAdminAccountRepository(client, db, nil)
	for i := 1; i <= 16; i++ {
		g := &service.Group{Name: fmt.Sprintf("synthetic-%d", i), Platform: "openai", Status: service.StatusActive, SubscriptionType: service.SubscriptionTypeStandard}
		require.NoError(t, groups.Create(ctx, g))
	}
	create := func(name, plan string) *service.Account {
		a := &service.Account{Name: name, Platform: "openai", Type: "oauth", Status: "active", Priority: 4, Concurrency: 1, Credentials: map[string]any{"plan_type": plan, "chatgpt_account_id": "synthetic-workspace", "access_token": "synthetic-only"}}
		require.NoError(t, accounts.Create(ctx, a))
		require.NoError(t, accounts.BindGroups(ctx, a.ID, []int64{2, 12, 14}))
		return a
	}
	a := create("target", "self_serve_business_prolite")
	b := create("other", "plus")
	cfg := pausedImportConfig()
	makeAdmin := func(enabled string) service.AdminService {
		t.Setenv("SUB2API_CODEX_POOL_POLICY_ENABLED", enabled)
		return service.NewAdminService(cfg, nil, groups, accounts, nil, nil, nil, nil, nil, nil, nil, nil, nil, client, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	}
	disabled := makeAdmin("")
	admin := makeAdmin("true")
	h := &AccountHandler{cfg: cfg, adminService: admin}
	r := gin.New()
	route := "/api/v1/admin/accounts/:id/pool-policy"
	r.Use(h.ScopedAdminKeyAccounts)
	r.GET(route, h.CodexPoolPolicy)
	r.PUT(route, h.CodexPoolPolicy)
	r.PUT("/api/v1/admin/accounts/:id", h.Update)
	perms := []string{"accounts.read", "accounts.pool-policy", "accounts.identity.read", "openai.quota.read", "accounts.usage.read", "accounts.stats.read", "accounts.schedule", "accounts.models.write", "accounts.status", "accounts.delete", "accounts.recover", "accounts.groups", "accounts.credentials", "accounts.pool-review"}
	grant := func(groups []int64, permissions []string) *adminaccess.Principal {
		return &adminaccess.Principal{KeyID: "synthetic-policy", Policy: adminaccess.Policy{Rules: []adminaccess.Rule{{GroupIDs: groups, Permissions: permissions, AccountTypes: []string{"oauth"}, Platforms: []string{"openai"}}}}}
	}
	ids := []int64{2, 5, 9, 11, 12, 14, 15, 16}
	p := grant(ids, perms)
	require.NoError(t, adminaccess.ValidatePolicy(p.Policy))
	request := func(id int64, body any, status int) service.PoolPolicyView {
		t.Helper()
		method := http.MethodGet
		if body != nil {
			method = http.MethodPut
		}
		path := fmt.Sprintf("/api/v1/admin/accounts/%d/pool-policy", id)
		if _, ok := body.(map[string]int); ok {
			path = strings.TrimSuffix(path, "/pool-policy")
		}
		data, err := json.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequest(method, path, bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req.WithContext(adminaccess.WithPrincipal(ctx, p)))
		require.Equal(t, status, w.Code, w.Body.String())
		require.NotContains(t, w.Body.String(), "synthetic-")
		require.NotContains(t, w.Body.String(), "access_token")
		var result struct {
			Data service.PoolPolicyView `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		return result.Data
	}
	get := func() service.PoolPolicyView { t.Helper(); return request(a.ID, nil, 200) }
	cmd := func(v service.PoolPolicyView, action string) map[string]any {
		return map[string]any{"action": action, "expected_revision": v.Revision, "expected_credential_generation": v.CredentialGeneration, "team5x_confirmed": true}
	}
	v := get()
	probe := accounts.(interface {
		PoolAstraRestrictionsExist(context.Context) (bool, error)
	})
	exists, err := probe.PoolAstraRestrictionsExist(ctx)
	require.NoError(t, err)
	require.False(t, exists)
	h.adminService = disabled
	request(a.ID, cmd(v, "deny_astra"), 409)
	require.Equal(t, v, get())
	h.adminService = admin
	require.NoError(t, accounts.BatchUpdateLastUsed(ctx, map[int64]time.Time{a.ID: time.Now()}))
	require.Equal(t, v, get())
	exec("UPDATE accounts SET schedulable=true WHERE id=$1", a.ID)
	exec("UPDATE accounts SET schedulable=false WHERE id=$1", a.ID)
	request(a.ID, cmd(v, "deny_astra"), 409)
	v = get()
	exec("UPDATE accounts SET status='error' WHERE id=$1", a.ID)
	request(a.ID, cmd(v, "deny_astra"), 409)
	exec("UPDATE accounts SET status='active' WHERE id=$1", a.ID)
	v = get()
	p = grant(ids, append(append([]string{}, perms[:len(perms)-2]...), "accounts.pool-review"))
	p.Policy.Rules = append(p.Policy.Rules, grant([]int64{2, 12, 14}, []string{"accounts.credentials"}).Policy.Rules[0])
	require.False(t, get().CanDemote)
	request(a.ID, cmd(v, "demote"), 403)
	p = grant(ids, perms)
	require.Equal(t, v, get())
	missingGeneration := cmd(v, "deny_astra")
	delete(missingGeneration, "expected_credential_generation")
	request(a.ID, missingGeneration, 400)
	require.True(t, v.CanDemote)
	require.Equal(t, scopedOAuthBinding(a)["generation"], v.CredentialGeneration)
	require.Nil(t, v.LastDowngrade)
	p = nil
	request(a.ID, nil, 403)
	p = &adminaccess.Principal{Policy: adminaccess.Policy{FullAccess: true}}
	request(a.ID, nil, 403)
	p = grant(ids, []string{"accounts.read", "accounts.schedule", "accounts.status"})
	request(a.ID, nil, 403)
	p = grant([]int64{2, 12}, perms)
	request(a.ID, nil, 404)
	p = grant([]int64{2, 12, 14}, perms)
	require.False(t, get().CanDemote)
	request(a.ID, cmd(v, "demote"), 403)
	p = grant(ids, perms)
	request(b.ID, cmd(request(b.ID, nil, 200), "deny_astra"), 403)
	request(a.ID, cmd(v, "allow_astra"), 400)
	request(a.ID, map[string]any{"action": "deny_astra", "expected_revision": v.Revision, "team5x_confirmed": true, "priority": 0}, 400)
	request(a.ID, cmd(v, "restore"), 400)
	const event = "ad43945d-f07e-4cee-bae9-67de075b9b4a"
	exec(`INSERT INTO pool_events(event_id,entry_id,account_id,credential_generation,entered_at,attempted_at,occurred_at,kind,requested_model,mapped_model,sent_model,response_model,terminal,conflict,protocol,stream,outcome,queue_ms,completion_ms,group_id)
 VALUES($1,$1,$2,$3,$4,$4,$4,'astra_to_luna','gpt-6','gpt-6-astra','gpt-6-astra','gpt-6-luna',true,false,'responses_http',true,'mismatch',1,20,2)`, event, a.ID, v.CredentialGeneration, time.Now().UTC().Add(-service.PoolEventSealDelay-time.Second))
	request(a.ID, cmd(v, "deny_astra"), 409)
	v = get()
	require.NotNil(t, v.LastDowngrade)
	require.Equal(t, event, v.LastDowngrade.EventID)
	// The GW reads incidents and policy separately. Prove the two APIs use
	// the same event, current generation, and deliberately shared witness.
	usage := service.NewAccountUsageService(accounts, repository.NewUsageLogRepository(client, db), nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	events := func() service.AccountPoolEvents {
		batch, err := usage.GetBatchPoolEvents(adminaccess.WithPrincipal(ctx, p), []int64{a.ID})
		require.NoError(t, err)
		require.Len(t, batch.Accounts, 1)
		return batch.Accounts[0]
	}
	observed := events()
	require.Len(t, observed.Events, 1)
	require.Equal(t, observed.Events[0].ID, v.LastDowngrade.EventID)
	require.Equal(t, observed.Events[0].Generation, v.CredentialGeneration)
	require.Equal(t, observed.Events[0].OccurredAt, v.LastDowngrade.ObservedAt)

	// A historical event in another group is not a visible receipt,
	// and it cannot make a review look clean.
	exec("UPDATE pool_events SET group_id=6 WHERE event_id=$1", event)
	hidden := get()
	require.Nil(t, hidden.LastDowngrade)
	require.Empty(t, events().Events)
	request(a.ID, cmd(hidden, "demote"), 403)
	exec("UPDATE pool_events SET group_id=2 WHERE event_id=$1", event)
	require.Equal(t, v, get())
	require.Equal(t, v.CredentialGeneration, v.LastDowngrade.CredentialGeneration)
	require.NoError(t, accounts.BatchUpdateLastUsed(ctx, map[int64]time.Time{a.ID: time.Now()}))
	applied := request(a.ID, cmd(v, "deny_astra"), 200)
	require.True(t, applied.AstraDenied)
	exists, err = probe.PoolAstraRestrictionsExist(ctx)
	require.NoError(t, err)
	require.True(t, exists)
	h.adminService = disabled
	require.Equal(t, applied, get())
	applied = request(a.ID, cmd(applied, "deny_astra"), 200)
	require.True(t, applied.AstraDenied)
	h.adminService = admin
	require.False(t, applied.Schedulable)
	require.Equal(t, applied.Revision, get().Revision)
	request(a.ID, cmd(v, "deny_astra"), 409)
	// Whole extra replacement and a synthetic import/model update cannot reopen Astra.
	exec(`UPDATE accounts SET extra='{}',credentials=credentials||'{"access_token":"synthetic-next","model_mapping":{"gpt-6-astra":"gpt-6-astra","gpt-6-luna":"gpt-6-luna"}}'::jsonb WHERE id=$1`, a.ID)
	v = get()
	require.True(t, v.AstraDenied)
	require.Nil(t, v.LastDowngrade)
	require.Empty(t, events().Events)
	require.NotEqual(t, applied.CredentialGeneration, v.CredentialGeneration)
	request(a.ID, cmd(applied, "demote"), 409)
	wrong := cmd(v, "demote")
	wrong["expected_credential_generation"] = applied.CredentialGeneration
	request(a.ID, wrong, 409)
	loaded, err := accounts.GetByID(ctx, a.ID)
	require.NoError(t, err)
	require.False(t, loaded.IsModelSupported("gpt-6-astra"))
	require.True(t, loaded.IsModelSupported("gpt-6-luna"))
	denied, err := accounts.(interface {
		PoolAstraDenied(context.Context, int64) (bool, error)
	}).PoolAstraDenied(ctx, a.ID)
	require.NoError(t, err)
	require.True(t, denied)
	exec("INSERT INTO settings (key,value,updated_at) VALUES ('openai_advanced_scheduler_enabled','true',now())")
	require.False(t, get().CanDemote)
	request(a.ID, cmd(v, "demote"), 409)
	exec("DELETE FROM settings WHERE key='openai_advanced_scheduler_enabled'")
	// Force a failure after BindGroups, then prove that the old groups survived.
	exec("ALTER TABLE accounts ADD CONSTRAINT simulate_failure CHECK(priority<>14)")
	request(a.ID, cmd(v, "demote"), 503)
	require.Equal(t, v, get())
	exec("ALTER TABLE accounts DROP CONSTRAINT simulate_failure")
	v = request(a.ID, cmd(v, "demote"), 200)
	require.Equal(t, []int64{5}, v.Groups)
	require.Equal(t, 14, v.Priority)
	require.True(t, v.AstraDenied)
	require.True(t, v.Demoted)
	require.Equal(t, 4, *v.BasePriority)
	v = request(a.ID, cmd(v, "demote"), 200)
	require.Equal(t, 14, v.Priority)
	request(a.ID, map[string]int{"priority": 4}, 409)
	restore := cmd(v, "restore")
	restore["group_ids"] = []int64{6, 13}
	request(a.ID, restore, 400)
	restore["group_ids"] = []int64{2, 5, 9, 16}
	v = request(a.ID, restore, 200)
	require.Equal(t, 4, v.Priority)
	require.False(t, v.Demoted)
	require.True(t, v.AstraDenied)
	require.Equal(t, []int64{2, 5, 9, 16}, v.Groups)
	approval := cmd(v, "allow_astra")
	approval["operator_reviewed"] = true
	approval["review_id"] = "case.1"
	p = grant(ids, perms[:len(perms)-1])
	request(a.ID, approval, 403)
	p = grant(ids, perms)
	h.adminService = disabled
	v = request(a.ID, approval, 200)
	require.False(t, v.AstraDenied)
	request(a.ID, cmd(v, "deny_astra"), 409)
	h.adminService = admin
	v = request(a.ID, cmd(v, "deny_astra"), 200)
	approval["expected_revision"] = v.Revision
	request(a.ID, approval, 409)
	require.True(t, get().AstraDenied)
	approval["review_id"] = "case.2"
	request(a.ID, approval, 200)
	exec("UPDATE accounts SET schedulable=true WHERE id=$1", a.ID)
	v = get()
	request(a.ID, cmd(v, "demote"), 409)
	request(a.ID, cmd(v, "deny_astra"), 409)
	hint := cmd(v, "hint")
	hint["kick_at"] = time.Now().UTC().Add(time.Hour)
	hint["hint_until"] = time.Now().UTC().Add(16 * time.Minute)
	request(a.ID, hint, 409)
	hint["hint_until"] = time.Now().UTC().Add(time.Minute)
	v = request(a.ID, hint, 200)
	require.NotNil(t, v.HintUntil)
	live := func() bool {
		var version int64
		require.NoError(t, db.QueryRow("SELECT (codex_pool_policy->>'version')::bigint FROM accounts WHERE id=$1", a.ID).Scan(&version))
		active, err := accounts.(interface {
			PoolHintsCurrent(context.Context, int64, []int64, []int64, []int64) (bool, error)
		}).PoolHintsCurrent(ctx, 2, []int64{a.ID}, []int64{version}, []int64{4})
		require.NoError(t, err)
		return active
	}
	require.True(t, live())
	v = request(a.ID, cmd(v, "withdraw_hint"), 200)
	require.Nil(t, v.HintUntil)
	require.False(t, live())
	hint["expected_revision"] = v.Revision
	request(a.ID, hint, 200)
	exec("UPDATE accounts SET schedulable=false WHERE id=$1", a.ID)
	require.Nil(t, get().HintUntil)
	require.False(t, live())
	// Two requests using the same precondition cannot both commit even
	// when they hit separate connections and intend different operations.
	v = get()
	results := make(chan int, 2)
	start := make(chan struct{})
	for _, action := range []string{"deny_astra", "demote"} {
		raw, err := json.Marshal(cmd(v, action))
		require.NoError(t, err)
		go func() {
			<-start
			req := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/api/v1/admin/accounts/%d/pool-policy", a.ID), bytes.NewReader(raw))
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req.WithContext(adminaccess.WithPrincipal(ctx, p)))
			results <- w.Code
		}()
	}
	close(start)
	require.ElementsMatch(t, []int{200, 409}, []int{<-results, <-results})
	committed := get()
	require.NotEqual(t, committed.AstraDenied, committed.Demoted)
	other := request(b.ID, nil, 200)
	require.Equal(t, 4, other.Priority)
	require.False(t, other.AstraDenied)
	require.Equal(t, []int64{2, 12, 14}, other.Groups)
}
