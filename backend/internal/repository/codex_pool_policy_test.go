package repository

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestCodexPoolSchedulerProjection(t *testing.T) {
	a := service.Account{ID: 1, Type: "oauth", Platform: "openai", Extra: map[string]any{
		service.CodexPoolPolicyKey: map[string]any{"version": 1, "astra_denied": true}, "unrelated": "discard",
	}, Credentials: map[string]any{"model_mapping": map[string]any{"alias": "gpt-6-astra", "gpt-6-luna": "gpt-6-luna"}}}
	payload, err := json.Marshal(buildSchedulerMetadataAccount(a))
	require.NoError(t, err)
	require.NotContains(t, string(payload), "discard")
	var cached service.Account
	require.NoError(t, json.Unmarshal(payload, &cached))
	require.False(t, cached.IsModelSupported("alias"))
	require.False(t, cached.IsModelSupported("gpt-6"))
	require.True(t, cached.IsModelSupported("gpt-6-luna"))
}

func TestCodexPoolUnsupportedVideoGap(t *testing.T) {
	t.Setenv("SUB2API_CODEX_POOL_EVENTS_EXCLUSIVE_SCOPE", "openai_http_native_v1")
	repo := &usageLogRepository{}
	repo.poolEvents.enabled = true
	end := time.Now().UTC().Truncate(time.Second).Add(-service.PoolEventSealDelay)
	window := service.PoolRateWindow{Start: end.Add(-10 * time.Minute), End: end, Generation: "synthetic"}
	repo.BeginPoolAttempt(7, window.Generation, window.Start.Add(-time.Second))
	repo.BeginPoolAttempt(7, window.Generation, end.Add(-time.Minute))
	repo.poolEvents.coverage(7, &window, 1, false)
	require.True(t, window.Complete)
	// Two unsupported inference turns see no certified terminal samples.
	for range 2 {
		repo.BeginPoolAttempt(7, window.Generation, end.Add(-time.Second))
	}
	repo.poolEvents.coverage(7, &window, 1, false)
	require.True(t, window.Gap)
	require.False(t, window.Complete)
	require.EqualValues(t, 3, window.Expected)
	require.EqualValues(t, 2, window.Pending)
}
