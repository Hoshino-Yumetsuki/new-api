package relay

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relay/channel/claude"
	"github.com/QuantumNous/new-api/relay/channel/gemini"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConvertedChatStreamBeforeNextEvent(t *testing.T) {
	previous := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previous })

	texts := []string{"开", "头", "𠀀 mixed 文本，保留空格和标点。", "继续", "。"}
	for _, tc := range []struct {
		name   string
		handle func(*gin.Context, *relaycommon.RelayInfo, *http.Response) (*dto.Usage, *types.NewAPIError)
		first  string
		text   string
		end    string
	}{
		{
			name:   "responses",
			handle: openai.OaiResponsesToChatStreamHandler,
			first:  `data: {"type":"response.reasoning_summary_text.delta","delta":"思考"}`,
			text:   `data: {"type":"response.output_text.delta","delta":%q}`,
			end:    `data: {"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}}}`,
		},
		{
			name: "claude",
			handle: func(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
				return claude.ClaudeStreamHandler(c, resp, info)
			},
			first: `data: {"type":"message_start","message":{"id":"msg_1","model":"test","usage":{"input_tokens":2}}}` + "\n\n" +
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"思考"}}`,
			text: `data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":%q}}`,
			end:  `data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":3}}`,
		},
		{
			name:   "gemini",
			handle: gemini.GeminiChatStreamHandler,
			first:  `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"思考","thought":true}]}}]}`,
			text:   `data: {"candidates":[{"content":{"role":"model","parts":[{"text":%q}]}}]}`,
			end: `data: {"candidates":[{"finishReason":"STOP"}]}` + "\n\n" +
				`data: {"usageMetadata":{"promptTokenCount":2,"candidatesTokenCount":3,"totalTokenCount":5}}` + "\n\ndata: [DONE]",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr, pw := io.Pipe()
			body := struct {
				io.Reader
				io.Closer
			}{io.MultiReader(strings.NewReader(tc.first+"\n\n"), pr), pr}
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, _ := gin.CreateTestContext(w)
				c.Request = r
				common.SetContextKey(c, constant.ContextKeyOriginalModel, "requested")
				info := &relaycommon.RelayInfo{
					ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "test"},
					RelayFormat: types.RelayFormatOpenAI, RelayMode: relayconstant.RelayModeChatCompletions,
					IsStream: true, DisablePing: true, ShouldIncludeUsage: true,
				}
				usage, apiErr := tc.handle(c, info, &http.Response{Body: body})
				assert.Nil(t, apiErr)
				if assert.NotNil(t, usage) {
					assert.Equal(t, 5, usage.TotalTokens)
				}
			}))
			defer gateway.Close()
			defer pw.Close()
			client := &http.Client{Timeout: 3 * time.Second}
			resp, err := client.Post(gateway.URL+"/v1/chat/completions", "application/json", nil)
			require.NoError(t, err)
			defer resp.Body.Close()
			assert.Contains(t, resp.Header.Get("Cache-Control"), "no-transform")
			reader := bufio.NewReader(resp.Body)
			send := func(events string) {
				t.Helper()
				_, err := io.WriteString(pw, events+"\n\n")
				require.NoError(t, err)
			}
			readChunk := func() dto.ChatCompletionsStreamResponse {
				t.Helper()
				line, err := reader.ReadString('\n')
				require.NoError(t, err, "delta stalled until the next upstream event")
				data, ok := strings.CutPrefix(line, "data: ")
				require.True(t, ok, line)
				blank, err := reader.ReadString('\n')
				require.NoError(t, err)
				require.Equal(t, "\n", blank)
				var chunk dto.ChatCompletionsStreamResponse
				require.NoError(t, common.UnmarshalJsonStr(data, &chunk))
				assert.Equal(t, "requested", chunk.Model)
				return chunk
			}
			start := readChunk()
			require.Len(t, start.Choices, 1)
			require.Equal(t, "assistant", start.Choices[0].Delta.Role)
			thought := readChunk()
			require.Len(t, thought.Choices, 1)
			require.Equal(t, "思考", thought.Choices[0].Delta.GetReasoningContent())
			// The next upstream event is unavailable until the client has read
			// the complete previous one, including its SSE delimiter.
			finishReason := "stop"
			if tc.name == "claude" {
				finishReason = "tool_calls"
				send(`data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"中"}}`)
				thought := readChunk()
				require.Len(t, thought.Choices, 1)
				require.Equal(t, "中", thought.Choices[0].Delta.GetReasoningContent())
				send(`data: {"type":"content_block_stop","index":0}` + "\n\n" +
					`data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`)
			}
			for _, text := range texts {
				send(fmt.Sprintf(tc.text, text))
				chunk := readChunk()
				require.Len(t, chunk.Choices, 1)
				require.Equal(t, text, chunk.Choices[0].Delta.GetContentString())
				assert.Nil(t, chunk.Usage)
			}
			if tc.name == "claude" {
				readTool := func(index int, id, name, arguments string) {
					t.Helper()
					chunk := readChunk()
					require.Len(t, chunk.Choices, 1)
					calls := chunk.Choices[0].Delta.ToolCalls
					require.Len(t, calls, 1)
					assert.Equal(t, &index, calls[0].Index)
					assert.Equal(t, id, calls[0].ID)
					assert.Equal(t, name, calls[0].Function.Name)
					assert.Equal(t, arguments, calls[0].Function.Arguments)
				}
				send(`data: {"type":"content_block_stop","index":1}` + "\n\n" +
					`data: {"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"call_a","name":"lookup","input":{}}}`)
				readTool(0, "call_a", "lookup", "")
				for _, fragment := range []string{`{"city":`, `"巴黎"}`} {
					send(fmt.Sprintf(`data: {"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":%q}}`, fragment))
					readTool(0, "", "", fragment)
				}
				send(`data: {"type":"content_block_stop","index":2}` + "\n\n" +
					`data: {"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"call_b","name":"lookup","input":{"city":"上海"}}}`)
				readTool(1, "call_b", "lookup", `{"city":"上海"}`)
				send(`data: {"type":"content_block_stop","index":3}` + "\n\n" +
					`data: {"type":"content_block_start","index":4,"content_block":{"type":"tool_use","id":"call_c","name":"status","input":{}}}`)
				readTool(2, "call_c", "status", "")
				send(`data: {"type":"content_block_stop","index":4}`)
				readTool(2, "", "", `{}`)
			}
			send(tc.end)
			finish := readChunk()
			require.Len(t, finish.Choices, 1)
			require.Equal(t, &finishReason, finish.Choices[0].FinishReason)
			if tc.name == "claude" {
				// The finish is already visible; usage-only updates and a repeated
				// stop reason must not insert extra Chat choices before final usage.
				send(`data: {"type":"message_delta","delta":{"stop_reason":null},"usage":{"output_tokens":3}}` + "\n\n" +
					`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"}}` + "\n\n" +
					`data: {"type":"message_stop"}`)
			}
			usage := readChunk().Usage
			require.NotNil(t, usage)
			assert.Equal(t, 5, usage.TotalTokens)
			last, err := io.ReadAll(reader)
			require.NoError(t, err, "completion should not wait for upstream EOF")
			assert.Equal(t, "data: [DONE]\n\n", string(last))
		})
	}
}

func TestConvertedChatContinuousDeltas(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
	helper.SetEventStreamHeaders(c)
	info := &relaycommon.RelayInfo{RelayFormat: types.RelayFormatOpenAI, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "test"}}
	stream := claude.NewStream(c, info)
	for _, text := range []string{"a", "b"} {
		w.Body.Reset()
		w.Flushed = false
		data := fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":%q}}`, text)
		require.Nil(t, stream.HandleData(c, info, data))
		assert.True(t, w.Flushed)
		assert.Contains(t, w.Body.String(), `"content":"`+text+`"`)
	}
	cancel()
	before := w.Body.String()
	apiErr := stream.HandleData(c, info, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"after cancel"}}`)
	require.NotNil(t, apiErr)
	assert.True(t, types.IsSkipRetryError(apiErr))
	assert.Equal(t, before, w.Body.String())
}

type interruptedChatWriter struct {
	*httptest.ResponseRecorder
	blocked []byte
}

func (w *interruptedChatWriter) Write(data []byte) (int, error) {
	if bytes.Contains(data, w.blocked) {
		return 0, io.ErrClosedPipe
	}
	return w.ResponseRecorder.Write(data)
}

func TestConvertedChatStopsAtWriteFailure(t *testing.T) {
	previous := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previous })
	w := &interruptedChatWriter{ResponseRecorder: httptest.NewRecorder(), blocked: []byte(`"content":"blocked"`)}
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	info := &relaycommon.RelayInfo{RelayFormat: types.RelayFormatOpenAI, DisablePing: true, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "test"}}
	const body = `data: {"type":"response.output_text.delta","delta":"first"}

data: {"type":"response.output_text.delta","delta":"blocked"}

data: {"type":"response.output_text.delta","delta":"later"}

`
	_, apiErr := openai.OaiResponsesToChatStreamHandler(c, info, &http.Response{Body: io.NopCloser(strings.NewReader(body))})
	require.NotNil(t, apiErr)
	assert.ErrorContains(t, apiErr, io.ErrClosedPipe.Error())
	assert.Contains(t, w.Body.String(), `"content":"first"`)
	assert.NotContains(t, w.Body.String(), "later")
	assert.NotContains(t, w.Body.String(), "[DONE]")
}

func TestClaudeConvertedChatStreamInterruptedTail(t *testing.T) {
	previous := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previous })

	const start = `data: {"type":"message_start","message":{"id":"msg_1","model":"test","usage":{"input_tokens":2}}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"first"}}

`
	const finish = `data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}

`
	for _, tc := range []struct {
		name       string
		tail       string
		blocked    string
		wantError  bool
		wantOutput int
	}{
		{name: "EOF instead of message_stop", tail: finish, wantError: true, wantOutput: 3},
		{name: "delta write fails", tail: `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"blocked"}}` + "\n\n" + finish, blocked: `"content":"blocked"`},
		{name: "final usage write fails", tail: finish + `data: {"type":"message_stop"}` + "\n\n", blocked: `"total_tokens":5`, wantOutput: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			var writer http.ResponseWriter = recorder
			if tc.blocked != "" {
				writer = &interruptedChatWriter{ResponseRecorder: recorder, blocked: []byte(tc.blocked)}
			}
			c, _ := gin.CreateTestContext(writer)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			info := &relaycommon.RelayInfo{RelayFormat: types.RelayFormatOpenAI, DisablePing: true, ShouldIncludeUsage: true, ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "test"}}
			usage, apiErr := claude.ClaudeStreamHandler(c, &http.Response{Body: io.NopCloser(strings.NewReader(start + tc.tail))}, info)
			require.Nil(t, apiErr)
			require.NotNil(t, usage)
			assert.Equal(t, 2, usage.PromptTokens)
			if tc.wantOutput == 0 {
				assert.Positive(t, usage.CompletionTokens)
			} else {
				assert.Equal(t, tc.wantOutput, usage.CompletionTokens)
			}
			assert.True(t, info.StreamStatus.ResponseFailed())
			assert.Contains(t, recorder.Body.String(), `"content":"first"`)
			assert.NotContains(t, recorder.Body.String(), `"total_tokens":`)
			if tc.blocked != "" {
				assert.NotContains(t, recorder.Body.String(), tc.blocked)
			}
			if tc.wantError {
				assert.Contains(t, recorder.Body.String(), "Claude stream ended before message_stop")
			} else {
				assert.NotContains(t, recorder.Body.String(), "[DONE]")
			}
		})
	}
}
