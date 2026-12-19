//go:build unit

package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestScopedAdminCompleteGroupReadCapability(t *testing.T) {
	previous := service.DefaultIdempotencyCoordinator()
	t.Cleanup(func() { service.SetDefaultIdempotencyCoordinator(previous) })
	service.SetDefaultIdempotencyCoordinator(service.NewIdempotencyCoordinator(newMemoryIdempotencyRepoStub(), service.DefaultIdempotencyConfig()))
	p := pausedImportPrincipal()
	p.Policy.Rules = append(p.Policy.Rules, adminaccess.Rule{
		Permissions: []string{"accounts.read", "accounts.identity.read", "accounts.stats.read", "openai.quota.read"},
		Platforms:   []string{"openai"}, AccountTypes: []string{"oauth"}, GroupIDs: []int64{1, 3},
	})
	router := pausedImportRouter(&AccountHandler{cfg: pausedImportConfig()}, &p)
	read := func(strict bool) string {
		t.Helper()
		p.Policy.RequireCompleteGroupRead = strict
		require.NoError(t, adminaccess.ValidatePolicy(p.Policy))
		w := pausedImportCall(t, router, http.MethodGet, "/api/v1/admin/accounts/import/codex-session/capabilities", "", nil)
		require.Equal(t, http.StatusOK, w.Code)
		require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		var reply struct {
			Data codexImportCapabilities `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &reply))
		if strict {
			require.Equal(t, []int64{1, 3}, reply.Data.CompleteGroupReadIDs)
		} else {
			require.NotContains(t, w.Body.String(), "complete_group_read_ids")
		}
		require.NotNil(t, reply.Data.ActiveUnscheduled)
		return reply.Data.ActiveUnscheduled.IdempotencyScope
	}
	legacy := read(false)
	require.NotEmpty(t, legacy)
	require.NotEqual(t, legacy, read(true))
	require.Equal(t, legacy, read(false))
}

func TestScopedAdminStrictGroupReadHTTP(t *testing.T) {
	rule := func(groups []int64, perms ...string) adminaccess.Rule {
		return adminaccess.Rule{Permissions: perms, Platforms: []string{"openai"}, AccountTypes: []string{"oauth"}, GroupIDs: groups}
	}
	p := &adminaccess.Principal{Policy: adminaccess.Policy{Rules: []adminaccess.Rule{
		rule([]int64{2, 14}, "accounts.read", "accounts.identity.read", "accounts.stats.read", "openai.quota.read"),
		rule([]int64{2}, "accounts.refresh"),
	}}}
	a := &service.Account{ID: 1, Name: "private-fixture", Type: "oauth", Platform: "openai", Credentials: map[string]any{"email": "private@example.invalid"}}
	h := &AccountHandler{adminService: &scopedAccountRefreshStub{account: a}}
	r := gin.New()
	r.Use(h.ScopedAdminKeyAccounts)
	const base = "/api/v1/admin/accounts"
	for _, path := range []string{"/:id", "/:id/models"} {
		r.GET(base+path, func(*gin.Context) { t.Fatal("unrestricted read") })
	}
	r.POST(base+"/:id/refresh", func(*gin.Context) { t.Fatal("unrestricted action") })
	call := func(method, path string, status int) string {
		t.Helper()
		require.NoError(t, adminaccess.ValidatePolicy(p.Policy))
		req := httptest.NewRequest(method, base+"/1"+path, nil)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req.WithContext(adminaccess.WithPrincipal(req.Context(), p)))
		require.Equal(t, status, w.Code)
		if status == http.StatusNotFound {
			require.NotContains(t, w.Body.String(), "private")
			require.NotContains(t, w.Body.String(), "group_ids")
		}
		return w.Body.String()
	}
	a.GroupIDs = []int64{2, 99}
	require.Contains(t, call(http.MethodGet, "", 200), `"group_ids":[2]`)
	p.Policy.RequireCompleteGroupRead = true
	for _, ids := range [][]int64{{2, 99}, {99}, nil} {
		a.GroupIDs = ids
		call(http.MethodGet, "", 404)
		call(http.MethodGet, "/models", 404)
		call(http.MethodPost, "/refresh", 404)
	}
	a.GroupIDs = []int64{2, 14}
	detail := call(http.MethodGet, "", 200)
	require.Contains(t, detail, `"group_ids":[2,14]`)
	require.Contains(t, detail, "private@example.invalid")
	a.GroupIDs = []int64{14}
	call(http.MethodGet, "", 200)
	call(http.MethodPost, "/refresh", 404)
}
