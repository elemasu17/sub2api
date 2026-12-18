//go:build unit

package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type poolCountRepo struct {
	*openAIWSFailoverHandlerAccountRepoStub
	reads int
	err   error
}

func (r *poolCountRepo) PoolAstraDenied(context.Context, int64) (bool, error) {
	r.reads++
	return r.err == nil, r.err
}

type poolCountUpstream struct {
	service.HTTPUpstream
	calls int
}

func (u *poolCountUpstream) Do(*http.Request, string, int64, int) (*http.Response, error) {
	u.calls++
	return nil, errors.New("unexpected count send")
}

func TestCodexPoolCountTokenRoutes(t *testing.T) {
	t.Setenv("SUB2API_CODEX_POOL_POLICY_ENABLED", "true")
	for _, path := range []string{"/v1/responses/input_tokens", "/v1/messages/count_tokens"} {
		for _, scenario := range []string{"selection", "before_send", "unavailable", "mapped_to_astra"} {
			t.Run(path+"/"+scenario, func(t *testing.T) {
				group := int64(1)
				source, target := "gpt-6-astra", "gpt-6-luna"
				if scenario == "mapped_to_astra" {
					source, target = target, source
				}
				a := service.Account{ID: 7, Platform: "openai", Type: "oauth", Status: service.StatusActive, Schedulable: true, Concurrency: 1, Credentials: map[string]any{"access_token": "synthetic", "chatgpt_account_id": "synthetic", "model_mapping": map[string]any{source: source, target: target}}}
				if scenario == "selection" {
					a.Extra = map[string]any{service.CodexPoolPolicyKey: map[string]any{"version": 1, "astra_denied": true}}
				}
				repo := &poolCountRepo{openAIWSFailoverHandlerAccountRepoStub: &openAIWSFailoverHandlerAccountRepoStub{accounts: []service.Account{a}}}
				if scenario == "unavailable" {
					repo.err = errors.New("storage down")
				}
				cfg := &config.Config{RunMode: config.RunModeSimple}
				billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
				t.Cleanup(billing.Stop)
				upstream := new(poolCountUpstream)
				channel := service.NewChannelService(&openAIWSUsageHandlerChannelRepoStub{
					channels:       []service.Channel{{ID: 1, Name: "synthetic", Status: service.StatusActive, GroupIDs: []int64{group}, ModelMapping: map[string]map[string]string{"openai": {source: target}}}},
					groupPlatforms: map[int64]string{group: "openai"},
				}, nil, nil, nil, nil)
				svc := service.NewOpenAIGatewayService(repo, nil, nil, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, billing, upstream, &service.DeferredService{}, nil, nil, nil, channel, nil, nil, nil)
				mapping, _ := svc.ResolveChannelMappingAndRestrict(t.Context(), &group, source)
				require.Equal(t, target, mapping.MappedModel)
				h := NewOpenAIGatewayHandler(svc, service.NewConcurrencyService(nil), billing, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"`+source+`","input":"synthetic","messages":[{"role":"user","content":"test"}]}`))
				c.Request.Header.Set("Content-Type", "application/json")
				c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 3, GroupID: &group, User: &service.User{ID: 5, Status: service.StatusActive}, Group: &service.Group{ID: group, Platform: "openai", Status: service.StatusActive, AllowMessagesDispatch: true}})
				c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 5})
				if strings.Contains(path, "messages") {
					h.CountTokens(c)
					require.Equal(t, "error", gjson.Get(rec.Body.String(), "type").String())
				} else {
					h.ResponsesInputTokens(c)
				}
				require.Zero(t, upstream.calls)
				require.NotEmpty(t, gjson.Get(rec.Body.String(), "error.message").String())
				require.NotContains(t, rec.Body.String(), "storage down")
				if scenario == "selection" {
					require.Zero(t, repo.reads)
					require.GreaterOrEqual(t, rec.Code, 400)
					require.NotContains(t, rec.Body.String(), "Model temporarily unavailable")
				} else {
					require.Equal(t, 503, rec.Code, rec.Body.String())
					require.Equal(t, 1, repo.reads, rec.Body.String())
				}
			})
		}
	}
}

func (r *poolCountRepo) ListModelAvailabilityCandidates(context.Context, *int64, []string, bool) ([]service.Account, error) {
	return r.accounts, nil
}
