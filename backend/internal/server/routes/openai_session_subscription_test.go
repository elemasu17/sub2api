//go:build unit

package routes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/handler"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

func TestScopedOpenAISessionSubscriptionRegisteredRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, allowed := range []bool{false, true} {
		t.Run(map[bool]string{false: "denied", true: "authorized"}[allowed], func(t *testing.T) {
			policy := adminaccess.Policy{Rules: []adminaccess.Rule{{GroupIDs: []int64{2}, AccountTypes: []string{"oauth"}, Platforms: []string{"openai"}}}}
			if allowed {
				policy.GlobalPermissions = []string{"openai.oauth.authorize"}
			}
			settings := service.NewSettingService(nil, nil)
			settings.SetScopedAdminKeyRepository(&scopedRouteKeys{})
			key, _, err := settings.CreateScopedAdminKey(context.Background(), service.ScopedAdminKeyInput{Name: "subscription probe", Enabled: true, Policy: policy}, 9)
			require.NoError(t, err)
			users := service.NewUserService(&scopedRouteUsers{}, nil, nil, nil)
			auth := middleware.NewAdminAuthMiddleware(nil, users, settings, nil)
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				require.Equal(t, "Bearer PRIVATE_BEARER", r.Header.Get("Authorization"))
				require.Equal(t, "PRIVATE_WORKSPACE", r.Header.Get("ChatGPT-Account-Id"))
				require.Equal(t, "/backend-api/wham/usage", r.URL.Path)
				_, _ = w.Write([]byte(`{"account_id":"PRIVATE_WORKSPACE","email":"PRIVATE_EMAIL","plan_type":"promax"}`))
			}))
			defer srv.Close()
			target, _ := url.Parse(srv.URL)
			factory := func(string) (*req.Client, error) {
				return req.C().WrapRoundTripFunc(func(rt req.RoundTripper) req.RoundTripFunc {
					return func(r *req.Request) (*req.Response, error) {
						r.URL.Scheme, r.URL.Host = target.Scheme, target.Host
						return rt.RoundTrip(r)
					}
				}), nil
			}
			quota := service.NewOpenAIQuotaService(nil, nil, nil, factory, nil)
			openai := adminhandler.NewOpenAIOAuthHandler(nil, nil, quota, nil)
			router := gin.New()
			group := router.Group("/api/v1/admin", gin.HandlerFunc(auth))
			registerOpenAIOAuthRoutes(group, &handler.Handlers{Admin: &handler.AdminHandlers{OpenAIOAuth: openai}})
			request := httptest.NewRequest("POST", "/api/v1/admin/openai/session-subscription", strings.NewReader(`{"access_token":"PRIVATE_BEARER","chatgpt_account_id":"PRIVATE_WORKSPACE","observation_id":"965ae17a-1466-463e-81ce-d18627cf9235"}`))
			request.Header.Set("x-api-key", key)
			request.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, request)
			require.NotContains(t, w.Body.String(), "PRIVATE_")
			if allowed {
				require.Equal(t, 200, w.Code, w.Body.String())
				require.Contains(t, w.Body.String(), `"plan_type":"promax"`)
				require.Equal(t, 1, calls)
			} else {
				require.Equal(t, 403, w.Code)
				require.Zero(t, calls)
			}
		})
	}
}
