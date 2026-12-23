package oaichat

import (
	"testing"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/convmeta"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/internal/oai_responses"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResponseOpenAI2GeminiMapsTextToolFinishReasonAndUsage(t *testing.T) {
	msg := dto.Message{
		Role:    "assistant",
		Content: "hello",
	}
	msg.SetToolCalls([]dto.ToolCallRequest{
		{
			ID:   "call_1",
			Type: "function",
			Function: dto.FunctionRequest{
				Name:      "lookup",
				Arguments: `{"q":"x"}`,
			},
		},
	})

	resp := ResponseOpenAI2Gemini(&dto.OpenAITextResponse{
		Model: "gpt-test",
		Choices: []dto.OpenAITextResponseChoice{
			{
				Index:        2,
				Message:      msg,
				FinishReason: "length",
			},
		},
		Usage: dto.Usage{
			PromptTokens:     11,
			CompletionTokens: 5,
			TotalTokens:      16,
		},
	}, nil)

	assert.Equal(t, 11, resp.UsageMetadata.PromptTokenCount)
	assert.Equal(t, 5, resp.UsageMetadata.CandidatesTokenCount)
	assert.Equal(t, 16, resp.UsageMetadata.TotalTokenCount)
	require.NotNil(t, resp.UsageMetadata.BillingUsage)
	require.NotNil(t, resp.UsageMetadata.BillingUsage.OpenAIUsage)
	assert.Equal(t, dto.BillingUsageSourceOAIChat, resp.UsageMetadata.BillingUsage.Source)
	assert.Equal(t, dto.BillingUsageSemanticOpenAI, resp.UsageMetadata.BillingUsage.Semantic)
	assert.Equal(t, 11, resp.UsageMetadata.BillingUsage.OpenAIUsage.PromptTokens)
	assert.Equal(t, 5, resp.UsageMetadata.BillingUsage.OpenAIUsage.CompletionTokens)
	assert.Equal(t, 16, resp.UsageMetadata.BillingUsage.OpenAIUsage.TotalTokens)
	assert.Nil(t, resp.UsageMetadata.BillingUsage.OpenAIUsage.BillingUsage)
	require.Len(t, resp.Candidates, 1)
	assert.Equal(t, int64(2), resp.Candidates[0].Index)
	require.NotNil(t, resp.Candidates[0].FinishReason)
	assert.Equal(t, "MAX_TOKENS", *resp.Candidates[0].FinishReason)
	require.Len(t, resp.Candidates[0].Content.Parts, 2)
	assert.Equal(t, "hello", resp.Candidates[0].Content.Parts[0].Text)
	require.NotNil(t, resp.Candidates[0].Content.Parts[1].FunctionCall)
	assert.Equal(t, "lookup", resp.Candidates[0].Content.Parts[1].FunctionCall.FunctionName)
	assert.Equal(t, map[string]any{"q": "x"}, resp.Candidates[0].Content.Parts[1].FunctionCall.Arguments)
}

func TestStreamResponseOpenAI2GeminiMapsToolCallFinishReasonAndUsage(t *testing.T) {
	resp := StreamResponseOpenAI2Gemini(&dto.ChatCompletionsStreamResponse{
		Choices: []dto.ChatCompletionsStreamResponseChoice{
			{
				Index:        1,
				FinishReason: geminiRespPtr("tool_calls"),
				Delta: dto.ChatCompletionsStreamResponseChoiceDelta{
					ToolCalls: []dto.ToolCallResponse{
						{
							Type: "function",
							Function: dto.FunctionResponse{
								Name:      "lookup",
								Arguments: `{"q":"x"}`,
							},
						},
					},
				},
			},
		},
		Usage: &dto.Usage{
			PromptTokens:     13,
			CompletionTokens: 8,
			TotalTokens:      21,
		},
	}, &convmeta.Values{})

	require.NotNil(t, resp)
	assert.Equal(t, 13, resp.UsageMetadata.PromptTokenCount)
	assert.Equal(t, 8, resp.UsageMetadata.CandidatesTokenCount)
	assert.Equal(t, 21, resp.UsageMetadata.TotalTokenCount)
	require.NotNil(t, resp.UsageMetadata.BillingUsage)
	require.NotNil(t, resp.UsageMetadata.BillingUsage.OpenAIUsage)
	assert.Equal(t, 13, resp.UsageMetadata.BillingUsage.OpenAIUsage.PromptTokens)
	assert.Equal(t, 8, resp.UsageMetadata.BillingUsage.OpenAIUsage.CompletionTokens)
	require.Len(t, resp.Candidates, 1)
	assert.Equal(t, int64(1), resp.Candidates[0].Index)
	require.NotNil(t, resp.Candidates[0].FinishReason)
	assert.Equal(t, "STOP", *resp.Candidates[0].FinishReason)
	require.Len(t, resp.Candidates[0].Content.Parts, 1)
	require.NotNil(t, resp.Candidates[0].Content.Parts[0].FunctionCall)
	assert.Equal(t, "lookup", resp.Candidates[0].Content.Parts[0].FunctionCall.FunctionName)
	assert.Equal(t, map[string]any{"q": "x"}, resp.Candidates[0].Content.Parts[0].FunctionCall.Arguments)
}

func TestResponsesToGeminiPreservesThoughtAndCustomToolInput(t *testing.T) {
	const input = "a \"quote\"\nand a \\ slash"
	tool := dto.ResponsesOutput{
		Type: "custom_tool_call", ID: "ct_1", CallId: "call_1", Name: "edit_file",
		Input: []byte(`"a \"quote\"\nand a \\ slash"`),
	}
	response := &dto.OpenAIResponsesResponse{
		Status:            []byte(`"incomplete"`),
		IncompleteDetails: &dto.IncompleteDetails{Reason: "max_output_tokens"},
		Usage:             &dto.Usage{InputTokens: 8, OutputTokens: 6, OutputTokensDetails: &dto.OutputTokenDetails{ReasoningTokens: 4}},
		Output: []dto.ResponsesOutput{
			{Type: "reasoning", ID: "rs_1", Summary: []dto.ResponsesReasoningSummaryPart{{Type: "summary_text", Text: "Plan"}}},
			{Type: "message", Role: "assistant", ID: "msg_1", Content: []dto.ResponsesOutputContent{{Type: "refusal", Refusal: "Cannot continue"}}},
			tool,
		},
	}
	chat, _, err := oairesponses.ResponsesResponseToChatCompletionsResponse(response, "chatcmpl-test")
	require.NoError(t, err)
	gemini := ResponseOpenAI2Gemini(chat, nil)
	require.Len(t, gemini.Candidates, 1)
	assert.Equal(t, "MAX_TOKENS", *gemini.Candidates[0].FinishReason)
	require.Len(t, gemini.Candidates[0].Content.Parts, 3)
	assert.Equal(t, dto.GeminiPart{Text: "Plan", Thought: true}, gemini.Candidates[0].Content.Parts[0])
	assert.Equal(t, dto.GeminiPart{Text: "Cannot continue"}, gemini.Candidates[0].Content.Parts[1])
	assert.Equal(t, &dto.FunctionCall{ID: "call_1", FunctionName: "edit_file", Arguments: map[string]any{"input": input}}, gemini.Candidates[0].Content.Parts[2].FunctionCall)
	assert.Equal(t, 2, gemini.UsageMetadata.CandidatesTokenCount)
	assert.Equal(t, 4, gemini.UsageMetadata.ThoughtsTokenCount)
	assert.Equal(t, 14, gemini.UsageMetadata.TotalTokenCount)

	chatState := oairesponses.NewResponsesToChatStreamState("test", true)
	geminiState := NewChatToGeminiStreamState()
	var responses []*dto.GeminiChatResponse
	var parts []dto.GeminiPart
	for _, event := range []dto.ResponsesStreamResponse{
		{Type: "response.reasoning_summary_text.delta", ItemID: "rs_1", Delta: "Plan"},
		{Type: "response.refusal.delta", ItemID: "msg_1", Delta: "Cannot continue"},
		{Type: "response.output_item.added", Item: &dto.ResponsesOutput{Type: tool.Type, ID: tool.ID, CallId: tool.CallId, Name: tool.Name}},
		{Type: "response.custom_tool_call_input.delta", ItemID: tool.ID, Delta: `a "quote"`},
		{Type: "response.custom_tool_call_input.delta", ItemID: tool.ID, Delta: "\nand a \\ slash"},
		{Type: "response.incomplete", Response: response},
	} {
		chunks, err := oairesponses.ResponsesStreamEventToChatChunks(&event, chatState)
		require.NoError(t, err)
		for i := range chunks {
			converted, err := geminiState.ConvertChunk(&chunks[i], nil)
			require.NoError(t, err)
			responses = append(responses, converted...)
			for _, result := range converted {
				for _, candidate := range result.Candidates {
					parts = append(parts, candidate.Content.Parts...)
				}
			}
		}
		if event.Type == "response.reasoning_summary_text.delta" {
			assert.Equal(t, gemini.Candidates[0].Content.Parts[:1], parts)
		}
	}
	assert.Equal(t, gemini.Candidates[0].Content.Parts, parts)
	require.Len(t, responses, 4)
	assert.Equal(t, "MAX_TOKENS", *responses[2].Candidates[0].FinishReason)
	assert.Equal(t, gemini.UsageMetadata.CandidatesTokenCount, responses[3].UsageMetadata.CandidatesTokenCount)
	assert.Equal(t, gemini.UsageMetadata.ThoughtsTokenCount, responses[3].UsageMetadata.ThoughtsTokenCount)
	assert.Equal(t, gemini.UsageMetadata.TotalTokenCount, responses[3].UsageMetadata.TotalTokenCount)
	finals, err := geminiState.Finalize(nil)
	require.NoError(t, err)
	assert.Empty(t, finals)
}

func geminiRespPtr[T any](value T) *T {
	return &value
}
