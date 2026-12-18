//go:build unit

package service

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type poolSampleSink struct{ rows []PoolSample }

func (*poolSampleSink) PoolEventsEnabled() bool                   { return true }
func (*poolSampleSink) BeginPoolAttempt(int64, string, time.Time) {}
func (s *poolSampleSink) EnqueuePoolEvent(r PoolSample)           { s.rows = append(s.rows, r) }

func TestPoolEventTerminalEvidence(t *testing.T) {
	const done = `{"type":"response.completed","response":{"model":"gpt-6-luna","status":"completed"}}`
	for _, tc := range []struct {
		name, payload, sent, kind string
		ok                        bool
	}{
		{"explicit_done", `{"type":"response.done","response":{"model":"gpt-6-luna","status":"completed"}}`, "gpt-6-astra", "astra_to_luna", true},
		{"confirmed", done, "gpt-6.3-astra", "astra_to_luna", true},
		{"active_mapping", done, "gpt-6-luna", "model_hint", true},
		{"missing_send", done, "", "model_hint", true},
		{"no_terminal", `{"type":"response.created","response":{"model":"gpt-6-luna"}}`, "gpt-6-astra", "model_hint", true},
		{"missing_model", `{"type":"response.completed","response":{"status":"completed"}}`, "gpt-6-astra", "model_hint", true},
		{"duplicate", `{"type":"response.completed","response":{"model":"gpt-6-luna","model":"gpt-6-astra"}}`, "gpt-6-astra", "model_hint", true},
		{"ambiguous_status", `{"type":"response.completed","response":{"status":"completed","model":"gpt-6-luna","status":"failed"}}`, "gpt-6-astra", "model_hint", true},
		{"conflicting_fields", `{"type":"response.completed","model":"gpt-6-astra","response":{"model":"gpt-6-luna"}}`, "gpt-6-astra", "model_hint", true},
		{"disconnected", done, "gpt-6-astra", "model_hint", false},
		{"stream_429", `{"type":"response.failed","response":{"error":{"status":429,"code":"rate_limit_exceeded","scope":"account"}}}`, "gpt-6-astra", "account_rate", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := new(poolSampleSink)
			p := &PoolCapture{sink: s, current: &PoolSample{PoolIncident: PoolIncident{Requested: "gpt-6", Mapped: "gpt-6-astra", Sent: tc.sent, Generation: "synthetic"}}, confirmed: true}
			p.evidence.observe([]byte(tc.payload), "")
			p.finishAttempt(nil, tc.ok)
			require.Equal(t, tc.kind, s.rows[0].Kind)
		})
	}
	require.Empty(t, poolSafeModel("private-model-123"))
	require.Empty(t, poolSafeModel("gpt-6-astra-credential"))
	require.Equal(t, "gpt-6.2-astra", poolSafeModel("private-name/gpt-6.2-astra"))
}

func TestPoolEvent429Kinds(t *testing.T) {
	for code, kind := range map[string]string{
		"insufficient_quota": "quota", "billing_hard_limit_reached": "billing", "concurrency_limit_exceeded": "concurrency",
		"server_overloaded": "overload", "model_rate_limit_exceeded": "model_rate", "rate_limit_exceeded": "unknown_429",
		"account_rate_limit_exceeded": "account_rate", "PRIVATE_DETAIL": "unknown_429",
	} {
		require.Equal(t, kind, pool429Kind(http.Header{}, []byte(`{"error":{"code":"`+code+`","message":"PRIVATE_ERROR"}}`)))
	}
	require.Equal(t, "unknown_429", pool429Kind(nil, []byte(`{"error":{"code":"account_rate_limit_exceeded","scope":"user"}}`)))
	require.Equal(t, "model_rate", pool429Kind(nil, []byte(`{"error":{"code":"rate_limit_exceeded","scope":"model"}}`)))
}

func TestPoolEventFirstVisibleFlush(t *testing.T) {
	for _, delta := range []string{
		`{"type":"response.output_text.delta","delta":"word"}`,
		`{"type":"content_block_delta","delta":{"type":"text_delta","text":"word"}}`,
		`{"choices":[{"delta":{"content":"word"}}]}`,
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		w := &poolOutputWriter{ResponseWriter: c.Writer, start: time.Now().Add(-time.Second)}
		_, _ = w.WriteString(": heartbeat\n\ndata: {\"type\":\"response.created\"}\n\ndata: {\"type\":\"response.reasoning.delta\",\"delta\":\"internals\"}\n\n")
		w.Flush()
		require.Nil(t, w.first())
		_, _ = w.WriteString("da")
		_, _ = w.Write([]byte("ta: " + delta + "\n\n"))
		require.Nil(t, w.first())
		w.Flush()
		require.NotNil(t, w.first())
		require.GreaterOrEqual(t, *w.first(), int64(1000))
	}
}

type poolCompatSink struct {
	UsageLogRepository
	poolSampleSink
}

func TestPoolEventCompatBufferedForward(t *testing.T) {
	const done = "data: " + `{"type":"response.completed","response":{"model":"gpt-6-luna","status":"completed","output":[]}}` + "\n\n"
	for _, proto := range []string{"messages", "chat_completions"} {
		for _, tc := range []struct {
			name, prefix, kind string
			stream             bool
		}{
			{"buffered", "", "astra_to_luna", false},
			{"buffered_conflict", "event: response.failed\n", "model_hint", false},
			{"stream", "event: response.completed\n", "astra_to_luna", true},
			{"stream_conflict", "event: response.failed\n", "model_hint", true},
		} {
			t.Run(proto+"/"+tc.name, func(t *testing.T) {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				path := "/v1/messages"
				if proto == "chat_completions" {
					path = "/v1/chat/completions"
				}
				c.Request = httptest.NewRequest(http.MethodPost, path, nil)
				sink := new(poolCompatSink)
				s := &OpenAIGatewayService{usageLogRepo: sink, httpUpstream: poolResponsesFixture{data: tc.prefix + done, sse: true}, cfg: rawChatCompletionsTestConfig()}
				p := s.BeginPoolCapture(c, "gpt-6-astra", proto, tc.stream, nil)
				p.Selection(nil, false)
				p.Map("gpt-6-astra")
				a := bufferedHostedItemsOAuthAccount()
				body := []byte(`{"model":"gpt-6-astra","max_tokens":64,"stream":false,"messages":[{"role":"user","content":"sample"}]}`)
				if tc.stream {
					body = []byte(`{"model":"gpt-6-astra","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"sample"}]}`)
				}
				var result *OpenAIForwardResult
				var err error
				if proto == "messages" {
					result, err = s.ForwardAsAnthropic(c.Request.Context(), c, a, body, "", "")
				} else {
					result, err = s.ForwardAsChatCompletions(c.Request.Context(), c, a, body, "", "")
				}
				p.CompleteForward(c, result, err)
				p.Finish(c)
				require.NoError(t, err)
				require.Len(t, sink.rows, 2)
				require.Equal(t, tc.kind, sink.rows[0].Kind, "%+v", sink.rows[0])
				require.Nil(t, sink.rows[0].FirstTextMS)
			})
		}
	}
}

func TestPoolEventRejectsAmbiguousTerminal(t *testing.T) {
	const done = `{"type":"response.completed","response":{"status":"completed","model":"gpt-6-luna"}}`
	const noModel = `{"type":"response.completed","response":{"status":"completed"}}`
	for name, frames := range map[string][]string{
		"done_without_status":    {`{"type":"response.done","response":{"model":"gpt-6-luna"}}`},
		"incomplete_details":     {`{"status":"completed","incomplete_details":{"reason":"limit"},"model":"gpt-6-luna"}`},
		"outer_failed":           {`{"type":"response.completed","status":"failed","response":{"status":"completed","model":"gpt-6-luna"}}`},
		"outer_incomplete":       {`{"type":"response.done","status":"incomplete","response":{"model":"gpt-6-luna"}}`},
		"nested_failed":          {`{"status":"completed","response":{"status":"failed","model":"gpt-6-luna"}}`},
		"nonstream_outer_failed": {`{"status":"failed","response":{"status":"completed","model":"gpt-6-luna"}}`},
		"null_status":            {`{"type":"response.completed","response":{"status":null,"model":"gpt-6-luna"}}`},
		"numeric_status":         {`{"type":"response.completed","status":200,"response":{"status":"completed","model":"gpt-6-luna"}}`},
		"empty_status":           {`{"type":"response.completed","status":"","model":"gpt-6-luna"}`},
		"null_type":              {`{"type":null,"status":"completed","model":"gpt-6-luna"}`},
		"nested_failure_type":    {`{"type":"response.completed","response":{"type":"response.failed","model":"gpt-6-luna"}}`},
		"outer_error":            {`{"status":"completed","error":"failed","model":"gpt-6-luna"}`},
		"nested_error":           {`{"type":"response.completed","response":{"error":false,"model":"gpt-6-luna"}}`},
		"status_code":            {`{"type":"response.completed","response":{"status_code":500,"model":"gpt-6-luna"}}`},
		"nested_array":           {`{"type":"response.completed","model":"gpt-6-luna","response":[]}`},
		"first_missing":          {noModel, done},
		"last_missing":           {done, noModel},
		"same_terminal_twice":    {done, done},
		"prior_failed":           {`{"status":"failed"}`, done},
		"typed_after_bare":       {`{"status":"completed"}`, done},
		"created_model_only":     {`{"type":"response.created","response":{"model":"gpt-6-luna"}}`, noModel},
		"model_only_on_wrapper":  {`{"type":"response.completed","model":"gpt-6-luna","response":{"status":"completed"}}`},
	} {
		t.Run(name, func(t *testing.T) {
			sink := new(poolSampleSink)
			p := &PoolCapture{sink: sink, current: &PoolSample{PoolIncident: PoolIncident{Requested: "gpt-6", Mapped: "gpt-6-astra", Sent: "gpt-6-astra", Generation: "synthetic"}}, confirmed: true}
			observer := upstreamResponseModelObserver{pool: p}
			for _, frame := range frames {
				observer.ObserveOpenAI([]byte(frame), "")
			}
			p.finishAttempt(nil, true)
			row := sink.rows[0]
			require.Equal(t, "model_hint", row.Kind)
			require.False(t, row.Terminal)
			require.Equal(t, "unknown", row.Outcome)
			if len(frames) > 1 && name != "created_model_only" {
				require.True(t, row.Conflict)
			}
		})
	}
}

func TestPoolEventAmbiguous429(t *testing.T) {
	for name, body := range map[string]string{
		"escaped_duplicate":   `{"error":{"sco\u0070e":"account","scope":"model","code":"rate_limit_exceeded"}}`,
		"duplicate_scope":     `{"error":{"scope":"account","scope":"user","code":"rate_limit_exceeded"}}`,
		"duplicate_same":      `{"error":{"scope":"account","scope":"account","code":"rate_limit_exceeded"}}`,
		"duplicate_code":      `{"error":{"code":"account_rate_limit_exceeded","code":"model_rate_limit_exceeded"}}`,
		"duplicate_type":      `{"error":{"code":"account_rate_limit_exceeded","type":"rate_limit_exceeded","type":"billing_not_active"}}`,
		"duplicate_error":     `{"error":{"code":"account_rate_limit_exceeded"},"error":{"scope":"user"}}`,
		"contradictory_scope": `{"error":{"code":"account_rate_limit_exceeded","scope":"model"}}`,
		"contradictory_model": `{"error":{"code":"model_rate_limit_exceeded","scope":"account"}}`,
		"contradictory_type":  `{"error":{"code":"account_rate_limit_exceeded","type":"concurrency_limit_exceeded"}}`,
		"unknown_type":        `{"error":{"code":"account_rate_limit_exceeded","type":"user_limit"}}`,
		"null_scope":          `{"error":{"code":"account_rate_limit_exceeded","scope":null}}`,
		"wrong_status":        `{"error":{"code":"account_rate_limit_exceeded","status":403}}`,
		"outer_scope":         `{"scope":"user","error":{"code":"account_rate_limit_exceeded"}}`,
		"two_errors":          `{"error":{"scope":"user"},"response":{"error":{"code":"account_rate_limit_exceeded"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, "unknown_429", pool429Kind(nil, []byte(body)))
			var e poolTerminalEvidence
			e.observe([]byte(`{"type":"response.failed","status_code":429,"response":`+body+`}`), "")
			require.Equal(t, "unknown_429", e.kind)
		})
	}
}

type poolResponsesFixture struct {
	HTTPUpstream
	data string
	sse  bool
}

func (u poolResponsesFixture) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	resp := bufferedHostedItemsSSEResponse(u.data)
	resp.Request = req
	if !u.sse {
		resp.Header.Set("Content-Type", "application/json")
	}
	return resp, nil
}

func TestPoolEventResponsesForward(t *testing.T) {
	const delta = "data: " + `{"type":"response.output_text.delta","delta":"ok"}` + "\n\n"
	const done = "data: " + `{"type":"response.completed","response":{"id":"resp_fixture","status":"completed","model":"gpt-6-luna","output":[],"usage":{"input_tokens":1,"output_tokens":1}}}` + "\n\n"
	const conflict = "event: response.failed\n" + done
	const jsonBody = `"model":"gpt-6-luna","usage":{"input_tokens":1,"output_tokens":1},"output":[]`
	for _, tc := range []struct {
		name, data          string
		stream, sse, strong bool
	}{
		{"json_completed", `{"status":"completed","error":null,` + jsonBody + `}`, false, false, true},
		{"json_missing", `{` + jsonBody + `}`, false, false, false},
		{"json_failed", `{"status":"failed",` + jsonBody + `}`, false, false, false},
		{"json_conflict", `{"type":"response.completed","status":"failed","response":{"status":"completed",` + jsonBody + `}}`, false, false, false},
		{"sse_buffered", delta + done, false, true, true},
		{"sse_buffered_conflict", delta + conflict, false, true, false},
		{"sse_buffered_missing_first", delta + "data: " + `{"type":"response.completed","response":{"status":"completed"}}` + "\n\n" + done, false, true, false},
		{"sse_buffered_twice", delta + done + done, false, true, false},
		{"sse_stream", delta + done, true, true, true},
		{"sse_stream_conflict", delta + conflict, true, true, false},
		{"passthrough_conflict", delta + conflict, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := newOpenAIImageGenerationControlTestContext(true, "codex_cli_rs/0.144.1")
			s := newOpenAIImageGenerationControlTestService(nil)
			sink := new(poolCompatSink)
			s.httpUpstream = poolResponsesFixture{data: tc.data, sse: tc.sse}
			s.usageLogRepo = sink
			p := s.BeginPoolCapture(c, "gpt-6-astra", "responses_http", tc.stream, nil)
			p.Selection(nil, false)
			p.Map("gpt-6-astra")
			body := []byte(`{"model":"gpt-6-astra","stream":false,"input":"sample","instructions":"test"}`)
			if tc.stream {
				body = []byte(`{"model":"gpt-6-astra","stream":true,"input":"sample","instructions":"test"}`)
			}
			account := bufferedHostedItemsOAuthAccount()
			if tc.name == "passthrough_conflict" {
				account.Extra = map[string]any{"openai_passthrough": true}
			}
			result, err := s.Forward(c.Request.Context(), c, account, body)
			p.CompleteForward(c, result, err)
			p.Finish(c)
			require.NoError(t, err, rec.Body.String())
			require.Equal(t, 200, rec.Code)
			require.Len(t, sink.rows, 2)
			row := sink.rows[0]
			require.Equal(t, tc.strong, row.Terminal, "%+v", row)
			if tc.strong {
				require.Equal(t, "astra_to_luna", row.Kind)
			} else {
				require.Equal(t, "model_hint", row.Kind)
			}
			if !tc.stream {
				require.Nil(t, row.FirstTextMS)
			}
		})
	}
}

type poolAttemptSink struct {
	poolCompatSink
	started []string
}

func (s *poolAttemptSink) BeginPoolAttempt(_ int64, gen string, _ time.Time) {
	s.started = append(s.started, gen)
}

func TestPoolEventCompactIsolation(t *testing.T) {
	sink := new(poolAttemptSink)
	s := &OpenAIGatewayService{usageLogRepo: sink}
	account := bufferedHostedItemsOAuthAccount()
	for _, mode := range []string{"native", "legacy", "subpath", "v2", "outbound_compact", "native", "unverified"} {
		c, _ := newOpenAIImageGenerationControlTestContext(true, "fixture")
		switch mode {
		case "legacy":
			c.Request.URL.Path += "/compact"
		case "subpath":
			c.Request.URL.Path += "/compact/subpath"
		case "v2":
			MarkOpenAINativeCompactionV2(c)
		}
		p := s.BeginPoolCapture(c, "gpt-6", "responses_http", true, nil)
		if mode == "legacy" || mode == "subpath" || mode == "v2" {
			require.Nil(t, p)
			require.Nil(t, poolCapture(c.Request.Context()))
			continue
		}
		p.Selection(nil, false)
		req := httptest.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", nil)
		req.Header.Set("ChatGPT-Account-Id", account.GetChatGPTAccountID())
		req.Header.Set("Authorization", "Bearer "+account.GetOpenAIAccessToken())
		if mode == "outbound_compact" {
			req.URL.Path += "/compact"
		} else if mode == "unverified" {
			req.URL.Host = "fixture.invalid"
		}
		p.startAttempt(req, account)
		p.Finish(c)
	}
	gen := CodexPoolGeneration(account)
	require.NotEmpty(t, gen)
	require.Equal(t, []string{gen, gen, ""}, sink.started)
	var attempts []string
	for _, row := range sink.rows {
		if row.AccountID != 0 {
			attempts = append(attempts, row.Generation)
		}
	}
	require.Equal(t, sink.started, attempts)
}

func TestPoolEventCompositeTargetAndChannel(t *testing.T) {
	for _, route := range []struct{ target, channel, kind string }{
		{"gpt-6-luna", "gpt-6-astra", "model_hint"},
		{"gpt-6-astra", "gpt-6-luna", "model_hint"},
		{"unrecognized-route", "gpt-6-astra", "model_hint"},
		{"gpt-6-astra", "gpt-6-astra", "astra_to_luna"},
	} {
		t.Run(route.target+"/"+route.channel, func(t *testing.T) {
			c, _ := newOpenAIImageGenerationControlTestContext(true, "fixture")
			ctx := WithCompositeRouteDecision(c.Request.Context(), CompositeRouteDecision{
				Matched: true, PublicModel: "gpt-6", UpstreamModel: route.target, Source: CompositeRouteSourceExplicit, TargetPlatform: PlatformOpenAI,
			})
			c.Request = c.Request.WithContext(ctx)
			sink := new(poolCompatSink)
			s := &OpenAIGatewayService{usageLogRepo: sink}
			p := s.BeginPoolCapture(c, route.target, "responses_http", false, nil)
			p.Map(route.channel)
			row := p.base
			row.Sent = "gpt-6-astra"
			row.Generation = "synthetic"
			p.current = &row
			p.confirmed = true
			p.evidence.observe([]byte(`{"model":"gpt-6-luna","status":"completed"}`), "")
			p.finishAttempt(nil, true)
			require.Equal(t, route.kind, sink.rows[0].Kind)
			require.Equal(t, route.channel, sink.rows[0].Mapped)
			require.Equal(t, "gpt-6", sink.rows[0].Requested)
		})
	}
}
