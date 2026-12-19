package admin

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCodexAuthRecoveryExactBody(t *testing.T) {
	raw := `{"contract_version":1,"cause":"upstream_unauthorized","account_id":42,"failed_observation_id":"eeeeeeee-0000-4000-8000-000000000000","failed_credential_generation":"` + strings.Repeat("a", 64) + `","current_credential_generation":"` + strings.Repeat("c", 64) + `","revision":"12","expected_status":"error","expected_schedulable":false,"expected_group_ids":[2,5]}`
	_, ok := decodeCodexRecovery(strings.NewReader(raw), 42)
	require.True(t, ok)
	_, ok = decodeCodexRecovery(strings.NewReader(raw), 43)
	require.False(t, ok)
	for _, tc := range [][2]string{
		{`"expected_schedulable":false,`, ""}, {`false`, `null`}, {`false`, `true`}, {`false`, `true,"expected_schedulable":false`},
		{`"error"`, `"active"`}, {`"revision"`, `"Revision"`}, {`"12"`, `"012"`}, {`"12"`, `12`}, {`"12"`, `"0"`},
		{`"12"`, `"12","reset":true`}, {`"12"`, `"12","revision":"12"`}, {`"12"`, `"12","revi\u0073ion":"12"`},
		{"upstream_unauthorized", "quota_unavailable"}, {"-4000-", "-1000-"}, {"-8000-", "-0000-"},
		{"[2,5]", "[2,2]"}, {"[2,5]", "[0]"}, {"[2,5]", "[]"}, {"[2,5]", "[null]"}, {"[2,5]", "null"},
		{strings.Repeat("c", 64), strings.Repeat("a", 64)}, {strings.Repeat("c", 64), strings.Repeat("Z", 64)},
		{`}`, `}{}`}, {`}`, `,}`}, {`}`, `]`},
	} {
		value := strings.Replace(raw, tc[0], tc[1], 1)
		_, ok := decodeCodexRecovery(strings.NewReader(value), 42)
		require.False(t, ok, "unexpectedly accepted %v", tc)
	}
}
