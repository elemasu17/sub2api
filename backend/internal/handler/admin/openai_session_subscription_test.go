//go:build unit

package admin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type sessionSubscriptionReaderStub struct {
	openAIQuotaService
	calls int
	usage *service.OpenAIQuotaUsage
	err   error
}

func (s *sessionSubscriptionReaderStub) QuerySessionUsage(_ context.Context, token, workspace string) (*service.OpenAIQuotaUsage, error) {
	s.calls++
	return s.usage, s.err
}

func TestSessionSubscriptionObservationBindsPlanToWorkspace(t *testing.T) {
	const nonce = "965ae17a-1466-463e-81ce-d18627cf9235"
	for _, tc := range []struct {
		name, workspace, plan, status, reason, wantPlan string
		code                                            int
	}{
		{"pro100", "PRIVATE_WORKSPACE", "prolite", "valid", "upstream_accepted", "prolite", 0},
		{"pro200", "PRIVATE_WORKSPACE", "chatgptpro", "valid", "upstream_accepted", "pro", 0},
		{"pro500", "PRIVATE_WORKSPACE", "promax", "valid", "upstream_accepted", "promax", 0},
		{"team5x", "PRIVATE_WORKSPACE", "self_serve_business_prolite", "valid", "upstream_accepted", "self_serve_business_prolite", 0},
		{"unknown plan", "PRIVATE_WORKSPACE", "PRIVATE_NEW_PLAN", "valid", "upstream_accepted", "", 0},
		{"other workspace", "OTHER_WORKSPACE", "promax", "unknown", "workspace_unconfirmed", "", 0},
		{"missing workspace", "", "promax", "unknown", "workspace_unconfirmed", "", 0},
		{"unauthorized", "", "", "invalid", "upstream_unauthorized", "", 401},
		{"forbidden", "", "", "unknown", "quota_unavailable", "", 403},
		{"rate limited", "", "", "unknown", "quota_unavailable", "", 429},
		{"unavailable", "", "", "unknown", "quota_unavailable", "", 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &sessionSubscriptionReaderStub{usage: &service.OpenAIQuotaUsage{AccountID: tc.workspace, PlanType: tc.plan, Email: "PRIVATE_EMAIL", UserID: "PRIVATE_USER"}}
			if tc.code != 0 {
				r.err = infraerrors.New(tc.code, "OPENAI_QUOTA_UPSTREAM_ERROR", "PRIVATE_ERROR")
			}
			h := &OpenAIOAuthHandler{quotaService: r}
			g := gin.New()
			g.POST("/session-subscription", h.SessionSubscription)
			request := httptest.NewRequest("POST", "/session-subscription", strings.NewReader(`{"access_token":"PRIVATE_BEARER","chatgpt_account_id":"PRIVATE_WORKSPACE","observation_id":"`+nonce+`"}`))
			w := httptest.NewRecorder()
			g.ServeHTTP(w, request)
			require.Equal(t, 200, w.Code)
			require.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))
			require.NotContains(t, w.Body.String(), "PRIVATE_")
			var response struct {
				Data sessionSubscriptionObservation `json:"data"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
			require.Equal(t, nonce, response.Data.ObservationID)
			bound := sha256.Sum256([]byte(nonce + "\nPRIVATE_WORKSPACE"))
			require.Equal(t, hex.EncodeToString(bound[:]), response.Data.WorkspaceBinding)
			require.Equal(t, tc.status, response.Data.Status)
			require.Equal(t, tc.reason, response.Data.Reason)
			if tc.wantPlan == "" {
				require.Nil(t, response.Data.Plan)
			} else {
				require.Equal(t, tc.wantPlan, *response.Data.Plan)
			}
			require.Equal(t, 1, r.calls)
		})
	}
}

func TestSessionSubscriptionRejectsExtraSecretsAndWrongPermission(t *testing.T) {
	const body = `{"access_token":"PRIVATE_BEARER","chatgpt_account_id":"PRIVATE_WORKSPACE","observation_id":"965ae17a-1466-463e-81ce-d18627cf9235"}`
	for _, tc := range []struct {
		body   string
		denied bool
		code   int
	}{
		{body, true, 403},
		{strings.TrimSuffix(body, "}") + `,"refresh_token":"PRIVATE_REFRESH"}`, false, 400},
		{strings.TrimSuffix(body, "}") + `,"proxy_id":1}`, false, 400},
		{body + `{}`, false, 400},
		{strings.Replace(body, "965ae17a-1466-463e-81ce-d18627cf9235", "bad-nonce", 1), false, 400},
		{strings.Replace(body, "PRIVATE_BEARER", strings.Repeat("A", 65536), 1), false, 400},
	} {
		r := &sessionSubscriptionReaderStub{}
		h := &OpenAIOAuthHandler{quotaService: r}
		g := gin.New()
		g.POST("/session-subscription", h.SessionSubscription)
		request := httptest.NewRequest("POST", "/session-subscription", strings.NewReader(tc.body))
		if tc.denied {
			request = request.WithContext(adminaccess.WithPrincipal(request.Context(), &adminaccess.Principal{KeyID: "fixture-key", Policy: adminaccess.Policy{GlobalPermissions: []string{"openai.tokens.refresh"}}}))
		}
		w := httptest.NewRecorder()
		g.ServeHTTP(w, request)
		require.Equal(t, tc.code, w.Code)
		require.NotContains(t, w.Body.String(), "PRIVATE_")
		require.Zero(t, r.calls)
	}
}
