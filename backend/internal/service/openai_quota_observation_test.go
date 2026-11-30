//go:build unit

package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/stretchr/testify/require"
)

func TestBoundQuotaObservationUsesOnlySelectedBearer(t *testing.T) {
	const workspace, bearer = "fixture-workspace", "fixture-access"
	tests := []struct {
		name                string
		cached              string
		status, calls, code int
	}{
		{"accepted", bearer, 200, 1, 0},
		{"expired", bearer, 401, 1, 401},
		{"rate limited", bearer, 429, 1, 429},
		{"temporarily unavailable", bearer, 503, 1, 502},
		{"routing credential changed", "other-fixture", 401, 0, 409},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := &Account{ID: 17, Platform: PlatformOpenAI, Type: AccountTypeOAuth, Credentials: map[string]any{"chatgpt_account_id": workspace, "access_token": bearer}}
			repo := &stubQuotaAccountRepo{accounts: map[int64]*Account{a.ID: a}}
			cache := &stubQuotaTokenCache{tokens: map[string]string{OpenAITokenCacheKey(a): tc.cached}}
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				require.Equal(t, "GET", r.Method)
				require.Equal(t, "/backend-api/wham/usage", r.URL.Path)
				require.Equal(t, "Bearer "+bearer, r.Header.Get("Authorization"))
				require.Equal(t, workspace, r.Header.Get("ChatGPT-Account-Id"))
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(`{"account_id":"fixture-workspace","plan_type":"free","rate_limit":{"primary_window":null,"secondary_window":{"limit_window_seconds":604800,"used_percent":0}}}`))
			}))
			defer srv.Close()
			s := NewOpenAIQuotaService(repo, nil, NewOpenAITokenProvider(repo, cache, nil), newQuotaRedirectingFactory(srv), nil)
			u, err := s.QueryUsageWindow(context.Background(), a)
			require.EqualValues(t, tc.calls, calls.Load())
			if tc.code != 0 {
				require.Error(t, err)
				require.Equal(t, tc.code, infraerrors.Code(err))
				require.Nil(t, u)
			} else {
				require.NoError(t, err)
				require.Equal(t, workspace, u.AccountID)
				require.NotNil(t, u.RateLimit.SecondaryWindow.UsedPercent)
				require.Zero(t, *u.RateLimit.SecondaryWindow.UsedPercent)
			}
			require.Zero(t, repo.extraUpdateCalls)
		})
	}
}
