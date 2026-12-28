package relayconvert

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/convmeta"
	sharedgemini "github.com/QuantumNous/new-api/relaykit/relayconvert/internal/shared/gemini"
	kitutil "github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/reasoning"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClaudeMessagesToOpenAIChatPreservesAssistantTextWithToolCalls(t *testing.T) {
	text := "I will look that up."
	request := dto.ClaudeRequest{
		Model: "claude-test",
		Messages: []dto.ClaudeMessage{
			{
				Role: "assistant",
				Content: []dto.ClaudeMediaMessage{
					{Type: "text", Text: &text},
					{
						Type:  "tool_use",
						Id:    "call_1",
						Name:  "lookup",
						Input: map[string]any{"query": "weather"},
					},
				},
			},
		},
	}

	result, err := ConvertRequest(
		context.Background(),
		&convmeta.Values{},
		types.RelayFormatOpenAI,
		&request,
	)
	require.NoError(t, err)

	converted, ok := result.Value.(*dto.GeneralOpenAIRequest)
	require.True(t, ok)
	require.Len(t, converted.Messages, 1)

	assistant := converted.Messages[0]
	assert.Equal(t, "assistant", assistant.Role)
	toolCalls := assistant.ParseToolCalls()
	require.Len(t, toolCalls, 1)
	assert.Equal(t, "call_1", toolCalls[0].ID)
	require.Len(t, assistant.ParseContent(), 1)
	assert.Equal(t, "text", assistant.ParseContent()[0].Type)
	assert.Equal(t, text, assistant.ParseContent()[0].Text)
}

func TestClaudeMessagesToOpenAIChatKeepsToolOnlyContentEmpty(t *testing.T) {
	request := dto.ClaudeRequest{
		Model: "claude-test",
		Messages: []dto.ClaudeMessage{
			{
				Role: "assistant",
				Content: []dto.ClaudeMediaMessage{
					{
						Type:  "tool_use",
						Id:    "call_1",
						Name:  "lookup",
						Input: map[string]any{"query": "weather"},
					},
				},
			},
		},
	}

	result, err := ConvertRequest(
		context.Background(),
		&convmeta.Values{},
		types.RelayFormatOpenAI,
		&request,
	)
	require.NoError(t, err)

	converted, ok := result.Value.(*dto.GeneralOpenAIRequest)
	require.True(t, ok)
	require.Len(t, converted.Messages, 1)

	assistant := converted.Messages[0]
	assert.Empty(t, assistant.ParseContent())
	toolCalls := assistant.ParseToolCalls()
	require.Len(t, toolCalls, 1)
	assert.Equal(t, "call_1", toolCalls[0].ID)
}

func TestRequestConverterRegistryListsSupportedTextConverters(t *testing.T) {
	tests := []struct {
		converter      string
		from           types.RelayFormat
		to             types.RelayFormat
		quality        RequestConverterQuality
		stepConverters []string
		advancedCustom bool
	}{
		{converter: ConverterClaudeMessagesToOpenAIChat, from: types.RelayFormatClaude, to: types.RelayFormatOpenAI, quality: RequestConverterQualityFair, advancedCustom: true},
		{converter: ConverterGeminiContentToOpenAIChat, from: types.RelayFormatGemini, to: types.RelayFormatOpenAI, quality: RequestConverterQualityFair, advancedCustom: true},
		{converter: ConverterOpenAIChatToClaudeMessages, from: types.RelayFormatOpenAI, to: types.RelayFormatClaude, quality: RequestConverterQualityFair, advancedCustom: true},
		{converter: ConverterOpenAIChatToGeminiContent, from: types.RelayFormatOpenAI, to: types.RelayFormatGemini, quality: RequestConverterQualityFair, advancedCustom: true},
		{converter: ConverterOpenAIChatToOpenAIResponses, from: types.RelayFormatOpenAI, to: types.RelayFormatOpenAIResponses, quality: RequestConverterQualityGood, advancedCustom: true},
		{converter: ConverterOpenAIResponsesToOpenAIChat, from: types.RelayFormatOpenAIResponses, to: types.RelayFormatOpenAI, quality: RequestConverterQualityGood, advancedCustom: true},
		{
			converter: requestConverterClaudeToGemini,
			from:      types.RelayFormatClaude,
			to:        types.RelayFormatGemini,
			quality:   RequestConverterQualityDiscouraged,
			stepConverters: []string{
				ConverterClaudeMessagesToOpenAIChat,
				ConverterOpenAIChatToGeminiContent,
			},
		},
		{
			converter:      requestConverterClaudeToResponses,
			from:           types.RelayFormatClaude,
			to:             types.RelayFormatOpenAIResponses,
			quality:        RequestConverterQualityFair,
			advancedCustom: true,
		},
		{
			converter: requestConverterGeminiToClaude,
			from:      types.RelayFormatGemini,
			to:        types.RelayFormatClaude,
			quality:   RequestConverterQualityDiscouraged,
			stepConverters: []string{
				ConverterGeminiContentToOpenAIChat,
				ConverterOpenAIChatToClaudeMessages,
			},
		},
		{
			converter: requestConverterGeminiToResponses,
			from:      types.RelayFormatGemini,
			to:        types.RelayFormatOpenAIResponses,
			quality:   RequestConverterQualityFair,
			stepConverters: []string{
				ConverterGeminiContentToOpenAIChat,
				ConverterOpenAIChatToOpenAIResponses,
			},
			advancedCustom: true,
		},
		{
			converter:      requestConverterResponsesToClaude,
			from:           types.RelayFormatOpenAIResponses,
			to:             types.RelayFormatClaude,
			quality:        RequestConverterQualityFair,
			advancedCustom: true,
		},
		{
			converter:      ConverterOpenAIResponsesToGemini,
			from:           types.RelayFormatOpenAIResponses,
			to:             types.RelayFormatGemini,
			quality:        RequestConverterQualityFair,
			advancedCustom: true,
		},
	}

	require.Len(t, requestConverters, len(tests))

	for _, tt := range tests {
		t.Run(tt.converter, func(t *testing.T) {
			spec, ok := LookupRequestConverter(tt.converter)

			require.True(t, ok)
			assert.Equal(t, tt.converter, spec.ID)
			assert.Equal(t, tt.from, spec.From)
			assert.Equal(t, tt.to, spec.To)
			assert.Equal(t, tt.quality, spec.Quality)
			assert.Equal(t, tt.stepConverters, spec.StepConverters)
			if len(tt.stepConverters) == 0 {
				assert.NotNil(t, spec.Convert)
			} else {
				assert.Nil(t, spec.Convert)
			}
			assert.Equal(t, tt.advancedCustom, dto.IsAdvancedCustomConverterAllowed(tt.converter))
		})
	}
}

func TestConvertRequestToTargetRecordsConversionChain(t *testing.T) {
	info := &convmeta.Values{
		ConversionChain: []types.RelayFormat{types.RelayFormatOpenAI},
	}
	req := &dto.GeneralOpenAIRequest{
		Model: "gpt-test",
		Messages: []dto.Message{
			{Role: "user", Content: "hello"},
		},
	}

	result, err := ConvertRequest(nil, info, types.RelayFormatOpenAIResponses, req)

	require.NoError(t, err)
	require.IsType(t, &dto.OpenAIResponsesRequest{}, result.Value)
	assert.Equal(t, types.RelayFormatOpenAI, result.From)
	assert.Equal(t, types.RelayFormat(types.RelayFormatOpenAIResponses), result.To)
	assert.Equal(t, ConverterOpenAIChatToOpenAIResponses, result.Converter)
	assert.Equal(t, RequestConverterQualityGood, result.Quality)
	assert.Equal(t, []RequestStep{
		{
			Converter: ConverterOpenAIChatToOpenAIResponses,
			From:      types.RelayFormatOpenAI,
			To:        types.RelayFormatOpenAIResponses,
		},
	}, result.Steps)
	assert.Equal(t, []types.RelayFormat{types.RelayFormatOpenAI, types.RelayFormatOpenAIResponses}, info.ConversionChain)
}

func TestConvertRequestChatToResponsesCustomTools(t *testing.T) {
	const flatTool = `{"type":"custom","name":"ApplyPatch","description":"Apply a patch","format":{"type":"grammar","syntax":"lark","definition":"start: \"x\""}}`
	const nestedTool = `{"type":"custom","custom":{"name":"ApplyPatch","description":"Apply a patch","format":{"type":"grammar","grammar":{"syntax":"lark","definition":"start: \"x\""}}}}`
	const flatChoice = `{"type":"custom","name":"ApplyPatch"}`
	const nestedChoice = `{"type":"custom","custom":{"name":"ApplyPatch"}}`

	for _, tc := range []struct {
		name, tool, choice, wantTool, wantChoice string
	}{
		{"flat tool and choice", flatTool, flatChoice, flatTool, flatChoice},
		{"nested tool and flat choice", nestedTool, flatChoice, flatTool, flatChoice},
		{"flat tool and nested choice", flatTool, nestedChoice, flatTool, flatChoice},
		{
			"nested takes precedence over flat",
			`{"type":"custom","name":"FlatPatch","custom":{"name":"ApplyPatch","description":"Apply a patch","format":{"type":"grammar","grammar":{"syntax":"lark","definition":"start: \"x\""}}}}`,
			`{"type":"custom","name":"FlatPatch","custom":{"name":"ApplyPatch"}}`,
			flatTool,
			flatChoice,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var req dto.GeneralOpenAIRequest
			require.NoError(t, kitutil.UnmarshalJsonStr(`{
				"model":"gpt-test","messages":[{"role":"user","content":"edit"}],
				"tools":[`+tc.tool+`],"tool_choice":`+tc.choice+`
			}`, &req))

			result, err := ConvertRequest(t.Context(), nil, types.RelayFormatOpenAIResponses, &req)
			require.NoError(t, err)
			responses, ok := result.Value.(*dto.OpenAIResponsesRequest)
			require.True(t, ok)
			assert.JSONEq(t, "["+tc.wantTool+"]", string(responses.Tools))
			assert.JSONEq(t, tc.wantChoice, string(responses.ToolChoice))
		})
	}
}

func TestConvertRequestRejectsInvalidChatCustomTools(t *testing.T) {
	for _, tc := range []struct {
		name    string
		target  types.RelayFormat
		fields  string
		wantErr string
	}{
		{"missing name", types.RelayFormatOpenAIResponses, `"tools":[{"type":"custom","format":{"type":"text"}}]`, "tools[0]"},
		{"non-string name", types.RelayFormatOpenAIResponses, `"tools":[{"type":"custom","name":123}]`, "tools[0]"},
		{"empty nested custom does not fall back to flat", types.RelayFormatOpenAIResponses, `"tools":[{"type":"custom","custom":{},"name":"edit"}]`, "tools[0]"},
		{"blank choice", types.RelayFormatOpenAIResponses, `"tools":[{"type":"custom","custom":{"name":"edit"}}],"tool_choice":{"type":"custom","name":" "}`, "tool_choice"},
		{"non-string choice name", types.RelayFormatOpenAIResponses, `"tools":[{"type":"custom","name":"edit"}],"tool_choice":{"type":"custom","name":123}`, "tool_choice"},
		{"unsupported tool", types.RelayFormatOpenAIResponses, `"tools":[{"type":"unknown","name":"edit"}]`, "unsupported type"},
		{"flat custom tool rejected for claude", types.RelayFormatClaude, `"tools":[{"type":"custom","name":"ApplyPatch","format":{"type":"text"}}]`, "without a native payload"},
		{"flat custom choice rejected for claude", types.RelayFormatClaude, `"tools":[{"type":"custom","custom":{"name":"ApplyPatch"}}],"tool_choice":{"type":"custom","name":"ApplyPatch"}`, "tool_choice"},
		{"flat custom tool rejected for gemini", types.RelayFormatGemini, `"tools":[{"type":"custom","name":"ApplyPatch","format":{"type":"text"}}]`, "without a native payload"},
		{"flat custom choice rejected for gemini", types.RelayFormatGemini, `"tools":[{"type":"custom","custom":{"name":"ApplyPatch"}}],"tool_choice":{"type":"custom","name":"ApplyPatch"}`, "tool_choice"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var req dto.GeneralOpenAIRequest
			require.NoError(t, kitutil.UnmarshalJsonStr(`{"model":"gpt-test",`+tc.fields+`}`, &req))
			_, err := ConvertRequest(t.Context(), nil, tc.target, &req)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestConvertRequestClaudeToResponsesUsesDirectPath(t *testing.T) {
	info := &convmeta.Values{
		ConversionChain: []types.RelayFormat{types.RelayFormatClaude},
	}
	req := &dto.ClaudeRequest{
		Model: "claude-test",
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: "hello"},
		},
	}

	result, err := ConvertRequest(nil, info, types.RelayFormatOpenAIResponses, req)

	require.NoError(t, err)
	require.IsType(t, &dto.OpenAIResponsesRequest{}, result.Value)
	assert.Equal(t, types.RelayFormat(types.RelayFormatClaude), result.From)
	assert.Equal(t, types.RelayFormat(types.RelayFormatOpenAIResponses), result.To)
	assert.Equal(t, requestConverterClaudeToResponses, result.Converter)
	assert.Equal(t, RequestConverterQualityFair, result.Quality)
	assert.Equal(t, []RequestStep{
		{
			Converter: requestConverterClaudeToResponses,
			From:      types.RelayFormatClaude,
			To:        types.RelayFormatOpenAIResponses,
		},
	}, result.Steps)
	assert.Equal(t, []types.RelayFormat{types.RelayFormatClaude, types.RelayFormatOpenAIResponses}, info.ConversionChain)
}

func TestConvertRequestClaudeToChatResolvesToolResultNames(t *testing.T) {
	req := &dto.ClaudeRequest{
		Model: "claude-test",
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: []dto.ClaudeMediaMessage{
				{Type: "tool_result", ToolUseId: "call_1", Content: "before call"},
			}},
			{Role: "assistant", Content: []dto.ClaudeMediaMessage{
				{Type: "tool_use", Id: "call_1", Name: "first", Input: map[string]any{}},
			}},
			{Role: "user", Content: []dto.ClaudeMediaMessage{
				{Type: "tool_result", ToolUseId: "call_1", Content: "after call"},
				{Type: "tool_result", ToolUseId: "missing", Content: "unknown"},
				{Type: "tool_result", ToolUseId: "call_1", Name: "explicit", Content: "named"},
			}},
			{Role: "assistant", Content: []dto.ClaudeMediaMessage{
				{Type: "tool_use", Id: "call_1", Name: "later", Input: map[string]any{}},
			}},
		},
	}

	result, err := ConvertRequestByID(nil, nil, ConverterClaudeMessagesToOpenAIChat, req)
	require.NoError(t, err)
	chatReq, ok := result.Value.(*dto.GeneralOpenAIRequest)
	require.True(t, ok)
	require.Len(t, chatReq.Messages, 6)
	for _, tt := range []struct {
		index int
		id    string
		name  string
	}{
		{0, "call_1", "first"},
		{2, "call_1", "first"},
		{3, "missing", ""},
		{4, "call_1", "explicit"},
	} {
		message := chatReq.Messages[tt.index]
		assert.Equal(t, "tool", message.Role)
		assert.Equal(t, tt.id, message.ToolCallId)
		require.NotNil(t, message.Name)
		assert.Equal(t, tt.name, *message.Name)
	}
	assert.Equal(t, "assistant", chatReq.Messages[1].Role)
	assert.Equal(t, "assistant", chatReq.Messages[5].Role)
}

func TestConvertRequestClaudeToResponsesPreservesMixedBlockOrder(t *testing.T) {
	info := &convmeta.Values{ConversionChain: []types.RelayFormat{types.RelayFormatClaude}}
	stream := true
	strict := true
	maxTokens := uint(4096)
	req := &dto.ClaudeRequest{
		Model:     "gpt-test",
		System:    []dto.ClaudeMediaMessage{{Type: "text", Text: kitutil.GetPointer("system ")}, {Type: "text", Text: kitutil.GetPointer("rules")}},
		MaxTokens: &maxTokens,
		Stream:    &stream,
		Tools: []dto.Tool{{
			Name:        "lookup",
			Description: "Look up a value",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`),
			Strict:      &strict,
		}},
		ToolChoice: dto.ClaudeToolChoice{Type: "tool", Name: "lookup", DisableParallelToolUse: true},
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: []dto.ClaudeMediaMessage{{Type: "text", Text: kitutil.GetPointer("question")}}},
			{Role: "assistant", Content: []dto.ClaudeMediaMessage{
				{Type: "text", Text: kitutil.GetPointer("before")},
				{Type: "tool_use", Id: "call_1", Name: "lookup", Input: map[string]any{"q": "x"}},
				{Type: "text", Text: kitutil.GetPointer("after")},
			}},
			{Role: "user", Content: []dto.ClaudeMediaMessage{
				{Type: "tool_result", ToolUseId: "call_1", Content: "result"},
				{Type: "text", Text: kitutil.GetPointer("continue")},
			}},
		},
	}

	result, err := ConvertRequest(nil, info, types.RelayFormatOpenAIResponses, req)
	require.NoError(t, err)
	responsesReq := result.Value.(*dto.OpenAIResponsesRequest)
	assert.Equal(t, "gpt-test", responsesReq.Model)
	assert.Equal(t, maxTokens, *responsesReq.MaxOutputTokens)
	assert.True(t, *responsesReq.Stream)
	assert.JSONEq(t, `"system rules"`, string(responsesReq.Instructions))
	assert.JSONEq(t, `[{"type":"function","name":"lookup","description":"Look up a value","parameters":{"type":"object","properties":{"q":{"type":"string"}}},"strict":true}]`, string(responsesReq.Tools))
	assert.JSONEq(t, `{"type":"function","name":"lookup"}`, string(responsesReq.ToolChoice))
	assert.JSONEq(t, `false`, string(responsesReq.ParallelToolCalls))

	var input []map[string]any
	require.NoError(t, kitutil.Unmarshal(responsesReq.Input, &input))
	require.Len(t, input, 6)
	assert.Equal(t, "user", input[0]["role"])
	assert.Equal(t, "question", inputContentText(t, input[0]))
	assert.Equal(t, "assistant", input[1]["role"])
	assert.Equal(t, "before", inputContentText(t, input[1]))
	assert.Equal(t, "function_call", input[2]["type"])
	assert.Equal(t, "call_1", input[2]["call_id"])
	assert.Equal(t, "lookup", input[2]["name"])
	assert.JSONEq(t, `{"q":"x"}`, input[2]["arguments"].(string))
	assert.Equal(t, "assistant", input[3]["role"])
	assert.Equal(t, "after", inputContentText(t, input[3]))
	assert.Equal(t, "function_call_output", input[4]["type"])
	assert.Equal(t, "result", input[4]["output"])
	assert.Equal(t, "user", input[5]["role"])
	assert.Equal(t, "continue", inputContentText(t, input[5]))
}

func TestConvertRequestClaudeToResponsesDefaultsImageDetail(t *testing.T) {
	const imageData = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+Xoy8AAAAASUVORK5CYII="
	req := &dto.ClaudeRequest{
		Model: "gpt-test",
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: []dto.ClaudeMediaMessage{{
				Type:   "image",
				Source: &dto.ClaudeMessageSource{Type: "url", Url: "https://example.test/a.png"},
			}}},
			{Role: "assistant", Content: []dto.ClaudeMediaMessage{{
				Type: "tool_use", Id: "call_1", Name: "screenshot", Input: map[string]any{},
			}}},
			{Role: "user", Content: []dto.ClaudeMediaMessage{{
				Type: "tool_result", ToolUseId: "call_1",
				Content: []dto.ClaudeMediaMessage{{
					Type:   "image",
					Source: &dto.ClaudeMessageSource{Type: "base64", MediaType: "image/png", Data: imageData},
				}},
			}}},
		},
	}

	result, err := ConvertRequestByID(context.Background(), nil, ConverterClaudeMessagesToOpenAIResponses, req)
	require.NoError(t, err)
	responsesReq, ok := result.Value.(*dto.OpenAIResponsesRequest)
	require.True(t, ok)
	assert.JSONEq(t, `[
		{"role":"user","content":[
			{"type":"input_image","image_url":"https://example.test/a.png","detail":"auto"}
		]},
		{"type":"function_call","call_id":"call_1","name":"screenshot","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_1","output":[
			{"type":"input_image","image_url":"data:image/png;base64,`+imageData+`","detail":"auto"}
		]}
	]`, string(responsesReq.Input))
}

func TestConvertRequestClaudeToResponsesDropsIncompatibleContextManagement(t *testing.T) {
	req := &dto.ClaudeRequest{
		Model: "gpt-test",
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: "hello"},
		},
		ContextManagement: mustRawMessage(t, map[string]any{
			"edits": []map[string]any{{"type": "clear_tool_uses_20250919"}},
		}),
	}

	result, err := ConvertRequest(nil, nil, types.RelayFormatOpenAIResponses, req)

	require.NoError(t, err)
	responsesReq, ok := result.Value.(*dto.OpenAIResponsesRequest)
	require.True(t, ok)
	assert.Empty(t, responsesReq.ContextManagement)
}

func TestReasoningEffortOnUpstreamWire(t *testing.T) {
	const chat, responses = types.RelayFormatOpenAI, types.RelayFormatOpenAIResponses
	const claude, gemini = types.RelayFormatClaude, types.RelayFormatGemini
	for _, tc := range []struct {
		from, to            types.RelayFormat
		model, effort, want string
	}{
		{chat, responses, "gpt-5.2", "high", `{"effort":"high"}`},
		{chat, responses, "gpt-6.3-astra", "persistent", `{"effort":"disabled"}`},
		{chat, claude, "claude-opus-5-5", "minimal", `{"effort":"low"}`},
		{chat, gemini, "models/gemini-2.5-flash", "medium", `{"thinkingBudget":8192}`},
		{responses, chat, "gpt-5", "none", `"minimal"`},
		{responses, claude, "claude-opus-5-5", "xhigh", `{"effort":"xhigh"}`},
		{responses, gemini, "models/gemini-3.8-flash", "none", `{"thinkingLevel":"low"}`},
		{claude, chat, "gpt-5.2-2025-12-11", "max", `"xhigh"`},
		{claude, responses, "gpt-6-astra", "max", `{"effort":"max"}`},
		{claude, gemini, "google/gemini-4-neon", "max", `{"thinkingLevel":"xhigh"}`},
		{gemini, chat, "gpt-6.2-astra", "MINIMAL", `"low"`},
		{gemini, responses, "gpt-5.4-pro", "LOW", `{"effort":"medium"}`},
		{gemini, claude, "claude-sonnet-4-6", "MEDIUM", `{"effort":"medium"}`},
	} {
		t.Run(string(tc.from)+"_to_"+string(tc.to), func(t *testing.T) {
			info := &convmeta.Values{ChannelMetaAttached: true, UpstreamModelName: tc.model}
			var request any
			switch tc.from {
			case chat:
				request = &dto.GeneralOpenAIRequest{Model: tc.model, Messages: []dto.Message{{Role: "user", Content: "hi"}}, ReasoningEffort: tc.effort}
			case responses:
				request = &dto.OpenAIResponsesRequest{Model: tc.model, Input: json.RawMessage(`"hi"`), Reasoning: &dto.Reasoning{Effort: tc.effort}}
			case claude:
				info.OriginModelName = "claude-opus-5-5"
				request = &dto.ClaudeRequest{Model: tc.model, Messages: []dto.ClaudeMessage{{Role: "user", Content: "hi"}}, Thinking: &dto.Thinking{Type: "adaptive"}, OutputConfig: mustRawMessage(t, map[string]string{"effort": tc.effort})}
			case gemini:
				info.OriginModelName = "gemini-3-flash-preview"
				request = &dto.GeminiChatRequest{}
				require.NoError(t, kitutil.UnmarshalJsonStr(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],"generation_config":{"thinking_config":{"thinking_level":"`+tc.effort+`"}}}`, request))
			}
			result, err := ConvertRequest(t.Context(), info, tc.to, request)
			require.NoError(t, err)
			wire, err := kitutil.Marshal(result.Value)
			require.NoError(t, err)
			var control json.RawMessage
			switch tc.to {
			case chat:
				control = kitutil.ObjectMember(wire, "reasoning_effort")
			case responses:
				control = kitutil.ObjectMember(wire, "reasoning")
			case claude:
				control = kitutil.ObjectMember(wire, "output_config")
				assert.JSONEq(t, `"adaptive"`, string(kitutil.ObjectMember(kitutil.ObjectMember(wire, "thinking"), "type")))
			case gemini:
				control = kitutil.ObjectMember(kitutil.ObjectMember(wire, "generationConfig"), "thinkingConfig")
			}
			assert.JSONEq(t, tc.want, string(control))
		})
	}
}

func TestPersistentRequiresResponsesUpstream(t *testing.T) {
	for _, tc := range []struct {
		target types.RelayFormat
		model  string
	}{
		{types.RelayFormatOpenAI, "gpt-6.3-astra"},
		{types.RelayFormatClaude, "claude-sonnet-4-6"},
		{types.RelayFormatGemini, "gemini-2.5-flash"},
	} {
		t.Run(string(tc.target), func(t *testing.T) {
			for _, raw := range []string{`{"effort":"disabled"}`, `{"effort":"persistent"}`, `{"experimental":{"persistent":{"deadline":"24h"}}}`} {
				req := &dto.OpenAIResponsesRequest{Model: tc.model, Input: json.RawMessage(`"hi"`)}
				require.NoError(t, kitutil.UnmarshalJsonStr(raw, &req.Reasoning))
				info := &convmeta.Values{ChannelMetaAttached: true, UpstreamModelName: tc.model}
				_, err := ConvertRequest(t.Context(), info, tc.target, req)
				require.ErrorIs(t, err, reasoning.ErrPersistentRequiresResponses)
				assert.True(t, reasoning.IsClientError(err))
			}
		})
	}
}

func TestGeminiDeploymentAliasKeepsChatEffort(t *testing.T) {
	info := &convmeta.Values{ChannelMetaAttached: true, OriginModelName: "gemini-2.5-flash", UpstreamModelName: "deployment-42"}
	req := &dto.GeneralOpenAIRequest{Model: info.UpstreamModelName, ReasoningEffort: "none", Messages: []dto.Message{{Role: "user", Content: "hi"}}}
	result, err := ConvertRequest(t.Context(), info, types.RelayFormatGemini, req)
	require.NoError(t, err)
	wire, err := kitutil.Marshal(result.Value)
	require.NoError(t, err)
	assert.JSONEq(t, `{"thinkingBudget":0}`, string(kitutil.ObjectMember(kitutil.ObjectMember(wire, "generationConfig"), "thinkingConfig")))
}

func TestConvertRequestClaudeAdaptiveThinkingPreservesEffort(t *testing.T) {
	tests := []struct {
		name         string
		outputConfig []byte
		wantEffort   string
	}{
		{name: "adaptive default", wantEffort: "high"},
		{name: "explicit low", outputConfig: mustRawMessage(t, map[string]any{"effort": "low"}), wantEffort: "low"},
		{name: "explicit xhigh", outputConfig: mustRawMessage(t, map[string]any{"effort": "xhigh"}), wantEffort: "xhigh"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info := &convmeta.Values{
				OriginModelName: "gpt-5.6-sol",
				ConversionChain: []types.RelayFormat{types.RelayFormatClaude},
			}
			req := &dto.ClaudeRequest{
				Model:        "gpt-5.6-sol",
				OutputConfig: tt.outputConfig,
				Thinking:     &dto.Thinking{Type: "adaptive", Display: "summarized"},
				Messages: []dto.ClaudeMessage{
					{Role: "user", Content: "hello"},
				},
			}

			result, err := ConvertRequest(nil, info, types.RelayFormatOpenAIResponses, req)

			require.NoError(t, err)
			responsesReq, ok := result.Value.(*dto.OpenAIResponsesRequest)
			require.True(t, ok)
			require.NotNil(t, responsesReq.Reasoning)
			assert.Equal(t, tt.wantEffort, responsesReq.Reasoning.Effort)
			assert.Equal(t, "detailed", responsesReq.Reasoning.Summary)
			assert.Equal(t, tt.wantEffort, info.GetReasoningEffort())
		})
	}
}

func TestGeminiThinkingLevelCaseInsensitiveAcrossPaths(t *testing.T) {
	newRequest := func(level string) *dto.GeminiChatRequest {
		return &dto.GeminiChatRequest{
			Contents: []dto.GeminiChatContent{{Role: "user", Parts: []dto.GeminiPart{{Text: "hello"}}}},
			GenerationConfig: dto.GeminiChatGenerationConfig{
				ThinkingConfig: &dto.GeminiThinkingConfig{ThinkingLevel: level},
			},
		}
	}

	t.Run("native passthrough records canonical effort without rewriting wire value", func(t *testing.T) {
		info := &convmeta.Values{OriginModelName: "gemini-3.7-flash", UpstreamModelName: "gemini-3.7-flash"}
		req := newRequest(" MEDIUM ")
		require.NoError(t, ApplyGeminiThinkingConfigChecked(req, info))
		assert.Equal(t, "medium", info.GetReasoningEffort())
		assert.Equal(t, " MEDIUM ", req.GenerationConfig.ThinkingConfig.ThinkingLevel)
	})

	t.Run("native passthrough keeps unknown level as sent", func(t *testing.T) {
		info := &convmeta.Values{OriginModelName: "gemini-3.7-flash", UpstreamModelName: "gemini-3.7-flash"}
		req := newRequest("ULTRA")
		require.NoError(t, ApplyGeminiThinkingConfigChecked(req, info))
		assert.Equal(t, "ULTRA", info.GetReasoningEffort())
	})

	t.Run("suffix state canonicalizes uppercase level against normalized effort", func(t *testing.T) {
		info := &convmeta.Values{
			OriginModelName:     "gemini-3.7-flash-thinking-medium",
			UpstreamModelName:   "gemini-3.7-flash",
			ChannelMetaAttached: true,
			ReasoningConversion: &dto.ReasoningConversionState{Mode: "enabled", Effort: "medium"},
		}
		req := newRequest("MEDIUM")
		require.NoError(t, ApplyGeminiThinkingConfigChecked(req, info))
		assert.Equal(t, "medium", info.GetReasoningEffort())
		assert.Equal(t, "medium", req.GenerationConfig.ThinkingConfig.ThinkingLevel)
	})

	t.Run("gemini to openai conversion accepts uppercase level", func(t *testing.T) {
		info := &convmeta.Values{
			OriginModelName:   "gemini-3.7-flash",
			UpstreamModelName: "gemini-3.7-flash",
			ConversionChain:   []types.RelayFormat{types.RelayFormatGemini},
		}
		result, err := ConvertRequest(nil, info, types.RelayFormatOpenAI, newRequest("MEDIUM"))
		require.NoError(t, err)
		openaiReq, ok := result.Value.(*dto.GeneralOpenAIRequest)
		require.True(t, ok)
		assert.Equal(t, "medium", openaiReq.ReasoningEffort)
		assert.Equal(t, "medium", info.GetReasoningEffort())
	})

	t.Run("gemini to openai conversion adjusts unsupported level with a diagnostic", func(t *testing.T) {
		info := &convmeta.Values{
			OriginModelName:   "gemini-3-pro-preview",
			UpstreamModelName: "gemini-3-pro-preview",
			ConversionChain:   []types.RelayFormat{types.RelayFormatGemini},
		}
		result, err := ConvertRequest(nil, info, types.RelayFormatOpenAI, newRequest("MINIMAL"))
		require.NoError(t, err)
		openaiReq, ok := result.Value.(*dto.GeneralOpenAIRequest)
		require.True(t, ok)
		assert.Equal(t, "low", openaiReq.ReasoningEffort)
		assert.Equal(t, "low", info.GetReasoningEffort())
		codes := make([]string, 0, len(result.Diagnostics))
		for _, diagnostic := range result.Diagnostics {
			codes = append(codes, diagnostic.Code)
		}
		assert.Contains(t, codes, "gemini_level_adjusted")
	})
}

func TestConvertRequestViaExecutesExplicitPath(t *testing.T) {
	info := &convmeta.Values{
		ConversionChain: []types.RelayFormat{types.RelayFormatOpenAI},
	}
	req := &dto.GeneralOpenAIRequest{
		Model: "gpt-test",
		Messages: []dto.Message{
			{Role: "user", Content: "hello"},
		},
	}

	result, err := ConvertRequestVia(nil, info, req, types.RelayFormatOpenAI, types.RelayFormatOpenAIResponses)

	require.NoError(t, err)
	require.IsType(t, &dto.OpenAIResponsesRequest{}, result.Value)
	assert.Equal(t, []RequestStep{
		{
			Converter: ConverterOpenAIChatToOpenAIResponses,
			From:      types.RelayFormatOpenAI,
			To:        types.RelayFormatOpenAIResponses,
		},
	}, result.Steps)
	assert.Equal(t, []types.RelayFormat{types.RelayFormatOpenAI, types.RelayFormatOpenAIResponses}, info.ConversionChain)
}

// customToolInputs are custom_tool_call inputs that must reach the upstream
// as the raw string, including ones that happen to look like JSON.
var customToolInputs = []struct {
	name  string
	input string
}{
	{"json object", `{"a":1}`},
	{"json array", `[1,2]`},
	{"plain text", "*** Begin Patch\n*** End Patch"},
}

func customToolHistoryRequest(t *testing.T, items ...map[string]any) *dto.OpenAIResponsesRequest {
	t.Helper()
	input := append([]map[string]any{{"role": "user", "content": "apply the patch"}}, items...)
	return &dto.OpenAIResponsesRequest{
		Model:           "model-test",
		MaxOutputTokens: lo.ToPtr(uint(64)),
		Input:           mustRawMessage(t, input),
		Tools:           mustRawMessage(t, []map[string]any{{"type": "custom", "name": "apply_patch"}}),
	}
}

func TestConvertRequestResponsesToClaudeKeepsCustomToolHistory(t *testing.T) {
	for _, tc := range customToolInputs {
		t.Run(tc.name, func(t *testing.T) {
			req := customToolHistoryRequest(t,
				map[string]any{"type": "custom_tool_call", "call_id": "call_custom", "name": "apply_patch", "input": tc.input},
				map[string]any{"type": "custom_tool_call_output", "call_id": "call_custom", "output": "ok"},
			)

			result, err := ConvertRequest(nil, &convmeta.Values{}, types.RelayFormatClaude, req)
			require.NoError(t, err)
			claudeReq, ok := result.Value.(*dto.ClaudeRequest)
			require.True(t, ok)
			require.Len(t, claudeReq.Messages, 3)

			assert.Equal(t, "assistant", claudeReq.Messages[1].Role)
			toolUse, err := claudeReq.Messages[1].ParseContent()
			require.NoError(t, err)
			assert.Equal(t, []dto.ClaudeMediaMessage{{
				Type:  "tool_use",
				Id:    "call_custom",
				Name:  "apply_patch",
				Input: map[string]any{"input": tc.input},
			}}, toolUse)

			assert.Equal(t, "user", claudeReq.Messages[2].Role)
			toolResult, err := claudeReq.Messages[2].ParseContent()
			require.NoError(t, err)
			assert.Equal(t, []dto.ClaudeMediaMessage{{Type: "tool_result", ToolUseId: "call_custom", Content: "ok"}}, toolResult)
		})
	}

	t.Run("missing name", func(t *testing.T) {
		req := customToolHistoryRequest(t, map[string]any{"type": "custom_tool_call", "call_id": "call_custom", "input": "ls"})
		_, err := ConvertRequest(nil, &convmeta.Values{}, types.RelayFormatClaude, req)
		require.ErrorContains(t, err, "custom_tool_call item is missing name")
	})
}

func TestConvertRequestResponsesToGeminiKeepsCustomToolHistory(t *testing.T) {
	info := func() *convmeta.Values {
		return &convmeta.Values{Options: &convmeta.Options{Gemini: convmeta.GeminiOptions{FunctionCallThoughtSignatureEnabled: true}}}
	}
	for _, tc := range customToolInputs {
		t.Run(tc.name, func(t *testing.T) {
			// Older Codex history may answer a custom call with function_call_output.
			req := customToolHistoryRequest(t,
				map[string]any{"type": "custom_tool_call", "call_id": "call_custom", "name": "apply_patch", "input": tc.input},
				map[string]any{"type": "custom_tool_call_output", "call_id": "call_custom", "output": "ok"},
				map[string]any{"type": "function_call_output", "call_id": "call_custom", "output": "legacy"},
			)

			result, err := ConvertRequest(nil, info(), types.RelayFormatGemini, req)
			require.NoError(t, err)
			geminiReq, ok := result.Value.(*dto.GeminiChatRequest)
			require.True(t, ok)
			tools := geminiReq.GetTools()
			require.Len(t, tools, 1)
			functions, err := kitutil.Any2Type[[]dto.FunctionRequest](tools[0].FunctionDeclarations)
			require.NoError(t, err)
			require.Len(t, functions, 1)
			assert.Equal(t, "apply_patch", functions[0].Name)
			require.Len(t, geminiReq.Contents, 3)

			model := geminiReq.Contents[1]
			assert.Equal(t, "model", model.Role)
			require.Len(t, model.Parts, 1)
			assert.Equal(t, &dto.FunctionCall{
				ID:           "call_custom",
				FunctionName: "apply_patch",
				Arguments:    map[string]any{"input": tc.input},
			}, model.Parts[0].FunctionCall)
			var thoughtSignature string
			require.NoError(t, kitutil.Unmarshal(model.Parts[0].ThoughtSignature, &thoughtSignature))
			assert.Equal(t, sharedgemini.ThoughtSignatureBypassValue, thoughtSignature)

			user := geminiReq.Contents[2]
			assert.Equal(t, "user", user.Role)
			require.Len(t, user.Parts, 2)
			for index, output := range []string{"ok", "legacy"} {
				assert.Equal(t, &dto.GeminiFunctionResponse{
					Name:     "apply_patch",
					Response: map[string]any{"content": output},
					ID:       []byte(`"call_custom"`),
				}, user.Parts[index].FunctionResponse)
			}
		})
	}

	t.Run("missing name", func(t *testing.T) {
		req := customToolHistoryRequest(t, map[string]any{"type": "custom_tool_call", "call_id": "call_custom", "input": "ls"})
		_, err := ConvertRequest(nil, info(), types.RelayFormatGemini, req)
		require.ErrorContains(t, err, "custom_tool_call item is missing name")
	})
}

func TestResponsesConfigurationUpdateConversion(t *testing.T) {
	maxTokens := uint(50000)
	input := json.RawMessage(`[{"type":"configuration_update","reasoning":{"effort":"medium"}},{"type":"configuration_update","reasoning":{"effort":"high"}},{"role":"user","content":"hello"}]`)
	for _, tc := range []struct {
		name   string
		target types.RelayFormat
		model  string
	}{
		{"chat", types.RelayFormatOpenAI, "gpt-test"},
		{"claude", types.RelayFormatClaude, "claude-sonnet-4-6"},
		{"gemini", types.RelayFormatGemini, "gemini-3-pro-preview"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &dto.OpenAIResponsesRequest{Model: tc.model, Input: input, Reasoning: &dto.Reasoning{Effort: "low"}, MaxOutputTokens: &maxTokens}
			info := &convmeta.Values{ConversionChain: []types.RelayFormat{types.RelayFormatOpenAIResponses}, ChannelMetaAttached: true, UpstreamModelName: tc.model}
			result, err := ConvertRequest(nil, info, tc.target, req)
			require.NoError(t, err)
			switch got := result.Value.(type) {
			case *dto.GeneralOpenAIRequest:
				assert.Equal(t, "high", got.ReasoningEffort)
				require.Len(t, got.Messages, 1)
			case *dto.ClaudeRequest:
				assert.Equal(t, "high", got.GetEfforts())
				require.Len(t, got.Messages, 1)
			case *dto.GeminiChatRequest:
				require.NotNil(t, got.GenerationConfig.ThinkingConfig)
				assert.Equal(t, "high", got.GenerationConfig.ThinkingConfig.ThinkingLevel)
				require.Len(t, got.Contents, 1)
			default:
				t.Fatalf("unexpected request type %T", result.Value)
			}
			assert.Equal(t, "low", req.Reasoning.Effort)
		})
	}
}

func TestConvertRequestResponsesToGeminiUsesDirectConverter(t *testing.T) {
	info := &convmeta.Values{
		Options:             &convmeta.Options{Gemini: convmeta.GeminiOptions{FunctionCallThoughtSignatureEnabled: true}},
		ConversionChain:     []types.RelayFormat{types.RelayFormatOpenAIResponses},
		ChannelMetaAttached: true,
		UpstreamModelName:   "gemini-test",
	}
	maxOutputTokens := uint(256)
	req := &dto.OpenAIResponsesRequest{
		Model:           "gemini-test",
		Instructions:    mustRawMessage(t, "system rules"),
		MaxOutputTokens: &maxOutputTokens,
		Input: mustRawMessage(t, []map[string]any{
			{
				"role": "assistant",
				"content": []map[string]any{
					{"type": "output_text", "text": "I will call."},
				},
			},
			{
				"type":      "function_call",
				"call_id":   "call_1",
				"name":      "lookup",
				"arguments": map[string]any{"q": "x"},
			},
			{
				"type":    "function_call_output",
				"call_id": "call_1",
				"output":  map[string]any{"ok": true},
			},
		}),
		Tools: mustRawMessage(t, []map[string]any{
			{
				"type":        "function",
				"name":        "lookup",
				"description": "Lookup data",
				"parameters": map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"propertyNames":        map[string]any{"pattern": "^[a-z]+$"},
					"properties": map[string]any{
						"q": map[string]any{
							"type":             "string",
							"exclusiveMinimum": 0,
						},
						"filters": map[string]any{
							"type": "array",
							"items": map[string]any{
								"type":                 "object",
								"additionalProperties": true,
								"properties": map[string]any{
									"name": map[string]any{"type": "string"},
								},
							},
						},
					},
				},
			},
		}),
		Text: mustRawMessage(t, map[string]any{
			"format": map[string]any{
				"type":   "json_schema",
				"name":   "answer",
				"schema": map[string]any{"type": "object"},
			},
		}),
	}

	result, err := ConvertRequest(nil, info, types.RelayFormatGemini, req)

	require.NoError(t, err)
	geminiReq, ok := result.Value.(*dto.GeminiChatRequest)
	require.True(t, ok)
	assert.Equal(t, ConverterOpenAIResponsesToGemini, result.Converter)
	assert.Equal(t, []RequestStep{
		{
			Converter: ConverterOpenAIResponsesToGemini,
			From:      types.RelayFormatOpenAIResponses,
			To:        types.RelayFormatGemini,
		},
	}, result.Steps)
	assert.Equal(t, []types.RelayFormat{types.RelayFormatOpenAIResponses, types.RelayFormatGemini}, info.ConversionChain)

	require.NotNil(t, geminiReq.SystemInstructions)
	require.Len(t, geminiReq.SystemInstructions.Parts, 1)
	assert.Equal(t, "system rules", geminiReq.SystemInstructions.Parts[0].Text)
	assert.Equal(t, "application/json", geminiReq.GenerationConfig.ResponseMimeType)
	assert.Equal(t, maxOutputTokens, *geminiReq.GenerationConfig.MaxOutputTokens)

	tools := geminiReq.GetTools()
	require.Len(t, tools, 1)
	functions, err := kitutil.Any2Type[[]dto.FunctionRequest](tools[0].FunctionDeclarations)
	require.NoError(t, err)
	require.Len(t, functions, 1)
	assert.Equal(t, "lookup", functions[0].Name)
	var params map[string]any
	require.NoError(t, kitutil.Unmarshal(functions[0].Parameters, &params))
	assert.Equal(t, "OBJECT", params["type"])
	assert.NotContains(t, params, "additionalProperties")
	assert.NotContains(t, params, "propertyNames")
	properties, ok := params["properties"].(map[string]any)
	require.True(t, ok)
	queryParam, ok := properties["q"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "STRING", queryParam["type"])
	assert.NotContains(t, queryParam, "exclusiveMinimum")
	filterParam, ok := properties["filters"].(map[string]any)
	require.True(t, ok)
	filterItems, ok := filterParam["items"].(map[string]any)
	require.True(t, ok)
	assert.NotContains(t, filterItems, "additionalProperties")

	require.Len(t, geminiReq.Contents, 2)
	assert.Equal(t, "model", geminiReq.Contents[0].Role)
	require.Len(t, geminiReq.Contents[0].Parts, 2)
	functionCall := geminiReq.Contents[0].Parts[0].FunctionCall
	require.NotNil(t, functionCall)
	assert.Equal(t, "lookup", functionCall.FunctionName)
	assert.Equal(t, map[string]any{"q": "x"}, functionCall.Arguments)
	var thoughtSignature string
	require.NoError(t, kitutil.Unmarshal(geminiReq.Contents[0].Parts[0].ThoughtSignature, &thoughtSignature))
	assert.Equal(t, sharedgemini.ThoughtSignatureBypassValue, thoughtSignature)
	assert.Equal(t, "I will call.", geminiReq.Contents[0].Parts[1].Text)

	assert.Equal(t, "user", geminiReq.Contents[1].Role)
	require.Len(t, geminiReq.Contents[1].Parts, 1)
	functionResponse := geminiReq.Contents[1].Parts[0].FunctionResponse
	require.NotNil(t, functionResponse)
	assert.Equal(t, "lookup", functionResponse.Name)
	assert.Equal(t, true, functionResponse.Response["ok"])
	assert.Empty(t, geminiReq.Contents[1].Parts[0].ThoughtSignature)
}

func TestConvertRequestResponsesToGeminiSkipsThoughtSignatureWhenDisabled(t *testing.T) {
	info := &convmeta.Values{
		Options:             &convmeta.Options{Gemini: convmeta.GeminiOptions{FunctionCallThoughtSignatureEnabled: false}},
		ConversionChain:     []types.RelayFormat{types.RelayFormatOpenAIResponses},
		ChannelMetaAttached: true,
		UpstreamModelName:   "gemini-test",
	}
	req := &dto.OpenAIResponsesRequest{
		Model: "gemini-test",
		Input: mustRawMessage(t, []map[string]any{
			{
				"type":      "function_call",
				"call_id":   "call_1",
				"name":      "lookup",
				"arguments": map[string]any{"q": "x"},
			},
		}),
		Tools: mustRawMessage(t, []map[string]any{
			{"type": "function", "name": "lookup", "parameters": map[string]any{"type": "object"}},
		}),
	}

	result, err := ConvertRequest(nil, info, types.RelayFormatGemini, req)

	require.NoError(t, err)
	geminiReq, ok := result.Value.(*dto.GeminiChatRequest)
	require.True(t, ok)
	require.Len(t, geminiReq.Contents, 1)
	require.Len(t, geminiReq.Contents[0].Parts, 1)
	require.NotNil(t, geminiReq.Contents[0].Parts[0].FunctionCall)
	assert.Empty(t, geminiReq.Contents[0].Parts[0].ThoughtSignature)
}

func TestConvertRequestOpenAIChatToGeminiImageConfig(t *testing.T) {
	tests := []struct {
		name   string
		fields string
		want   string
	}{
		{
			name: "omitted",
		},
		{
			name:   "top level 4K",
			fields: `,"imageConfig":{"imageSize":"4K"}`,
			want:   `{"imageSize":"4K"}`,
		},
		{
			name:   "top level aspect ratio",
			fields: `,"imageConfig":{"imageSize":"4K","aspectRatio":"16:9"}`,
			want:   `{"imageSize":"4K","aspectRatio":"16:9"}`,
		},
		{
			name:   "google extra body",
			fields: `,"extra_body":{"google":{"image_config":{"image_size":"4K","aspect_ratio":"16:9"}}}`,
			want:   `{"imageSize":"4K","aspectRatio":"16:9"}`,
		},
		{
			name:   "google extra body takes precedence",
			fields: `,"imageConfig":{"imageSize":"1K"},"extra_body":{"google":{"image_config":{"image_size":"4K"}}}`,
			want:   `{"imageSize":"4K"}`,
		},
		{
			name:   "empty google image config keeps top level config",
			fields: `,"imageConfig":{"imageSize":"4K"},"extra_body":{"google":{"image_config":{}}}`,
			want:   `{"imageSize":"4K"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := `{"model":"gemini-3.1-flash-image-preview","temperature":0.7,"top_p":1,"messages":[{"role":"user","content":[{"type":"text","text":"Remove the distant car"}]}]` + tt.fields + `}`
			var request dto.GeneralOpenAIRequest
			require.NoError(t, kitutil.Unmarshal([]byte(raw), &request))

			body, err := kitutil.Marshal(request)
			require.NoError(t, err)
			var copiedRequest dto.GeneralOpenAIRequest
			require.NoError(t, kitutil.Unmarshal(body, &copiedRequest))

			result, err := ConvertRequest(context.Background(), nil, types.RelayFormatGemini, &copiedRequest)
			require.NoError(t, err)
			body, err = kitutil.Marshal(result.Value)
			require.NoError(t, err)
			var upstream map[string]json.RawMessage
			require.NoError(t, kitutil.Unmarshal(body, &upstream))
			var generationConfig map[string]json.RawMessage
			require.NoError(t, kitutil.Unmarshal(upstream["generationConfig"], &generationConfig))

			assert.NotContains(t, upstream, "imageConfig")
			if tt.want == "" {
				assert.NotContains(t, generationConfig, "imageConfig")
				return
			}
			require.Contains(t, generationConfig, "imageConfig")
			assert.JSONEq(t, tt.want, string(generationConfig["imageConfig"]))
		})
	}
}

func TestConvertRequestOpenAIChatToGeminiAddsThoughtSignatureForAdvancedCustom(t *testing.T) {
	assistantMessage := dto.Message{Role: "assistant", Content: ""}
	assistantMessage.SetToolCalls([]dto.ToolCallRequest{
		{
			ID:   "call_1",
			Type: "function",
			Function: dto.FunctionRequest{
				Name:      "lookup",
				Arguments: `{"q":"x"}`,
			},
		},
	})
	info := &convmeta.Values{
		Options:             &convmeta.Options{Gemini: convmeta.GeminiOptions{FunctionCallThoughtSignatureEnabled: true}},
		ConversionChain:     []types.RelayFormat{types.RelayFormatOpenAI},
		ChannelMetaAttached: true,
		ChannelType:         58, // advanced-custom in the host
		UpstreamModelName:   "gemini-test",
	}
	req := &dto.GeneralOpenAIRequest{
		Model: "gemini-test",
		Messages: []dto.Message{
			{Role: "user", Content: "hi"},
			assistantMessage,
			{Role: "tool", ToolCallId: "call_1", Content: `{"ok":true}`},
		},
		Tools: []dto.ToolCallRequest{
			{
				Type: "function",
				Function: dto.FunctionRequest{
					Name:       "lookup",
					Parameters: json.RawMessage(`{"type":"object"}`),
				},
			},
		},
	}

	result, err := ConvertRequest(nil, info, types.RelayFormatGemini, req)

	require.NoError(t, err)
	geminiReq, ok := result.Value.(*dto.GeminiChatRequest)
	require.True(t, ok)
	require.Len(t, geminiReq.Contents, 3)
	assert.Equal(t, "model", geminiReq.Contents[1].Role)
	require.Len(t, geminiReq.Contents[1].Parts, 1)
	require.NotNil(t, geminiReq.Contents[1].Parts[0].FunctionCall)
	var thoughtSignature string
	require.NoError(t, kitutil.Unmarshal(geminiReq.Contents[1].Parts[0].ThoughtSignature, &thoughtSignature))
	assert.Equal(t, sharedgemini.ThoughtSignatureBypassValue, thoughtSignature)
}

func TestConvertRequestViaResponsesToGeminiStillUsesDirectSteps(t *testing.T) {
	info := &convmeta.Values{
		ConversionChain:     []types.RelayFormat{types.RelayFormatOpenAIResponses},
		ChannelMetaAttached: true,
		UpstreamModelName:   "gemini-test",
	}
	req := &dto.OpenAIResponsesRequest{
		Model: "gemini-test",
		Input: mustRawMessage(t, []map[string]any{
			{
				"role":    "user",
				"content": "hello",
			},
		}),
	}

	result, err := ConvertRequestVia(nil, info, req, types.RelayFormatOpenAI, types.RelayFormatGemini)

	require.NoError(t, err)
	require.IsType(t, &dto.GeminiChatRequest{}, result.Value)
	assert.Equal(t, ConverterOpenAIResponsesToOpenAIChat+","+ConverterOpenAIChatToGeminiContent, result.Converter)
	assert.Equal(t, []RequestStep{
		{
			Converter: ConverterOpenAIResponsesToOpenAIChat,
			From:      types.RelayFormatOpenAIResponses,
			To:        types.RelayFormatOpenAI,
		},
		{
			Converter: ConverterOpenAIChatToGeminiContent,
			From:      types.RelayFormatOpenAI,
			To:        types.RelayFormatGemini,
		},
	}, result.Steps)
}

func TestConvertRequestByIDDeduplicatesConversionChain(t *testing.T) {
	info := &convmeta.Values{
		ConversionChain: []types.RelayFormat{types.RelayFormatOpenAI, types.RelayFormatOpenAIResponses},
	}
	req := &dto.GeneralOpenAIRequest{
		Model: "gpt-test",
		Messages: []dto.Message{
			{Role: "user", Content: "hello"},
		},
	}

	result, err := ConvertRequestByID(nil, info, ConverterOpenAIChatToOpenAIResponses, req)

	require.NoError(t, err)
	require.IsType(t, &dto.OpenAIResponsesRequest{}, result.Value)
	require.Len(t, result.Steps, 1)
	assert.Equal(t, []types.RelayFormat{types.RelayFormatOpenAI, types.RelayFormatOpenAIResponses}, info.ConversionChain)
}

func TestConvertRequestByIDExecutesDirectClaudeToResponsesConverter(t *testing.T) {
	info := &convmeta.Values{
		ConversionChain: []types.RelayFormat{types.RelayFormatClaude},
	}
	req := &dto.ClaudeRequest{
		Model: "claude-test",
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: "hello"},
		},
	}

	result, err := ConvertRequestByID(nil, info, requestConverterClaudeToResponses, req)

	require.NoError(t, err)
	require.IsType(t, &dto.OpenAIResponsesRequest{}, result.Value)
	assert.Equal(t, requestConverterClaudeToResponses, result.Converter)
	assert.Equal(t, RequestConverterQualityFair, result.Quality)
	assert.Equal(t, []RequestStep{
		{
			Converter: requestConverterClaudeToResponses,
			From:      types.RelayFormatClaude,
			To:        types.RelayFormatOpenAIResponses,
		},
	}, result.Steps)
	assert.Equal(t, []types.RelayFormat{types.RelayFormatClaude, types.RelayFormatOpenAIResponses}, info.ConversionChain)
}

func TestConvertRequestRejectsUnsupportedConverterAndNilRequest(t *testing.T) {
	_, err := ConvertRequestByID(nil, &convmeta.Values{}, "missing_converter", &dto.GeneralOpenAIRequest{Model: "gpt-test"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not registered")

	_, err = ConvertRequest(nil, &convmeta.Values{}, types.RelayFormatOpenAIResponses, (*dto.GeneralOpenAIRequest)(nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "request is nil")
}

func TestConvertRequestByIDRejectsWrongSourceFormat(t *testing.T) {
	_, err := ConvertRequestByID(
		nil,
		&convmeta.Values{},
		ConverterOpenAIChatToOpenAIResponses,
		&dto.ClaudeRequest{Model: "claude-test"},
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "expects openai request")
}

func TestConvertRequestRejectsUnregisteredExplicitPath(t *testing.T) {
	_, err := ConvertRequest(
		nil,
		&convmeta.Values{},
		types.RelayFormatEmbedding,
		&dto.ClaudeRequest{Model: "claude-test"},
	)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "from claude to embedding is not registered")
}

func mustRawMessage(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := kitutil.Marshal(value)
	require.NoError(t, err)
	return raw
}

func inputContentText(t *testing.T, item map[string]any) string {
	t.Helper()
	content, ok := item["content"].([]any)
	require.True(t, ok)
	require.Len(t, content, 1)
	part, ok := content[0].(map[string]any)
	require.True(t, ok)
	text, ok := part["text"].(string)
	require.True(t, ok)
	return text
}

func TestConvertRequestRecordsResponsesCustomToolsForEachTarget(t *testing.T) {
	codexRequest := func(tools ...map[string]any) *dto.OpenAIResponsesRequest {
		return &dto.OpenAIResponsesRequest{
			Model:           "model-test",
			MaxOutputTokens: lo.ToPtr(uint(64)),
			Input:           mustMarshalRequestJSON(t, "hello"),
			Tools:           mustMarshalRequestJSON(t, tools),
		}
	}
	execTool := map[string]any{"type": "custom", "name": "exec", "description": "Run code", "format": map[string]any{"type": "text"}}
	waitTool := map[string]any{"type": "function", "name": "wait", "parameters": map[string]any{"type": "object"}}

	for _, target := range []types.RelayFormat{types.RelayFormatOpenAI, types.RelayFormatClaude, types.RelayFormatGemini} {
		t.Run(string(target), func(t *testing.T) {
			info := &convmeta.Values{}
			_, err := ConvertRequest(nil, info, target, codexRequest(execTool, waitTool))
			require.NoError(t, err)
			require.NotNil(t, info.ResponsesTools)
			assert.True(t, info.ResponsesTools.IsCustomTool("exec"))
			assert.False(t, info.ResponsesTools.IsCustomTool("wait"))

			_, err = ConvertRequest(nil, info, target, codexRequest(waitTool))
			require.NoError(t, err)
			assert.Nil(t, info.ResponsesTools, "a retry without custom tools must not keep the previous record")
		})
	}
}

func mustMarshalRequestJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := kitutil.Marshal(value)
	require.NoError(t, err)
	return raw
}

func TestConvertRequestGeminiToResponsesPreservesToolHistoryAndControls(t *testing.T) {
	var req dto.GeminiChatRequest
	require.NoError(t, kitutil.Unmarshal([]byte(`{
		"systemInstruction":{"parts":[{"text":"system rules"}]},
		"contents":[
			{"role":"user","parts":[{"text":"Check these"}]},
			{"role":"model","parts":[
				{"functionCall":{"name":"first"}},
				{"functionCall":{"id":"call_1","name":"second","args":{"q":"x"}}}
			]},
			{"role":"user","parts":[
				{"functionResponse":{"id":"call_1","name":"second","response":{"result":2}}},
				{"functionResponse":{"name":"first","response":{"result":1}}}
			]}
		],
		"tools":{"functionDeclarations":[{"name":"first"},{"name":"second"},{"name":"third"}]},
		"toolConfig":{"functionCallingConfig":{"mode":"ANY","allowedFunctionNames":["second","first"]}},
		"generationConfig":{
			"temperature":0,"maxOutputTokens":64,"presencePenalty":0,"frequencyPenalty":0.5,
			"responseMimeType":"application/json",
			"responseJsonSchema":{"type":"object","properties":{"z":{"type":"string"},"a":{"type":"string"}}}
		}
	}`), &req))
	result, err := ConvertRequest(context.Background(), &convmeta.Values{
		UpstreamModelName: "gpt-4o", ChannelMetaAttached: true, IsStream: true,
		Options: &convmeta.Options{ToolLossPolicy: types.ConversionLossPolicySafe},
	}, types.RelayFormatOpenAIResponses, &req)
	require.NoError(t, err)
	got := result.Value.(*dto.OpenAIResponsesRequest)
	require.NotNil(t, got.Stream)
	assert.True(t, *got.Stream)
	require.NotNil(t, got.Temperature)
	assert.Zero(t, *got.Temperature)
	require.NotNil(t, got.MaxOutputTokens)
	assert.Equal(t, uint(64), *got.MaxOutputTokens)
	assert.JSONEq(t, `0`, string(got.PresencePenalty))
	assert.JSONEq(t, `0.5`, string(got.FrequencyPenalty))
	assert.JSONEq(t, `"system rules"`, string(got.Instructions))
	assert.JSONEq(t, `[
		{"role":"user","content":"Check these"},
		{"type":"function_call","name":"first","call_id":"call_2","arguments":"{}"},
		{"type":"function_call","name":"second","call_id":"call_1","arguments":"{\"q\":\"x\"}"},
		{"type":"function_call_output","call_id":"call_1","output":"{\"result\":2}"},
		{"type":"function_call_output","call_id":"call_2","output":"{\"result\":1}"}
	]`, string(got.Input))
	assert.JSONEq(t, `{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"second"},{"type":"function","name":"first"}]}`, string(got.ToolChoice))
	assert.JSONEq(t, `{"format":{"type":"json_schema","name":"gemini_response","strict":false,"schema":{"type":"object","properties":{"z":{"type":"string"},"a":{"type":"string"}}}}}`, string(got.Text))
	assert.Contains(t, string(got.Text), `"properties":{"z":{"type":"string"},"a":{"type":"string"}}`)
}

func TestConvertRequestGeminiToResponsesPreservesMultimodalResults(t *testing.T) {
	var req dto.GeminiChatRequest
	require.NoError(t, kitutil.Unmarshal([]byte(`{
		"contents":[
			{"role":"user","parts":[{"fileData":{"mimeType":"application/pdf","fileUri":"https://example.test/doc.pdf"}}]},
			{"role":"model","parts":[{"functionCall":{"id":"screen_1","name":"capture"}}]},
			{"role":"user","parts":[{"functionResponse":{"id":"screen_1","name":"capture","response":{"ok":true},"parts":[
				{"inlineData":{"mimeType":"image/png","data":"aW1n"}},
				{"fileData":{"mimeType":"application/pdf","fileUri":"https://example.test/result.pdf"}}
			]}}]}
		],
		"tools":[{"functionDeclarations":[{"name":"capture"},{"name":"other"}]}],
		"toolConfig":{"functionCallingConfig":{"mode":"VALIDATED","allowedFunctionNames":["capture"]}}
	}`), &req))
	info := &convmeta.Values{UpstreamModelName: "gpt-4o", ChannelMetaAttached: true}
	result, err := ConvertRequest(nil, info, types.RelayFormatOpenAIResponses, &req)
	require.NoError(t, err)
	got := result.Value.(*dto.OpenAIResponsesRequest)
	assert.JSONEq(t, `[
		{"role":"user","content":[{"type":"input_file","file_url":"https://example.test/doc.pdf"}]},
		{"type":"function_call","name":"capture","call_id":"screen_1","arguments":"{}"},
		{"type":"function_call_output","call_id":"screen_1","output":[
			{"type":"input_text","text":"{\"ok\":true}"},
			{"type":"input_image","image_url":"data:image/png;base64,aW1n","detail":"auto"},
			{"type":"input_file","file_url":"https://example.test/result.pdf"}
		]}
	]`, string(got.Input))
	assert.JSONEq(t, `{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"capture"}]}`, string(got.ToolChoice))
	assert.True(t, hasConversionDiagnosticCode(result.Diagnostics, "validated_tool_choice_approximated"))
	info.Options = &convmeta.Options{ToolLossPolicy: types.ConversionLossPolicySafe}
	_, err = ConvertRequest(nil, info, types.RelayFormatOpenAIResponses, &req)
	var loss *types.ConversionLossError
	require.ErrorAs(t, err, &loss)
	assert.True(t, hasConversionDiagnosticCode(loss.Diagnostics, "validated_tool_choice_approximated"))
}

func TestConvertRequestChatToResponsesLegacyFunctionHistory(t *testing.T) {
	var req dto.GeneralOpenAIRequest
	require.NoError(t, kitutil.Unmarshal([]byte(`{
		"model":"gpt-4o","messages":[
			{"role":"assistant","content":null,"function_call":{"name":"first","arguments":"{\"n\":42}"}},
			{"role":"function","name":"first","content":"done"},
			{"role":"assistant","content":"checking","tool_calls":[{"id":"call_legacy_1","type":"function","function":{"name":"second","arguments":"{}"}}]},
			{"role":"tool","tool_call_id":"call_legacy_1","content":"result"}
		]
	}`), &req))
	result, err := ConvertRequest(nil, nil, types.RelayFormatOpenAIResponses, &req)
	require.NoError(t, err)
	got := result.Value.(*dto.OpenAIResponsesRequest)
	assert.JSONEq(t, `[
		{"type":"function_call","name":"first","call_id":"call_legacy_2","arguments":"{\"n\":42}"},
		{"type":"function_call_output","call_id":"call_legacy_2","output":"done"},
		{"role":"assistant","content":"checking"},
		{"type":"function_call","name":"second","call_id":"call_legacy_1","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_legacy_1","output":"result"}
	]`, string(got.Input))
}

func TestConvertRequestChatToResponsesPreservesAllowedToolsAndStrictness(t *testing.T) {
	var req dto.GeneralOpenAIRequest
	require.NoError(t, kitutil.Unmarshal([]byte(`{
		"model":"gpt-4o","messages":[{"role":"user","content":"hello"}],
		"tools":[
			{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{"limit":{"type":"integer"}}}}},
			{"type":"function","function":{"name":"now","strict":true,"parameters":{"type":"object","properties":{},"required":[],"additionalProperties":false}}},
			{"type":"custom","custom":{"name":"patch","format":{"type":"text"}}}
		],
		"tool_choice":{"type":"allowed_tools","allowed_tools":{"mode":"auto","tools":[
			{"type":"function","function":{"name":"lookup"}},
			{"type":"custom","custom":{"name":"patch"}}
		]}}
	}`), &req))
	result, err := ConvertRequest(context.Background(), &convmeta.Values{
		Options: &convmeta.Options{ToolLossPolicy: types.ConversionLossPolicySafe},
	}, types.RelayFormatOpenAIResponses, &req)
	require.NoError(t, err)
	got := result.Value.(*dto.OpenAIResponsesRequest)
	assert.JSONEq(t, `{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"lookup"},{"type":"custom","name":"patch"}]}`, string(got.ToolChoice))
	assert.JSONEq(t, `[
		{"type":"function","name":"lookup","strict":false,"parameters":{"type":"object","properties":{"limit":{"type":"integer"}}}},
		{"type":"function","name":"now","strict":true,"parameters":{"type":"object","properties":{},"required":[],"additionalProperties":false}},
		{"type":"custom","name":"patch","format":{"type":"text"}}
	]`, string(got.Tools))
}

func TestGeminiToOpenAIChatPreservesTextAlongsideToolCalls(t *testing.T) {
	const text = "I will check the weather."
	call := dto.GeminiPart{FunctionCall: &dto.FunctionCall{
		ID: "call_weather", FunctionName: "get_weather", Arguments: map[string]any{"city": "Paris"},
	}}
	for _, tt := range []struct {
		name      string
		parts     []dto.GeminiPart
		wantText  []string
		wantCalls int
	}{
		{name: "text and call", parts: []dto.GeminiPart{{Text: text}, call}, wantText: []string{text}, wantCalls: 1},
		{name: "text around call", parts: []dto.GeminiPart{{Text: text}, call, {Text: "Please wait."}}, wantText: []string{text, "Please wait."}, wantCalls: 1},
		{name: "call only", parts: []dto.GeminiPart{call}, wantCalls: 1},
		{name: "text only", parts: []dto.GeminiPart{{Text: text}}, wantText: []string{text}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			request := &dto.GeminiChatRequest{Contents: []dto.GeminiChatContent{{Role: "model", Parts: tt.parts}}}
			result, err := ConvertRequest(context.Background(), &convmeta.Values{
				UpstreamModelName: "gpt-4o", ChannelMetaAttached: true,
			}, types.RelayFormatOpenAI, request)
			require.NoError(t, err)
			converted, ok := result.Value.(*dto.GeneralOpenAIRequest)
			require.True(t, ok)
			// Verify the JSON sent upstream, including custom DTO serialization.
			body, err := kitutil.Marshal(converted)
			require.NoError(t, err)
			var wire dto.GeneralOpenAIRequest
			require.NoError(t, kitutil.Unmarshal(body, &wire))
			require.Len(t, wire.Messages, 1)
			assistant := wire.Messages[0]
			assert.Equal(t, "assistant", assistant.Role)
			content := assistant.ParseContent()
			require.Len(t, content, len(tt.wantText))
			for i, want := range tt.wantText {
				assert.Equal(t, "text", content[i].Type)
				assert.Equal(t, want, content[i].Text)
			}
			calls := assistant.ParseToolCalls()
			require.Len(t, calls, tt.wantCalls)
			if tt.wantCalls > 0 {
				assert.Equal(t, "call_weather", calls[0].ID)
				assert.Equal(t, "get_weather", calls[0].Function.Name)
				assert.JSONEq(t, `{"city":"Paris"}`, calls[0].Function.Arguments)
			}
		})
	}
}
