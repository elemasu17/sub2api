package service

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOpenAIQuotaWindowPercentPresence(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	for _, tt := range []struct {
		name   string
		window string
		known  bool
		want   float64
	}{
		{"missing window", "null", false, 0},
		{"missing percent", `{"limit_window_seconds":604800}`, false, 0},
		{"null percent", `{"limit_window_seconds":604800,"used_percent":null}`, false, 0},
		{"explicit zero", `{"limit_window_seconds":604800,"used_percent":0}`, true, 0},
		{"fractional", `{"limit_window_seconds":604800,"used_percent":3.25}`, true, 3.25},
		{"exhausted", `{"limit_window_seconds":604800,"used_percent":100}`, true, 100},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var limits OpenAIRateLimit
			require.NoError(t, json.Unmarshal([]byte(`{"secondary_window":`+tt.window+`}`), &limits))
			usage := &OpenAIQuotaUsage{
				RateLimit: &limits,
				AdditionalRateLimits: []OpenAIAdditionalRateLimit{
					{MeteredFeature: "codex_bengalfox", RateLimit: &limits},
				},
			}
			if limits.SecondaryWindow != nil && !tt.known {
				encoded, err := json.Marshal(limits.SecondaryWindow)
				require.NoError(t, err)
				require.Contains(t, string(encoded), `"used_percent":null`)
			}
			for _, snapshot := range []map[string]any{
				buildOpenAIAutoResetUsageUpdates(usage, now),
				buildCodexSparkWindowExtraUpdates(usage, now),
			} {
				value, present := snapshot["codex_7d_used_percent"]
				require.Equal(t, tt.known, present)
				require.Equal(t, tt.known, hasOpenAIQuotaObservation(snapshot))
				if tt.known {
					require.Equal(t, tt.want, value)
				} else {
					require.NotContains(t, snapshot, "codex_usage_updated_at")
				}
			}
		})
	}
}
