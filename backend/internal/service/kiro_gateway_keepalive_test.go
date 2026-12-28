//go:build unit

package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func withKiroKeepaliveInterval(t *testing.T, d time.Duration) {
	t.Helper()
	old := kiroStreamKeepaliveInterval
	kiroStreamKeepaliveInterval = d
	t.Cleanup(func() { kiroStreamKeepaliveInterval = old })
}

func runKiroStreamWithStall(t *testing.T, u *kiroBlockingUpstream, stall time.Duration) (*httptest.ResponseRecorder, forwardOutcome) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	body := `{"model":"claude-sonnet-4-5-20250929","max_tokens":100,"messages":[{"role":"user","content":"hi"}],"stream":true}`
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	svc := &KiroGatewayService{callEndpointOverride: kiroTestOverrideCallingServer(u.srv)}
	done := make(chan forwardOutcome, 1)
	go func() {
		result, err := svc.ForwardUpstream(context.Background(), c, kiroTestOAuthAccount(501), []byte(body))
		done <- forwardOutcome{result: result, err: err}
	}()
	waitClosed(t, u.received, "upstream request")
	time.Sleep(stall)
	close(u.release)
	return rec, waitOutcome(t, done)
}

// 上游在吐出内容后长时间静默（例如生成大段工具输入），网关要持续发 ping，
// 防止 Cloudflare 等中间层按空闲超时断开连接。
func TestKiroStream_SendsKeepaliveWhileUpstreamStalls(t *testing.T) {
	withKiroKeepaliveInterval(t, 20*time.Millisecond)
	head := kiroTestEventFrame("assistantResponseEvent", `{"content":"Hello"}`)
	tail := kiroTestConcatFrames(
		kiroTestEventFrame("assistantResponseEvent", `{"content":" world"}`),
		kiroTestEventFrame("metadataEvent", `{"stopReason":"end_turn"}`),
	)
	u := newKiroBlockingUpstream(t, http.StatusOK, head, tail)

	rec, out := runKiroStreamWithStall(t, u, 200*time.Millisecond)
	require.NoError(t, out.err)
	require.NotNil(t, out.result)

	got := rec.Body.String()
	pingAt := strings.Index(got, "event: ping\n")
	require.Positive(t, pingAt, "expected a keepalive ping during the stall, body=%s", got)
	require.Less(t, strings.Index(got, "Hello"), pingAt)
	require.Greater(t, strings.Index(got, " world"), pingAt)
	require.Contains(t, got, "message_stop")

	// 首字时间按第一条真实事件算，不能被心跳改写。
	require.NotNil(t, out.result.FirstTokenMs)
	require.Less(t, *out.result.FirstTokenMs, 150)
}

// 第一条真实事件之前不能发心跳：写出任何字节都会提交响应头，
// 上游失败时就无法再换账号重试。
func TestKiroStream_NoKeepaliveBeforeFirstContent(t *testing.T) {
	withKiroKeepaliveInterval(t, 20*time.Millisecond)
	frames := kiroTestConcatFrames(
		kiroTestEventFrame("assistantResponseEvent", `{"content":"Hello"}`),
		kiroTestEventFrame("metadataEvent", `{"stopReason":"end_turn"}`),
	)
	u := newKiroBlockingUpstream(t, http.StatusOK, nil, frames)

	rec, out := runKiroStreamWithStall(t, u, 150*time.Millisecond)
	require.NoError(t, out.err)
	require.NotContains(t, rec.Body.String(), "ping")
}

func TestWriteKiroKeepalive_FramePerProtocol(t *testing.T) {
	for proto, want := range map[kiroOutputProtocol]string{
		kiroOutputAnthropic:       "event: ping\ndata: {\"type\": \"ping\"}\n\n",
		kiroOutputResponses:       ": ping\n\n",
		kiroOutputChatCompletions: ": ping\n\n",
	} {
		gin.SetMode(gin.TestMode)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		cw := newAntigravityClientWriter(c.Writer, c.Writer.(http.Flusher), "test")
		called := false
		cw.beforeFirstWrite = func() { called = true }
		require.True(t, writeKiroKeepalive(cw, proto))
		require.Equal(t, want, rec.Body.String())
		require.False(t, called, "keepalive must not trigger first-token timing")
	}
}
