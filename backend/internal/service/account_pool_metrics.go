package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

var (
	ErrPoolMetricsInvalid = errors.New("invalid pool metrics request")
	ErrPoolMetricsHidden  = errors.New("account unavailable")
	ErrPoolMetricsBudget  = errors.New("pool metrics read budget exceeded")
)

// PoolUsage is an aggregate of posted usage, never a request or billing DTO.
type PoolUsage struct {
	Rows          int64    `json:"rows"`
	StreamRows    int64    `json:"stream_rows"`
	TTFTCount     int64    `json:"ttft_count"`
	TTFTSumMS     int64    `json:"ttft_sum_ms"`
	TTFTMissing   int64    `json:"ttft_missing"`
	TTFTZero      int64    `json:"ttft_zero"`
	TTFTNegative  int64    `json:"ttft_negative"`
	TTFTMeanMS    *float64 `json:"ttft_mean_ms"`
	TTFTP50MS     *float64 `json:"ttft_p50_ms"`
	TTFTP95MS     *float64 `json:"ttft_p95_ms"`
	TTFTHistogram []int64  `json:"ttft_histogram,omitempty"`
	CostUSD       string   `json:"cost_usd"`
}

type PoolMetricsStratum struct {
	GroupID        *int64 `json:"group_id"`
	RequestedModel string `json:"requested_model"`
	SentModel      string `json:"sent_model"`
	ResponseModel  string `json:"response_model"`
	Protocol       string `json:"protocol"`
	Stream         bool   `json:"stream"`
	TTFTMode       string `json:"ttft_mode"`
	PoolUsage
}

type PoolMetricsWindow struct {
	Minutes int `json:"minutes"`
	PoolUsage
	LatestMinute   *time.Time           `json:"latest_minute,omitempty"`
	Complete       bool                 `json:"complete"`
	Strata         []PoolMetricsStratum `json:"strata"`
	StrataComplete bool                 `json:"strata_complete"`
}

type PoolMetricsRuntime struct {
	ObservedAt        time.Time  `json:"observed_at"`
	RateLimitedAt     *time.Time `json:"rate_limited_at,omitempty"`
	RateLimitResetAt  *time.Time `json:"rate_limit_reset_at,omitempty"`
	OverloadUntil     *time.Time `json:"overload_until,omitempty"`
	LastQuotaEventAt  *time.Time `json:"last_quota_event_at,omitempty"`
	LastAstraToLunaAt *time.Time `json:"last_astra_to_luna_at,omitempty"`
}

type AccountPoolMetrics struct {
	AccountID int64               `json:"account_id"`
	Revision  string              `json:"revision"`
	Windows   []PoolMetricsWindow `json:"windows"`
	Runtime   *PoolMetricsRuntime `json:"runtime,omitempty"`
}

type PoolMetricsBatch struct {
	AsOf     time.Time            `json:"as_of"`
	Accounts []AccountPoolMetrics `json:"accounts"`
}

type poolMetricsReader interface {
	// Authorize every ID against the same read-only snapshot as the aggregates.
	ReadPoolMetrics(context.Context, []int64, time.Time) ([]AccountPoolMetrics, error)
}

// Keep diagnostics from occupying the application connection pool. Do not
// queue expensive requests if another batch can be retried on the next poll.
var poolMetricsSlots = make(chan struct{}, 2)

func (s *AccountUsageService) GetBatchPoolMetrics(ctx context.Context, ids []int64, rawAsOf *string) (*PoolMetricsBatch, error) {
	if len(ids) < 1 || len(ids) > 100 {
		return nil, ErrPoolMetricsInvalid
	}
	unique := make([]int64, 0, len(ids))
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if id <= 0 {
			return nil, ErrPoolMetricsInvalid
		}
		if !seen[id] {
			unique = append(unique, id)
			seen[id] = true
		}
	}
	now := time.Now().UTC()
	asOf := now
	if rawAsOf != nil {
		t, err := time.Parse(time.RFC3339Nano, *rawAsOf)
		if err != nil || t.After(now) || t.Before(now.Add(-24*time.Hour)) {
			return nil, ErrPoolMetricsInvalid
		}
		asOf = t.UTC()
	}
	asOf = asOf.Truncate(time.Microsecond)
	reader, ok := s.usageLogRepo.(poolMetricsReader)
	if !ok {
		return nil, errors.New("pool metrics unavailable")
	}
	select {
	case poolMetricsSlots <- struct{}{}:
		defer func() { <-poolMetricsSlots }()
	default:
		return nil, errors.New("pool metrics busy")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	accounts, err := reader.ReadPoolMetrics(ctx, unique, asOf)
	if err != nil {
		return nil, err
	}
	if len(accounts) != len(unique) {
		return nil, ErrPoolMetricsHidden
	}
	// A stable revision of the visible aggregates detects late postings
	// when replaying the same as_of. Exclude the live cooldown snapshot.
	for i := range accounts {
		if accounts[i].AccountID != unique[i] {
			return nil, ErrPoolMetricsHidden
		}
		visible, err := json.Marshal(accounts[i].Windows)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(visible)
		accounts[i].Revision = hex.EncodeToString(sum[:16])
	}
	return &PoolMetricsBatch{AsOf: asOf, Accounts: accounts}, nil
}
