//go:build unit

package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type observationAccounts struct {
	service.AdminService
	a *service.Account
}

func (s observationAccounts) GetAccount(context.Context, int64) (*service.Account, error) {
	return s.a, nil
}
func (s observationAccounts) UpdateAccountExtra(_ context.Context, _ int64, values map[string]any) error {
	for k, v := range values {
		s.a.Extra[k] = v
	}
	return nil
}

type observationReader struct {
	openAIQuotaService
	calls   int
	u       *service.OpenAIQuotaUsage
	err     error
	history *time.Time
	onRead  func()
}

func (s *observationReader) QueryUsageWindow(context.Context, *service.Account) (*service.OpenAIQuotaUsage, error) {
	s.calls++
	if s.onRead != nil {
		s.onRead()
	}
	return s.u, s.err
}
func (s *observationReader) LastQuotaSample(*service.Account) *time.Time { return s.history }

func TestCodexUsageObservationEvidence(t *testing.T) {
	for _, tc := range []struct {
		name           string
		bound          bool
		code           int
		workspace      string
		rotate         bool
		status, reason string
		calls          int
	}{
		{"standard OAuth", true, 200, "workspace", false, "valid", "upstream_accepted", 1},
		{"mismatched workspace", true, 200, "other", false, "unknown", "workspace_unconfirmed", 1},
		{"upstream denied current credential", true, 401, "", false, "invalid", "upstream_unauthorized", 1},
		{"quota forbidden", true, 403, "", false, "unknown", "quota_unavailable", 1},
		{"rate limited", true, 429, "", false, "unknown", "quota_unavailable", 1},
		{"newer credential", true, 401, "", true, "unknown", "credential_changed", 1},
		{"unbound workspace", false, 200, "workspace", false, "unknown", "workspace_unconfirmed", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &service.Account{ID: 17, Platform: "openai", Type: "oauth", Credentials: map[string]any{"access_token": "fixture-old", "refresh_token": "fixture-refresh", "chatgpt_account_id": "workspace"}, Extra: map[string]any{}}
			at := time.Now().UTC().Truncate(time.Second).Add(-4 * time.Minute)
			percent := float64(0)
			r := &observationReader{history: &at, u: &service.OpenAIQuotaUsage{AccountID: tc.workspace, PlanType: "free", RateLimit: &service.OpenAIRateLimit{SecondaryWindow: &service.OpenAIRateLimitWindow{LimitWindowSeconds: 604800, UsedPercent: &percent, ResetAt: 2900000000}}}}
			if tc.code != 200 {
				r.err = infraerrors.New(tc.code, "OPENAI_QUOTA_UPSTREAM_ERROR", "PRIVATE_DETAIL")
			}
			if tc.rotate {
				r.onRead = func() { a.Credentials["refresh_token"] = "fixture-rotated" }
			}
			h := &OpenAIOAuthHandler{adminService: observationAccounts{a: a}, quotaService: r}
			g := gin.New()
			g.GET("/accounts/:id/codex-usage-observation", h.CodexUsageObservation)
			request := httptest.NewRequest("GET", "/accounts/17/codex-usage-observation", nil)
			request.Header.Set("X-Codex-Observation-Id", "965ae17a-1466-463e-81ce-d18627cf9235")
			if tc.bound {
				request.Header.Set("X-Codex-Workspace-Binding", workspaceBinding(request.Header.Get("X-Codex-Observation-Id"), 17, "workspace"))
			}
			w := httptest.NewRecorder()
			g.ServeHTTP(w, request)
			require.Equal(t, http.StatusOK, w.Code)
			require.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))
			require.NotContains(t, w.Body.String(), "fixture-")
			require.NotContains(t, w.Body.String(), "PRIVATE_DETAIL")
			var response struct {
				Data usageObservation `json:"data"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
			require.Equal(t, tc.status, response.Data.Status)
			require.Equal(t, tc.reason, response.Data.Reason)
			require.Equal(t, tc.calls, r.calls)
			if tc.status == "valid" {
				require.Equal(t, "free", *response.Data.Plan)
				require.Zero(t, *response.Data.WeeklyUsed)
			} else {
				require.Nil(t, response.Data.Plan)
				require.Nil(t, response.Data.WeeklyUsed)
			}
			if tc.bound {
				require.NotNil(t, response.Data.LastSampleAt)
				require.True(t, response.Data.LastSampleAt.Equal(at))
			}
		})
	}
}

func TestCodexUsageObservationProPlans(t *testing.T) {
	for raw, expected := range map[string]string{"prolite": "prolite", "pro": "pro", "promax": "promax", "chatgptpro": "pro", "self_serve_business_prolite": "self_serve_business_prolite"} {
		t.Run(raw, func(t *testing.T) {
			a := &service.Account{ID: 17, Platform: "openai", Type: "oauth", Credentials: map[string]any{"access_token": "fixture-access", "chatgpt_account_id": "workspace"}}
			r := &observationReader{u: &service.OpenAIQuotaUsage{AccountID: "workspace", PlanType: raw}}
			h := &OpenAIOAuthHandler{adminService: observationAccounts{a: a}, quotaService: r}
			g := gin.New()
			g.GET("/accounts/:id/codex-usage-observation", h.CodexUsageObservation)
			request := httptest.NewRequest("GET", "/accounts/17/codex-usage-observation", nil)
			request.Header.Set("X-Codex-Observation-Id", "965ae17a-1466-463e-81ce-d18627cf9235")
			request.Header.Set("X-Codex-Workspace-Binding", workspaceBinding(request.Header.Get("X-Codex-Observation-Id"), 17, "workspace"))
			w := httptest.NewRecorder()
			g.ServeHTTP(w, request)
			require.Equal(t, 200, w.Code)
			var response struct {
				Data usageObservation `json:"data"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
			require.Equal(t, "valid", response.Data.Status)
			require.Equal(t, expected, *response.Data.Plan)
		})
	}
}
