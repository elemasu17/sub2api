//go:build poolpg

package repository_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	admin "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/server/routes"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

type unauthorizedUpstream struct{ service.HTTPUpstream }

func (unauthorizedUpstream) Do(r *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	return &http.Response{Request: r, StatusCode: 401, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"detail":"Unauthorized"}`))}, nil
}

func TestCodexAuthRecoveryPostgres(t *testing.T) {
	db := poolPostgres(t)
	require.NoError(t, repository.ApplyMigrations(t.Context(), db))
	require.NoError(t, repository.ApplyMigrations(t.Context(), db))
	client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	accounts := repository.NewAdminAccountRepository(client, db, nil)
	cfg := &config.Config{}
	groups := repository.NewAdminGroupRepository(client, db)
	svc := service.NewAdminService(cfg, nil, groups, accounts, nil, nil, nil, nil, nil, nil, nil, nil, nil, client, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	h := admin.NewAccountHandler(svc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	limiter := service.NewRateLimitService(accounts, nil, cfg, nil, nil)
	gateway := service.NewOpenAIGatewayService(accounts, nil, nil, nil, nil, nil, nil, cfg, nil, nil, nil, limiter, nil, unauthorizedUpstream{}, nil, nil, nil, nil, nil, nil, nil, nil)
	const valid = `{"account_id":"space","user_id":"person","plan_type":"plus","rate_limit":{"allowed":true,"primary_window":{"limit_window_seconds":18000,"used_percent":10},"secondary_window":{"limit_window_seconds":604800,"used_percent":20}}}`
	var rejectAfter atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Header.Get("Authorization") {
		case "Bearer fixture-before":
			w.WriteHeader(401)
		case "Bearer fixture-after":
			if code := rejectAfter.Load(); code != 0 {
				if code == 302 {
					if r.URL.Path == "/redirected" {
						w.WriteHeader(401)
						return
					}
					http.Redirect(w, r, "/redirected", 302)
					return
				}
				w.WriteHeader(int(code))
				return
			}
			_, _ = io.WriteString(w, valid)
		default:
			w.WriteHeader(500)
		}
	}))
	defer srv.Close()
	local, err := url.Parse(srv.URL)
	require.NoError(t, err)
	quota := service.NewOpenAIQuotaService(accounts, nil, nil, func(string) (*req.Client, error) {
		return req.C().WrapRoundTripFunc(func(rt req.RoundTripper) req.RoundTripFunc {
			return func(r *req.Request) (*req.Response, error) {
				r.URL.Scheme, r.URL.Host = local.Scheme, local.Host
				return rt.RoundTrip(r)
			}
		}), nil
	}, nil)
	oauth := admin.NewOpenAIOAuthHandler(nil, svc, quota, nil)
	router := gin.New()
	// Inject only the already authenticated synthetic principal. The real router,
	// scoped gate, observer and admin service carry the rest of the contract.
	pass := func(c *gin.Context) { c.Next() }
	routes.RegisterAdminRoutes(router.Group("/api/v1"), &handler.Handlers{Admin: &handler.AdminHandlers{Account: h, OpenAIOAuth: oauth}},
		middleware.AdminAuthMiddleware(pass), middleware.AuditLogMiddleware(pass), middleware.StepUpAuthMiddleware(pass), nil, nil)
	p := poolGrant(t, "accounts.read", "accounts.identity.read", "accounts.credentials", "accounts.status", "openai.quota.read", "accounts.codex-auth-recovery")
	p.CreatorID = 1
	policy, err := json.Marshal(p.Policy)
	require.NoError(t, err)
	poolExec(t, db, `INSERT INTO users(id,email,password_hash,role,status) VALUES(1,'admin@example.invalid','unused','admin','active')`)
	require.NoError(t, db.QueryRow(`INSERT INTO scoped_admin_api_keys(id,name,key_prefix,key_hash,created_by,policy)
        VALUES($1,'fixture','unused','unused',1,$2) RETURNING updated_at`, p.KeyID, string(policy)).Scan(&p.KeyUpdatedAt))
	poolExec(t, db, `INSERT INTO groups(id,name,platform) VALUES (2,'second','openai'),(12,'extra','openai');
        INSERT INTO accounts(id,name,platform,type,credentials,schedulable)
        SELECT i,'fixture','openai','oauth','{"access_token":"fixture-before","chatgpt_account_id":"space","chatgpt_user_id":"person","plan_type":"plus"}',true
        FROM generate_series(1,17) i;
        INSERT INTO account_groups(account_id,group_id) SELECT i,g FROM generate_series(1,17) i CROSS JOIN unnest(ARRAY[2,12]) g;`)
	close401 := func(id int64) {
		t.Helper()
		a, err := accounts.GetByID(t.Context(), id)
		require.NoError(t, err)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
		_, err = gateway.Forward(t.Context(), c, a, []byte(`{"model":"gpt-5","input":"fixture","stream":false}`))
		require.Error(t, err)
		var found bool
		require.NoError(t, db.QueryRow(`SELECT EXISTS(SELECT 1 FROM codex_auth_recoveries WHERE account_id=$1)`, id).Scan(&found))
		require.True(t, found, err.Error())
	}
	observe := func(id int64, nonce string, status int) string {
		t.Helper()
		r := httptest.NewRequestWithContext(adminaccess.WithPrincipal(t.Context(), p), "GET", fmt.Sprintf("%s/%d/codex-usage-observation", poolPath, id), nil)
		r.Header.Set("X-Codex-Observation-Id", nonce)
		r.Header.Set("X-Codex-Workspace-Binding", fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s\n%d\nspace", nonce, id)))))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		require.Equal(t, status, w.Code, w.Body.String())
		require.NotContains(t, w.Body.String(), "fixture-")
		var obs struct {
			Data struct {
				Reason string `json:"reason_code"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &obs))
		return obs.Data.Reason
	}
	detail := func(id int64, principal *adminaccess.Principal) map[string]any {
		t.Helper()
		var dto map[string]any
		poolRequest(t, router, principal, "GET", fmt.Sprintf("/%d", id), nil, 200, &dto)
		return dto
	}
	rotate := func(id int64, user string) {
		t.Helper()
		var updated map[string]any
		poolRequest(t, router, p, "PUT", fmt.Sprintf("/%d", id), gin.H{"credentials": gin.H{"access_token": "fixture-after", "chatgpt_account_id": "space", "chatgpt_user_id": user}}, 200, &updated)
		require.Equal(t, "error", updated["status"])
	}
	const recoverPath = "/1/recover-codex-auth-error"
	close401(1)
	failed := uuid.NewString()
	old := detail(1, p)
	require.Equal(t, "upstream_unauthorized", observe(1, failed, 200))
	require.Equal(t, "upstream_unauthorized", observe(1, uuid.NewString(), 200))
	require.Nil(t, detail(1, p)["codex_auth_error_recovery"])
	rotate(1, "person")
	require.Nil(t, detail(1, p)["codex_auth_error_recovery"])
	observe(1, failed, 409)
	require.Equal(t, "upstream_accepted", observe(1, uuid.NewString(), 200))
	command := func(id int64) map[string]any {
		t.Helper()
		dto := detail(id, p)
		require.Equal(t, false, dto["schedulable"])
		require.Equal(t, "error", dto["status"])
		proof, ok := dto["codex_auth_error_recovery"].(map[string]any)
		require.True(t, ok)
		require.Len(t, proof, 7)
		require.Equal(t, dto["codex_oauth_binding"].(map[string]any)["generation"], proof["current_credential_generation"])
		proof["expected_group_ids"] = []int64{12, 2}
		proof["expected_status"] = "error"
		proof["expected_schedulable"] = false
		return proof
	}
	cmd := command(1)
	require.Equal(t, failed, cmd["failed_observation_id"])
	require.Equal(t, old["codex_oauth_binding"].(map[string]any)["generation"], cmd["failed_credential_generation"])
	restricted := poolGrant(t, p.Policy.Rules[0].Permissions...)
	restricted.CreatorID, restricted.KeyUpdatedAt = p.CreatorID, p.KeyUpdatedAt
	restricted.Policy.Rules[0].GroupIDs = []int64{2}
	require.Nil(t, detail(1, restricted)["codex_auth_error_recovery"])
	poolRequest(t, router, restricted, "POST", recoverPath, cmd, 409, nil)
	poolRequest(t, router, p, "POST", "/2/recover-codex-auth-error", cmd, 400, nil)
	other := *p
	other.KeyID = "other"
	require.Nil(t, detail(1, &other)["codex_auth_error_recovery"])
	poolRequest(t, router, &other, "POST", recoverPath, cmd, 409, nil)
	for _, bad := range []*adminaccess.Principal{nil, {Policy: adminaccess.Policy{FullAccess: true}}, poolGrant(t, "accounts.recover", "accounts.status")} {
		poolRequest(t, router, bad, "POST", recoverPath, cmd, 403, nil)
	}
	for field, bad := range map[string]any{"failed_observation_id": uuid.NewString(), "revision": "98765", "failed_credential_generation": strings.Repeat("d", 64), "current_credential_generation": strings.Repeat("e", 64), "expected_group_ids": []int{2}} {
		prev := cmd[field]
		cmd[field] = bad
		poolRequest(t, router, p, "POST", recoverPath, cmd, 409, nil)
		cmd[field] = prev
	}
	for _, column := range []string{"rate_limit_reset_at", "overload_until", "temp_unschedulable_until"} {
		poolExec(t, db, "UPDATE accounts SET "+column+"=now()+interval '1 hour' WHERE id=1")
		require.Nil(t, detail(1, p)["codex_auth_error_recovery"])
		poolRequest(t, router, p, "POST", recoverPath, cmd, 409, nil)
		poolExec(t, db, "UPDATE accounts SET "+column+"=now()-interval '1 hour' WHERE id=1")
		poolRequest(t, router, p, "POST", recoverPath, cmd, 409, nil)
		cmd = command(1)
	}
	poolExec(t, db, "DELETE FROM account_groups WHERE account_id=1 AND group_id=12; INSERT INTO account_groups(account_id,group_id) VALUES(1,12)")
	poolRequest(t, router, p, "POST", recoverPath, cmd, 409, nil)
	cmd = command(1)
	poolExec(t, db, `ALTER TABLE scheduler_outbox ADD CONSTRAINT fail_outbox CHECK (account_id<>1) NOT VALID`)
	poolRequest(t, router, p, "POST", recoverPath, cmd, 503, nil)
	require.Equal(t, cmd, command(1))
	poolExec(t, db, `ALTER TABLE scheduler_outbox DROP CONSTRAINT fail_outbox`)
	results := make(chan *httptest.ResponseRecorder, 2)
	payload, err := json.Marshal(cmd)
	require.NoError(t, err)
	for range 2 {
		go func() {
			w := httptest.NewRecorder()
			r := httptest.NewRequestWithContext(adminaccess.WithPrincipal(t.Context(), p), "POST", poolPath+recoverPath, bytes.NewReader(payload))
			router.ServeHTTP(w, r)
			results <- w
		}()
	}
	left, right := <-results, <-results
	if right.Code == 200 {
		left, right = right, left
	}
	require.Equal(t, 200, left.Code, left.Body.String())
	require.Equal(t, 409, right.Code, right.Body.String())
	var receipt struct {
		Data service.CodexAuthReceipt `json:"data"`
	}
	require.NoError(t, json.Unmarshal(left.Body.Bytes(), &receipt))
	require.Equal(t, cmd["revision"], receipt.Data.PreviousRevision)
	prev, _ := strconv.Atoi(receipt.Data.PreviousRevision)
	next, _ := strconv.Atoi(receipt.Data.Revision)
	require.Greater(t, next, prev)
	require.True(t, receipt.Data.Schedulable)
	require.Equal(t, "active", receipt.Data.Status)
	after := detail(1, p)
	require.Equal(t, true, after["schedulable"])
	require.Equal(t, "active", after["status"])
	require.Nil(t, after["codex_auth_error_recovery"])
	for _, k := range []string{"rate_limit_reset_at", "overload_until", "temp_unschedulable_until"} {
		require.NotNil(t, after[k])
	}

	var consumed int
	require.NoError(t, db.QueryRow("SELECT count(*) FROM codex_auth_observation_ids WHERE account_id=1 AND consumed_revision=$1", next).Scan(&consumed))
	require.Equal(t, 2, consumed)
	t.Run("no origin even with identical error text", func(t *testing.T) {
		require.NoError(t, accounts.SetError(t.Context(), 2, "Codex upstream authentication failed (401)"))
		require.Equal(t, "upstream_unauthorized", observe(2, uuid.NewString(), 200))
		rotate(2, "person")
		require.Equal(t, "upstream_accepted", observe(2, uuid.NewString(), 200))
		require.Nil(t, detail(2, p)["codex_auth_error_recovery"])
	})
	t.Run("no first 401 or repeated nonce", func(t *testing.T) {
		close401(3)
		observe(3, failed, 409)
		rotate(3, "person")
		observe(3, uuid.NewString(), 200)
		require.Nil(t, detail(3, p)["codex_auth_error_recovery"])
	})
	t.Run("different user", func(t *testing.T) {
		close401(4)
		observe(4, uuid.NewString(), 200)
		rotate(4, "different")
		observe(4, uuid.NewString(), 200)
		require.Nil(t, detail(4, p)["codex_auth_error_recovery"])
	})
	t.Run("unscoped change followed by a return to the same grant", func(t *testing.T) {
		close401(5)
		observe(5, uuid.NewString(), 200)
		poolExec(t, db, `UPDATE accounts SET credentials=credentials||'{"chatgpt_account_id":"other"}' WHERE id=5;
            UPDATE accounts SET credentials=credentials||'{"chatgpt_account_id":"space"}' WHERE id=5`)
		rotate(5, "person")
		observe(5, uuid.NewString(), 200)
		require.Nil(t, detail(5, p)["codex_auth_error_recovery"])
	})
	prepare := func(id int64) map[string]any {
		t.Helper()
		close401(id)
		observe(id, uuid.NewString(), 200)
		rotate(id, "person")
		observe(id, uuid.NewString(), 200)
		return command(id)
	}
	for i, tc := range []struct{ name, sql string }{
		{"expired success", `UPDATE codex_auth_recoveries SET blocked_at=blocked_at-interval '2 minutes',
            failed_at=failed_at-interval '2 minutes',rotated_at=rotated_at-interval '2 minutes',accepted_at=accepted_at-interval '2 minutes' WHERE account_id=$1`},
		{"new independent error", `UPDATE accounts SET error_message='workspace disabled' WHERE id=$1`},
		{"later operator stop", `UPDATE accounts SET status='inactive' WHERE id=$1`},
		{"missing observation", `DELETE FROM codex_auth_observation_ids WHERE account_id=$1 AND outcome='upstream_unauthorized'`},
		{"expired account", `UPDATE accounts SET expires_at=now()-interval '1 minute' WHERE id=$1`},
		{"background credential update", `UPDATE accounts SET credentials=credentials||'{"access_token":"fixture-other"}' WHERE id=$1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := int64(6 + i)
			c := prepare(id)
			poolExec(t, db, tc.sql, id)
			if i == 0 {
				poolExec(t, db, `UPDATE codex_auth_observation_ids SET observed_at=observed_at-interval '2 minutes' WHERE account_id=$1`, id)
			}
			require.Nil(t, detail(id, p)["codex_auth_error_recovery"])
			poolRequest(t, router, p, "POST", fmt.Sprintf("/%d/recover-codex-auth-error", id), c, 409, nil)
			require.Equal(t, false, detail(id, p)["schedulable"])
		})
	}
	t.Run("latest observation must still be valid", func(t *testing.T) {
		old := prepare(12)
		rejectAfter.Store(302)
		require.Equal(t, "quota_unavailable", observe(12, uuid.NewString(), 200))
		require.Nil(t, detail(12, p)["codex_auth_error_recovery"])
		rejectAfter.Store(429)
		observe(12, uuid.NewString(), 200)
		require.Nil(t, detail(12, p)["codex_auth_error_recovery"])
		rejectAfter.Store(0)
		observe(12, uuid.NewString(), 200)
		require.NotEqual(t, old["revision"], command(12)["revision"])
		poolRequest(t, router, p, "POST", "/12/recover-codex-auth-error", old, 409, nil)
		rejectAfter.Store(401)
		observe(12, uuid.NewString(), 200)
		rejectAfter.Store(0)
		observe(12, uuid.NewString(), 200)
		require.Nil(t, detail(12, p)["codex_auth_error_recovery"])
	})

	t.Run("independent error writes same text", func(t *testing.T) {
		c := prepare(13)
		require.NoError(t, accounts.SetError(t.Context(), 13, "Codex upstream authentication failed (401)"))
		observe(13, uuid.NewString(), 200)
		require.Nil(t, detail(13, p)["codex_auth_error_recovery"])
		poolRequest(t, router, p, "POST", "/13/recover-codex-auth-error", c, 409, nil)
	})
	t.Run("new process requires a new bound observation", func(t *testing.T) {
		c := prepare(14)
		poolExec(t, db, `UPDATE codex_auth_observation_ids SET generation=repeat('a',64) WHERE account_id=14 AND outcome='upstream_accepted'`)
		require.Nil(t, detail(14, p)["codex_auth_error_recovery"])
		poolRequest(t, router, p, "POST", "/14/recover-codex-auth-error", c, 409, nil)
		observe(14, uuid.NewString(), 200)
		require.NotEqual(t, c["revision"], command(14)["revision"])
	})
	t.Run("refresh only is not a replacement", func(t *testing.T) {
		close401(15)
		observe(15, uuid.NewString(), 200)
		var result map[string]any
		poolRequest(t, router, p, "PUT", "/15", gin.H{"credentials": gin.H{"refresh_token": "fixture-refresh"}}, 200, &result)
		rotate(15, "person")
		observe(15, uuid.NewString(), 200)
		require.Nil(t, detail(15, p)["codex_auth_error_recovery"])
	})
	t.Run("model-only edit and new group revision", func(t *testing.T) {
		old := prepare(16)
		principal := poolGrant(t, append(p.Policy.Rules[0].Permissions, "accounts.models.write")...)
		var result map[string]any
		poolRequest(t, router, principal, "PUT", "/16", gin.H{"credentials": gin.H{"model_mapping": gin.H{"fixture": "fixture"}}}, 200, &result)
		require.NotEqual(t, old["revision"], command(16)["revision"])
		poolRequest(t, router, p, "POST", "/16/recover-codex-auth-error", old, 409, nil)
	})

	t.Run("same key ID changed after authentication", func(t *testing.T) {
		c := prepare(17)
		poolExec(t, db, `UPDATE scoped_admin_api_keys SET updated_at=clock_timestamp() WHERE id=$1`, p.KeyID)
		require.Nil(t, detail(17, p)["codex_auth_error_recovery"])
		poolRequest(t, router, p, "POST", "/17/recover-codex-auth-error", c, 409, nil)
		require.NoError(t, db.QueryRow("SELECT updated_at FROM scoped_admin_api_keys WHERE id=$1", p.KeyID).Scan(&p.KeyUpdatedAt))
		require.Nil(t, detail(17, p)["codex_auth_error_recovery"])
		poolRequest(t, router, p, "POST", "/17/recover-codex-auth-error", c, 409, nil)
		require.Equal(t, false, detail(17, p)["schedulable"])
	})
}
