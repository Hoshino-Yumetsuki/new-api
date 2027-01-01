package claudemessages

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/convmeta"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/internal/convdiag"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClaudeMessagesRequestToOpenAIChatStreamFlag(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stream   *bool
		expected string
	}{
		{"streaming", lo.ToPtr(true), "true"},
		{"nonstreaming", lo.ToPtr(false), "false"},
		{"unspecified", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ClaudeMessagesRequestToOpenAIChat(t.Context(), dto.ClaudeRequest{
				Model: "gpt-test", Stream: tc.stream,
				Messages: []dto.ClaudeMessage{{Role: "user", Content: "hello"}},
			}, nil)
			require.NoError(t, err)
			wire, err := kitutil.Marshal(got)
			require.NoError(t, err)
			var request struct {
				Stream json.RawMessage `json:"stream"`
			}
			require.NoError(t, kitutil.Unmarshal(wire, &request))
			assert.Equal(t, tc.expected, string(request.Stream))
		})
	}
}

func TestClaudeChatCacheControlByUpstream(t *testing.T) {
	const marker = `{"type":"ephemeral","ttl":"5m"}`
	req := dto.ClaudeRequest{
		Model:    "claude-test",
		Metadata: []byte(`{"user_id":"user-123"}`),
		System:   []dto.ClaudeMediaMessage{{Type: "text", Text: lo.ToPtr("rules"), CacheControl: []byte(marker)}},
		Messages: []dto.ClaudeMessage{{Role: "user", Content: []dto.ClaudeMediaMessage{
			{Type: "text", Text: lo.ToPtr("hello"), CacheControl: []byte(marker)},
			{Type: "text", Text: lo.ToPtr("world")},
		}}},
	}
	for _, tc := range []struct {
		name, model  string
		router, keep bool
	}{
		{"plain Chat", "gpt-4o", false, false},
		{"Claude name alone", "anthropic/claude-sonnet-4", false, false},
		{"OpenRouter Qwen", "qwen/qwen3-coder-plus", true, true},
		{"OpenRouter Gemini", "google/gemini-2.5-pro", true, true},
		{"OpenRouter GPT", "openai/gpt-5.6", true, true},
		{"strict Chat", "glm-5.2", false, false},
		{"OpenRouter Claude", "anthropic/claude-sonnet-4", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meta := &convmeta.Values{ChannelMetaAttached: true, UpstreamModelName: tc.model, Options: &convmeta.Options{OpenRouterDialect: tc.router}}
			got, err := ClaudeMessagesRequestToOpenAIChat(context.Background(), req, meta)
			require.NoError(t, err)
			require.Len(t, got.Messages, 2)
			assert.Empty(t, got.PromptCacheKey)
			for i, text := range []string{"rules", "hello"} {
				parts := got.Messages[i].ParseContent()
				require.NotEmpty(t, parts)
				assert.Equal(t, text, parts[0].Text)
				if tc.keep {
					assert.JSONEq(t, marker, string(parts[0].CacheControl))
				} else {
					assert.Empty(t, parts[0].CacheControl)
				}
			}
			parts := got.Messages[1].ParseContent()
			require.Len(t, parts, 2)
			assert.Equal(t, "world", parts[1].Text)
			assert.Empty(t, parts[1].CacheControl)
		})
	}
}

func TestClaudeMessagesRequestToOpenAIResponsesExplicitFields(t *testing.T) {
	const schema = `{"type":"object","properties":{"z":{"type":"string"},"a":{"type":"boolean"}},"required":["z","a"],"additionalProperties":false}`
	for _, tc := range []struct {
		name      string
		stream    string
		format    string
		reasoning string
	}{
		{"streaming modern format", "true", `"output_config":{"effort":"low","format":{"type":"json_schema","schema":` + schema + `}},"thinking":{"type":"adaptive","display":"summarized"}`, `{"effort":"low","summary":"detailed"}`},
		{"nonstreaming legacy format", "false", `"output_format":{"type":"json_schema","schema":` + schema + `},"thinking":{"type":"enabled","budget_tokens":1024,"display":"omitted"}`, `{"effort":"low"}`},
		{"omitted stream flag", "", `"output_config":{"format":{"type":"json_schema","schema":` + schema + `}},"thinking":{"type":"disabled"}`, `{"effort":"none"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var req dto.ClaudeRequest
			stream := ""
			if tc.stream != "" {
				stream = `,"stream":` + tc.stream
			}
			require.NoError(t, kitutil.Unmarshal([]byte(`{
				"model":"gpt-5.2","max_tokens":2048,"temperature":0,"top_p":0,"service_tier":"standard_only",
				"metadata":{"user_id":"client-1"},"chat_template_kwargs":{"custom":false},"messages":[{"role":"user","content":"hello"}],
				`+tc.format+stream+`}`), &req))
			got, err := ClaudeMessagesRequestToOpenAIResponses(t.Context(), req, nil)
			require.NoError(t, err)
			wire, err := kitutil.Marshal(got)
			require.NoError(t, err)
			assert.JSONEq(t, `{"user_id":"client-1"}`, string(kitutil.ObjectMember(wire, "metadata")))
			assert.JSONEq(t, `{"custom":false}`, string(kitutil.ObjectMember(wire, "chat_template_kwargs")))
			assert.JSONEq(t, tc.reasoning, string(kitutil.ObjectMember(wire, "reasoning")))
			format := kitutil.ObjectMember(kitutil.ObjectMember(wire, "text"), "format")
			assert.JSONEq(t, `{"name":"response","schema":`+schema+`,"strict":true,"type":"json_schema"}`, string(format))
			assert.Equal(t, schema, string(kitutil.ObjectMember(format, "schema")), "do not sort schema properties")
			assert.Equal(t, `"default"`, string(kitutil.ObjectMember(wire, "service_tier")))
			assert.Equal(t, `2048`, string(kitutil.ObjectMember(wire, "max_output_tokens")))
			assert.Equal(t, `0`, string(kitutil.ObjectMember(wire, "temperature")))
			assert.Equal(t, `0`, string(kitutil.ObjectMember(wire, "top_p")))
			assert.Equal(t, tc.stream, string(kitutil.ObjectMember(wire, "stream")))
		})
	}
}

func TestClaudeMessagesRequestToOpenAIResponsesSchemaStrictness(t *testing.T) {
	const goal = `{"type":"object","properties":{"ok":{"type":"boolean"},"reason":{"type":"string"},"impossible":{"type":"boolean"}},"required":["ok","reason"],"additionalProperties":false}`
	const optional = `{"type":"object","properties":{"enabled":{"type":"boolean","default":false}},"additionalProperties":false}`
	const nested = `{"type":"object","properties":{"result":`
	const required = `},"required":["result"],"additionalProperties":false}`
	for _, tc := range []struct {
		name   string
		schema string
		strict string
	}{
		{"goal verdict", goal, "false"},
		{"nested optional", nested + optional + required, "false"},
		{"array of optional objects", nested + `{"type":"array","items":` + optional + `}` + required, "false"},
		{"optional in union", nested + `{"anyOf":[{"type":"null"},` + optional + `]}` + required, "false"},
		{"local reference", `{"$defs":{"item":` + optional + `},"type":"object","properties":{"result":{"$ref":"#/$defs/item"}` + required, "false"},
		{"legacy definitions", `{"definitions":{"item":` + optional + `},"type":"object","properties":{"result":{"$ref":"#/definitions/item"}` + required, "false"},
		{"open object", `{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"]}`, "false"},
		{"optional in allOf", nested + `{"allOf":[` + optional + `]}` + required, "false"},
		{"duplicate required key", `{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok","ok"],"additionalProperties":false}`, "false"},
		{"wrong required key", `{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["other"],"additionalProperties":false}`, "false"},
		{"required array fields", nested + `{"type":"array","items":{"type":"object","properties":{"z":{"type":"boolean"},"a":{"type":"string"}},"required":["a","z"],"additionalProperties":false}}` + required, "true"},
		{"required nullable", nested + `{"type":["boolean","null"]}` + required, "true"},
		{"recursive reference", nested + `{"anyOf":[{"$ref":"#"},{"type":"null"}]}` + required, "true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			format := `{"type":"json_schema","schema":` + tc.schema + `}`
			for _, req := range []dto.ClaudeRequest{
				{OutputConfig: json.RawMessage(`{"format":` + format + `}`), Stream: lo.ToPtr(false)},
				{OutputFormat: json.RawMessage(format), Stream: lo.ToPtr(true)},
			} {
				req.Model = "gpt-test"
				req.Messages = []dto.ClaudeMessage{{Role: "user", Content: "evaluate"}}
				got, err := ClaudeMessagesRequestToOpenAIResponses(t.Context(), req, nil)
				require.NoError(t, err)
				wire := kitutil.ObjectMember(got.Text, "format")
				assert.Equal(t, tc.strict, string(kitutil.ObjectMember(wire, "strict")), "stream=%t", *req.Stream)
				assert.Equal(t, tc.schema, string(kitutil.ObjectMember(wire, "schema")), "stream=%t", *req.Stream)
			}
		})
	}
}

func TestClaudeMessagesRequestToOpenAIResponsesHistory(t *testing.T) {
	var req dto.ClaudeRequest
	require.NoError(t, kitutil.Unmarshal([]byte(`{
		"model":"gpt-5.2","max_tokens":2048,"thinking":{"type":"adaptive"},"output_config":{"effort":"high"},
		"system":[{"type":"text","text":"First rule."},{"type":"text","text":"Second rule."}],
		"messages":[
			{"role":"system","content":"","output_config":{"effort":"low"}},
			{"role":"user","content":"read both files"},
			{"role":"assistant","content":[
				{"type":"thinking","thinking":"internal summary","signature":"opaque-signature"},
				{"type":"text","text":"I can look."},
				{"type":"tool_use","id":"toolu_first","name":"read","input":{"path":"first"}},
				{"type":"redacted_thinking","data":"opaque-data"},
				{"type":"tool_use","id":"toolu_second","name":"read","input":{}}
			]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"toolu_first","is_error":true,"content":[
					{"type":"text","text":"access denied"},
					{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aW1hZ2U="}}
				]},
				{"type":"tool_result","tool_use_id":"toolu_second","content":[]},
				{"type":"text","text":"continue"}
			]},
			{"role":"system","content":"Keep answers brief."}
		]
	}`), &req))
	got, err := ClaudeMessagesRequestToOpenAIResponses(t.Context(), req, nil)
	require.NoError(t, err)
	assert.JSONEq(t, `"First rule.\nSecond rule."`, string(got.Instructions))
	require.NotNil(t, got.Reasoning)
	assert.Equal(t, "low", got.Reasoning.Effort)
	assert.JSONEq(t, `[
		{"role":"user","content":"read both files"},
		{"role":"assistant","content":[{"type":"output_text","text":"I can look.","annotations":[]}]},
		{"type":"function_call","call_id":"toolu_first","name":"read","arguments":"{\"path\":\"first\"}"},
		{"type":"function_call","call_id":"toolu_second","name":"read","arguments":"{}"},
		{"type":"function_call_output","call_id":"toolu_first","output":[
			{"type":"input_text","text":"Tool execution failed."},
			{"type":"input_text","text":"access denied"},
			{"type":"input_image","image_url":"data:image/png;base64,aW1hZ2U=","detail":"auto"}
		]},
		{"type":"function_call_output","call_id":"toolu_second","output":""},
		{"role":"user","content":[{"type":"input_text","text":"continue"}]},
		{"role":"system","content":"Keep answers brief."}
	]`, string(got.Input))
}

func TestClaudeMessagesRequestToOpenAIResponsesMappedThinkingAlias(t *testing.T) {
	got, err := ClaudeMessagesRequestToOpenAIResponses(t.Context(), dto.ClaudeRequest{
		Model:    "gpt-5.2",
		Messages: []dto.ClaudeMessage{{Role: "user", Content: "hello"}},
	}, &convmeta.Values{
		OriginModelName: "claude-sonnet-4-6-thinking", UpstreamModelName: "gpt-5.2", ChannelMetaAttached: true,
		ReasoningConversion: &dto.ReasoningConversionState{Mode: "enabled", Effort: "high"},
	})
	require.NoError(t, err)
	assert.Equal(t, "gpt-5.2", got.Model)
	require.NotNil(t, got.Reasoning)
	assert.Equal(t, "high", got.Reasoning.Effort)
}

func TestClaudeMessagesRequestToOpenAIResponsesDocuments(t *testing.T) {
	ctx, diagnostics := convdiag.WithCollector(t.Context())
	var req dto.ClaudeRequest
	require.NoError(t, kitutil.Unmarshal([]byte(`{"model":"gpt-5.2","messages":[{"role":"user","content":[
		{"type":"document","source":{"type":"text","media_type":"text/plain","data":"plain document"}},
		{"type":"document","source":{"type":"url","url":"https://example.com/doc.pdf"}},
		{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERg=="}},
		{"type":"document","source":{"type":"content","content":[
			{"type":"text","text":"embedded content"},
			{"type":"image","source":{"type":"url","url":"https://example.com/embedded.png"}}
		]}},
		{"type":"image","source":{"type":"file","file_id":"file_anthropic_only"}}
	]}]}`), &req))
	got, err := ClaudeMessagesRequestToOpenAIResponses(ctx, req, nil)
	require.NoError(t, err)
	assert.JSONEq(t, `[{"role":"user","content":[
		{"type":"input_text","text":"plain document"},
		{"type":"input_file","file_url":"https://example.com/doc.pdf"},
		{"type":"input_file","file_data":"data:application/pdf;base64,JVBERg==","filename":"document.pdf"},
		{"type":"input_text","text":"embedded content"},
		{"type":"input_image","image_url":"https://example.com/embedded.png","detail":"auto"}
	]}]`, string(got.Input))
	require.Len(t, diagnostics.Diagnostics(), 1)
	assert.Equal(t, "messages[0].content[4]", diagnostics.Diagnostics()[0].Path)
}

func TestOpenRouterUnmarkedSystemKeepsString(t *testing.T) {
	meta := &convmeta.Values{ChannelMetaAttached: true, UpstreamModelName: "qwen/qwen3-coder-plus", Options: &convmeta.Options{OpenRouterDialect: true}}
	req := dto.ClaudeRequest{Model: "qwen/qwen3-coder-plus", System: []dto.ClaudeMediaMessage{
		{Type: "text", Text: lo.ToPtr("one")}, {Type: "text", Text: lo.ToPtr(" two")},
	}}
	got, err := ClaudeMessagesRequestToOpenAIChat(t.Context(), req, meta)
	require.NoError(t, err)
	require.Len(t, got.Messages, 1)
	assert.Equal(t, "one two", got.Messages[0].Content)
}

func TestClaudeMessagesRequestToOpenAIChatToolResultContent(t *testing.T) {
	const imageData = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="
	const dataURL = "data:image/png;base64," + imageData
	imageBlock := dto.ClaudeMediaMessage{
		Type:   "image",
		Source: &dto.ClaudeMessageSource{Type: "base64", MediaType: "image/png", Data: imageData},
	}
	textBlock := func(text string) dto.ClaudeMediaMessage {
		return dto.ClaudeMediaMessage{Type: "text", Text: lo.ToPtr(text)}
	}

	tests := []struct {
		name        string
		content     any
		wantContent string
		wantImages  []string
	}{
		{
			name:        "string passes through",
			content:     "done",
			wantContent: "done",
		},
		{
			name:        "text and image keep text on tool message",
			content:     []dto.ClaudeMediaMessage{textBlock("screenshot taken"), imageBlock},
			wantContent: "screenshot taken",
			wantImages:  []string{dataURL},
		},
		{
			name:        "image only uses placeholder",
			content:     []dto.ClaudeMediaMessage{imageBlock},
			wantContent: "[image]",
			wantImages:  []string{dataURL},
		},
		{
			name: "url image source is forwarded as is",
			content: []dto.ClaudeMediaMessage{{
				Type:   "image",
				Source: &dto.ClaudeMessageSource{Type: "url", Url: "https://example.com/shot.png"},
			}},
			wantContent: "[image]",
			wantImages:  []string{"https://example.com/shot.png"},
		},
		{
			name:        "text blocks join with newline",
			content:     []dto.ClaudeMediaMessage{textBlock("first"), textBlock(""), textBlock("second")},
			wantContent: "first\nsecond",
		},
		{
			name:        "unknown block keeps whole array",
			content:     []dto.ClaudeMediaMessage{textBlock("see doc"), {Type: "document", Data: "opaque"}},
			wantContent: `[{"type":"text","text":"see doc"},{"type":"document","data":"opaque"}]`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ClaudeMessagesRequestToOpenAIChat(context.Background(), dto.ClaudeRequest{
				Model:     "claude-test",
				MaxTokens: lo.ToPtr(uint(64)),
				Messages: []dto.ClaudeMessage{
					{Role: "user", Content: "take a screenshot"},
					{Role: "assistant", Content: []dto.ClaudeMediaMessage{
						{Type: "tool_use", Id: "toolu_1", Name: "screenshot", Input: map[string]any{}},
					}},
					{Role: "user", Content: []dto.ClaudeMediaMessage{
						{Type: "tool_result", ToolUseId: "toolu_1", Content: tt.content},
						textBlock("what do you see?"),
					}},
				},
			}, &convmeta.Values{})
			require.NoError(t, err)

			require.Len(t, got.Messages, 4)
			tool := got.Messages[2]
			assert.Equal(t, "tool", tool.Role)
			assert.Equal(t, "toolu_1", tool.ToolCallId)
			if tt.wantImages == nil && tt.wantContent[0] == '[' {
				assert.JSONEq(t, tt.wantContent, tool.StringContent())
			} else {
				assert.Equal(t, tt.wantContent, tool.StringContent())
			}

			user := got.Messages[3]
			assert.Equal(t, "user", user.Role)
			parts := user.ParseContent()
			require.Len(t, parts, len(tt.wantImages)+1)
			for i, wantURL := range tt.wantImages {
				assert.Equal(t, dto.ContentTypeImageURL, parts[i].Type)
				require.NotNil(t, parts[i].GetImageMedia())
				assert.Equal(t, wantURL, parts[i].GetImageMedia().Url)
			}
			assert.Equal(t, dto.ContentTypeText, parts[len(parts)-1].Type)
			assert.Equal(t, "what do you see?", parts[len(parts)-1].Text)
		})
	}
}

func TestClaudeMessagesRequestToOpenAIChatKeepsParallelToolResultsContiguous(t *testing.T) {
	const dataURL = "data:image/png;base64,iVBORw0KGgo="
	got, err := ClaudeMessagesRequestToOpenAIChat(context.Background(), dto.ClaudeRequest{
		Model:     "claude-test",
		MaxTokens: lo.ToPtr(uint(64)),
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: "screenshot and read the note"},
			{Role: "assistant", Content: []dto.ClaudeMediaMessage{
				{Type: "text", Text: lo.ToPtr("Let me look.")},
				{Type: "tool_use", Id: "toolu_shot", Name: "screenshot", Input: map[string]any{}},
				{Type: "tool_use", Id: "toolu_read", Name: "read_file", Input: map[string]any{"path": "note.txt"}},
			}},
			{Role: "user", Content: []dto.ClaudeMediaMessage{
				{Type: "tool_result", ToolUseId: "toolu_shot", Content: []dto.ClaudeMediaMessage{{
					Type:   "image",
					Source: &dto.ClaudeMessageSource{Type: "base64", MediaType: "image/png", Data: "iVBORw0KGgo="},
				}}},
				{Type: "tool_result", ToolUseId: "toolu_read", Content: "note contents"},
			}},
		},
	}, &convmeta.Values{})
	require.NoError(t, err)

	roles := make([]string, 0, len(got.Messages))
	for _, message := range got.Messages {
		roles = append(roles, message.Role)
	}
	assert.Equal(t, []string{"user", "assistant", "tool", "tool", "user"}, roles)
	assert.Len(t, got.Messages[1].ParseToolCalls(), 2)
	assert.Equal(t, "[image]", got.Messages[2].StringContent())
	assert.Equal(t, "toolu_shot", got.Messages[2].ToolCallId)
	assert.Equal(t, "note contents", got.Messages[3].StringContent())
	assert.NotContains(t, got.Messages[2].StringContent()+got.Messages[3].StringContent(), "base64")

	parts := got.Messages[4].ParseContent()
	require.Len(t, parts, 1)
	assert.Equal(t, dto.ContentTypeImageURL, parts[0].Type)
	require.NotNil(t, parts[0].GetImageMedia())
	assert.Equal(t, dataURL, parts[0].GetImageMedia().Url)
}

func TestClaudeToChatKeepsSingleStopSequenceAsArray(t *testing.T) {
	request := dto.ClaudeRequest{Model: "gpt-test", StopSequences: []string{"END"}}
	result, err := ClaudeMessagesRequestToOpenAIChat(context.Background(), request, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"END"}, result.Stop)
}

func TestClaudeMessagesRequestToOpenAIChatSkipsEmptyTextBlocks(t *testing.T) {
	got, err := ClaudeMessagesRequestToOpenAIChat(context.Background(), dto.ClaudeRequest{
		Model:     "claude-test",
		MaxTokens: lo.ToPtr(uint(64)),
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: "hi"},
			{Role: "assistant", Content: []dto.ClaudeMediaMessage{
				{Type: "text", Text: lo.ToPtr("")},
				{Type: "text"},
				{Type: "input_text", Text: lo.ToPtr("")},
				{Type: "text", Text: lo.ToPtr("answer")},
			}},
			{Role: "user", Content: []dto.ClaudeMediaMessage{
				{Type: "text"},
				{Type: "text", Text: lo.ToPtr("")},
			}},
			{Role: "assistant", Content: []dto.ClaudeMediaMessage{
				{Type: "text", Text: lo.ToPtr("")},
				{Type: "tool_use", Id: "toolu_1", Name: "lookup", Input: map[string]any{"q": "x"}},
			}},
		},
	}, &convmeta.Values{})
	require.NoError(t, err)

	require.Len(t, got.Messages, 3)
	assert.Equal(t, "user", got.Messages[0].Role)
	assert.Equal(t, "hi", got.Messages[0].StringContent())
	parts := got.Messages[1].ParseContent()
	require.Len(t, parts, 1)
	assert.Equal(t, "answer", parts[0].Text)
	assert.Equal(t, "assistant", got.Messages[2].Role)
	assert.Empty(t, got.Messages[2].ParseContent())
	toolCalls := got.Messages[2].ParseToolCalls()
	require.Len(t, toolCalls, 1)
	assert.Equal(t, "toolu_1", toolCalls[0].ID)

	raw, err := kitutil.Marshal(got)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), `{"type":"text"}`)
}

func TestClaudeMessagesRequestToOpenAIChatSkipsEmptyDocumentAndSystemText(t *testing.T) {
	info := &convmeta.Values{
		UpstreamModelName:   "anthropic/claude-sonnet-5",
		ChannelMetaAttached: true,
		Options:             &convmeta.Options{OpenRouterDialect: true},
	}
	cacheControl := json.RawMessage(`{"type":"ephemeral"}`)
	got, err := ClaudeMessagesRequestToOpenAIChat(context.Background(), dto.ClaudeRequest{
		Model:     "claude-test",
		MaxTokens: lo.ToPtr(uint(64)),
		System: []dto.ClaudeMediaMessage{
			{Type: "text", Text: lo.ToPtr("")},
			{Type: "text", Text: lo.ToPtr("system prompt"), CacheControl: cacheControl},
		},
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: []dto.ClaudeMediaMessage{
				{Type: "document", Source: &dto.ClaudeMessageSource{Type: "text", Data: ""}},
				{Type: "document", Source: &dto.ClaudeMessageSource{Type: "text", Data: "document text"}},
			}},
		},
	}, info)
	require.NoError(t, err)

	require.Len(t, got.Messages, 2)
	assert.Equal(t, "system", got.Messages[0].Role)
	systemParts := got.Messages[0].ParseContent()
	require.Len(t, systemParts, 1)
	assert.Equal(t, "system prompt", systemParts[0].Text)
	assert.JSONEq(t, string(cacheControl), string(systemParts[0].CacheControl))

	assert.Equal(t, "user", got.Messages[1].Role)
	userParts := got.Messages[1].ParseContent()
	require.Len(t, userParts, 1)
	assert.Equal(t, "document text", userParts[0].Text)

	raw, err := kitutil.Marshal(got)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), `{"type":"text"}`)

	// All-empty OpenRouter system blocks do not emit an empty system message.
	got, err = ClaudeMessagesRequestToOpenAIChat(context.Background(), dto.ClaudeRequest{
		Model:     "claude-test",
		MaxTokens: lo.ToPtr(uint(64)),
		System:    []dto.ClaudeMediaMessage{{Type: "text", Text: lo.ToPtr("")}},
		Messages:  []dto.ClaudeMessage{{Role: "user", Content: "hi"}},
	}, info)
	require.NoError(t, err)
	require.Len(t, got.Messages, 1)
	assert.Equal(t, "user", got.Messages[0].Role)
}

func TestClaudeMessagesRequestToOpenAIChatRecordsEmptyBlockCacheMarkerLoss(t *testing.T) {
	cacheControl := json.RawMessage(`{"type":"ephemeral"}`)
	for _, tc := range []struct {
		name     string
		meta     *convmeta.Values
		block    dto.ClaudeMediaMessage
		keepMark bool
		wantLoss bool
	}{
		{
			name: "OpenRouter empty text",
			meta: &convmeta.Values{
				UpstreamModelName:   "anthropic/claude-sonnet-5",
				ChannelMetaAttached: true,
				Options:             &convmeta.Options{OpenRouterDialect: true},
			},
			block:    dto.ClaudeMediaMessage{Type: "text", Text: lo.ToPtr(""), CacheControl: cacheControl},
			wantLoss: true,
		},
		{
			name: "OpenRouter empty text null cache_control",
			meta: &convmeta.Values{
				UpstreamModelName:   "anthropic/claude-sonnet-5",
				ChannelMetaAttached: true,
				Options:             &convmeta.Options{OpenRouterDialect: true},
			},
			block: dto.ClaudeMediaMessage{Type: "text", Text: lo.ToPtr(""), CacheControl: json.RawMessage("null")},
		},
		{
			name: "native empty text",
			meta: &convmeta.Values{
				UpstreamModelName:   "gpt-5.6",
				ChannelMetaAttached: true,
				Options:             &convmeta.Options{NativeOpenAI: true},
			},
			block:    dto.ClaudeMediaMessage{Type: "text", Text: lo.ToPtr(""), CacheControl: cacheControl},
			keepMark: true,
			wantLoss: true,
		},
		{
			name: "native empty text document",
			meta: &convmeta.Values{
				UpstreamModelName:   "gpt-5.6",
				ChannelMetaAttached: true,
				Options:             &convmeta.Options{NativeOpenAI: true},
			},
			block:    dto.ClaudeMediaMessage{Type: "document", Source: &dto.ClaudeMessageSource{Type: "text", Data: ""}, CacheControl: cacheControl},
			keepMark: true,
			wantLoss: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := dto.ClaudeRequest{
				Model:     "claude-test",
				MaxTokens: lo.ToPtr(uint(64)),
				Messages: []dto.ClaudeMessage{
					{Role: "user", Content: []dto.ClaudeMediaMessage{
						tc.block,
						{Type: "text", Text: lo.ToPtr("after"), CacheControl: cacheControl},
					}},
				},
			}
			ctx, collector := convdiag.WithCollector(context.Background())
			got, err := ClaudeMessagesRequestToOpenAIChat(ctx, req, tc.meta)
			require.NoError(t, err)

			require.Len(t, got.Messages, 1)
			parts := got.Messages[0].ParseContent()
			require.Len(t, parts, 1)
			assert.Equal(t, "after", parts[0].Text)
			if tc.keepMark {
				assert.NotEmpty(t, parts[0].PromptCacheBreakpoint)
			} else {
				assert.JSONEq(t, string(cacheControl), string(parts[0].CacheControl))
			}
			diagnostics := collector.Diagnostics()
			if !tc.wantLoss {
				assert.Empty(t, diagnostics)
				tc.meta.Options.ToolLossPolicy = types.ConversionLossPolicyStrict
				_, err = ClaudeMessagesRequestToOpenAIChat(context.Background(), req, tc.meta)
				require.NoError(t, err)
				return
			}
			require.Len(t, diagnostics, 1)
			assert.Equal(t, "cache_breakpoint_unrepresentable", diagnostics[0].Code)

			tc.meta.Options.ToolLossPolicy = types.ConversionLossPolicyStrict
			_, err = ClaudeMessagesRequestToOpenAIChat(context.Background(), req, tc.meta)
			var loss *types.ConversionLossError
			require.ErrorAs(t, err, &loss)
		})
	}
}

func TestClaudeMessagesRequestToOpenAIChatRecordsEmptySystemCacheMarkerLoss(t *testing.T) {
	cacheControl := json.RawMessage(`{"type":"ephemeral"}`)
	for _, tc := range []struct {
		name            string
		info            *convmeta.Values
		system          []dto.ClaudeMediaMessage
		keepMark        bool
		systemHasMarker bool
		wantLoss        bool
	}{
		{
			name: "OpenRouter marked empty system",
			info: &convmeta.Values{
				UpstreamModelName:   "anthropic/claude-sonnet-5",
				ChannelMetaAttached: true,
				Options:             &convmeta.Options{OpenRouterDialect: true},
			},
			system: []dto.ClaudeMediaMessage{
				{Type: "text", Text: lo.ToPtr("rules"), CacheControl: cacheControl},
				{Type: "text", Text: lo.ToPtr(""), CacheControl: cacheControl},
			},
			systemHasMarker: true,
			wantLoss:        true,
		},
		{
			name: "OpenRouter null cache_control on empty system",
			info: &convmeta.Values{
				UpstreamModelName:   "anthropic/claude-sonnet-5",
				ChannelMetaAttached: true,
				Options:             &convmeta.Options{OpenRouterDialect: true},
			},
			system: []dto.ClaudeMediaMessage{
				{Type: "text", Text: lo.ToPtr("rules"), CacheControl: cacheControl},
				{Type: "text", Text: lo.ToPtr(""), CacheControl: json.RawMessage("null")},
			},
			systemHasMarker: true,
		},
		{
			name: "native marked and empty system",
			info: &convmeta.Values{
				UpstreamModelName:   "gpt-5.6",
				ChannelMetaAttached: true,
				Options:             &convmeta.Options{NativeOpenAI: true},
			},
			system: []dto.ClaudeMediaMessage{
				{Type: "text", Text: lo.ToPtr("rules"), CacheControl: cacheControl},
				{Type: "text", Text: lo.ToPtr(""), CacheControl: cacheControl},
			},
			keepMark:        true,
			systemHasMarker: true,
			wantLoss:        true,
		},
		{
			name: "native unmarked and marked empty system",
			info: &convmeta.Values{
				UpstreamModelName:   "gpt-5.6",
				ChannelMetaAttached: true,
				Options:             &convmeta.Options{NativeOpenAI: true},
			},
			system: []dto.ClaudeMediaMessage{
				{Type: "text", Text: lo.ToPtr("rules")},
				{Type: "text", Text: lo.ToPtr(""), CacheControl: cacheControl},
			},
			keepMark: true,
			wantLoss: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := dto.ClaudeRequest{
				Model:     "claude-test",
				MaxTokens: lo.ToPtr(uint(64)),
				System:    tc.system,
				Messages: []dto.ClaudeMessage{
					{Role: "user", Content: []dto.ClaudeMediaMessage{
						{Type: "text", Text: lo.ToPtr("question"), CacheControl: cacheControl},
					}},
				},
			}
			ctx, collector := convdiag.WithCollector(context.Background())
			got, err := ClaudeMessagesRequestToOpenAIChat(ctx, req, tc.info)
			require.NoError(t, err)

			require.Len(t, got.Messages, 2)
			systemParts := got.Messages[0].ParseContent()
			require.Len(t, systemParts, 1)
			assert.Equal(t, "rules", systemParts[0].Text)
			if tc.systemHasMarker {
				if tc.keepMark {
					assert.NotEmpty(t, systemParts[0].PromptCacheBreakpoint)
				} else {
					assert.JSONEq(t, string(cacheControl), string(systemParts[0].CacheControl))
				}
			}
			userParts := got.Messages[1].ParseContent()
			require.Len(t, userParts, 1)
			if tc.keepMark {
				assert.NotEmpty(t, userParts[0].PromptCacheBreakpoint)
			} else {
				assert.JSONEq(t, string(cacheControl), string(userParts[0].CacheControl))
			}
			diagnostics := collector.Diagnostics()
			if !tc.wantLoss {
				assert.Empty(t, diagnostics)
				tc.info.Options.ToolLossPolicy = types.ConversionLossPolicyStrict
				_, err = ClaudeMessagesRequestToOpenAIChat(context.Background(), req, tc.info)
				require.NoError(t, err)
				return
			}
			require.Len(t, diagnostics, 1)
			assert.Equal(t, "cache_breakpoint_unrepresentable", diagnostics[0].Code)
			assert.Equal(t, "system[1].cache_control", diagnostics[0].Path)

			tc.info.Options.ToolLossPolicy = types.ConversionLossPolicyStrict
			_, err = ClaudeMessagesRequestToOpenAIChat(context.Background(), req, tc.info)
			var loss *types.ConversionLossError
			require.ErrorAs(t, err, &loss)
		})
	}
}
