package service

import (
	"io"
	"time"
)

// kiroStreamKeepaliveInterval 是 Kiro 流式响应在上游静默时向客户端发心跳的间隔。
//
// Kiro 上游生成大段工具输入（例如一次 Write 写整份 HTML）时，可能连续一两分钟
// 不吐任何字节。网关前面的 Cloudflare 在源站约 100 秒无数据时会断开连接，客户端
// 看到的就是 "Connection lost mid-response"。其他通道按
// gateway.stream_keepalive_interval 发 ping；Kiro 服务没有持有 cfg，为了不改构造
// 函数和 wire 生成代码，这里用固定间隔（参考实现 kiro.rs 是 25 秒）。
// 声明为变量仅供测试缩短。
var kiroStreamKeepaliveInterval = 15 * time.Second

// kiroReadResult 是后台读协程交回给主循环的一次 Read 结果。
type kiroReadResult struct {
	n   int
	err error
}

// startKiroBodyReader 在后台协程里读上游 body，让主循环可以同时等待心跳计时器。
//
// 协程与主循环共享同一个 buf：协程把一次 Read 的结果发到返回的通道后，会等
// 主循环在 next 上放行才发起下一次 Read，因此主循环处理 buf[:n] 期间 buf 不会被
// 覆盖。stop 关闭后协程不再阻塞在发送上；若它正阻塞在 Read 中，调用方关闭
// resp.Body 后 Read 会返回，协程随之退出。
func startKiroBodyReader(body io.Reader, buf []byte, next <-chan struct{}, stop <-chan struct{}) <-chan kiroReadResult {
	results := make(chan kiroReadResult)
	go func() {
		defer close(results)
		for {
			n, err := body.Read(buf)
			select {
			case results <- kiroReadResult{n: n, err: err}:
			case <-stop:
				return
			}
			if err != nil {
				return
			}
			select {
			case <-next:
			case <-stop:
				return
			}
		}
	}()
	return results
}

// writeKiroKeepalive 向客户端写一帧心跳。
//
// Anthropic 协议用标准的 ping 事件（官方 SDK 会忽略它）；Responses / Chat
// Completions 客户端（Codex 等）遇到未知事件会报错，所以改用 SSE 注释行。
//
// 直接写底层 ResponseWriter，绕过 cw.Write：心跳不能触发 beforeFirstWrite，
// 否则首字时间会被记成第一次心跳的时间。
func writeKiroKeepalive(cw *antigravityClientWriter, outputProtocol kiroOutputProtocol) bool {
	if cw.disconnected {
		return false
	}
	frame := ": ping\n\n"
	if outputProtocol != kiroOutputResponses && outputProtocol != kiroOutputChatCompletions {
		frame = "event: ping\ndata: {\"type\": \"ping\"}\n\n"
	}
	if _, err := io.WriteString(cw.w, frame); err != nil {
		cw.markDisconnected()
		return false
	}
	if cw.flusher != nil {
		cw.flusher.Flush()
	}
	return true
}
