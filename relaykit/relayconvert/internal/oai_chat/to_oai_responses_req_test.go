package oaichat

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/relaykit/dto"
	kitutil "github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChatCompletionsRequestToResponsesRequestInstructionsAndTools(t *testing.T) {
	req := &dto.GeneralOpenAIRequest{
		Model: "gpt-test",
		N:     lo.ToPtr(1),
		Messages: []dto.Message{
			{Role: "system", Content: "system rules"},
			{Role: "developer", Content: "developer rules"},
			{Role: "user", Content: []any{
				map[string]any{"type": "text", "text": "look"},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.test/a.png"}},
			}},
			assistantMessageWithTool("partial text", "call_1", "lookup", `{"q":"x"}`),
			{Role: "tool", ToolCallId: "call_1", Content: "tool result"},
		},
	}

	got, err := ChatCompletionsRequestToResponsesRequest(context.Background(), req)
	require.NoError(t, err)

	assert.Equal(t, "gpt-test", got.Model)
	assert.Equal(t, `"system rules\n\ndeveloper rules"`, string(got.Instructions))
	assert.Equal(t, "input_image", ojson.GetBytes(got.Input, "0.content.1.type").String())
	assert.Equal(t, "function_call", ojson.GetBytes(got.Input, "2.type").String())
	assert.Equal(t, "call_1", ojson.GetBytes(got.Input, "2.call_id").String())
	assert.Equal(t, "function_call_output", ojson.GetBytes(got.Input, "3.type").String())
}

func TestChatCompletionsRequestToResponsesRequestImageDetail(t *testing.T) {
	tests := []struct {
		name     string
		imageURL any
		want     string
	}{
		{name: "object without detail defaults to auto", imageURL: map[string]any{"url": "https://example.test/a.png"}, want: "auto"},
		{name: "low detail is preserved", imageURL: map[string]any{"url": "https://example.test/a.png", "detail": "low"}, want: "low"},
		{name: "high detail is preserved", imageURL: map[string]any{"url": "https://example.test/a.png", "detail": "high"}, want: "high"},
		{name: "auto detail is preserved", imageURL: map[string]any{"url": "https://example.test/a.png", "detail": "auto"}, want: "auto"},
		{name: "original detail is preserved", imageURL: map[string]any{"url": "https://example.test/a.png", "detail": "original"}, want: "original"},
		{name: "unknown detail falls back to auto", imageURL: map[string]any{"url": "https://example.test/a.png", "detail": "bogus"}, want: "auto"},
		{name: "plain string url defaults to auto", imageURL: "https://example.test/a.png", want: "auto"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ChatCompletionsRequestToResponsesRequest(context.Background(), &dto.GeneralOpenAIRequest{
				Model: "gpt-test",
				Messages: []dto.Message{{Role: "user", Content: []any{
					map[string]any{"type": "image_url", "image_url": tt.imageURL},
				}}},
			})
			require.NoError(t, err)

			assert.Equal(t, "input_image", ojson.GetBytes(got.Input, "0.content.0.type").String())
			assert.Equal(t, tt.want, ojson.GetBytes(got.Input, "0.content.0.detail").String())
		})
	}
}

func TestChatCompletionsRequestToResponsesRequestPreservesPromptCacheKey(t *testing.T) {
	t.Run("present", func(t *testing.T) {
		key := "session-\"quoted\"\\path\n世界"
		got, err := ChatCompletionsRequestToResponsesRequest(context.Background(), &dto.GeneralOpenAIRequest{
			Model:          "gpt-test",
			Messages:       []dto.Message{{Role: "user", Content: "hello"}},
			PromptCacheKey: key,
		})
		require.NoError(t, err)

		keyRaw, err := kitutil.Marshal(key)
		require.NoError(t, err)
		assert.Equal(t, keyRaw, []byte(got.PromptCacheKey))

		encoded, err := kitutil.Marshal(got)
		require.NoError(t, err)
		assert.Equal(t, key, ojson.GetBytes(encoded, "prompt_cache_key").String())
	})

	t.Run("absent", func(t *testing.T) {
		got, err := ChatCompletionsRequestToResponsesRequest(context.Background(), &dto.GeneralOpenAIRequest{
			Model:    "gpt-test",
			Messages: []dto.Message{{Role: "user", Content: "hello"}},
		})
		require.NoError(t, err)

		encoded, err := kitutil.Marshal(got)
		require.NoError(t, err)
		assert.False(t, ojson.GetBytes(encoded, "prompt_cache_key").Exists())
	})
}

func TestChatCompletionsRequestToResponsesRequestPreservesQwenThinkingBudget(t *testing.T) {
	tests := []struct {
		name   string
		budget json.RawMessage
		want   int64
	}{
		{name: "positive budget", budget: json.RawMessage(`128`), want: 128},
		{name: "zero budget", budget: json.RawMessage(`0`), want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &dto.GeneralOpenAIRequest{
				Model:          "qwen-plus",
				EnableThinking: json.RawMessage(`true`),
				ThinkingBudget: tt.budget,
				Messages: []dto.Message{
					{Role: "user", Content: "hello"},
				},
			}

			got, err := ChatCompletionsRequestToResponsesRequest(context.Background(), req)
			require.NoError(t, err)
			assert.Equal(t, tt.budget, got.ThinkingBudget)

			encoded, err := kitutil.Marshal(got)
			require.NoError(t, err)

			assert.True(t, ojson.GetBytes(encoded, "enable_thinking").Bool())
			value := ojson.GetBytes(encoded, "thinking_budget")
			assert.True(t, value.Exists())
			assert.Equal(t, tt.want, value.Int())
		})
	}
}

func TestChatCompletionsRequestToResponsesRequestRejectsMultipleChoices(t *testing.T) {
	_, err := ChatCompletionsRequestToResponsesRequest(context.Background(), &dto.GeneralOpenAIRequest{
		Model: "gpt-test",
		N:     lo.ToPtr(2),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "n>1")
}

func TestChatCompletionsRequestToResponsesRequestPreservesPenalties(t *testing.T) {
	tests := []struct {
		name          string
		frequency     *float64
		frequencyWant json.RawMessage
		presence      *float64
		presenceWant  json.RawMessage
	}{
		{
			name:          "positive values",
			frequency:     lo.ToPtr(0.5),
			frequencyWant: json.RawMessage(`0.5`),
			presence:      lo.ToPtr(1.5),
			presenceWant:  json.RawMessage(`1.5`),
		},
		{
			name:          "explicit zero values",
			frequency:     lo.ToPtr(0.0),
			frequencyWant: json.RawMessage(`0`),
			presence:      lo.ToPtr(0.0),
			presenceWant:  json.RawMessage(`0`),
		},
		{
			name:      "unset stays nil",
			frequency: nil,
			presence:  nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ChatCompletionsRequestToResponsesRequest(context.Background(), &dto.GeneralOpenAIRequest{
				Model:            "gpt-test",
				Messages:         []dto.Message{{Role: "user", Content: "hello"}},
				FrequencyPenalty: tt.frequency,
				PresencePenalty:  tt.presence,
			})
			require.NoError(t, err)

			assert.Equal(t, tt.frequencyWant, got.FrequencyPenalty)
			assert.Equal(t, tt.presenceWant, got.PresencePenalty)
		})
	}
}

func TestChatCompletionsRequestToResponsesRequestKeepsToolHistory(t *testing.T) {
	var req dto.GeneralOpenAIRequest
	require.NoError(t, kitutil.Unmarshal([]byte(`{
		"model":"gpt-test",
		"messages":[
			{"role":"system","content":"starting rules"},
			{"role":"user","content":"check this"},
			{"role":"assistant","content":[{"type":"text","text":"checking"}],"tool_calls":[
				{"id":" call_fn ","type":"function","function":{"name":"lookup","arguments":"{}"}}
			]},
			{"role":"tool","tool_call_id":"call_fn","content":[{"type":"text","text":"found"},{"type":"text","text":"two rows"}]},
			{"role":"developer","content":"updated rules"},
			{"role":"assistant","content":null,"tool_calls":[
				{"id":" call_custom ","type":"custom","custom":{"name":"patch","input":"raw input"}}
			]},
			{"role":"tool","tool_call_id":"call_custom","content":"applied"}
		]
	}`), &req))

	got, err := ChatCompletionsRequestToResponsesRequest(context.Background(), &req)
	require.NoError(t, err)
	assert.JSONEq(t, `"starting rules"`, string(got.Instructions))
	assert.JSONEq(t, `[
		{"role":"user","content":"check this"},
		{"role":"assistant","content":[{"type":"output_text","text":"checking","annotations":[]}]},
		{"type":"function_call","call_id":"call_fn","name":"lookup","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_fn","output":[{"type":"input_text","text":"found"},{"type":"input_text","text":"two rows"}]},
		{"role":"developer","content":"updated rules"},
		{"type":"custom_tool_call","call_id":"call_custom","name":"patch","input":"raw input"},
		{"type":"custom_tool_call_output","call_id":"call_custom","output":"applied"}
	]`, string(got.Input))
}

func TestChatCompletionsRequestToResponsesRequestPreservesCompatibleControls(t *testing.T) {
	var req dto.GeneralOpenAIRequest
	require.NoError(t, kitutil.Unmarshal([]byte(`{
		"model":"gpt-test",
		"messages":[{"role":"user","content":"hello"}],
		"stream":true,"stream_options":{"include_usage":true,"include_obfuscation":true},
		"temperature":0,"top_p":0,"max_completion_tokens":128,"max_tokens":64,"store":false,
		"service_tier":"flex","safety_identifier":"client-tag",
		"prompt_cache_options":{"ttl":60},"prompt_cache_retention":"24h",
		"verbosity":"low","response_format":{"type":"json_schema","json_schema":{
			"name":"answer","strict":false,"schema":{"type":"object","properties":{"z":{"type":"string"},"a":{"type":"string"}}}
		}}
	}`), &req))
	got, err := ChatCompletionsRequestToResponsesRequest(context.Background(), &req)
	require.NoError(t, err)
	wire, err := kitutil.Marshal(got)
	require.NoError(t, err)

	assert.Equal(t, "true", ojson.GetBytes(wire, "stream").Raw)
	assert.JSONEq(t, `{"include_obfuscation":true}`, ojson.GetBytes(wire, "stream_options").Raw)
	assert.Equal(t, "0", ojson.GetBytes(wire, "temperature").Raw)
	assert.Equal(t, "0", ojson.GetBytes(wire, "top_p").Raw)
	assert.Equal(t, "128", ojson.GetBytes(wire, "max_output_tokens").Raw)
	assert.Equal(t, "false", ojson.GetBytes(wire, "store").Raw)
	assert.Equal(t, "flex", ojson.GetBytes(wire, "service_tier").String())
	assert.Equal(t, "client-tag", ojson.GetBytes(wire, "safety_identifier").String())
	assert.Equal(t, "24h", ojson.GetBytes(wire, "prompt_cache_retention").String())
	assert.JSONEq(t, `{"ttl":60}`, ojson.GetBytes(wire, "prompt_cache_options").Raw)
	assert.JSONEq(t, `{"verbosity":"low","format":{"type":"json_schema","name":"answer","strict":false,"schema":{"type":"object","properties":{"z":{"type":"string"},"a":{"type":"string"}}}}}`, string(got.Text))
	assert.Equal(t, `{"z":{"type":"string"},"a":{"type":"string"}}`, ojson.GetBytes(wire, "text.format.schema.properties").Raw)

	req.StreamOptions.IncludeObfuscation = lo.ToPtr(false)
	got, err = ChatCompletionsRequestToResponsesRequest(context.Background(), &req)
	require.NoError(t, err)
	wire, err = kitutil.Marshal(got)
	require.NoError(t, err)
	assert.JSONEq(t, `{"include_obfuscation":false}`, ojson.GetBytes(wire, "stream_options").Raw)

	req.StreamOptions.IncludeObfuscation = nil
	got, err = ChatCompletionsRequestToResponsesRequest(context.Background(), &req)
	require.NoError(t, err)
	assert.Nil(t, got.StreamOptions, "include_usage alone must not produce upstream stream_options")
}

func assistantMessageWithTool(content string, id string, name string, args string) dto.Message {
	msg := dto.Message{Role: "assistant", Content: content}
	msg.SetToolCalls([]dto.ToolCallRequest{
		{
			ID:   id,
			Type: "function",
			Function: dto.FunctionRequest{
				Name:      name,
				Arguments: args,
			},
		},
	})
	return msg
}
