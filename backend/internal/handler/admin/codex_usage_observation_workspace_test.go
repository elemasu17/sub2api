//go:build unit

package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// AIBJ 2026-12-28: a bound 402 rejection of the workspace is reported only to callers that opt in.
func TestCodexUsageObservationWorkspaceFailure(t *testing.T) {
	for _, tc := range []struct {
		name, kind, header, reason string
	}{
		{"payment required, opted in", "payment_required", "1", "upstream_payment_required"},
		{"deactivated workspace, opted in", "workspace_deactivated", "1", "workspace_deactivated"},
		{"payment required, legacy caller", "payment_required", "", "quota_unavailable"},
		{"deactivated workspace, legacy caller", "workspace_deactivated", "", "quota_unavailable"},
		{"unknown marker", "other", "1", "quota_unavailable"},
		{"no marker", "", "1", "quota_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &service.Account{ID: 17, Platform: "openai", Type: "oauth", Credentials: map[string]any{"access_token": "fixture-old", "refresh_token": "fixture-refresh", "chatgpt_account_id": "workspace"}, Extra: map[string]any{}}
			failure := infraerrors.New(http.StatusBadGateway, "OPENAI_QUOTA_UPSTREAM_ERROR", "PRIVATE_DETAIL")
			if tc.kind != "" {
				failure = failure.WithMetadata(map[string]string{service.QuotaWorkspaceFailureKey: tc.kind})
			}
			r := &observationReader{err: failure}
			h := &OpenAIOAuthHandler{adminService: observationAccounts{a: a}, quotaService: r}
			g := gin.New()
			g.GET("/accounts/:id/codex-usage-observation", h.CodexUsageObservation)
			request := httptest.NewRequest("GET", "/accounts/17/codex-usage-observation", nil)
			request.Header.Set("X-Codex-Observation-Id", "965ae17a-1466-463e-81ce-d18627cf9235")
			request.Header.Set("X-Codex-Workspace-Binding", workspaceBinding(request.Header.Get("X-Codex-Observation-Id"), 17, "workspace"))
			if tc.header != "" {
				request.Header.Set("X-Codex-Workspace-Failure", tc.header)
			}
			w := httptest.NewRecorder()
			g.ServeHTTP(w, request)
			require.Equal(t, http.StatusOK, w.Code)
			require.NotContains(t, w.Body.String(), "PRIVATE_DETAIL")
			var response struct {
				Data usageObservation `json:"data"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
			require.Equal(t, "unknown", response.Data.Status)
			require.Equal(t, tc.reason, response.Data.Reason)
			require.Nil(t, response.Data.Plan)
		})
	}
}
