package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/stretchr/testify/require"
)

func recoveryFixture() *Account {
	return &Account{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeOAuth, GroupIDs: []int64{2, 12}, Status: StatusError,
		Credentials: map[string]any{"chatgpt_user_id": "person", "chatgpt_account_id": "space", "access_token": "fixture"}}
}
func TestCodexAuthRecoveryScope(t *testing.T) {
	a := recoveryFixture()
	p := &adminaccess.Principal{KeyID: "test", CreatorID: 1, KeyUpdatedAt: time.Now(), Policy: adminaccess.Policy{Rules: []adminaccess.Rule{{Platforms: []string{"openai"}, AccountTypes: []string{"oauth"}, GroupIDs: []int64{2, 12},
		Permissions: []string{codexRecoveryPermission, "accounts.read", "accounts.status", "openai.quota.read", "accounts.identity.read", "accounts.credentials"}}}}}
	ctx := adminaccess.WithPrincipal(t.Context(), p)
	require.NoError(t, adminaccess.ValidatePolicy(p.Policy))
	path := "/api/v1/admin/accounts/:id/recover-codex-auth-error"
	require.True(t, adminaccess.RouteAllowed(p.Policy, "POST", path))
	require.False(t, adminaccess.RouteAllowed(p.Policy, "GET", path))
	require.False(t, adminaccess.RouteAllowed(p.Policy, "POST", "/api/v1/admin/accounts/:id/clear-error"))
	scope := recoveryScope(ctx, a)
	require.NotEmpty(t, scope)
	require.Empty(t, recoveryScope(context.Background(), a))
	for i, v := range p.Policy.Rules[0].Permissions {
		p.Policy.Rules[0].Permissions[i] = "accounts.recover"
		require.Empty(t, recoveryScope(ctx, a), v)
		p.Policy.Rules[0].Permissions[i] = v
	}
	p.Policy.FullAccess = true
	require.Empty(t, recoveryScope(ctx, a))
	p.Policy.FullAccess = false
	p.CreatorID++
	require.NotEqual(t, scope, recoveryScope(ctx, a))
	p.CreatorID--
	for _, change := range []func(*Account){
		func(a *Account) { a.Status = "inactive" }, func(a *Account) { a.Schedulable = true },
		func(a *Account) { a.Platform = "other" }, func(a *Account) { a.Type = "apikey" },
		func(a *Account) { a.GroupIDs = []int64{2, 77} }, func(a *Account) { a.GroupIDs = nil },
		func(a *Account) { delete(a.Credentials, "chatgpt_user_id") }, func(a *Account) { a.Credentials["chatgpt_account_id"] = " " },
	} {
		b := recoveryFixture()
		change(b)
		require.Empty(t, recoveryScope(ctx, b))
	}
}
func TestCodexAuthRecoveryOrigin(t *testing.T) {
	a := recoveryFixture()
	newResp := func() *http.Response {
		r := httptest.NewRequest("POST", "https://chatgpt.com/backend-api/codex/responses", nil)
		r.Header.Set("Authorization", "Bearer fixture")
		r.Header.Set("ChatGPT-Account-Id", "space")
		return &http.Response{StatusCode: 401, Request: r}
	}
	require.Equal(t, CodexPoolGeneration(a), withCodexHTTP401(t.Context(), a, newResp()).Value(codexHTTP401Key{}))
	for _, change := range []func(*http.Response){
		func(r *http.Response) { r.StatusCode = 403 }, func(r *http.Response) { r.Request = nil },
		func(r *http.Response) { r.Request.URL.Host = "invalid.example" },
		func(r *http.Response) { r.Request.Header.Add("Authorization", "Bearer duplicate") },
		func(r *http.Response) { r.Request.Header.Set("Authorization", "Bearer different") },
		func(r *http.Response) { r.Request.Header.Set("ChatGPT-Account-Id", "other") },
	} {
		r := newResp()
		change(r)
		require.Nil(t, withCodexHTTP401(t.Context(), a, r).Value(codexHTTP401Key{}))
	}
}
func TestCodexAuthRecoveryWHAM(t *testing.T) {
	a := recoveryFixture()
	valid := func() *OpenAIQuotaUsage {
		return &OpenAIQuotaUsage{AccountID: "space", UserID: "person", PlanType: "plus", RateLimit: &OpenAIRateLimit{
			Allowed: true, PrimaryWindow: &OpenAIRateLimitWindow{LimitWindowSeconds: 18000, UsedPercent: new(float64)}, SecondaryWindow: &OpenAIRateLimitWindow{LimitWindowSeconds: 604800, UsedPercent: new(float64)}}}
	}
	require.True(t, acceptedCodexUsage(a, valid()))
	for _, change := range []func(*OpenAIQuotaUsage){
		func(u *OpenAIQuotaUsage) { u.UserID = "another" }, func(u *OpenAIQuotaUsage) { u.UserID = "" }, func(u *OpenAIQuotaUsage) { u.AccountID = "another" },
		func(u *OpenAIQuotaUsage) { u.PlanType = "free" }, func(u *OpenAIQuotaUsage) { u.RateLimit = nil },
		func(u *OpenAIQuotaUsage) { u.RateLimit.Allowed = false }, func(u *OpenAIQuotaUsage) { u.RateLimit.LimitReached = true },
		func(u *OpenAIQuotaUsage) { u.RateLimit.SecondaryWindow = nil }, func(u *OpenAIQuotaUsage) { u.RateLimit.PrimaryWindow.UsedPercent = nil },
		func(u *OpenAIQuotaUsage) { *u.RateLimit.PrimaryWindow.UsedPercent = 100 }, func(u *OpenAIQuotaUsage) { *u.RateLimit.SecondaryWindow.UsedPercent = 100 },
	} {
		u := valid()
		change(u)
		require.False(t, acceptedCodexUsage(a, u))
	}
}
