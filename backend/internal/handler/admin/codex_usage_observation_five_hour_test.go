//go:build unit

package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestCodexUsageObservationIncludesFreshFiveHourWindow(t *testing.T) {
	usedFiveHour := 37.5
	usedWeekly := 12.25
	fiveHourReset := int64(1900000000)
	weeklyReset := int64(1900604800)
	a := &service.Account{
		ID: 17, Platform: "openai", Type: "oauth",
		Credentials: map[string]any{"access_token": "fixture-access", "chatgpt_account_id": "workspace"},
	}
	r := &observationReader{u: &service.OpenAIQuotaUsage{
		AccountID: "workspace",
		RateLimit: &service.OpenAIRateLimit{
			PrimaryWindow: &service.OpenAIRateLimitWindow{
				LimitWindowSeconds: 18000,
				UsedPercent:        &usedFiveHour,
				ResetAt:            fiveHourReset,
			},
			SecondaryWindow: &service.OpenAIRateLimitWindow{
				LimitWindowSeconds: 604800,
				UsedPercent:        &usedWeekly,
				ResetAt:            weeklyReset,
			},
		},
	}}

	response := performCodexUsageObservationFiveHourRequest(t, a, r)
	require.Equal(t, "valid", response.Data.Status)
	require.Equal(t, usedFiveHour, *response.Data.FiveHourUsed)
	require.Equal(t, fiveHourReset, *response.Data.FiveHourReset)
	require.Equal(t, usedWeekly, *response.Data.WeeklyUsed)
	require.Equal(t, weeklyReset, *response.Data.WeeklyReset)
}

func TestCodexUsageObservationLeavesFiveHourUnknownWhenWindowIsMissingOrInvalid(t *testing.T) {
	valid := 41.0
	invalidUsed := 101.0
	for _, tc := range []struct {
		name   string
		window *service.OpenAIRateLimitWindow
	}{
		{name: "missing", window: &service.OpenAIRateLimitWindow{LimitWindowSeconds: 604800}},
		{name: "invalid used percent", window: &service.OpenAIRateLimitWindow{LimitWindowSeconds: 18000, UsedPercent: &invalidUsed, ResetAt: 1900000000}},
		{name: "missing reset", window: &service.OpenAIRateLimitWindow{LimitWindowSeconds: 18000, UsedPercent: &valid}},
		{name: "invalid reset", window: &service.OpenAIRateLimitWindow{LimitWindowSeconds: 18000, UsedPercent: &valid, ResetAt: 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &service.Account{
				ID: 17, Platform: "openai", Type: "oauth",
				Credentials: map[string]any{"access_token": "fixture-access", "chatgpt_account_id": "workspace"},
			}
			r := &observationReader{u: &service.OpenAIQuotaUsage{
				AccountID: "workspace",
				RateLimit: &service.OpenAIRateLimit{PrimaryWindow: tc.window},
			}}
			response := performCodexUsageObservationFiveHourRequest(t, a, r)
			require.Equal(t, "valid", response.Data.Status)
			if tc.name == "missing" || tc.name == "invalid used percent" {
				require.Nil(t, response.Data.FiveHourUsed)
			} else {
				require.Equal(t, valid, *response.Data.FiveHourUsed)
			}
			if tc.name == "missing" || tc.name == "missing reset" || tc.name == "invalid reset" {
				require.Nil(t, response.Data.FiveHourReset)
			} else {
				require.Equal(t, int64(1900000000), *response.Data.FiveHourReset)
			}
		})
	}
}

func TestCodexUsageObservationDoesNotAttributeFiveHourWindowToAnotherWorkspace(t *testing.T) {
	used := 50.0
	a := &service.Account{
		ID: 17, Platform: "openai", Type: "oauth",
		Credentials: map[string]any{"access_token": "fixture-access", "chatgpt_account_id": "workspace"},
	}
	r := &observationReader{u: &service.OpenAIQuotaUsage{
		AccountID: "other-workspace",
		RateLimit: &service.OpenAIRateLimit{PrimaryWindow: &service.OpenAIRateLimitWindow{
			LimitWindowSeconds: 18000, UsedPercent: &used, ResetAt: 1900000000,
		}},
	}}
	response := performCodexUsageObservationFiveHourRequest(t, a, r)
	require.Equal(t, "unknown", response.Data.Status)
	require.Nil(t, response.Data.FiveHourUsed)
	require.Nil(t, response.Data.FiveHourReset)
}

type fiveHourObservationResponse struct {
	Data usageObservation `json:"data"`
}

func performCodexUsageObservationFiveHourRequest(t *testing.T, a *service.Account, r *observationReader) fiveHourObservationResponse {
	t.Helper()
	h := &OpenAIOAuthHandler{adminService: observationAccounts{a: a}, quotaService: r}
	g := gin.New()
	g.GET("/accounts/:id/codex-usage-observation", h.CodexUsageObservation)
	request := httptest.NewRequest("GET", "/accounts/17/codex-usage-observation", nil)
	request.Header.Set("X-Codex-Observation-Id", "965ae17a-1466-463e-81ce-d18627cf9235")
	request.Header.Set("X-Codex-Workspace-Binding", workspaceBinding(request.Header.Get("X-Codex-Observation-Id"), 17, "workspace"))
	w := httptest.NewRecorder()
	g.ServeHTTP(w, request)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))
	require.NotContains(t, w.Body.String(), "fixture-")
	var response fiveHourObservationResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	return response
}
