//go:build unit

package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/imroc/req/v3"
	"github.com/stretchr/testify/require"
)

func TestSessionSubscriptionUsesSuppliedBearerWithoutAccountOrRefresh(t *testing.T) {
	for _, tc := range []struct {
		name, body   string
		status, code int
	}{
		{"pro100", `{"account_id":"fixture-workspace","plan_type":"prolite"}`, 200, 0},
		{"pro500", `{"account_id":"fixture-workspace","plan_type":"promax"}`, 200, 0},
		{"denied", `PRIVATE_UPSTREAM_BODY`, 401, 401},
		{"limited", `PRIVATE_UPSTREAM_BODY`, 429, 429},
		{"unavailable", `PRIVATE_UPSTREAM_BODY`, 503, 502},
		{"invalid JSON", `PRIVATE_UPSTREAM_BODY`, 200, 502},
		{"oversized", strings.Repeat(" ", 1024*1024+1), 200, 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				require.Equal(t, "GET", r.Method)
				require.Equal(t, "/backend-api/wham/usage", r.URL.Path)
				require.Equal(t, "Bearer PRIVATE_BEARER", r.Header.Get("Authorization"))
				require.Equal(t, "fixture-workspace", r.Header.Get("ChatGPT-Account-Id"))
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			// All account/token dependencies are nil: this read must never use them.
			s := NewOpenAIQuotaService(nil, nil, nil, newQuotaRedirectingFactory(srv), nil)
			u, err := s.QuerySessionUsage(scopedOAuthContext("fixture-key", "openai.oauth.authorize"), "PRIVATE_BEARER", "fixture-workspace")
			require.Equal(t, 1, calls)
			require.Zero(t, s.usageSamples.ItemCount())
			if tc.code == 0 {
				require.NoError(t, err)
				require.Equal(t, "fixture-workspace", u.AccountID)
				require.NotEmpty(t, u.PlanType)
			} else {
				require.Nil(t, u)
				require.Equal(t, tc.code, infraerrors.Code(err))
				require.NotContains(t, err.Error(), "PRIVATE_")
			}
		})
	}
}

func TestSessionSubscriptionRejectsUnauthorizedOrInvalidInputBeforeNetwork(t *testing.T) {
	for _, tc := range []struct {
		permission, token, workspace string
		code                         int
	}{
		{"accounts.read", "fixture-bearer", "workspace", 403},
		{"openai.oauth.authorize", "", "workspace", 400},
		{"openai.oauth.authorize", "fixture-bearer\r\nInjected: x", "workspace", 400},
		{"openai.oauth.authorize", "fixture-bearer", "wrong\nworkspace", 400},
		{"openai.oauth.authorize", strings.Repeat("a", 32769), "workspace", 400},
	} {
		s := NewOpenAIQuotaService(nil, nil, nil, func(string) (*req.Client, error) {
			t.Fatal("invalid/unauthorized input reached transport")
			return nil, nil
		}, nil)
		_, err := s.QuerySessionUsage(scopedOAuthContext("fixture-key", tc.permission), tc.token, tc.workspace)
		require.Equal(t, tc.code, infraerrors.Code(err))
	}
}

func TestSessionSubscriptionSanitizesTransportErrorsAndDoesNotFollowRedirect(t *testing.T) {
	s := NewOpenAIQuotaService(nil, nil, nil, func(string) (*req.Client, error) { return nil, errors.New("PRIVATE_BEARER") }, nil)
	_, err := s.QuerySessionUsage(context.Background(), "fixture-bearer", "workspace")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "PRIVATE_BEARER")
	redirectCalls := 0
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirectCalls++ }))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, http.StatusFound) }))
	defer srv.Close()
	s = NewOpenAIQuotaService(nil, nil, nil, newQuotaRedirectingFactory(srv), nil)
	_, err = s.QuerySessionUsage(context.Background(), "fixture-bearer", "workspace")
	require.Error(t, err)
	require.Zero(t, redirectCalls)
	_, err = s.QuerySessionUsage(adminaccess.WithPrincipal(context.Background(), &adminaccess.Principal{Policy: adminaccess.Policy{FullAccess: true}}), "fixture-bearer", "workspace")
	require.Equal(t, 403, infraerrors.Code(err))
}

func TestKnownOpenAIPlanKeepsIndividualProAndTeamDistinct(t *testing.T) {
	for raw, expected := range map[string]string{"prolite": "prolite", "pro": "pro", " ProMax ": "promax", "chatgptpro": "pro", "self_serve_business_prolite": "self_serve_business_prolite", "pro_500": "", "new-plan": ""} {
		require.Equal(t, expected, KnownOpenAIPlan(raw))
	}
}
