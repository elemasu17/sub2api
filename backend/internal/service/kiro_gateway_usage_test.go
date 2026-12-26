//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/kiro"
	"github.com/stretchr/testify/require"
)

type kiroUsageTestAccountRepo struct {
	AccountRepository
	mu       sync.Mutex
	tempIDs  []int64
	tempWhys []string
}

func (r *kiroUsageTestAccountRepo) SetTempUnschedulable(_ context.Context, id int64, _ time.Time, reason string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tempIDs = append(r.tempIDs, id)
	r.tempWhys = append(r.tempWhys, reason)
	return nil
}

type kiroUsageTestSettings struct {
	SettingRepository
	value string
}

func (s *kiroUsageTestSettings) GetValue(context.Context, string) (string, error) {
	return s.value, nil
}

const kiroRestrictedMetadata = `{"stopDetails":{"refusal":{"explanation":"Your access to this model is restricted. You can continue using other available models. Contact support if you believe this is a mistake."}},"stopReason":"CONTENT_FILTERED"}`

// 账号被上游限制使用模型：客户端还没收到任何字节，必须换账号，并暂停该账号调度，
// 而不是把一个空的 refusal 当成功回给客户端。
func TestKiroForwardUpstreamRestrictedAccountFailsOver(t *testing.T) {
	srv, _ := kiroTestFakeUpstream(t, func(int) (int, []byte) {
		return 200, kiroTestEventFrame("metadataEvent", kiroRestrictedMetadata)
	})
	repo := &kiroUsageTestAccountRepo{}
	svc := &KiroGatewayService{accountRepo: repo}
	svc.callEndpointOverride = kiroTestOverrideCallingServer(srv)

	rec, c := kiroTestContext()
	result, err := svc.ForwardUpstream(context.Background(), c, kiroTestOAuthAccount(7), []byte(kiroTestRequestBody))

	require.Nil(t, result)
	var failover *UpstreamFailoverError
	require.True(t, errors.As(err, &failover), "受限账号必须返回可换账号的失败转移错误，实际: %v", err)
	require.NotEqual(t, NextAccountStop, failover.NextAccountAction)
	require.Equal(t, []int64{7}, repo.tempIDs)
	require.Equal(t, []string{"kiro_model_access_restricted"}, repo.tempWhys)
	require.Zero(t, rec.Body.Len(), "失败转移前不能向客户端写任何字节")
}

// 被内容过滤、没有任何输出：不向用户计费，但上游扣的 credit 仍要留证据。
func TestKiroForwardUpstreamFilteredEmptyReplyIsNotBilled(t *testing.T) {
	frames := kiroTestConcatFrames(
		kiroTestEventFrame("metadataEvent", `{"stopReason":"CONTENT_FILTERED"}`),
		kiroTestEventFrame("meteringEvent", `{"unit":"credit","unitPlural":"credits","usage":0.5}`),
	)
	srv, _ := kiroTestFakeUpstream(t, func(int) (int, []byte) { return 200, frames })
	svc := &KiroGatewayService{promptCache: kiro.NewPromptCacheTracker()}
	svc.callEndpointOverride = kiroTestOverrideCallingServer(srv)

	_, c := kiroTestContext()
	result, err := svc.ForwardUpstream(context.Background(), c, kiroTestOAuthAccount(1), []byte(kiroPromptCacheTestRequestBody(t, "q")))
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Zero(t, result.Usage.InputTokens)
	require.Zero(t, result.Usage.OutputTokens)
	require.Zero(t, result.Usage.CacheReadInputTokens)
	require.Zero(t, result.Usage.CacheCreationInputTokens)

	// 空回复不能把前缀写进模拟缓存：下一次同样的请求不能凭空命中。
	frames2 := kiroTestConcatFrames(
		kiroTestEventFrame("assistantResponseEvent", `{"content":"ok"}`),
		kiroTestEventFrame("metadataEvent", `{"stopReason":"end_turn"}`),
	)
	srv2, _ := kiroTestFakeUpstream(t, func(int) (int, []byte) { return 200, frames2 })
	svc.callEndpointOverride = kiroTestOverrideCallingServer(srv2)
	_, c2 := kiroTestContext()
	result2, err := svc.ForwardUpstream(context.Background(), c2, kiroTestOAuthAccount(1), []byte(kiroPromptCacheTestRequestBody(t, "q")))
	require.NoError(t, err)
	require.Zero(t, result2.Usage.CacheReadInputTokens)
}

// 有 credit 且模型已校准：缓存命中量由 credit 反推，而不是本地模拟。
func TestKiroForwardUpstreamDerivesCacheFromCredit(t *testing.T) {
	body := kiroPromptCacheTestRequestBody(t, "question")
	// 先拿到本地计数，再按"全部命中"正向算出 credit。
	inbound := kiroUsageTestInbound(t, body)
	total := kiro.EstimateRequestInput(inbound)
	profile := kiro.BuildPromptCacheProfile(inbound, total)
	uncached, cacheable := kiro.CacheableSplit(profile, total)
	require.Positive(t, cacheable, "fixture 必须有可缓存前缀")

	const k, c0 = 3e-6, 0.015
	output := kiro.EstimateText("Hello")
	credit := c0 + k*(float64(uncached)+kiro.CacheReadWeight*float64(cacheable)+kiro.DefaultOutputRatio*float64(output))

	frames := kiroTestConcatFrames(
		kiroTestEventFrame("assistantResponseEvent", `{"content":"Hello"}`),
		kiroTestEventFrame("metadataEvent", `{"stopReason":"end_turn"}`),
		kiroTestEventFrame("meteringEvent", `{"unit":"credit","unitPlural":"credits","usage":`+kiroUsageTestFloat(credit)+`}`),
	)
	srv, calls := kiroTestFakeUpstream(t, func(int) (int, []byte) { return 200, frames })
	settings := &kiroUsageTestSettings{value: `{"models":{"claude-sonnet-4.5":{"k":3e-6,"c0":0.015,"output_ratio":5}}}`}
	svc := &KiroGatewayService{promptCache: kiro.NewPromptCacheTracker(), usageMeter: newKiroUsageMeter(settings, nil)}
	svc.callEndpointOverride = kiroTestOverrideCallingServer(srv)

	_, c := kiroTestContext()
	result, err := svc.ForwardUpstream(context.Background(), c, kiroTestOAuthAccount(1), []byte(body))
	require.NoError(t, err)
	require.EqualValues(t, 1, atomic.LoadInt32(calls))
	// 本地模拟此时一定是 0 命中（首次请求），能出现命中只能来自 credit 反推。
	require.InDelta(t, cacheable, result.Usage.CacheReadInputTokens, 2)
	require.Equal(t, uncached, result.Usage.InputTokens)
	require.Equal(t, cacheable, result.Usage.CacheReadInputTokens+result.Usage.CacheCreationInputTokens)
}

// 未校准时：首次请求全部写入，第二次命中，命中比例按分组配置缩放。
func TestKiroForwardUpstreamSimulationUsesGroupHitRatio(t *testing.T) {
	frames := kiroTestConcatFrames(
		kiroTestEventFrame("assistantResponseEvent", `{"content":"Hello"}`),
		kiroTestEventFrame("metadataEvent", `{"stopReason":"end_turn"}`),
	)
	srv, _ := kiroTestFakeUpstream(t, func(int) (int, []byte) { return 200, frames })
	settings := &kiroUsageTestSettings{value: `{"default_hit_ratio":0.5}`}
	svc := &KiroGatewayService{promptCache: kiro.NewPromptCacheTracker(), usageMeter: newKiroUsageMeter(settings, nil)}
	svc.callEndpointOverride = kiroTestOverrideCallingServer(srv)

	body := kiroPromptCacheTestRequestBody(t, "question")
	_, c1 := kiroTestContext()
	first, err := svc.ForwardUpstream(context.Background(), c1, kiroTestOAuthAccount(1), []byte(body))
	require.NoError(t, err)
	require.Zero(t, first.Usage.CacheReadInputTokens)
	cacheable := first.Usage.CacheCreationInputTokens
	require.Positive(t, cacheable)

	_, c2 := kiroTestContext()
	second, err := svc.ForwardUpstream(context.Background(), c2, kiroTestOAuthAccount(1), []byte(body))
	require.NoError(t, err)
	require.Equal(t, cacheable/2, second.Usage.CacheReadInputTokens, "命中比例 0.5")
	require.Equal(t, cacheable-cacheable/2, second.Usage.CacheCreationInputTokens, "未命中的部分按缓存写入计")
}

func TestKiroUsageConfigParamsPrecedence(t *testing.T) {
	t.Parallel()
	gid := int64(2)
	settings := &kiroUsageTestSettings{value: `{"default_hit_ratio":0.9,"group_hit_ratio":{"2":0.6},"models":{"claude-sonnet-4.6":{"k":2e-6,"c0":0.01}}}`}
	m := newKiroUsageMeter(settings, nil)

	p := m.Params(context.Background(), "Claude-Sonnet-4.6", &gid)
	require.InDelta(t, 0.6, p.HitRatio, 1e-9, "分组配置优先于默认值")
	require.InDelta(t, 2e-6, p.K, 1e-12)

	p = m.Params(context.Background(), "claude-haiku-4.5", nil)
	require.InDelta(t, 0.9, p.HitRatio, 1e-9)
	require.Zero(t, p.K, "未校准的模型不做 credit 反推")

	var nilMeter *kiroUsageMeter
	require.InDelta(t, 1.0, nilMeter.Params(context.Background(), "x", nil).HitRatio, 1e-9, "无配置时命中比例默认 100%")
}

func kiroUsageTestInbound(t *testing.T, body string) *apicompat.AnthropicRequest {
	t.Helper()
	var req apicompat.AnthropicRequest
	require.NoError(t, json.Unmarshal([]byte(body), &req))
	return &req
}

func kiroUsageTestFloat(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}
