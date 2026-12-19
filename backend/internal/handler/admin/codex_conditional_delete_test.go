package admin

import (
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestCodexConditionalDeleteInput(t *testing.T) {
	const closed = `"expected_schedulable":false`
	body := `{"contract_version":1,"account_id":42,"expected_credential_generation":"` + strings.Repeat("a", 64) +
		`","expected_revision":"` + strings.Repeat("b", 64) + `",` + closed + `}`
	_, ok := decodeCodexDelete(strings.NewReader(body), 42)
	require.True(t, ok)
	_, ok = decodeCodexDelete(strings.NewReader(body), 41)
	require.False(t, ok)
	for _, bad := range []string{
		"{}", "null", body + "{}", body + "!",
		strings.Replace(body, ","+closed, "", 1),
		strings.Replace(body, closed, `"expected_schedulable":true,`+closed, 1),
		strings.Replace(body, closed, `"expected_schedulable":null`, 1),
		strings.Replace(body, closed, `"Expected_schedulable":false`, 1),
		strings.Replace(body, closed, `"other":1,`+closed, 1),
		strings.Replace(body, "false", "true", 1),
		strings.Replace(body, "version\":1", "version\":2", 1),
		strings.Replace(body, "aaa", "xx", 1), strings.Replace(body, "bbb", "xxx", 1),
	} {
		_, ok := decodeCodexDelete(strings.NewReader(bad), 42)
		require.False(t, ok, bad)
	}
}

func TestCodexConditionalDeleteProofScope(t *testing.T) {
	a := &service.Account{ID: 42, GroupIDs: []int64{2}, Type: "oauth", Platform: "openai", UpdatedAt: time.Now(),
		Credentials: map[string]any{"access_token": "synthetic", "chatgpt_account_id": "workspace"}}
	p := adminaccess.Policy{Rules: []adminaccess.Rule{{AccountTypes: []string{"oauth"}, Platforms: []string{"openai"}, GroupIDs: []int64{2},
		Permissions: []string{"accounts.delete", "accounts.read", "openai.quota.read", "accounts.identity.read"}}}}
	const key = "codex_delete_precondition"
	require.Contains(t, scopedAdminAccountDTO(a, p, true), key)
	require.NotContains(t, scopedAdminAccountDTO(a, p), key)
	a.GroupIDs = []int64{2, 5}
	require.NotContains(t, scopedAdminAccountDTO(a, p, true), key)
	a.GroupIDs = []int64{2}
	a.Schedulable = true
	require.NotContains(t, scopedAdminAccountDTO(a, p, true), key)
	a.Schedulable = false
	a.UpdatedAt = time.Time{}
	require.NotContains(t, scopedAdminAccountDTO(a, p, true), key)
}
