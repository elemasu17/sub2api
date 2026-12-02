package admin

import (
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
)

func TestScopedOAuthBindingRotates(t *testing.T) {
	a := &service.Account{ID: 991, Platform: "openai", Type: "oauth", Credentials: map[string]any{"access_token": "fixture", "refresh_token": "refresh", "chatgpt_account_id": "workspace", "chatgpt_user_id": "user"}}
	binding := scopedOAuthBinding(a)
	require.Equal(t, "workspace", binding["workspace_id"])
	require.Equal(t, "user", binding["user_id"])
	require.Len(t, binding["generation"], 64)
	require.Equal(t, binding, scopedOAuthBinding(a))
	a.Credentials["access_token"] = "rotated"
	require.NotEqual(t, binding["generation"], scopedOAuthBinding(a)["generation"])
	delete(a.Credentials, "chatgpt_account_id")
	require.Nil(t, scopedOAuthBinding(a))
}

func TestScopedOAuthBindingIsDetailOnly(t *testing.T) {
	a := &service.Account{ID: 991, Platform: "openai", Type: "oauth", Credentials: map[string]any{"access_token": "fixture", "refresh_token": "refresh", "chatgpt_account_id": "workspace", "chatgpt_user_id": "user"}}
	p := adminaccess.Policy{Rules: []adminaccess.Rule{{Permissions: []string{"accounts.read", "accounts.identity.read", "openai.quota.read"}, AllGroups: true, IncludeUngrouped: true, AccountTypes: []string{"oauth"}, Platforms: []string{"openai"}}}}
	require.NotContains(t, scopedAdminAccountDTO(a, p), "codex_oauth_binding")
	require.Contains(t, scopedAdminAccountDTO(a, p, true), "codex_oauth_binding")
}
