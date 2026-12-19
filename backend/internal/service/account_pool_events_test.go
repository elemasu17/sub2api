//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type poolEventsTestReader struct {
	UsageLogRepository
	read func(context.Context, []int64, time.Time) ([]AccountPoolEvents, error)
}

func (r poolEventsTestReader) ReadPoolEvents(ctx context.Context, ids []int64, end time.Time) ([]AccountPoolEvents, error) {
	return r.read(ctx, ids, end)
}

func TestPoolEventsSealedBatch(t *testing.T) {
	before := time.Now().UTC().Add(-PoolEventSealDelay).Truncate(time.Second)
	s := AccountUsageService{usageLogRepo: poolEventsTestReader{read: func(ctx context.Context, ids []int64, end time.Time) ([]AccountPoolEvents, error) {
		require.Equal(t, []int64{2, 1}, ids)
		require.False(t, end.Before(before))
		require.False(t, end.After(time.Now().Add(-PoolEventSealDelay)))
		require.True(t, end.After(time.Now().Add(-5*time.Minute)))
		require.Equal(t, 0, end.Nanosecond())
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		require.WithinDuration(t, time.Now().Add(5*time.Second), deadline, time.Second)
		return []AccountPoolEvents{{AccountID: 2, Rate: PoolRateWindow{End: end}}, {AccountID: 1}}, nil
	}}}
	b, err := s.GetBatchPoolEvents(t.Context(), []int64{2, 1, 2})
	require.NoError(t, err)
	require.Equal(t, b.AsOf, b.Accounts[0].Rate.End)
	require.False(t, b.Accounts[0].HistoryComplete)
}

func TestPoolEventsSharedReadBudget(t *testing.T) {
	started := make(chan struct{}, 2)
	s := AccountUsageService{usageLogRepo: poolEventsTestReader{read: func(ctx context.Context, _ []int64, _ time.Time) ([]AccountPoolEvents, error) {
		started <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 2)
	for range 2 {
		go func() { _, err := s.GetBatchPoolEvents(ctx, []int64{1}); done <- err }()
	}
	for range 2 {
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("read never started")
		}
	}
	_, err := s.GetBatchPoolEvents(ctx, []int64{2})
	require.ErrorContains(t, err, "busy")
	require.NotErrorIs(t, err, ErrPoolMetricsBudget)
	require.Len(t, poolMetricsSlots, 2)
	cancel()
	for range 2 {
		require.ErrorIs(t, <-done, context.Canceled)
	}
	require.Empty(t, poolMetricsSlots)
}
