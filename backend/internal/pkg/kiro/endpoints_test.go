package kiro

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRustEndpointsForUsesKiroRSIDEEndpoint(t *testing.T) {
	t.Parallel()

	oauth := RustEndpointsFor(false, "us-east-1")
	require.Len(t, oauth, 1)
	require.Equal(t, "https://q.us-east-1.amazonaws.com/generateAssistantResponse", oauth[0].URL)
	require.Equal(t, "AI_EDITOR", oauth[0].Origin)

	apiKey := RustEndpointsFor(true, "us-east-1")
	require.Len(t, apiKey, 1)
	require.Equal(t, oauth[0].URL, apiKey[0].URL)
	require.Equal(t, "AI_EDITOR", apiKey[0].Origin)
}

func TestRustEndpointsForDefaultsRegion(t *testing.T) {
	t.Parallel()

	eps := RustEndpointsFor(false, "")
	require.Len(t, eps, 1)
	require.Equal(t, "https://q."+defaultRegion+".amazonaws.com/generateAssistantResponse", eps[0].URL)
}
