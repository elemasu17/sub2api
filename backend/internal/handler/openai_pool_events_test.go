//go:build unit

package handler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type poolTestAccounts struct {
	*openAIWSFailoverHandlerAccountRepoStub
}

func (poolTestAccounts) PoolAstraDenied(context.Context, int64) (bool, error) {
	return false, nil
}

type poolTestSink struct {
	service.UsageLogRepository
	rows   []service.PoolSample
	starts int
}

func (s *poolTestSink) Create(context.Context, *service.UsageLog) (bool, error) { return true, nil }
func (s *poolTestSink) BeginPoolAttempt(int64, string, time.Time)               { s.starts++ }
func (s *poolTestSink) EnqueuePoolEvent(row service.PoolSample)                 { s.rows = append(s.rows, row) }

func (s *poolTestSink) PoolEventsEnabled() bool { return true }

type poolTestUpstream struct {
	service.HTTPUpstream
	status int
	data   string
}

func (s poolTestUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	return &http.Response{Request: req, StatusCode: s.status, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(s.data))}, nil
}

func TestPoolEventsNaturalResponses(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const delta = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"PRIVATE_CONTENT\"}\n\n"
	const done = "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"PRIVATE_RESPONSE\",\"status\":\"completed\",\"model\":\"gpt-6-luna\",\"output\":[]}}\n\n"
	for _, tc := range []struct {
		name, data, kind string
		status           int
	}{
		{"downgrade", delta + done, "astra_to_luna", 200},
		{"event_conflict", delta + "event: response.failed\n" + done, "model_hint", 200},
		{"ambiguous_rate", `{"error":{"scope":"account","scope":"model","code":"rate_limit_exceeded"}}`, "unknown_429", 429},
		{"conflict", "data: {\"type\":\"response.created\",\"response\":{\"model\":\"gpt-6-astra\"}}\n\n" + delta + done, "model_hint", 200},
		{"incomplete", delta + strings.ReplaceAll(done, "completed", "incomplete"), "model_hint", 200},
		{"rate", `{"error":{"code":"account_rate_limit_exceeded","message":"PRIVATE_ERROR"}}`, "account_rate", 429},
		{"empty", "", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group := int64(1)
			account := service.Account{ID: 7, Platform: "openai", Type: "oauth", Status: service.StatusActive, Schedulable: true, UpdatedAt: time.Now(), Credentials: map[string]any{"access_token": "PRIVATE_TOKEN", "chatgpt_account_id": "PRIVATE_ACCOUNT", "model_mapping": map[string]any{"gpt-6-astra": "gpt-6-astra"}}}
			repo := poolTestAccounts{&openAIWSFailoverHandlerAccountRepoStub{accounts: []service.Account{account}}}
			if tc.status == 0 {
				repo.accounts = nil
			}
			cfg := &config.Config{RunMode: config.RunModeSimple}
			cfg.Default.RateMultiplier = 1
			billing := service.NewBillingCacheService(nil, nil, nil, nil, nil, nil, cfg, nil)
			t.Cleanup(billing.Stop)
			sink := new(poolTestSink)
			svc := service.NewOpenAIGatewayService(repo, sink, nil, nil, nil, nil, nil, cfg, nil, nil, service.NewBillingService(cfg, nil), service.NewRateLimitService(repo, nil, cfg, nil, nil), billing, poolTestUpstream{status: tc.status, data: tc.data}, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil)
			h := NewOpenAIGatewayHandler(svc, service.NewConcurrencyService(nil), billing, service.NewAPIKeyService(nil, nil, nil, nil, nil, nil, cfg), nil, nil, nil, nil, cfg)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/openai/v1/responses", strings.NewReader(`{"model":"gpt-6-astra","input":"PRIVATE_INPUT","stream":true}`))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Set(string(middleware.ContextKeyAPIKey), &service.APIKey{ID: 3, GroupID: &group, User: &service.User{ID: 5, Status: service.StatusActive}, Group: &service.Group{ID: group, Platform: "openai", Status: service.StatusActive}})
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 5})
			if tc.status == 429 {
				ctx, cancel := context.WithTimeout(c.Request.Context(), 100*time.Millisecond)
				defer cancel()
				c.Request = c.Request.WithContext(ctx)
			}
			h.Responses(c)
			require.NotEmpty(t, sink.rows, rec.Body.String())
			encoded, err := json.Marshal(sink.rows)
			require.NoError(t, err)
			require.NotContains(t, string(encoded), "PRIVATE_")
			last := sink.rows[len(sink.rows)-1]
			require.Zero(t, last.AccountID)
			if tc.status == 0 {
				require.Equal(t, "no_candidate", last.Outcome)
				return
			}
			require.Equal(t, 1, sink.starts, rec.Body.String())
			require.Len(t, sink.rows, 2)
			first := sink.rows[0]
			require.Equal(t, last.EntryID, first.EntryID)
			require.Equal(t, service.CodexPoolGeneration(&account), first.Generation)
			require.Equal(t, tc.kind, first.Kind, "%+v", first)
			if tc.name == "event_conflict" {
				require.False(t, first.Terminal)
				require.True(t, first.Conflict)
				require.Equal(t, "unknown", first.Outcome)
			}
			if tc.name == "downgrade" {
				require.True(t, first.Terminal)
				require.Equal(t, "mismatch", first.Outcome)
				require.NotNil(t, first.FirstTextMS)
				require.Equal(t, "gpt-6-luna", first.Response)
			}
		})
	}
}
