package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openaivideo"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type poolVideoSink struct {
	UsageLogRepository
	ids         []int64
	generations []string
	rows        []PoolSample
}

func (*poolVideoSink) PoolEventsEnabled() bool { return true }
func (s *poolVideoSink) BeginPoolAttempt(id int64, gen string, _ time.Time) {
	s.ids = append(s.ids, id)
	s.generations = append(s.generations, gen)
}
func (s *poolVideoSink) EnqueuePoolEvent(r PoolSample) { s.rows = append(s.rows, r) }

func TestCodexPoolVideoReadPerTurn(t *testing.T) {
	const file = "file-00112233445566778899eeff"
	for _, when := range []string{"before_upload", "during_upload", "after_first", "second_429"} {
		t.Run(when, func(t *testing.T) {
			repo := &poolSendRepo{denied: when == "before_upload"}
			sink := new(poolVideoSink)
			turns := 0
			upstream := &scriptedVideoUpstream{}
			upstream.handler = func(req *http.Request, body []byte, _ int) (*http.Response, error) {
				reply := func(code int, data string) (*http.Response, error) {
					return &http.Response{Request: req, StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(data))}, nil
				}
				switch {
				case req.URL.Path == "/backend-api/files":
					return reply(200, `{"status":"success","file_id":"file_remote_synthetic","upload_url":"https://upload.blob.core.windows.net/videos/clip.mp4?sig=synthetic"}`)
				case req.Method == http.MethodPut:
					return reply(201, "")
				case req.URL.Path == "/backend-api/files/file_remote_synthetic/uploaded":
					repo.denied = when == "during_upload"
					return reply(200, `{"status":"success","download_url":"https://files.oaiusercontent.com/clip.mp4"}`)
				case req.URL.String() == chatgptCodexURL:
					turns++
					if turns > 1 {
						return reply(429, `{"error":{"code":"account_rate_limit_exceeded"}}`)
					}
					repo.denied = when == "after_first"
					return reply(200, `{"id":"resp_turn_1","object":"response","status":"completed","model":"gpt-6-luna","output":[{"id":"fc_1","type":"function_call","call_id":"call_vr_1","name":"video_read","arguments":"{\"start\":0,\"end\":1,\"fps\":1}"}],"usage":{"input_tokens":110,"output_tokens":20,"total_tokens":130}}`)
				case req.URL.Path == "/backend-api/ps/mcp":
					if req.Method == http.MethodDelete {
						return reply(204, "")
					}
					switch gjson.GetBytes(body, "method").String() {
					case "initialize":
						res, _ := reply(200, `{"jsonrpc":"2.0","id":0,"result":{"protocolVersion":"2025-06-18"}}`)
						res.Header.Set("Mcp-Session-Id", "synthetic")
						return res, nil
					case "notifications/initialized":
						return reply(202, "")
					case "tools/call":
						return reply(200, `{"jsonrpc":"2.0","id":1,"result":{"isError":false,"content":[{"type":"image","mimeType":"image/png","data":"`+testVideoFrameBase64+`"}]}}`)
					}
				}
				t.Fatalf("unexpected video request %s", req.URL.Path)
				return nil, nil
			}
			cfg := new(config.Config)
			cfg.Gateway.CodexVideoReadBridgeEnabled = true
			svc := &OpenAIGatewayService{accountRepo: repo, usageLogRepo: sink, httpUpstream: upstream, cfg: cfg, poolGuard: poolGuardRequired}
			a := newOAuthVideoAccount(5, nil)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			body := testHostedVideoRequestJSON("gpt-6-luna", file)
			ctx := WithCodexPoolOriginalModel(context.Background(), "gpt-6-astra")
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body)).WithContext(openaivideo.WithFile(ctx, file, testVideoMP4Bytes()))
			p := svc.BeginPoolCapture(c, "gpt-6-astra", "responses_http", false, nil)
			p.Selection(nil, false)
			res, err := svc.Forward(c.Request.Context(), c, a, body)
			p.CompleteForward(c, res, err)
			p.Finish(c)
			if when == "second_429" {
				require.Equal(t, 429, rec.Code, "%v", err)
				require.Equal(t, 2, turns)
			} else {
				require.ErrorIs(t, err, errPoolModelDenied)
				var replay *UpstreamFailoverError
				require.NotErrorAs(t, err, &replay)
				require.Equal(t, 503, rec.Code)
				if when == "before_upload" {
					require.Empty(t, upstream.snapshot())
				}
				if when == "after_first" {
					require.Equal(t, 1, turns)
				} else {
					require.Zero(t, turns)
				}
			}
			if turns > 0 {
				require.NotNil(t, res)
				require.Equal(t, 110, res.Usage.InputTokens)
			}
			require.Len(t, sink.ids, turns)
			for i, id := range sink.ids {
				require.Equal(t, a.ID, id)
				require.Equal(t, CodexPoolGeneration(a), sink.generations[i])
			}
			// No matching stored account sample: the independent denominator
			// forces a gap. Uploads, frame tools and denied sends do not count.
			for _, row := range sink.rows {
				require.Zero(t, row.AccountID)
				require.Empty(t, row.Kind)
			}
		})
	}
}
