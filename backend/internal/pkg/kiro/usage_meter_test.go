package kiro

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

// creditFor 按 ResolveMeter 的同一计价模型正向算出 credit，用来验证反推。
func creditFor(p MeterParams, uncached, read, write, output int) float64 {
	equiv := float64(uncached) + CacheWriteWeight*float64(write) + CacheReadWeight*float64(read) + DefaultOutputRatio*float64(output)
	return p.C0 + p.K*equiv
}

func TestResolveMeterDerivesReadFromCredit(t *testing.T) {
	t.Parallel()
	p := MeterParams{K: 3e-6, C0: 0.015, HitRatio: 1}

	// 真实情况：20000 可缓存里命中 15000，写入 5000。
	credit := creditFor(p, 400, 15000, 5000, 120)
	got := ResolveMeter(MeterInput{Uncached: 400, Cacheable: 20000, Output: 120, Credit: credit, HasCredit: true}, p)

	require.Equal(t, MeterSourceCredit, got.Source)
	require.InDelta(t, 15000, got.CacheReadTokens, 1)
	require.Equal(t, 20000, got.CacheReadTokens+got.CacheWriteTokens, "read + write 必须守恒为可缓存总量")
	require.Equal(t, 400, got.InputTokens)
	require.Equal(t, 120, got.OutputTokens)
}

func TestResolveMeterClampsDerivedRead(t *testing.T) {
	t.Parallel()
	p := MeterParams{K: 3e-6, C0: 0.015}

	// credit 比"全部写入"还高：命中只能是 0，不能为负。
	high := creditFor(p, 400, 0, 20000, 120) * 1.5
	got := ResolveMeter(MeterInput{Uncached: 400, Cacheable: 20000, Output: 120, Credit: high, HasCredit: true}, p)
	require.Zero(t, got.CacheReadTokens)
	require.Equal(t, 20000, got.CacheWriteTokens)

	// credit 比"全部命中"还低：命中封顶为可缓存总量。
	low := p.C0
	got = ResolveMeter(MeterInput{Uncached: 400, Cacheable: 20000, Output: 120, Credit: low, HasCredit: true}, p)
	require.Equal(t, 20000, got.CacheReadTokens)
	require.Zero(t, got.CacheWriteTokens)
}

func TestResolveMeterFallsBackToSimulationWithHitRatio(t *testing.T) {
	t.Parallel()

	// 没有 credit：用本地模拟，按命中比例缩放，未命中部分记为写入（1.25x）。
	got := ResolveMeter(MeterInput{Uncached: 400, Cacheable: 20000, Output: 10, SimulatedRead: 18000}, MeterParams{K: 3e-6, HitRatio: 0.8})
	require.Equal(t, MeterSourceSimulated, got.Source)
	require.Equal(t, 14400, got.CacheReadTokens)
	require.Equal(t, 5600, got.CacheWriteTokens)

	// 有 credit 但未校准（K=0）：同样走本地模拟。
	got = ResolveMeter(MeterInput{Uncached: 1, Cacheable: 2000, SimulatedRead: 2000, Credit: 0.5, HasCredit: true}, MeterParams{HitRatio: 1})
	require.Equal(t, MeterSourceSimulated, got.Source)
	require.Equal(t, 2000, got.CacheReadTokens)
}

func TestResolveMeterNothingCacheable(t *testing.T) {
	t.Parallel()
	got := ResolveMeter(MeterInput{Uncached: 500, Output: 20, Credit: 0.02, HasCredit: true}, MeterParams{K: 3e-6})
	require.Equal(t, MeterSourceNone, got.Source)
	require.Equal(t, 500, got.InputTokens)
	require.Zero(t, got.CacheReadTokens+got.CacheWriteTokens)
}

func TestResolveMeterHitRatioIsClamped(t *testing.T) {
	t.Parallel()
	got := ResolveMeter(MeterInput{Cacheable: 1000, SimulatedRead: 1000}, MeterParams{HitRatio: 1.7})
	require.Equal(t, 1000, got.CacheReadTokens)
	got = ResolveMeter(MeterInput{Cacheable: 1000, SimulatedRead: 1000}, MeterParams{HitRatio: math.NaN()})
	require.Zero(t, got.CacheReadTokens, "NaN 命中比例按 0 处理")
}

func TestCacheableSplitRespectsMinimum(t *testing.T) {
	t.Parallel()
	small := &PromptCacheProfile{model: "claude-sonnet-4-5", breakpoints: []promptCacheBreakpoint{{cumulativeTokens: 800}}}
	u, c := CacheableSplit(small, 1000)
	require.Equal(t, 1000, u)
	require.Zero(t, c, "低于 1024 的前缀不可缓存")

	big := &PromptCacheProfile{model: "claude-sonnet-4-5", breakpoints: []promptCacheBreakpoint{{cumulativeTokens: 3000}}}
	u, c = CacheableSplit(big, 3500)
	require.Equal(t, 500, u)
	require.Equal(t, 3000, c)

	u, c = CacheableSplit(nil, 42)
	require.Equal(t, 42, u)
	require.Zero(t, c)
}

func TestResolveMeterPrefersUpstreamTokenUsage(t *testing.T) {
	t.Parallel()
	got := ResolveMeter(MeterInput{
		Uncached: 441, Cacheable: 9000, Output: 3, SimulatedRead: 9000, Credit: 0.2, HasCredit: true,
		UpstreamTokens: &TokenUsage{UncachedInputTokens: 101, OutputTokens: 23, CacheReadInputTokens: 300, CacheWriteInputTokens: 40},
	}, MeterParams{K: 3e-6, C0: 0.015, HitRatio: 1})
	require.Equal(t, MeterResult{InputTokens: 101, OutputTokens: 23, CacheReadTokens: 300, CacheWriteTokens: 40, Source: MeterSourceUpstream}, got)
}
