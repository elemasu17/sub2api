//go:build unit

package service

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestQuotaWorkspaceFailure(t *testing.T) {
	require.Equal(t, "workspace_deactivated", quotaWorkspaceFailure(http.StatusPaymentRequired, []byte(`{"detail":{"code":"deactivated_workspace"}}`)))
	require.Equal(t, "payment_required", quotaWorkspaceFailure(http.StatusPaymentRequired, []byte(`{"detail":"Payment Required"}`)))
	require.Equal(t, "payment_required", quotaWorkspaceFailure(http.StatusPaymentRequired, []byte(`not json`)))
	require.Empty(t, quotaWorkspaceFailure(http.StatusUnauthorized, []byte(`{"detail":{"code":"deactivated_workspace"}}`)))
	require.Empty(t, quotaWorkspaceFailure(http.StatusForbidden, nil))
}
