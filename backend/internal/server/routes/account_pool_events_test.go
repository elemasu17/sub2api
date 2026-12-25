//go:build unit

package routes

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/handler"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type poolRouteLogs struct {
	service.UsageLogRepository
	queries   int
	err       error
	oversized bool
}

func (r *poolRouteLogs) ReadPoolEvents(ctx context.Context, ids []int64, _ time.Time) ([]service.AccountPoolEvents, error) {
	out := make([]service.AccountPoolEvents, 0, len(ids))
	for _, id := range ids {
		record, err := new(scopedRouteStatisticsAccounts).GetAccount(ctx, id)
		if err != nil {
			return nil, err
		}
		resource := adminaccess.Account{ID: id, Type: record.Type, Platform: record.Platform, GroupIDs: record.GroupIDs}
		if !service.CanReadPoolEvents(ctx, resource) {
			return nil, service.ErrPoolEventsHidden
		}
		a := service.AccountPoolEvents{AccountID: id, Gap: true, Events: []service.PoolIncident{}}
		if service.CanReadPoolGeneration(ctx, resource) {
			a.Generation = service.CodexPoolGeneration(record)
		}
		if r.oversized {
			a.Events = append(a.Events, service.PoolIncident{ID: strings.Repeat("X", 1<<20)})
		}
		out = append(out, a)
	}
	r.queries++
	return out, r.err
}

func TestPoolEventsRestrictedRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	logs := new(poolRouteLogs)
	accounts := &scopedRouteStatisticsRepo{admin: new(scopedRouteStatisticsAccounts)}
	settings := service.NewSettingService(nil, nil)
	settings.SetScopedAdminKeyRepository(&scopedRouteKeys{})
	usage := service.NewAccountUsageService(accounts, logs, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	h := adminhandler.NewAccountHandler(nil, nil, nil, nil, nil, nil, nil, usage, nil, nil, nil, nil, nil, nil)
	router := gin.New()
	auth := middleware.NewAdminAuthMiddleware(nil, service.NewUserService(&scopedRouteUsers{}, nil, nil, nil), settings, nil)
	RegisterAdminRoutes(router.Group("/api/v1"), &handler.Handlers{Admin: &handler.AdminHandlers{Account: h}}, auth, middleware.AuditLogMiddleware(func(c *gin.Context) { c.Next() }), middleware.StepUpAuthMiddleware(func(c *gin.Context) { c.Next() }), nil, nil)
	const ok = `{"account_ids":[1,1]}`
	run := func(body string, status int, permissions ...string) string {
		t.Helper()
		p := adminaccess.Policy{Rules: []adminaccess.Rule{{GroupIDs: []int64{1}, AccountTypes: []string{"oauth"}, Platforms: []string{"openai"}, Permissions: permissions}}}
		key, _, err := settings.CreateScopedAdminKey(context.Background(), service.ScopedAdminKeyInput{Name: "synthetic", Enabled: true, Policy: p}, 9)
		require.NoError(t, err)
		req := httptest.NewRequest("POST", "/api/v1/admin/accounts/pool-events/batch", strings.NewReader(body))
		req.Header.Set("x-api-key", key)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		require.Equal(t, status, rec.Code, rec.Body.String())
		require.NotContains(t, rec.Body.String(), "PRIVATE_")
		if status != 200 {
			require.NotContains(t, rec.Body.String(), "account_id")
		}
		return rec.Body.String()
	}
	const stats = "accounts.stats.read"
	run(ok, 403, "accounts.read")
	run(ok, 403, "accounts.usage.read")
	for _, body := range []string{"{}", ok + "{}", ok + strings.Repeat(" ", 4096), `{"account_ids":[1,-1]}`, `{"account_ids":[` + strings.Repeat("1,", 100) + "1]}", `{"account_ids":[1],"all":true}`} {
		run(body, 400, stats)
	}
	for _, body := range []string{`{"account_ids":[1,2]}`, `{"account_ids":[1,3]}`, `{"account_ids":[1,4]}`} {
		run(body, 404, stats)
	}
	require.Zero(t, logs.queries)
	limited := run(ok, 200, stats)
	require.Equal(t, 1, strings.Count(limited, `"account_id":1`))
	require.NotContains(t, limited, "credential_generation")
	require.NotContains(t, run(ok, 200, stats, "accounts.read", "accounts.identity.read"), "credential_generation")
	require.Contains(t, run(ok, 200, stats, "accounts.read", "accounts.identity.read", "openai.quota.read"), "credential_generation")
	logs.oversized = true
	run(ok, 422, stats)
	logs.oversized = false
	logs.err = service.ErrPoolMetricsBudget
	run(ok, 422, stats)
	logs.err = errors.New("PRIVATE_FAILURE")
	run(ok, 503, stats)
}
