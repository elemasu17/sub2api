//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCodexPoolForwardRejectsBeforeTransport(t *testing.T) {
	for _, passthrough := range []bool{false, true} {
		upstream := &httpUpstreamRecorder{}
		svc := newOpenAIImageGenerationControlTestService(upstream)
		c, _ := newOpenAIImageGenerationControlTestContext(true, "codex_cli_rs/0.144.1")
		a := syntheticPoolActor(7, poolPolicy{Version: 1, AstraDenied: true})
		a.Extra["openai_passthrough"] = passthrough
		result, err := svc.Forward(context.Background(), c, a, []byte(`{"model":"gpt-6-astra","stream":true,"instructions":"test","input":"synthetic"}`))
		require.ErrorIs(t, err, errPoolModelDenied)
		require.Nil(t, result)
		require.Nil(t, upstream.lastReq)
	}
}

func TestCodexPoolAdvancedScheduler(t *testing.T) {
	a := syntheticPoolActor(1, poolPolicy{Version: 1, AstraDenied: true})
	a.Credentials["compact_model_mapping"] = map[string]any{"gpt-6-sol": "gpt-6.3-astra"}
	scheduler := &defaultOpenAIAccountScheduler{}
	ok, reason := scheduler.isAccountRequestCompatibleReason(context.Background(), a, OpenAIAccountScheduleRequest{RequestedModel: "gpt-6-sol", RequireCompact: true})
	require.False(t, ok)
	require.Equal(t, "model_not_supported", reason)
	require.Empty(t, (&OpenAIGatewayService{}).resolveOpenAICompactFallbackModel(a, "gpt-6-sol"))
	ok, _ = scheduler.isAccountRequestCompatibleReason(context.Background(), a, OpenAIAccountScheduleRequest{RequestedModel: "gpt-6-sol"})
	require.True(t, ok)
}
