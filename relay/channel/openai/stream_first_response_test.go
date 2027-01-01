package openai

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHasOpenAIStreamOutput(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		data string
		want bool
	}{
		{
			name: "role and empty content keepalive chunk",
			data: `{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1700000005,"model":"gpt-4o","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`,
			want: false,
		},
		{
			name: "role only chunk",
			data: `{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1700000000,"model":"gpt-4o","choices":[{"index":0,"delta":{"role":"assistant"}}]}`,
			want: false,
		},
		{
			name: "null content and empty tool calls",
			data: `{"choices":[{"index":0,"delta":{"role":"assistant","content":null,"reasoning_content":null,"tool_calls":[]},"finish_reason":null}]}`,
			want: false,
		},
		{
			name: "usage only chunk with empty choices",
			data: `{"id":"chatcmpl-1","choices":[],"usage":{"prompt_tokens":100,"completion_tokens":0,"total_tokens":100}}`,
			want: false,
		},
		{
			name: "zero output content filter terminal chunk",
			data: `{"choices":[{"index":0,"delta":{"content":""},"finish_reason":"content_filter"}],"usage":{"prompt_tokens":100,"completion_tokens":0,"total_tokens":100}}`,
			want: false,
		},
		{
			name: "legacy completions empty text",
			data: `{"choices":[{"index":0,"text":"","finish_reason":null}]}`,
			want: false,
		},
		{
			name: "inline error object",
			data: `{"error":{"message":"upstream failed","type":"server_error"}}`,
			want: false,
		},
		{
			name: "non-json payload",
			data: `not-json`,
			want: false,
		},
		{
			name: "text content token",
			data: `{"choices":[{"index":0,"delta":{"content":"Hello"}}]}`,
			want: true,
		},
		{
			name: "whitespace content token",
			data: `{"choices":[{"index":0,"delta":{"content":" "}}]}`,
			want: true,
		},
		{
			name: "reasoning_content token",
			data: `{"choices":[{"index":0,"delta":{"reasoning_content":"The"}}]}`,
			want: true,
		},
		{
			name: "reasoning alias token",
			data: `{"choices":[{"index":0,"delta":{"reasoning":"Step 1"}}]}`,
			want: true,
		},
		{
			name: "reasoning_details array",
			data: `{"choices":[{"index":0,"delta":{"reasoning_details":[{"type":"reasoning.text","text":"step"}]}}]}`,
			want: true,
		},
		{
			name: "refusal token",
			data: `{"choices":[{"index":0,"delta":{"refusal":"I cannot help with that."}}]}`,
			want: true,
		},
		{
			name: "tool_calls chunk",
			data: `{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":""}}]}}]}`,
			want: true,
		},
		{
			name: "legacy function_call chunk",
			data: `{"choices":[{"index":0,"delta":{"function_call":{"name":"get_weather","arguments":""}}}]}`,
			want: true,
		},
		{
			name: "audio chunk",
			data: `{"choices":[{"index":0,"delta":{"audio":{"id":"audio_1","data":"//uQ"}}}]}`,
			want: true,
		},
		{
			name: "annotations chunk",
			data: `{"choices":[{"index":0,"delta":{"annotations":[{"type":"url_citation"}]}}]}`,
			want: true,
		},
		{
			name: "multimodal content array",
			data: `{"choices":[{"index":0,"delta":{"content":[{"type":"text","text":"Hi"}]}}]}`,
			want: true,
		},
		{
			name: "legacy completions non-empty text",
			data: `{"choices":[{"index":0,"text":"Hello"}]}`,
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, hasOpenAIStreamOutput(tt.data))
		})
	}
}

func TestOpenAIStreamDeliversDeltaBeforeNextEvent(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	for _, upstream := range []struct {
		name   string
		handle func(*gin.Context, *relaycommon.RelayInfo, *http.Response) (*dto.Usage, *types.NewAPIError)
		first  string
		finish string
	}{
		{
			name:   "chat",
			handle: OaiStreamHandler,
			first:  `data: {"id":"chat-1","choices":[{"index":0,"delta":{"content":"hello"}}]}`,
			finish: `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
				`data: {"choices":[],"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5}}` + "\n\ndata: [DONE]",
		},
		{
			name:   "responses",
			handle: OaiResponsesToChatStreamHandler,
			first:  `data: {"type":"response.output_text.delta","output_index":0,"delta":"hello"}`,
			finish: `data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}}}`,
		},
	} {
		for _, client := range []struct {
			format types.RelayFormat
			delta  string
			end    string
		}{
			{types.RelayFormatOpenAI, `"content":"hello"`, "data: [DONE]"},
			{types.RelayFormatClaude, `"text":"hello"`, "event: message_stop"},
			{types.RelayFormatGemini, `"text":"hello"`, `"finishReason":"STOP"`},
		} {
			t.Run(upstream.name+"/"+string(client.format), func(t *testing.T) {
				// Hold back the next event until the HTTP client reads a complete
				// delta. Keep the pipe open even after the protocol terminal.
				pr, pw := io.Pipe()
				body := struct {
					io.Reader
					io.Closer
				}{io.MultiReader(strings.NewReader(upstream.first+"\n\n"), pr), pr}
				gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					c, _ := gin.CreateTestContext(w)
					c.Request = r
					info := &relaycommon.RelayInfo{
						ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gpt-test"},
						RelayMode:   relayconstant.RelayModeChatCompletions, RelayFormat: client.format,
						IsStream: true, DisablePing: true, ShouldIncludeUsage: true,
					}
					usage, apiErr := upstream.handle(c, info, &http.Response{Body: body})
					assert.Nil(t, apiErr)
					if assert.NotNil(t, usage) {
						assert.Equal(t, 5, usage.TotalTokens)
					}
				}))
				defer gateway.Close()
				defer pw.Close()

				httpClient := &http.Client{Timeout: 3 * time.Second}
				resp, err := httpClient.Post(gateway.URL, "application/json", nil)
				require.NoError(t, err, "no response before the next upstream event")
				defer resp.Body.Close()
				reader := bufio.NewReader(resp.Body)
				var received strings.Builder
				for !strings.Contains(received.String(), client.delta) || !strings.HasSuffix(received.String(), "\n\n") {
					line, err := reader.ReadString('\n')
					require.NoError(t, err, "missing delta before the next upstream event")
					received.WriteString(line)
				}
				assert.NotContains(t, received.String(), client.end)
				_, err = io.WriteString(pw, upstream.finish+"\n\n")
				require.NoError(t, err)
				final, err := io.ReadAll(reader)
				require.NoError(t, err, "the terminal event must finish the stream without upstream EOF")
				received.Write(final)
				assert.Equal(t, 1, strings.Count(received.String(), client.delta))
				assert.Equal(t, 1, strings.Count(received.String(), client.end))
				if client.format == types.RelayFormatClaude {
					assert.Equal(t, 1, strings.Count(received.String(), "event: message_start"))
				}
			})
		}
	}
}

func TestOaiStreamHandlerClaudeDeliversMixedDeltasBeforeUpstreamContinues(t *testing.T) {
	previous := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previous })

	const first = `data: {"id":"chat-1","model":"gpt-test","choices":[{"delta":{"reasoning":"thinking now","content":"looking now","tool_calls":[{"index":5,"function":{"name":"lookup","arguments":"{\"q\":"}}]}}]}` + "\n\n"
	pr, pw := io.Pipe()
	body := struct {
		io.Reader
		io.Closer
	}{io.MultiReader(strings.NewReader(first), pr), pr}
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, _ := gin.CreateTestContext(w)
		c.Request = r
		info := &relaycommon.RelayInfo{
			ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gpt-test"},
			RelayFormat: types.RelayFormatClaude, IsStream: true, DisablePing: true,
		}
		usage, apiErr := OaiStreamHandler(c, info, &http.Response{Body: body})
		assert.Nil(t, apiErr)
		if assert.NotNil(t, usage) {
			assert.Equal(t, 11, usage.TotalTokens)
		}
	}))
	defer gateway.Close()
	defer pw.Close()

	httpClient := &http.Client{Timeout: 3 * time.Second}
	resp, err := httpClient.Post(gateway.URL+"/v1/messages", "application/json", nil)
	require.NoError(t, err)
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	var events []dto.ClaudeResponse
	readThrough := func(deltaType, value string) int {
		t.Helper()
		for {
			line, err := reader.ReadString('\n')
			require.NoError(t, err, "missing %s before next upstream event", deltaType)
			data, ok := strings.CutPrefix(line, "data: ")
			if !ok {
				continue
			}
			var event dto.ClaudeResponse
			require.NoError(t, common.UnmarshalJsonStr(data, &event))
			blank, err := reader.ReadString('\n')
			require.NoError(t, err)
			require.Equal(t, "\n", blank, "SSE event must have its delimiter")
			require.NotEqual(t, "message_stop", event.Type)
			events = append(events, event)
			if event.Delta != nil && event.Delta.Type == deltaType {
				var got *string
				switch deltaType {
				case "input_json_delta":
					got = event.Delta.PartialJson
				case "text_delta":
					got = event.Delta.Text
				}
				require.NotNil(t, got)
				require.Equal(t, value, *got)
				return event.GetIndex()
			}
		}
	}
	firstToolIndex := readThrough("input_json_delta", `{"q":`)
	require.Len(t, events, 9)
	assert.Equal(t, "message_start", events[0].Type)
	require.NotNil(t, events[2].Delta)
	require.NotNil(t, events[2].Delta.Thinking)
	assert.Equal(t, "thinking now", *events[2].Delta.Thinking)
	require.NotNil(t, events[5].Delta)
	require.NotNil(t, events[5].Delta.Text)
	assert.Equal(t, "looking now", *events[5].Delta.Text)
	require.NotNil(t, events[7].ContentBlock)
	assert.Equal(t, "lookup", events[7].ContentBlock.Name)
	assert.NotEmpty(t, events[7].ContentBlock.Id)
	assert.Equal(t, 2, firstToolIndex)

	_, err = io.WriteString(pw, `data: {"choices":[{"delta":{"content":"still looking"}}]}`+"\n\n")
	require.NoError(t, err)
	textIndex := readThrough("text_delta", "still looking")
	assert.Equal(t, 3, textIndex)
	beforeContinuation := len(events)
	_, err = io.WriteString(pw, `data: {"choices":[{"delta":{"tool_calls":[{"index":5,"id":"call-late","function":{"arguments":"42}"}}]},"finish_reason":"tool_calls"}]}`+"\n\n")
	require.NoError(t, err)
	assert.Equal(t, firstToolIndex, readThrough("input_json_delta", "42}"))
	require.Len(t, events[beforeContinuation:], 2)
	assert.Equal(t, "content_block_stop", events[beforeContinuation].Type)
	assert.Equal(t, textIndex, events[beforeContinuation].GetIndex())

	_, err = io.WriteString(pw, `data: {"choices":[],"usage":{"prompt_tokens":8,"completion_tokens":3,"total_tokens":11}}`+"\n\ndata: [DONE]\n\n")
	require.NoError(t, err)
	final, err := io.ReadAll(reader)
	require.NoError(t, err, "[DONE] should finish without waiting for upstream EOF")
	requireOrderedSubstrings(t, string(final), "event: content_block_stop", `"index":2`, "event: message_delta", "event: message_stop")
	assert.Equal(t, 1, strings.Count(string(final), "event: content_block_stop"))
	assert.Contains(t, string(final), `"stop_reason":"tool_use"`)
	assert.Contains(t, string(final), `"output_tokens":3`)
	assert.Equal(t, 1, strings.Count(string(final), "event: message_stop"))
}

func TestOaiStreamHandlerFinalDeltaAndUsage(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	const final = `data: {"id":"chat-1","choices":[{"index":0,"delta":{"content":"last"},"finish_reason":"stop"}]}`
	const usage = `"usage":{"prompt_tokens":7,"completion_tokens":2,"total_tokens":9}`
	for _, tt := range []struct {
		name   string
		format types.RelayFormat
		frames string
		end    string
	}{
		{"mixed usage", types.RelayFormatOpenAI, strings.TrimSuffix(final, "}") + "," + usage + "}", `"finish_reason":"stop"`},
		{"penultimate usage", types.RelayFormatOpenAI, final + "\n\ndata: {\"choices\":[]," + usage + "}\n\ndata: {\"choices\":[]}", `"finish_reason":"stop"`},
		{"claude without usage", types.RelayFormatClaude, final, "event: message_stop"},
		{"gemini without usage", types.RelayFormatGemini, final, `"finishReason":"STOP"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, recorder, resp, info := newResponsesChatTestContext(t, tt.frames+"\n\ndata: [DONE]\n\n", true)
			info.RelayMode = relayconstant.RelayModeChatCompletions
			info.RelayFormat = tt.format
			info.ShouldIncludeUsage = false
			got, apiErr := OaiStreamHandler(c, info, resp)
			require.Nil(t, apiErr)
			require.NotNil(t, got)
			body := recorder.Body.String()
			assert.Equal(t, 1, strings.Count(body, `"last"`))
			assert.Equal(t, 1, strings.Count(body, tt.end))
			if tt.format == types.RelayFormatOpenAI {
				assert.Equal(t, 9, got.TotalTokens)
				assert.NotContains(t, body, `"usage"`)
				assert.Equal(t, 1, strings.Count(body, "data: [DONE]"))
			}
		})
	}
}

func TestOaiStreamHandlerClaudeSummary(t *testing.T) {
	previous := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previous })
	const start = `data: {"id":"summary","model":"gpt-test","choices":[],"usage":{"prompt_tokens":42,"prompt_tokens_details":{"cached_tokens":8}}}` + "\n\n"
	const first = `data: {"choices":[{"delta":{"content":"first"}}]}` + "\n\n"
	const interim = `data: {"choices":[],"usage":{"completion_tokens":1}}` + "\n\n"
	const last = `data: {"choices":[{"delta":{"content":"last"},"finish_reason":"length"}]}` + "\n\n"
	const usage = `data: {"choices":[],"usage":{"completion_tokens":3}}` + "\n\n"
	const tool = `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n"
	for _, tc := range []struct {
		name, frames, reason string
		want                 []string
	}{
		{"usage before and between deltas", first + interim + last + usage + "data: [DONE]\n\n", "max_tokens", []string{`"text":"first"`, `"text":"last"`}},
		{"finish and usage without DONE", tool + usage, "tool_use", []string{`"name":"lookup"`, `"partial_json":"{}"`}},
		{"DONE without finish reason", first + usage + "data: [DONE]\n\n", "end_turn", []string{`"text":"first"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, w, resp, info := newResponsesChatTestContext(t, start+tc.frames, true)
			info.RelayFormat = types.RelayFormatClaude
			info.SetEstimatePromptTokens(413000)
			got, apiErr := OaiStreamHandler(c, info, resp)
			require.Nil(t, apiErr)
			require.NotNil(t, got)
			assert.Equal(t, 42, got.PromptTokens)
			assert.Equal(t, 3, got.CompletionTokens)
			assert.Equal(t, 45, got.TotalTokens)
			assert.False(t, common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens))
			body := w.Body.String()
			assert.Equal(t, 1, strings.Count(body, "event: message_start\n"))
			assert.Equal(t, 1, strings.Count(body, "event: message_stop\n"))
			requireOrderedSubstrings(t, body, "event: message_start", "event: content_block_start", tc.want[0])
			requireOrderedSubstrings(t, body, tc.want...)
			requireOrderedSubstrings(t, body, tc.want[len(tc.want)-1], "event: content_block_stop", "event: message_delta", "event: message_stop")
			var startEvent, endEvent dto.ClaudeResponse
			for line := range strings.SplitSeq(body, "\n") {
				if data, ok := strings.CutPrefix(line, "data: "); ok {
					var event dto.ClaudeResponse
					require.NoError(t, common.UnmarshalJsonStr(data, &event))
					switch event.Type {
					case "message_start":
						startEvent = event
					case "message_delta":
						endEvent = event
					}
				}
			}
			require.NotNil(t, startEvent.Message)
			assert.Equal(t, "summary", startEvent.Message.Id)
			require.NotNil(t, startEvent.Message.Usage)
			assert.Equal(t, 34, startEvent.Message.Usage.InputTokens)
			assert.Equal(t, 8, startEvent.Message.Usage.CacheReadInputTokens)
			require.NotNil(t, endEvent.Usage)
			assert.Equal(t, 3, endEvent.Usage.OutputTokens)
			require.NotNil(t, endEvent.Delta)
			assert.Equal(t, common.GetPointer(tc.reason), endEvent.Delta.StopReason)
		})
	}
}

func TestOaiStreamHandlerStreamFailures(t *testing.T) {
	require.NoError(t, i18n.Init())
	previous := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previous })
	const timeout = `{"error":{"message":"upstream timeout","type":"upstream_error"},"status_code":524}`
	const errFrame = "data: " + timeout + "\n\ndata: [DONE]\n\n"
	const meta = `data: {"choices":[],"usage":{"prompt_tokens":42}}` + "\n\n"
	const role = `data: {"choices":[{"delta":{"role":"assistant"}}]}` + "\n\n"
	const text = `data: {"choices":[{"delta":{"content":"actual summary output"}}]}` + "\n\n"
	const finish = `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":42,"completion_tokens":3}}` + "\n\n"
	for _, tc := range []struct {
		name, body     string
		status         int
		started, retry bool
	}{
		{"524 after heartbeat", ": PING\n\n" + errFrame, 524, false, false},
		{"524 in JSON instead of SSE", timeout, 524, false, false},
		{"recoverable error before output", meta + `data: {"error":{"message":"unavailable"},"status_code":503}`, 503, false, true},
		{"error after message start", role + `data: {"error":"unavailable","status_code":503}`, 503, true, false},
		{"usage only", meta + "data: [DONE]\n\n", 502, false, true},
		{"empty assistant", role + finish + "data: [DONE]\n\n", 502, true, false},
		{"truncated after role", role, 502, true, false},
		{"bad frame", "data: {bad\n\n", 502, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, w, resp, info := newResponsesChatTestContext(t, tc.body, true)
			info.RelayFormat = types.RelayFormatClaude
			got, apiErr := OaiStreamHandler(c, info, resp)
			require.NotNil(t, apiErr)
			assert.Nil(t, got)
			assert.Equal(t, tc.status, apiErr.StatusCode)
			assert.Equal(t, tc.status, info.StreamStatus.OutcomeSnapshot().ErrorStatus)
			assert.Equal(t, tc.retry, service.ShouldRetryRelayError(c, apiErr, 1))
			assert.Equal(t, tc.started, w.Body.Len() > 0)
			assert.NotContains(t, w.Body.String(), "message_stop")
		})
	}
	t.Run("timeout after Chat keepalive crosses both gateways", func(t *testing.T) {
		c, w, resp, info := newResponsesChatTestContext(t, errFrame, true)
		helper.SetEventStreamHeaders(c)
		require.NoError(t, helper.PingData(c))
		_, apiErr := OaiStreamHandler(c, info, resp)
		require.NotNil(t, apiErr)
		helper.StreamErrorData(c, info.RelayFormat, apiErr)
		require.Equal(t, http.StatusOK, w.Code)
		c, downstream, resp, info := newResponsesChatTestContext(t, w.Body.String(), true)
		info.RelayFormat = types.RelayFormatClaude
		got, apiErr := OaiStreamHandler(c, info, resp)
		require.NotNil(t, apiErr)
		assert.Nil(t, got)
		assert.Equal(t, 524, apiErr.StatusCode)
		assert.False(t, service.ShouldRetryRelayError(c, apiErr, 1))
		assert.Empty(t, downstream.Body.String())
	})
	for _, tc := range []struct {
		name, tail         string
		status, completion int
	}{
		{"bare EOF", "", 502, 0},
		{"broken JSON", "data: {bad\n\n", 502, 0},
		{"524 after finish", finish + errFrame, 524, 3},
		{"error finish reason", `data: {"choices":[{"delta":{"content":"last partial delta"},"finish_reason":"error"}],"usage":{"completion_tokens":3}}` + "\n\ndata: [DONE]\n\n", 502, 3},
		{"usage on failure", `data: {"error":"interrupted","status_code":504,"usage":{"completion_tokens":9}}`, 504, 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, w, resp, info := newResponsesChatTestContext(t, meta+text+tc.tail, true)
			info.RelayFormat = types.RelayFormatClaude
			info.SetEstimatePromptTokens(413000)
			got, apiErr := OaiStreamHandler(c, info, resp)
			require.Nil(t, apiErr, "never retry after delivering text")
			require.NotNil(t, got)
			assert.Equal(t, 42, got.PromptTokens)
			if tc.completion > 0 {
				assert.Equal(t, tc.completion, got.CompletionTokens)
			} else {
				assert.Positive(t, got.CompletionTokens)
				assert.True(t, common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens))
			}
			assert.Equal(t, tc.status, info.StreamStatus.OutcomeSnapshot().ErrorStatus)
			requireOrderedSubstrings(t, w.Body.String(), "actual summary output", "event: error\n")
			if tc.name == "error finish reason" {
				requireOrderedSubstrings(t, w.Body.String(), "last partial delta", "event: error\n")
			}
			assert.Equal(t, 1, strings.Count(w.Body.String(), "event: error\n"))
			assert.NotContains(t, w.Body.String(), "message_stop")
		})
	}
}

func TestOaiStreamHandlerDownstreamStop(t *testing.T) {
	previous := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previous })
	const data = `data: {"choices":[{"delta":{"content":"partial"}}],"usage":{"prompt_tokens":42,"completion_tokens":5}}` + "\n\n"
	for _, disconnect := range []bool{false, true} {
		t.Run(fmt.Sprintf("disconnect=%t", disconnect), func(t *testing.T) {
			body := &responsesLifecycleBody{data: strings.NewReader(data), waiting: make(chan struct{}), closed: make(chan struct{})}
			w := &responsesLifecycleWriter{ResponseRecorder: httptest.NewRecorder(), body: body, needle: `"text":"partial"`}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if disconnect {
				w.cancel = cancel
				w.waitForCleanup = true
			} else {
				w.flushErr = io.ErrClosedPipe
			}
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil).WithContext(ctx)
			info := &relaycommon.RelayInfo{RelayFormat: types.RelayFormatClaude, IsStream: true, DisablePing: true, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gpt-test"}}
			got, apiErr := OaiStreamHandler(c, info, &http.Response{Body: body})
			assert.NotContains(t, w.Body.String(), "message_stop")
			if disconnect {
				require.Nil(t, apiErr)
				require.NotNil(t, got)
				assert.Equal(t, 5, got.CompletionTokens)
				assert.Equal(t, relaycommon.StreamEndReasonClientGone, info.StreamStatus.EndReason)
			} else {
				require.NotNil(t, apiErr)
				assert.True(t, types.IsSkipRetryError(apiErr))
				assert.Contains(t, apiErr.Error(), io.ErrClosedPipe.Error())
			}
		})
	}
}

func TestOaiStreamHandler_FirstResponseTimeSkipsEmptyChunks(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	pr, pw := io.Pipe()
	go func() {
		defer pw.Close()
		_, _ = fmt.Fprint(pw, "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1700000005,\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"},\"finish_reason\":null}]}\n\n")
		time.Sleep(80 * time.Millisecond)
		_, _ = fmt.Fprint(pw, "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"Think\"},\"finish_reason\":null}]}\n\n")
		_, _ = fmt.Fprint(pw, "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"Hello\"},\"finish_reason\":null}]}\n\n")
		_, _ = fmt.Fprint(pw, "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\"gpt-4o\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":10,\"total_tokens\":110}}\n\n")
		_, _ = fmt.Fprint(pw, "data: [DONE]\n\n")
	}()

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	stream := true
	info, err := relaycommon.GenRelayInfo(c, types.RelayFormatOpenAI, &dto.GeneralOpenAIRequest{Model: "gpt-4o", Stream: &stream}, nil)
	require.NoError(t, err)
	info.ChannelMeta = &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"}
	info.DisablePing = true

	usage, apiErr := OaiStreamHandler(c, info, &http.Response{Body: pr})
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Equal(t, 100, usage.PromptTokens)
	assert.Equal(t, 10, usage.CompletionTokens)
	assert.True(t, info.HasSendResponse())
	assert.GreaterOrEqual(t, info.FirstResponseTime.Sub(info.StartTime), 70*time.Millisecond)
	assert.Contains(t, recorder.Body.String(), `"reasoning_content":"Think"`)
	assert.Contains(t, recorder.Body.String(), `"content":"Hello"`)
}

func TestOaiStreamHandler_ZeroOutputDoesNotSetFirstResponseTime(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	body := strings.Join([]string{
		`data: {"id":"chatcmpl-2","object":"chat.completion.chunk","created":1700000005,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl-2","object":"chat.completion.chunk","created":1700000000,"model":"gpt-4o-mini","choices":[{"index":0,"delta":{"content":""},"finish_reason":"content_filter"}],"usage":{"prompt_tokens":100,"completion_tokens":0,"total_tokens":100}}`,
		`data: [DONE]`,
		``,
	}, "\n\n")

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	stream := true
	info, err := relaycommon.GenRelayInfo(c, types.RelayFormatOpenAI, &dto.GeneralOpenAIRequest{Model: "gpt-4o-mini", Stream: &stream}, nil)
	require.NoError(t, err)
	info.ChannelMeta = &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o-mini"}
	info.DisablePing = true

	usage, apiErr := OaiStreamHandler(c, info, &http.Response{Body: io.NopCloser(strings.NewReader(body))})
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Equal(t, 0, usage.CompletionTokens)
	assert.False(t, info.HasSendResponse())
}

func TestHandleStreamFormatPreservesToolCallDeltas(t *testing.T) {
	const calls = `[
		{"index":0,"function":{"arguments":"1}"}},
		{"index":1,"id":"call_2","type":"function","function":{"name":"lookup","arguments":""}}
	]`
	const data = `{"choices":[{"index":0,"delta":{"tool_calls":` + calls + `}}]}`

	for _, tc := range []struct {
		name                        string
		forceFormat, thinkToContent bool
	}{
		{"force_format", true, false},
		{"thinking_to_content", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			info := &relaycommon.RelayInfo{
				RelayFormat: types.RelayFormatOpenAI,
				ChannelMeta: &relaycommon.ChannelMeta{ChannelSetting: dto.ChannelSettings{
					ForceFormat: tc.forceFormat, ThinkingToContent: tc.thinkToContent,
				}},
			}
			var chunk dto.ChatCompletionsStreamResponse
			require.NoError(t, common.UnmarshalJsonStr(data, &chunk))
			require.NoError(t, HandleStreamFormat(c, info, &chunk, data))

			frame := strings.TrimPrefix(recorder.Body.String(), "data: ")
			assert.JSONEq(t, calls, ojson.Get(frame, "choices.0.delta.tool_calls").Raw)
		})
	}
}

func TestOaiStreamHandlerClaudeMessageFraming(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	const (
		role      = `data: {"id":"chat-1","choices":[{"delta":{"role":"assistant"}}]}`
		text      = `data: {"id":"chat-1","choices":[{"delta":{"content":"ok"}}]}`
		usage     = `"usage":{"prompt_tokens":11,"completion_tokens":2,"total_tokens":13}`
		stop      = `data: {"id":"chat-1","choices":[{"delta":{},"finish_reason":"stop"}],` + usage + `}`
		single    = `data: {"id":"chat-1","choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}],` + usage + `}`
		tool      = `data: {"id":"chat-1","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`
		usageOnly = `data: {"id":"chat-1","choices":[],` + usage + `}`
	)
	for _, tc := range []struct {
		name       string
		frames     []string
		stopReason string
	}{
		{"single frame", []string{single}, "end_turn"},
		{"separate stop", []string{text, stop}, "end_turn"},
		{"tool with trailing usage", []string{tool, usageOnly}, "tool_use"},
		{"trailing usage after message stop", []string{single, usageOnly}, "end_turn"},
		{"role before text", []string{role, text, stop}, "end_turn"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			stream := true
			info := relaycommon.GenRelayInfoClaude(c, &dto.ClaudeRequest{Model: "gpt-test", Stream: &stream})
			info.ChannelMeta = &relaycommon.ChannelMeta{UpstreamModelName: "gpt-test"}
			info.DisablePing = true

			body := strings.Join(tc.frames, "\n\n") + "\n\ndata: [DONE]\n\n"
			_, apiErr := OaiStreamHandler(c, info, &http.Response{Body: io.NopCloser(strings.NewReader(body))})
			require.Nil(t, apiErr)

			got := recorder.Body.String()
			var events []string
			for line := range strings.SplitSeq(got, "\n") {
				if event, ok := strings.CutPrefix(line, "event: "); ok {
					events = append(events, event)
				}
			}
			assert.Equal(t, []string{
				"message_start", "content_block_start", "content_block_delta",
				"content_block_stop", "message_delta", "message_stop",
			}, events)
			_, delta, ok := strings.Cut(got, "event: message_delta\n")
			require.True(t, ok)
			assert.Contains(t, delta, `"stop_reason":"`+tc.stopReason+`"`)
			assert.Contains(t, delta, `"input_tokens":11`)
			assert.Contains(t, delta, `"output_tokens":2`)
		})
	}
}

func TestOaiStreamHandlerClaudeFinalizesOnlyCleanOutput(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	const (
		role  = `data: {"id":"c","choices":[{"delta":{"role":"assistant"}}]}` + "\n\n"
		text  = `data: {"id":"c","choices":[{"delta":{"content":"hello"}}]}` + "\n\n"
		tool  = `data: {"id":"c","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","function":{"name":"read","arguments":"{}"}}]}}]}` + "\n\n"
		usage = `data: {"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":2}}` + "\n\n"
		done  = "data: [DONE]\n\n"
	)
	for _, tc := range []struct {
		name, body, stopReason    string
		wantError, wantRequestErr bool
	}{
		{"single text chunk", text + done, "end_turn", false, false},
		{"text after role", role + text + done, "end_turn", false, false},
		{"tool without finish reason", tool + done, "tool_use", false, false},
		{"empty", done, "", true, false},
		{"role only", role + done, "", false, true},
		{"role followed by usage", role + usage + done, "", false, true},
		{"empty object", "data: {}\n\n" + done, "", false, true},
		{"bare EOF", text, "", true, false},
		{"usage before EOF", text + usage, "", true, false},
		{"usage before done", text + usage + done, "end_turn", false, false},
		{"explicit stop before EOF", text + `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n", "end_turn", false, false},
		{"empty trailer before EOF", text + "data: {}\n\n", "", true, false},
		{"empty trailer before done", text + "data: {}\n\n" + done, "end_turn", false, false},
		{"bad frame", text + "data: not-json\n\n" + done, "", true, false},
		{"usage after bad frame", text + "data: not-json\n\n" + usage + done, "", true, false},
		{"incomplete tool", strings.Replace(tool, `"arguments":"{}"`, `"arguments":"{"`, 1) + done, "", true, false},
		{"upstream error", text + `data: {"error":{"message":"upstream failed","type":"server_error"}}` + "\n\n" + done, "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, recorder, resp, info := newResponsesChatTestContext(t, tc.body, true)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			info.RelayFormat = types.RelayFormatClaude
			info.SetEstimatePromptTokens(11)
			_, apiErr := OaiStreamHandler(c, info, resp)
			if tc.wantRequestErr {
				require.NotNil(t, apiErr)
			} else {
				require.Nil(t, apiErr)
			}
			got := recorder.Body.String()
			assert.Equal(t, tc.wantError, strings.Contains(got, "event: error\n"))
			if tc.stopReason == "" {
				if strings.HasPrefix(tc.body, role) {
					assert.Contains(t, got, "event: message_start\n")
					assert.True(t, types.IsSkipRetryError(apiErr))
				}
				assert.NotContains(t, got, "event: message_stop\n")
				assert.NotContains(t, got, "event: message_delta\n")
				if tc.wantError {
					assert.True(t, info.StreamStatus.ResponseFailed())
				}
				return
			}
			assert.Equal(t, 1, strings.Count(got, "event: message_start\n"))
			assert.Equal(t, 1, strings.Count(got, "event: content_block_stop\n"))
			assert.Equal(t, 1, strings.Count(got, "event: message_delta\n"))
			assert.Equal(t, 1, strings.Count(got, "event: message_stop\n"))
			requireOrderedSubstrings(t, got, "event: content_block_start\n", "event: content_block_delta\n", "event: content_block_stop\n", "event: message_delta\n", `"stop_reason":"`+tc.stopReason+`"`, "event: message_stop\n")
		})
	}
}

func TestOaiStreamHandlerClaudeUsageBetweenDeltas(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	body := strings.Join([]string{
		`data: {"id":"chat-1","model":"deepseek","choices":[{"delta":{"role":"assistant"}}],"usage":{"prompt_tokens":10}}`,
		`data: {"choices":[{"delta":{"content":"first"}}]}`,
		`data: {"choices":[],"usage":{"completion_tokens":2}}`,
		`data: {"choices":[{"delta":{"content":"second"},"finish_reason":"stop"}]}`,
		`data: {"choices":[],"usage":{"prompt_tokens":12,"prompt_cache_hit_tokens":5,"completion_tokens":4}}`,
		"data: [DONE]", "",
	}, "\n\n")
	c, recorder, resp, info := newResponsesChatTestContext(t, body, true)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	info.RelayFormat = types.RelayFormatClaude
	info.ChannelType = constant.ChannelTypeDeepSeek
	usage, apiErr := OaiStreamHandler(c, info, resp)
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Equal(t, 12, usage.PromptTokens)
	assert.Equal(t, 4, usage.CompletionTokens)
	got := recorder.Body.String()
	assert.Equal(t, 1, strings.Count(got, "event: message_start\n"))
	assert.Equal(t, 1, strings.Count(got, "event: message_stop\n"))
	requireOrderedSubstrings(t, got, "event: message_start\n", `"text":"first"`, `"text":"second"`, "event: message_delta\n", "event: message_stop\n")
	start, tail, found := strings.Cut(got, "event: message_delta\n")
	require.True(t, found)
	assert.Contains(t, start, `"id":"chat-1"`)
	assert.Contains(t, start, `"model":"deepseek"`)
	assert.Contains(t, start, `"input_tokens":10`)
	assert.Contains(t, tail, `"input_tokens":7`)
	assert.Contains(t, tail, `"cache_read_input_tokens":5`)
	assert.Contains(t, tail, `"output_tokens":4`)
}
