package kiro

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRustCompatAPIHeadersMatchKiroRS(t *testing.T) {
	h := BuildRustCompatAPIHeaders(HeaderOptions{
		Endpoint:    RustIDEEndpointFor("us-east-1"),
		BearerToken: "access-token",
		MachineID:   "machine-1",
		Profile:     RustCompatProfile(),
	})

	require.Equal(t, "application/json", h.Get("Content-Type"))
	require.Equal(t, "true", h.Get("x-amzn-codewhisperer-optout"))
	require.Equal(t, "vibe", h.Get("x-amzn-kiro-agent-mode"))
	require.Equal(t, "q.us-east-1.amazonaws.com", h.Get("Host"))
	require.Equal(t, "attempt=1; max=3", h.Get("amz-sdk-request"))
	require.Equal(t, "Bearer access-token", h.Get("Authorization"))
	require.Contains(t, h.Get("User-Agent"), "api/codewhispererstreaming#1.0.34")
	require.Contains(t, h.Get("User-Agent"), "KiroIDE-1.4.178-machine-1")
	require.NotEmpty(t, h.Get("amz-sdk-invocation-id"))
}

func TestRustCompatUsageHeadersMatchKiroRS(t *testing.T) {
	h := BuildRustCompatUsageHeaders(
		"https://q.eu-central-1.amazonaws.com/getUsageLimits",
		"api-key",
		"machine-2",
		true,
		RustCompatProfile(),
	)

	require.Equal(t, "q.eu-central-1.amazonaws.com", h.Get("Host"))
	require.Equal(t, "attempt=1; max=1", h.Get("amz-sdk-request"))
	require.Equal(t, "Bearer api-key", h.Get("Authorization"))
	require.Equal(t, "API_KEY", h.Get("tokentype"))
	require.Contains(t, h.Get("User-Agent"), "api/codewhispererruntime#1.0.0")
	require.Contains(t, h.Get("User-Agent"), "m/N,E")
}

func TestRustCompatProfileAppliesSupportedOverrides(t *testing.T) {
	p := applyProfileOverrides(ClientProfile{
		KiroVersion:   "1.4.178",
		NodeVersion:   "22.22.0",
		SystemVersion: "darwin#24.6.0",
	}, func(key string) string {
		switch key {
		case envKiroVersion:
			return " 9.9.9 "
		case envKiroNodeVersion:
			return " 23.0.0 "
		case envKiroSystemVersion:
			return " win32#10.0.22631 "
		default:
			return ""
		}
	})

	require.Equal(t, "9.9.9", p.KiroVersion)
	require.Equal(t, "23.0.0", p.NodeVersion)
	require.Equal(t, "win32#10.0.22631", p.SystemVersion)
}
