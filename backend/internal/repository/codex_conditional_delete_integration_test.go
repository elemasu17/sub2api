//go:build poolpg

package repository_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/config"
	admin "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// Uses the private socket-only PostgreSQL fixture. No ambient DSN or live key.
func TestCodexConditionalDeletePostgres(t *testing.T) {
	db := poolPostgres(t)
	require.NoError(t, repository.ApplyMigrations(t.Context(), db))
	poolExec(t, db, `
 INSERT INTO groups (id,name,platform) VALUES (2,'in','openai'),(5,'other','openai'),(6,'hidden','openai');
 INSERT INTO accounts (id,name,platform,type,credentials,schedulable)
 SELECT i,'fixture-'||i,'openai','oauth',
 '{"chatgpt_account_id":"workspace","chatgpt_user_id":"user","access_token":"synthetic-only"}',
 false FROM generate_series(1,9) i;
 INSERT INTO account_groups (account_id,group_id) SELECT i,2 FROM generate_series(1,9) i;`)
	client := dbent.NewClient(dbent.Driver(entsql.OpenDB(dialect.Postgres, db)))
	accounts := repository.NewAdminAccountRepository(client, db, nil)
	groups := repository.NewAdminGroupRepository(client, db)
	svc := service.NewAdminService(&config.Config{}, nil, groups, accounts, nil, nil, nil, nil, nil, nil, nil, nil, nil, client, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	h := admin.NewAccountHandler(svc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	r := gin.New()
	r.Use(h.ScopedAdminKeyAccounts)
	const suffix = "/delete-codex-if-closed"
	r.GET(poolPath+"/:id", h.GetByID)
	r.POST(poolPath+"/:id"+suffix, h.DeleteCodexIfClosed)
	r.DELETE(poolPath+"/:id", h.Delete)
	p := poolGrant(t, "accounts.read", "accounts.identity.read", "openai.quota.read", "accounts.delete")
	read := func(t *testing.T, id int) service.CodexDeleteCondition {
		t.Helper()
		var detail struct {
			Condition service.CodexDeleteCondition `json:"codex_delete_precondition"`
			Binding   struct {
				Generation string `json:"generation"`
			} `json:"codex_oauth_binding"`
		}
		poolRequest(t, r, p, "GET", fmt.Sprintf("/%d", id), nil, 200, &detail)
		require.True(t, detail.Condition.Valid(int64(id)))
		require.Equal(t, detail.Binding.Generation, detail.Condition.ExpectedGeneration)
		return detail.Condition
	}
	live := func(t *testing.T, id int) bool {
		t.Helper()
		var ok bool
		require.NoError(t, db.QueryRow("SELECT deleted_at IS NULL FROM accounts WHERE id=$1", id).Scan(&ok))
		return ok
	}
	for i, tc := range []struct{ name, change string }{
		{"rotation", `credentials=jsonb_set(credentials,'{access_token}','"synthetic-rotated"')`},
		{"version", "updated_at=updated_at + interval '1 second'"},
		{"reopened", "schedulable=true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := i + 1
			cmd := read(t, id)
			tx, err := db.Begin()
			require.NoError(t, err)
			defer tx.Rollback()
			var pid int
			require.NoError(t, tx.QueryRow("UPDATE accounts SET "+tc.change+" WHERE id=$1 RETURNING pg_backend_pid()", id).Scan(&pid))
			raw, err := json.Marshal(cmd)
			require.NoError(t, err)
			req := httptest.NewRequestWithContext(adminaccess.WithPrincipal(t.Context(), p), "POST", fmt.Sprintf("%s/%d%s", poolPath, id, suffix), bytes.NewReader(raw))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			done := make(chan struct{})
			go func() { defer close(done); r.ServeHTTP(w, req) }()
			// Wait until the competing transaction actually blocks the deletion.
			require.Eventually(t, func() bool {
				var waiting bool
				err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))", pid).Scan(&waiting)
				return err == nil && waiting
			}, 5*time.Second, 10*time.Millisecond)
			require.NoError(t, tx.Commit())
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("deletion did not resume")
			}
			require.Equal(t, 409, w.Code, w.Body.String())
			require.NotContains(t, w.Body.String(), cmd.ExpectedGeneration)
			require.True(t, live(t, id))
		})
	}
	t.Run("scope and membership", func(t *testing.T) {
		cmd := read(t, 4)
		readonly := poolGrant(t, "accounts.read", "accounts.identity.read", "openai.quota.read")
		var dto gin.H
		poolRequest(t, r, readonly, "GET", "/4", nil, 200, &dto)
		require.NotContains(t, dto, "codex_delete_precondition")
		poolRequest(t, r, readonly, "POST", "/4"+suffix, cmd, 403, nil)
		poolRequest(t, r, nil, "POST", "/4"+suffix, cmd, 403, nil)
		poolRequest(t, r, &adminaccess.Principal{Policy: adminaccess.Policy{FullAccess: true}}, "POST", "/4"+suffix, cmd, 403, nil)
		poolRequest(t, r, poolGrant(t, "accounts.delete"), "POST", "/4"+suffix, cmd, 404, nil)
		poolExec(t, db, "UPDATE account_groups SET group_id=5 WHERE account_id=4")
		poolRequest(t, r, p, "POST", "/4"+suffix, cmd, 409, nil)
		poolExec(t, db, "UPDATE account_groups SET group_id=6 WHERE account_id=4")
		poolRequest(t, r, p, "POST", "/4"+suffix, cmd, 404, nil)
		require.True(t, live(t, 4))
	})
	t.Run("rejected or rolled back", func(t *testing.T) {
		cmd := read(t, 5)
		poolRequest(t, r, p, "POST", "/6"+suffix, cmd, 400, nil)
		poolRequest(t, r, p, "POST", "/5"+suffix, gin.H{"account_id": 5}, 400, nil)
		reopened := cmd
		reopened.ExpectedSchedulable = new(true)
		poolRequest(t, r, p, "POST", "/5"+suffix, reopened, 400, nil)
		stale := cmd
		stale.ExpectedGeneration = read(t, 6).ExpectedGeneration
		poolRequest(t, r, p, "POST", "/5"+suffix, stale, 409, nil)
		poolExec(t, db, `CREATE FUNCTION fail_delete() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'synthetic-commit-failure'; END $$;
 CREATE CONSTRAINT TRIGGER fail_delete AFTER UPDATE ON accounts DEFERRABLE INITIALLY DEFERRED
 FOR EACH ROW WHEN (NEW.id = 5 AND NEW.deleted_at IS NOT NULL) EXECUTE FUNCTION fail_delete();`)
		poolRequest(t, r, p, "POST", "/5"+suffix, cmd, 503, nil)
		require.True(t, live(t, 5))
		require.Equal(t, cmd, read(t, 5))
	})
	t.Run("committed receipt only", func(t *testing.T) {
		cmd := read(t, 6)
		var receipt gin.H
		poolRequest(t, r, p, "POST", "/6"+suffix, cmd, 200, &receipt)
		require.Equal(t, gin.H{"contract_version": float64(1), "account_id": float64(6), "credential_generation": cmd.ExpectedGeneration,
			"previous_revision": cmd.ExpectedRevision, "previous_schedulable": false, "deleted": true}, receipt)
		require.False(t, live(t, 6))
		poolRequest(t, r, p, "POST", "/6"+suffix, cmd, 404, nil)
		var legacy gin.H
		poolRequest(t, r, p, "DELETE", "/7", nil, 200, &legacy)
		require.Equal(t, float64(7), legacy["id"])
		require.NotContains(t, legacy, "deleted")
		require.False(t, live(t, 7))
	})
	t.Run("no cascade", func(t *testing.T) {
		cmd := read(t, 8)
		poolExec(t, db, "UPDATE accounts SET parent_account_id=8, quota_dimension='spark' WHERE id=9")
		poolRequest(t, r, p, "POST", "/8"+suffix, cmd, 403, nil)
		require.True(t, live(t, 8))
		require.True(t, live(t, 9))
	})
}
