//go:build unit

package routes

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type compositeCaptureAccounts struct{ compatibleImagesAccounts }

func (compositeCaptureAccounts) PoolAstraDenied(context.Context, int64) (bool, error) {
	return false, nil
}

type compositeCaptureSink struct {
	compatibleImagesUsage
	rows []service.PoolSample
}

func (*compositeCaptureSink) PoolEventsEnabled() bool                   { return true }
func (*compositeCaptureSink) BeginPoolAttempt(int64, string, time.Time) {}
func (s *compositeCaptureSink) EnqueuePoolEvent(row service.PoolSample) {
	s.rows = append(s.rows, row)
}

type compositeCaptureUpstream struct {
	service.HTTPUpstream
}

func (compositeCaptureUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	const sse = "data: " + `{"type":"response.output_text.delta","delta":"ok"}` + "\n\ndata: " + `{"type":"response.completed","response":{"id":"resp_fixture","status":"completed","model":"gpt-6-luna","output":[]}}` + "\n\n"
	return &http.Response{Request: req, StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sse))}, nil
}

func TestPoolEventExplicitCompositeRoute(t *testing.T) {
	const astra = "gpt-6-astra"
	for _, tc := range []struct{ public, requested, kind string }{
		{"private-business-alias", "", "model_hint"},
		{"gpt-6-luna", "gpt-6-luna", "model_hint"},
		{"gpt-6", "gpt-6", "astra_to_luna"},
	} {
		t.Run(tc.public, func(t *testing.T) {
			groupID := int64(101)
			group := &service.Group{ID: groupID, Platform: service.PlatformComposite, Status: service.StatusActive, RateMultiplier: 1}
			account := service.Account{ID: 7, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive, Schedulable: true, UpdatedAt: time.Now(),
				Credentials: map[string]any{"access_token": "synthetic", "chatgpt_account_id": "fixture", "model_mapping": map[string]any{astra: astra}}}
			cfg := &config.Config{RunMode: config.RunModeSimple}
			cfg.Default.RateMultiplier = 1
			billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billing.Stop)
			sink := new(compositeCaptureSink)
			repo := compositeCaptureAccounts{compatibleImagesAccounts{accounts: []service.Account{account}}}
			svc := service.NewOpenAIGatewayService(repo, sink, nil, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, billing, compositeCaptureUpstream{}, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
			h := handler.NewOpenAIGatewayHandler(svc, service.NewConcurrencyService(nil), billing, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
			resolver := service.NewCompositeRouteResolver(compositeRouteRepoStub{routes: []service.CompositeModelRoute{{ID: 1, GroupID: groupID, PublicModel: tc.public, MatchType: service.CompositeRouteMatchExact, TargetPlatform: service.PlatformOpenAI, UpstreamModel: astra, Endpoint: service.CompositeRouteEndpointResponses, Enabled: true}}})
			router := gin.New()
			router.Use(func(c *gin.Context) {
				c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 3, GroupID: &groupID, Group: group, User: &service.User{ID: 5, Status: service.StatusActive}})
				c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 5})
			}, compositeTargetPlatformMiddleware(resolver))
			router.POST("/v1/responses", func(c *gin.Context) {
				dispatchOpenAICompatibleGateway(c, h.Responses, func(*gin.Context) { t.Fatal("expected OpenAI dispatch") })
			})
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(fmt.Sprintf(`{"model":%q,"input":"sample","stream":true}`, tc.public)))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			require.Equal(t, 200, rec.Code, rec.Body.String())
			require.Len(t, sink.rows, 2)
			attempt := sink.rows[0]
			require.Equal(t, tc.kind, attempt.Kind)
			require.Equal(t, tc.requested, attempt.Requested)
			require.Equal(t, tc.requested, sink.rows[1].Requested)
			require.Equal(t, astra, attempt.Mapped)
			require.Equal(t, astra, attempt.Sent)
			require.Equal(t, "gpt-6-luna", attempt.Response)
		})
	}
}
