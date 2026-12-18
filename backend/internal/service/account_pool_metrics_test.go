//go:build unit

package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type poolMetricsWaitingReader struct {
	UsageLogRepository
	started chan time.Time
}

func (r *poolMetricsWaitingReader) ReadPoolMetrics(ctx context.Context, ids []int64, asOf time.Time) ([]AccountPoolMetrics, error) {
	deadline, _ := ctx.Deadline()
	r.started <- deadline
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestPoolMetricsCancellationReleasesCapacity(t *testing.T) {
	repo := &poolMetricsWaitingReader{started: make(chan time.Time, 3)}
	s := &AccountUsageService{usageLogRepo: repo}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := s.GetBatchPoolMetrics(ctx, []int64{1}, nil)
			done <- err
		}()
	}
	for range 2 {
		select {
		case deadline := <-repo.started:
			require.WithinDuration(t, time.Now().Add(5*time.Second), deadline, time.Second)
		case <-time.After(time.Second):
			t.Fatal("batch never started")
		}
	}
	_, err := s.GetBatchPoolMetrics(ctx, []int64{2}, nil)
	require.ErrorContains(t, err, "busy")
	cancel()
	for range 2 {
		require.ErrorIs(t, <-done, context.Canceled)
	}
	require.Empty(t, poolMetricsSlots)
}
