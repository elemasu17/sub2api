//go:build unit

package adminaccess

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func completeReadPolicy() Policy {
	return Policy{RequireCompleteGroupRead: true, Rules: []Rule{
		{Permissions: []string{"accounts.read"}, GroupIDs: []int64{1, 2, 3}, Platforms: []string{"openai"}, AccountTypes: []string{"oauth"}},
		{Permissions: []string{"accounts.status", "accounts.groups", "accounts.credentials", "accounts.stats.read", "accounts.identity.read", "openai.quota.read"}, GroupIDs: []int64{1, 3}, Platforms: []string{"openai"}, AccountTypes: []string{"oauth"}},
	}}
}

func TestCompleteGroupReadValidation(t *testing.T) {
	p := completeReadPolicy()
	require.NoError(t, ValidatePolicy(p))
	p.GlobalPermissions = []string{"openai.oauth.authorize"}
	require.NoError(t, ValidatePolicy(p))
	for name, change := range map[string]func(*Policy){
		"full":             func(p *Policy) { p.FullAccess = true },
		"global":           func(p *Policy) { p.GlobalPermissions = []string{"dashboard.read"} },
		"multiple globals": func(p *Policy) { p.GlobalPermissions = []string{"openai.oauth.authorize", "openai.oauth.authorize"} },
		"missing read":     func(p *Policy) { p.Rules = p.Rules[1:] },
		"multiple read":    func(p *Policy) { p.Rules[1].Permissions = []string{"accounts.read"} },
		"outside":          func(p *Policy) { p.Rules[1].GroupIDs = []int64{1, 9} },
		"invalid group":    func(p *Policy) { p.Rules[0].GroupIDs = []int64{1, 2, 3, 0} },
	} {
		t.Run(name, func(t *testing.T) { p := completeReadPolicy(); change(&p); require.Error(t, ValidatePolicy(p)) })
	}
	for name, change := range map[string]func(*Rule){
		"all":                func(r *Rule) { r.AllGroups = true },
		"ungrouped":          func(r *Rule) { r.IncludeUngrouped = true },
		"no groups":          func(r *Rule) { r.GroupIDs = nil },
		"no platform":        func(r *Rule) { r.Platforms = nil },
		"wrong platform":     func(r *Rule) { r.Platforms = []string{"anthropic"} },
		"multiple platforms": func(r *Rule) { r.Platforms = []string{"openai", "anthropic"} },
		"no type":            func(r *Rule) { r.AccountTypes = nil },
		"wrong type":         func(r *Rule) { r.AccountTypes = []string{"apikey"} },
		"multiple types":     func(r *Rule) { r.AccountTypes = []string{"oauth", "apikey"} },
	} {
		t.Run(name, func(t *testing.T) {
			for i := range completeReadPolicy().Rules {
				p := completeReadPolicy()
				change(&p.Rules[i])
				require.Error(t, ValidatePolicy(p), "rule %d", i)
			}
		})
	}
}

func TestCompleteGroupReadActionAnchors(t *testing.T) {
	p := completeReadPolicy()
	a := Account{GroupIDs: []int64{1, 2}, Type: "oauth", Platform: "openai"}
	require.True(t, p.AllowsAccount("accounts.read", a))
	require.True(t, p.AllowsAccount("accounts.status", a))
	require.True(t, p.AllowsGroup("accounts.groups", a, 3))
	require.False(t, p.AllowsGroup("accounts.groups", a, 2))
	require.False(t, p.AllowsGroup("accounts.groups", a, 9))
	a.GroupIDs = []int64{2}
	require.True(t, p.AllowsAccount("accounts.read", a))
	require.False(t, p.AllowsAccount("accounts.status", a))
	require.False(t, p.AllowsGroup("accounts.groups", a, 1))
	for _, ids := range [][]int64{nil, {1, 9}, {1, 0}, {-1, 1}, {9}} {
		a.GroupIDs = ids
		require.False(t, p.AllowsAccount("accounts.read", a))
		for _, action := range p.Rules[1].Permissions {
			require.False(t, p.AllowsAccount(action, a), action)
		}
		require.False(t, p.AllowsGroup("accounts.groups", a, 1))
	}
	p.RequireCompleteGroupRead = false
	a.GroupIDs = []int64{1, 9}
	require.True(t, p.AllowsAccount("accounts.status", a))
	require.True(t, p.AllowsGroup("accounts.groups", a, 3))
}

func TestCompleteGroupReadLegacyPolicyBytes(t *testing.T) {
	// The exact JSON (including field order) participates in existing HMAC inputs.
	const legacy = `{"rules":[{"permissions":["accounts.read"],"group_ids":[1,2,3],"all_groups":false,"include_ungrouped":false,"account_types":["oauth"],"platforms":["openai"]}],"global_permissions":null}`
	var p Policy
	require.NoError(t, json.Unmarshal([]byte(legacy), &p))
	b, err := json.Marshal(p)
	require.NoError(t, err)
	require.Equal(t, legacy, string(b))
	p.RequireCompleteGroupRead = true
	b, err = json.Marshal(p)
	require.NoError(t, err)
	require.Contains(t, string(b), `"require_complete_group_read":true`)
}
