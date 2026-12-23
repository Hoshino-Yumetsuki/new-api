package oairesponses

import (
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/relaykit/dto"
	kitutil "github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeResponsesUsagePreservesImageCacheDetails(t *testing.T) {
	for _, tc := range []struct {
		name        string
		imageTokens int
	}{
		{name: "image cache", imageTokens: 200},
		{name: "explicit zero image cache", imageTokens: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			imageTokens, audioTokens := tc.imageTokens, 0
			source := &dto.Usage{
				InputTokens:  1000,
				OutputTokens: 100,
				InputTokensDetails: &dto.InputTokenDetails{
					CachedTokens:         300,
					CachedCreationTokens: 20,
					CacheWriteTokens:     10,
					TextTokens:           400,
					ImageTokens:          600,
					CachedTokensDetails: &dto.CachedTokenDetails{
						ImageTokens: &imageTokens,
						AudioTokens: &audioTokens,
					},
				},
			}

			usage := NormalizeResponsesUsage(source)
			assert.Equal(t, *source.InputTokensDetails, usage.PromptTokensDetails)
			details := usage.PromptTokensDetails.CachedTokensDetails
			require.NotNil(t, details)
			require.NotNil(t, details.ImageTokens)
			require.NotNil(t, details.AudioTokens)
			assert.Nil(t, details.TextTokens, "missing modalities must remain absent")

			imageTokens, audioTokens = 999, 888
			source.InputTokensDetails.ImageTokens = 9999
			assert.Equal(t, tc.imageTokens, *details.ImageTokens, "later source updates must not change billable image cache")
			assert.Zero(t, *details.AudioTokens, "explicit zero must survive normalization and source mutation")
			assert.Equal(t, 600, usage.PromptTokensDetails.ImageTokens)
		})
	}
}

func TestResponsesResponseToChatCompletionsPreservesTextAndToolCalls(t *testing.T) {
	resp := &dto.OpenAIResponsesResponse{
		ID:        "resp_1",
		CreatedAt: 123,
		Model:     "gpt-test",
		Status:    []byte(`"completed"`),
		Output: []dto.ResponsesOutput{
			{
				Type: responsesOutputTypeMessage,
				Role: "assistant",
				Content: []dto.ResponsesOutputContent{
					{Type: "output_text", Text: "I will call a tool."},
				},
			},
			{
				Type:      responsesOutputTypeFunctionCall,
				ID:        "fc_1",
				CallId:    "call_1",
				Name:      "lookup",
				Arguments: []byte(`{"q":"x"}`),
			},
		},
		Usage: &dto.Usage{InputTokens: 3, OutputTokens: 4, TotalTokens: 7},
	}

	chat, usage, err := ResponsesResponseToChatCompletionsResponse(resp, "chatcmpl_1")
	require.NoError(t, err)
	require.NotNil(t, usage)

	require.Len(t, chat.Choices, 1)
	assert.Equal(t, "tool_calls", chat.Choices[0].FinishReason)
	assert.Equal(t, "I will call a tool.", chat.Choices[0].Message.StringContent())
	toolCalls := chat.Choices[0].Message.ParseToolCalls()
	require.Len(t, toolCalls, 1)
	assert.Equal(t, "call_1", toolCalls[0].ID)
	assert.Equal(t, "lookup", toolCalls[0].Function.Name)
	assert.Equal(t, `{"q":"x"}`, toolCalls[0].Function.Arguments)
	assert.Equal(t, 7, usage.TotalTokens)
}

func TestResponsesResponseToChatCompletionsPreservesReasoningSummary(t *testing.T) {
	resp := &dto.OpenAIResponsesResponse{
		ID:     "resp_1",
		Model:  "gpt-test",
		Status: []byte(`"completed"`),
		Output: []dto.ResponsesOutput{
			{
				Type: responsesOutputTypeReasoning,
				Summary: []dto.ResponsesReasoningSummaryPart{
					{Type: "summary_text", Text: "first summary"},
					{Type: "summary_text", Text: "second summary"},
				},
			},
			{
				Type: responsesOutputTypeMessage,
				Role: "assistant",
				Content: []dto.ResponsesOutputContent{
					{Type: "output_text", Text: "final"},
				},
			},
		},
	}

	chat, _, err := ResponsesResponseToChatCompletionsResponse(resp, "chatcmpl_1")
	require.NoError(t, err)
	assert.Equal(t, "first summary\n\nsecond summary", chat.Choices[0].Message.GetReasoningContent())
	assert.Equal(t, "final", chat.Choices[0].Message.StringContent())
}

func TestResponsesResponseToChatCompletionsSeparatesInterleavedOutputItems(t *testing.T) {
	resp := &dto.OpenAIResponsesResponse{
		ID:     "resp_1",
		Model:  "gpt-test",
		Status: []byte(`"completed"`),
		Output: interleavedReasoningAndTextOutput(),
	}

	chat, _, err := ResponsesResponseToChatCompletionsResponse(resp, "chatcmpl_1")
	require.NoError(t, err)
	assert.Equal(t, "**Planning file inspection**\n\n**Clarifying environment task requirements**", chat.Choices[0].Message.GetReasoningContent())
	assert.Equal(t, "I’ll inspect the starter repository.\n\nWhat would you like me to build?", chat.Choices[0].Message.StringContent())
}

func TestResponsesFinishReasonFromIncompleteStatus(t *testing.T) {
	tests := []struct {
		name   string
		reason string
		want   string
	}{
		{name: "max output", reason: responsesIncompleteReasonMaxTokens, want: "length"},
		{name: "content filter", reason: responsesIncompleteReasonContentFilter, want: "content_filter"},
		{name: "unknown", reason: "other", want: "length"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ResponsesFinishReasonFromStatus(&dto.OpenAIResponsesResponse{
				Status:            []byte(`"incomplete"`),
				IncompleteDetails: &dto.IncompleteDetails{Reason: tt.reason},
			})
			require.True(t, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestResponsesStreamEventToChatChunksUsesOutputIndexForToolArguments(t *testing.T) {
	state := newTestResponsesStreamState()
	outputIndex := 1

	var chunks []dto.ChatCompletionsStreamResponse
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{Type: responsesEventCreated})...)
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{Type: responsesEventOutputTextDelta, Delta: "text before tool"})...)
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type:        responsesEventFunctionArgsDelta,
		OutputIndex: &outputIndex,
		Delta:       `{"cmd":"ls"}`,
	})...)
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type:        responsesEventOutputItemAdded,
		OutputIndex: &outputIndex,
		Item: &dto.ResponsesOutput{
			Type:   responsesOutputTypeFunctionCall,
			ID:     "fc_1",
			CallId: "call_1",
			Name:   "exec",
		},
	})...)
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type: responsesEventCompleted,
		Response: &dto.OpenAIResponsesResponse{
			Status: []byte(`"completed"`),
			Usage:  &dto.Usage{InputTokens: 1, OutputTokens: 2, TotalTokens: 3},
		},
	})...)

	require.Len(t, chunks, 4)
	assert.Equal(t, "assistant", chunks[0].Choices[0].Delta.Role)
	assert.Equal(t, "text before tool", chunks[1].Choices[0].Delta.GetContentString())
	tool := chunks[2].Choices[0].Delta.ToolCalls[0]
	require.NotNil(t, tool.Index)
	assert.Equal(t, 0, *tool.Index)
	assert.Equal(t, "call_1", tool.ID)
	assert.Equal(t, "exec", tool.Function.Name)
	assert.Equal(t, `{"cmd":"ls"}`, tool.Function.Arguments)
	require.NotNil(t, chunks[3].Choices[0].FinishReason)
	assert.Equal(t, "tool_calls", *chunks[3].Choices[0].FinishReason)
	assert.Equal(t, 3, state.Usage.TotalTokens)
}

func TestResponsesStreamEventToChatChunksDoesNotDuplicatePendingArgsWithOutputIndexAndItemID(t *testing.T) {
	state := newTestResponsesStreamState()
	outputIndex := 1

	var chunks []dto.ChatCompletionsStreamResponse
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{Type: responsesEventCreated})...)
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type:        responsesEventFunctionArgsDelta,
		OutputIndex: &outputIndex,
		ItemID:      "fc_1",
		Delta:       `{"q":"x"}`,
	})...)
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type:        responsesEventOutputItemAdded,
		OutputIndex: &outputIndex,
		ItemID:      "fc_1",
		Item: &dto.ResponsesOutput{
			Type:   responsesOutputTypeFunctionCall,
			ID:     "fc_1",
			CallId: "call_1",
			Name:   "lookup",
		},
	})...)

	require.Len(t, chunks, 2)
	tool := chunks[1].Choices[0].Delta.ToolCalls[0]
	assert.Equal(t, "call_1", tool.ID)
	assert.Equal(t, "lookup", tool.Function.Name)
	assert.Equal(t, `{"q":"x"}`, tool.Function.Arguments)
	assert.Empty(t, state.pendingArgsByOutputIndex)
	assert.Empty(t, state.pendingArgsByItemID)
}

func TestResponsesStreamEventToChatChunksDrainsItemOnlyPendingArgsWhenOutputIndexArrives(t *testing.T) {
	state := newTestResponsesStreamState()
	outputIndex := 1

	var chunks []dto.ChatCompletionsStreamResponse
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{Type: responsesEventCreated})...)
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type:   responsesEventFunctionArgsDelta,
		ItemID: "fc_1",
		Delta:  `{"q":"x"}`,
	})...)
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type:        responsesEventOutputItemAdded,
		OutputIndex: &outputIndex,
		ItemID:      "fc_1",
		Item: &dto.ResponsesOutput{
			Type:   responsesOutputTypeFunctionCall,
			CallId: "call_1",
			Name:   "lookup",
		},
	})...)

	require.Len(t, chunks, 2)
	tool := chunks[1].Choices[0].Delta.ToolCalls[0]
	assert.Equal(t, "call_1", tool.ID)
	assert.Equal(t, "lookup", tool.Function.Name)
	assert.Equal(t, `{"q":"x"}`, tool.Function.Arguments)
	assert.Empty(t, state.pendingArgsByOutputIndex)
	assert.Empty(t, state.pendingArgsByItemID)
}

func TestResponsesStreamEventToChatChunksCustomToolAndReasoning(t *testing.T) {
	state := newTestResponsesStreamState()
	outputIndex := 0

	chunks := mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type:  responsesEventReasoningTextDelta,
		Delta: "thinking",
	})
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type:        responsesEventOutputItemAdded,
		OutputIndex: &outputIndex,
		Item: &dto.ResponsesOutput{
			Type:   responsesOutputTypeCustomToolCall,
			ID:     "ct_1",
			CallId: "call_custom",
			Name:   "apply_patch",
		},
	})...)
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type:        responsesEventCustomToolInputDelta,
		OutputIndex: &outputIndex,
		Delta:       "patch body",
	})...)
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type: responsesEventIncomplete,
		Response: &dto.OpenAIResponsesResponse{
			IncompleteDetails: &dto.IncompleteDetails{Reason: responsesIncompleteReasonContentFilter},
		},
	})...)

	require.Len(t, chunks, 5)
	assert.Equal(t, "thinking", chunks[1].Choices[0].Delta.GetReasoningContent())
	assert.Equal(t, "call_custom", chunks[2].Choices[0].Delta.ToolCalls[0].ID)
	assert.Equal(t, dto.CustomType, chunks[2].Choices[0].Delta.ToolCalls[0].Type)
	require.NotNil(t, chunks[2].Choices[0].Delta.ToolCalls[0].Custom)
	assert.Equal(t, "apply_patch", chunks[2].Choices[0].Delta.ToolCalls[0].Custom.Name)
	assert.Empty(t, chunks[3].Choices[0].Delta.ToolCalls[0].ID)
	assert.Equal(t, dto.CustomType, chunks[3].Choices[0].Delta.ToolCalls[0].Type)
	require.NotNil(t, chunks[3].Choices[0].Delta.ToolCalls[0].Custom)
	assert.Equal(t, "patch body", chunks[3].Choices[0].Delta.ToolCalls[0].Custom.Input)
	require.NotNil(t, chunks[4].Choices[0].FinishReason)
	assert.Equal(t, "content_filter", *chunks[4].Choices[0].FinishReason)
}

func TestResponsesStreamEventToChatChunksUsesTerminalDoneOutput(t *testing.T) {
	state := newTestResponsesStreamState()
	chunks := mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type: responsesEventDone,
		Response: &dto.OpenAIResponsesResponse{
			Status: []byte(`"completed"`),
			Output: []dto.ResponsesOutput{
				{
					Type: responsesOutputTypeMessage,
					Role: "assistant",
					Content: []dto.ResponsesOutputContent{
						{Type: "output_text", Text: "terminal text"},
					},
				},
				{
					Type:      responsesOutputTypeFunctionCall,
					ID:        "fc_1",
					CallId:    "call_1",
					Name:      "lookup",
					Arguments: []byte(`{"q":"x"}`),
				},
			},
		},
	})

	require.Len(t, chunks, 4)
	assert.Equal(t, "assistant", chunks[0].Choices[0].Delta.Role)
	assert.Equal(t, "terminal text", chunks[1].Choices[0].Delta.GetContentString())
	tool := chunks[2].Choices[0].Delta.ToolCalls[0]
	assert.Equal(t, "lookup", tool.Function.Name)
	assert.Equal(t, `{"q":"x"}`, tool.Function.Arguments)
	require.NotNil(t, chunks[3].Choices[0].FinishReason)
	assert.Equal(t, "tool_calls", *chunks[3].Choices[0].FinishReason)
}

func TestResponsesStreamEventToChatChunksDoesNotResendToolOnTerminalOutput(t *testing.T) {
	state := newTestResponsesStreamState()
	outputIndex := 0

	var chunks []dto.ChatCompletionsStreamResponse
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{Type: responsesEventCreated})...)
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type:        responsesEventOutputItemAdded,
		OutputIndex: &outputIndex,
		Item: &dto.ResponsesOutput{
			Type:   responsesOutputTypeFunctionCall,
			ID:     "fc_1",
			CallId: "call_1",
			Name:   "lookup",
		},
	})...)
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type:        responsesEventFunctionArgsDelta,
		OutputIndex: &outputIndex,
		Delta:       `{"q":"x"}`,
	})...)
	chunks = append(chunks, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
		Type: responsesEventCompleted,
		Response: &dto.OpenAIResponsesResponse{
			Status: []byte(`"completed"`),
			Output: []dto.ResponsesOutput{
				{
					Type:      responsesOutputTypeFunctionCall,
					ID:        "fc_1",
					CallId:    "call_1",
					Name:      "lookup",
					Arguments: []byte(`{"q":"x"}`),
				},
			},
		},
	})...)

	var totalArgs strings.Builder
	toolIndexes := map[int]bool{}
	var finishReason string
	for _, chunk := range chunks {
		for _, choice := range chunk.Choices {
			for _, tc := range choice.Delta.ToolCalls {
				require.NotNil(t, tc.Index)
				toolIndexes[*tc.Index] = true
				totalArgs.WriteString(tc.Function.Arguments)
			}
			if choice.FinishReason != nil {
				finishReason = *choice.FinishReason
			}
		}
	}

	assert.Equal(t, map[int]bool{0: true}, toolIndexes)
	assert.Equal(t, `{"q":"x"}`, totalArgs.String())
	assert.Equal(t, "tool_calls", finishReason)
}

func TestResponsesStreamToolUsesFinalCallIdentity(t *testing.T) {
	for _, callID := range []string{"call_real", ""} {
		t.Run("call_id="+callID, func(t *testing.T) {
			state := newTestResponsesStreamState()
			item := dto.ResponsesOutput{Type: responsesOutputTypeFunctionCall, ID: "fc_1", Name: "lookup"}
			arguments := `{"q":"x"}`
			assert.Empty(t, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{Type: responsesEventOutputItemAdded, OutputIndex: intPointer(0), Item: &item}))
			assert.Empty(t, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{Type: responsesEventFunctionArgsDelta, ItemID: item.ID, Delta: `{"q":`}))
			assert.Empty(t, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{Type: responsesEventFunctionArgsDone, ItemID: item.ID, Arguments: &arguments}))
			finalItem := item
			finalItem.Arguments = []byte(arguments)
			assert.Empty(t, mustStreamChunks(t, state, &dto.ResponsesStreamResponse{Type: responsesEventOutputItemDone, OutputIndex: intPointer(0), Item: &finalItem}))
			finalItem.CallId = callID
			chunks := mustStreamChunks(t, state, &dto.ResponsesStreamResponse{
				Type: responsesEventCompleted, Response: &dto.OpenAIResponsesResponse{Output: []dto.ResponsesOutput{finalItem}},
			})
			require.Len(t, chunks, 3)
			require.Len(t, chunks[1].Choices[0].Delta.ToolCalls, 1)
			tool := chunks[1].Choices[0].Delta.ToolCalls[0]
			wantID := callID
			if wantID == "" {
				wantID = item.ID
			}
			assert.Equal(t, wantID, tool.ID)
			assert.Equal(t, "lookup", tool.Function.Name)
			assert.Equal(t, arguments, tool.Function.Arguments)
			require.NotNil(t, chunks[2].Choices[0].FinishReason)
			assert.Equal(t, "tool_calls", *chunks[2].Choices[0].FinishReason)
		})
	}
}

func TestFinalizeResponsesToChatStreamFlushesPendingDeltaOnlyArguments(t *testing.T) {
	state := newTestResponsesStreamState()
	outputIndex := 2
	_, err := ResponsesStreamEventToChatChunks(&dto.ResponsesStreamResponse{
		Type:        responsesEventFunctionArgsDelta,
		OutputIndex: &outputIndex,
		Delta:       `{"pending":true}`,
	}, state)
	require.NoError(t, err)

	chunks := FinalizeResponsesToChatStream(state)
	require.Len(t, chunks, 3)
	tool := chunks[1].Choices[0].Delta.ToolCalls[0]
	assert.Equal(t, "call_output_2", tool.ID)
	assert.Equal(t, `{"pending":true}`, tool.Function.Arguments)
	require.NotNil(t, chunks[2].Choices[0].FinishReason)
	assert.Equal(t, "tool_calls", *chunks[2].Choices[0].FinishReason)
}

func TestResponsesStreamFailureDoesNotEmitSuccessOnFinalize(t *testing.T) {
	for _, event := range []dto.ResponsesStreamResponse{
		{Type: "error", Message: "upstream overloaded"},
		{Type: "response.error", Message: "upstream overloaded"},
		{Type: "response.failed", Response: &dto.OpenAIResponsesResponse{Error: map[string]any{"message": "upstream overloaded"}}},
	} {
		t.Run(event.Type, func(t *testing.T) {
			chat := newTestResponsesStreamState()
			claude := NewResponsesToClaudeStreamState("msg", "test")
			text := &dto.ResponsesStreamResponse{Type: responsesEventOutputTextDelta, Delta: "partial"}
			require.NotEmpty(t, mustStreamChunks(t, chat, text))
			_, _, err := claude.ConvertChunk(text, 0)
			require.NoError(t, err)
			out, err := ResponsesStreamEventToChatChunks(&event, chat)
			require.ErrorContains(t, err, "upstream overloaded")
			assert.Empty(t, out)
			assert.Empty(t, FinalizeResponsesToChatStream(chat))
			claudeOut, _, err := claude.ConvertChunk(&event, 0)
			require.ErrorContains(t, err, "upstream overloaded")
			assert.Empty(t, claudeOut)
			claudeOut, err = claude.Finalize(0)
			require.NoError(t, err)
			assert.Empty(t, claudeOut)
		})
	}
}

func TestResponsesIncompleteEventKeepsRefusalAndReasoningUsage(t *testing.T) {
	var event dto.ResponsesStreamResponse
	require.NoError(t, kitutil.Unmarshal([]byte(`{
		"type":"response.incomplete",
		"response":{"status":"completed","incomplete_details":{"reason":"content_filter"},
			"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Sorry. "},{"type":"refusal","refusal":"I can’t help with that."}]}],
			"usage":{"input_tokens":3,"output_tokens":8,"output_tokens_details":{"reasoning_tokens":5}}
		}
	}`), &event))
	const wantText = "Sorry. I can’t help with that."
	chat, usage, err := ResponsesResponseToChatCompletionsResponse(responsesTerminalResponse(&event), "chatcmpl-test")
	require.NoError(t, err)
	assert.Equal(t, wantText, chat.Choices[0].Message.StringContent())
	assert.Equal(t, "content_filter", chat.Choices[0].FinishReason)
	assert.Equal(t, 5, usage.CompletionTokenDetails.ReasoningTokens)
	assert.Equal(t, 11, usage.TotalTokens)
	assert.Equal(t, "completed", responseStatusString(event.Response), "the terminal event is shared with other consumers")

	state := newTestResponsesStreamState()
	state.IncludeUsage = true
	chunks := mustStreamChunks(t, state, &event)
	var text strings.Builder
	for _, chunk := range chunks {
		for _, choice := range chunk.Choices {
			text.WriteString(choice.Delta.GetContentString())
		}
	}
	assert.Equal(t, wantText, text.String())
	assert.Equal(t, "content_filter", *chunks[len(chunks)-2].Choices[0].FinishReason)
	assert.Equal(t, 5, chunks[len(chunks)-1].Usage.CompletionTokenDetails.ReasoningTokens)

	message, _, err := ResponsesResponseToClaudeMessagesResponse(responsesTerminalResponse(&event))
	require.NoError(t, err)
	require.Len(t, message.Content, 2)
	assert.Equal(t, wantText, message.Content[0].GetText()+message.Content[1].GetText())
	claude := NewResponsesToClaudeStreamState("", "test")
	converted, _, err := claude.ConvertChunk(&event, 0)
	require.NoError(t, err)
	assert.Equal(t, wantText, joinedClaudeDeltas(converted, "text_delta"))
	assert.Equal(t, message.StopReason, *responsesOfType(converted, "message_delta")[0].Delta.StopReason)
}

func TestResponsesReasoningSnapshotUsesStreamedRepresentation(t *testing.T) {
	terminalItem := dto.ResponsesOutput{
		Type:    responsesOutputTypeReasoning,
		ID:      "rs",
		Summary: []dto.ResponsesReasoningSummaryPart{{Type: "summary_text", Text: "Plan first"}, {Type: "summary_text", Text: "Then answer"}},
		Content: []dto.ResponsesOutputContent{{Type: "reasoning_text", Text: "Unrelated content"}, {Type: "reasoning_text", Text: "Must not replace this summary part"}},
	}
	chat := newTestResponsesStreamState()
	claude := NewResponsesToClaudeStreamState("", "test")
	var chatText, claudeText strings.Builder
	for _, event := range []dto.ResponsesStreamResponse{
		{Type: responsesEventReasoningSummaryDelta, ItemID: terminalItem.ID, SummaryIndex: intPointer(0), Delta: "Plan"},
		{Type: responsesEventCompleted, Response: &dto.OpenAIResponsesResponse{Output: []dto.ResponsesOutput{terminalItem}}},
	} {
		for _, chunk := range mustStreamChunks(t, chat, &event) {
			for _, choice := range chunk.Choices {
				chatText.WriteString(choice.Delta.GetReasoningContent())
			}
		}
		converted, _, err := claude.ConvertChunk(&event, 0)
		require.NoError(t, err)
		claudeText.WriteString(joinedClaudeDeltas(converted, "thinking_delta"))
	}
	assert.Equal(t, "Plan first\n\nThen answer", chatText.String())
	assert.Equal(t, chatText.String(), claudeText.String())
}

func TestResponsesContentPartDonePreservesAnnotations(t *testing.T) {
	var partDone dto.ResponsesStreamResponse
	require.NoError(t, kitutil.Unmarshal([]byte(`{
		"type":"response.content_part.done","output_index":0,"content_index":0,"item_id":"msg",
		"part":{"type":"output_text","text":"Source","annotations":[{"type":"url_citation","url":"https://example.com","start_index":0,"end_index":6}]}
	}`), &partDone))
	terminalItem := dto.ResponsesOutput{Type: responsesOutputTypeMessage, Role: "assistant", ID: "msg", Content: []dto.ResponsesOutputContent{
		{Type: "output_text", Text: "Source", Annotations: partDone.Part.Annotations},
	}}
	chat := newTestResponsesStreamState()
	claude := NewResponsesToClaudeStreamState("", "test")
	buffer := NewResponsesBufferedAccumulator()
	var chatAnnotations, claudeAnnotations []string
	for _, event := range []dto.ResponsesStreamResponse{
		partDone,
		{Type: responsesEventOutputItemDone, OutputIndex: intPointer(0), Item: &terminalItem},
		{Type: responsesEventCompleted, Response: &dto.OpenAIResponsesResponse{Output: []dto.ResponsesOutput{terminalItem}}},
	} {
		for _, chunk := range mustStreamChunks(t, chat, &event) {
			for _, choice := range chunk.Choices {
				if len(choice.Delta.Annotations) > 0 {
					chatAnnotations = append(chatAnnotations, string(choice.Delta.Annotations))
				}
			}
		}
		converted, _, err := claude.ConvertChunk(&event, 0)
		require.NoError(t, err)
		for _, chunk := range responsesOfType(converted, "content_block_delta") {
			if chunk.Delta.Type == "citations_delta" {
				claudeAnnotations = append(claudeAnnotations, string(chunk.Delta.Citation))
			}
		}
	}
	require.Len(t, chatAnnotations, 1)
	assert.JSONEq(t, `[{"type":"url_citation","url_citation":{"url":"https://example.com","start_index":0,"end_index":6}}]`, chatAnnotations[0])
	require.Len(t, claudeAnnotations, 1)
	assert.JSONEq(t, `{"type":"web_search_result_location","url":"https://example.com","cited_text":"Source"}`, claudeAnnotations[0])
	buffer.ProcessEvent(&partDone)
	response := &dto.OpenAIResponsesResponse{}
	buffer.SupplementResponseOutput(response)
	chatResponse, _, err := ResponsesResponseToChatCompletionsResponse(response, "chatcmpl-test")
	require.NoError(t, err)
	assert.JSONEq(t, chatAnnotations[0], string(chatResponse.Choices[0].Message.Annotations))
}

func TestResponsesBufferedAccumulatorSupplementsEmptyTerminalOutput(t *testing.T) {
	acc := NewResponsesBufferedAccumulator()
	outputIndex := 1
	acc.ProcessEvent(&dto.ResponsesStreamResponse{Type: responsesEventOutputTextDelta, Delta: "buffered text"})
	acc.ProcessEvent(&dto.ResponsesStreamResponse{
		Type:        responsesEventOutputItemAdded,
		OutputIndex: &outputIndex,
		Item: &dto.ResponsesOutput{
			Type:   responsesOutputTypeFunctionCall,
			ID:     "fc_1",
			CallId: "call_1",
			Name:   "lookup",
		},
	})
	acc.ProcessEvent(&dto.ResponsesStreamResponse{
		Type:        responsesEventFunctionArgsDelta,
		OutputIndex: &outputIndex,
		Delta:       `{"q":"x"}`,
	})

	resp := &dto.OpenAIResponsesResponse{
		Status: []byte(`"completed"`),
		Model:  "gpt-test",
	}
	acc.SupplementResponseOutput(resp)

	chat, _, err := ResponsesResponseToChatCompletionsResponse(resp, "chatcmpl_1")
	require.NoError(t, err)
	assert.Equal(t, "buffered text", chat.Choices[0].Message.StringContent())
	toolCalls := chat.Choices[0].Message.ParseToolCalls()
	require.Len(t, toolCalls, 1)
	assert.Equal(t, `{"q":"x"}`, toolCalls[0].Function.Arguments)
}

func TestResponsesBufferedAccumulatorMergesPartialTerminalOutput(t *testing.T) {
	acc := NewResponsesBufferedAccumulator()
	events := []dto.ResponsesStreamResponse{
		{Type: responsesEventOutputTextDelta, OutputIndex: intPointer(0), ItemID: "msg_1", Delta: "First answer."},
		{Type: responsesEventFunctionArgsDelta, OutputIndex: intPointer(1), ItemID: "fc_1", Delta: `{"q":"x"}`},
		{Type: responsesEventOutputItemDone, OutputIndex: intPointer(1), Item: &dto.ResponsesOutput{Type: responsesOutputTypeFunctionCall, ID: "fc_1", CallId: "call_1", Name: "lookup"}},
		{Type: responsesEventRefusalDelta, OutputIndex: intPointer(3), ItemID: "msg_2", Delta: "Cannot answer."},
	}
	for i := range events {
		acc.ProcessEvent(&events[i])
	}
	response := &dto.OpenAIResponsesResponse{Output: []dto.ResponsesOutput{
		{Type: "web_search_call", ID: "ws_1"},
		{Type: responsesOutputTypeMessage, ID: "msg_2", Role: "assistant", Content: []dto.ResponsesOutputContent{{Type: "refusal"}}},
	}}
	acc.SupplementResponseOutput(response)
	require.Len(t, response.Output, 4)
	assert.Equal(t, "ws_1", response.Output[0].ID)
	assert.Equal(t, "msg_1", response.Output[1].ID)
	assert.Equal(t, "fc_1", response.Output[2].ID)
	assert.Equal(t, "msg_2", response.Output[3].ID)
	assert.Equal(t, "Cannot answer.", response.Output[3].Content[0].Refusal)
	chat, _, err := ResponsesResponseToChatCompletionsResponse(response, "chatcmpl_1")
	require.NoError(t, err)
	calls := chat.Choices[0].Message.ParseToolCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, "call_1", calls[0].ID)
	assert.JSONEq(t, `{"q":"x"}`, calls[0].Function.Arguments)
}

func TestResponsesBufferedAccumulatorMatchesAnonymousTextSnapshot(t *testing.T) {
	acc := NewResponsesBufferedAccumulator()
	acc.ProcessEvent(&dto.ResponsesStreamResponse{Type: responsesEventOutputTextDelta, Delta: "one answer"})
	response := &dto.OpenAIResponsesResponse{Output: []dto.ResponsesOutput{
		{Type: responsesOutputTypeMessage, Role: "assistant", Content: []dto.ResponsesOutputContent{{Type: "output_text", Text: "one answer"}}},
	}}
	acc.SupplementResponseOutput(response)
	require.Len(t, response.Output, 1)
	assert.Equal(t, "one answer", ExtractOutputTextFromResponses(response))
}

func TestResponsesBufferedAccumulatorDoesNotDuplicatePendingArgsWithOutputIndexAndItemID(t *testing.T) {
	acc := NewResponsesBufferedAccumulator()
	outputIndex := 1
	acc.ProcessEvent(&dto.ResponsesStreamResponse{
		Type:        responsesEventFunctionArgsDelta,
		OutputIndex: &outputIndex,
		ItemID:      "fc_1",
		Delta:       `{"q":"x"}`,
	})
	acc.ProcessEvent(&dto.ResponsesStreamResponse{
		Type:        responsesEventOutputItemAdded,
		OutputIndex: &outputIndex,
		ItemID:      "fc_1",
		Item: &dto.ResponsesOutput{
			Type:   responsesOutputTypeFunctionCall,
			ID:     "fc_1",
			CallId: "call_1",
			Name:   "lookup",
		},
	})

	resp := &dto.OpenAIResponsesResponse{
		Status: []byte(`"completed"`),
		Model:  "gpt-test",
	}
	acc.SupplementResponseOutput(resp)

	chat, _, err := ResponsesResponseToChatCompletionsResponse(resp, "chatcmpl_1")
	require.NoError(t, err)
	toolCalls := chat.Choices[0].Message.ParseToolCalls()
	require.Len(t, toolCalls, 1)
	assert.Equal(t, `{"q":"x"}`, toolCalls[0].Function.Arguments)
	assert.Empty(t, acc.pendingByOutputIndex)
	assert.Empty(t, acc.pendingByItemID)
}

func TestResponsesBufferedAccumulatorPreservesInterleavedReasoningAndTextItems(t *testing.T) {
	acc := NewResponsesBufferedAccumulator()
	events := []dto.ResponsesStreamResponse{
		bufferedOutputItemAdded(0, "rs_1", responsesOutputTypeReasoning),
		{Type: responsesEventReasoningSummaryDelta, OutputIndex: intPointer(0), ItemID: "rs_1", Delta: "**Planning file inspection**"},
		bufferedOutputItemAdded(1, "msg_1", responsesOutputTypeMessage),
		{Type: responsesEventOutputTextDelta, OutputIndex: intPointer(1), ItemID: "msg_1", Delta: "I’ll inspect the starter repository."},
		bufferedOutputItemAdded(2, "rs_2", responsesOutputTypeReasoning),
		{Type: responsesEventReasoningSummaryDelta, OutputIndex: intPointer(2), ItemID: "rs_2", Delta: "**Clarifying environment task requirements**"},
		bufferedOutputItemAdded(3, "msg_2", responsesOutputTypeMessage),
		{Type: responsesEventOutputTextDelta, OutputIndex: intPointer(3), ItemID: "msg_2", Delta: "What would you like me to build?"},
	}
	for index := range events {
		acc.ProcessEvent(&events[index])
	}

	output := acc.BuildOutput()
	require.Len(t, output, 4)
	assert.Equal(t, []string{
		responsesOutputTypeReasoning,
		responsesOutputTypeMessage,
		responsesOutputTypeReasoning,
		responsesOutputTypeMessage,
	}, []string{output[0].Type, output[1].Type, output[2].Type, output[3].Type})
	assert.Equal(t, "**Planning file inspection**", output[0].Summary[0].Text)
	assert.Equal(t, "I’ll inspect the starter repository.", output[1].Content[0].Text)
	assert.Equal(t, "**Clarifying environment task requirements**", output[2].Summary[0].Text)
	assert.Equal(t, "What would you like me to build?", output[3].Content[0].Text)
}

func TestResponsesStreamTerminalOutputPreservesInterleavedReasoningAndTextItems(t *testing.T) {
	state := newTestResponsesStreamState()
	chunks, err := ResponsesStreamEventToChatChunks(&dto.ResponsesStreamResponse{
		Type: responsesEventCompleted,
		Response: &dto.OpenAIResponsesResponse{
			Status: []byte(`"completed"`),
			Output: interleavedReasoningAndTextOutput(),
		},
	}, state)
	require.NoError(t, err)

	var deltas []string
	for _, chunk := range chunks {
		if len(chunk.Choices) == 0 {
			continue
		}
		delta := chunk.Choices[0].Delta
		if delta.ReasoningContent != nil {
			deltas = append(deltas, "thinking:"+*delta.ReasoningContent)
		}
		if delta.Content != nil && *delta.Content != "" {
			deltas = append(deltas, "text:"+*delta.Content)
		}
	}
	assert.Equal(t, []string{
		"thinking:**Planning file inspection**",
		"text:I’ll inspect the starter repository.",
		"thinking:**Clarifying environment task requirements**",
		"text:What would you like me to build?",
	}, deltas)
}

func TestResponsesCompletionSnapshotsPreserveStreamedAndBufferedParts(t *testing.T) {
	prefix := "First "
	text := "First answer. "
	last := "Second answer."
	toolArgs := `{"q":"x"}`
	response := &dto.OpenAIResponsesResponse{
		Output: []dto.ResponsesOutput{
			{Type: responsesOutputTypeReasoning, ID: "rs", Summary: []dto.ResponsesReasoningSummaryPart{{Type: "summary_text", Text: "Plan first"}}},
			{Type: responsesOutputTypeMessage, ID: "msg", Role: "assistant", Content: []dto.ResponsesOutputContent{
				{Type: "output_text"}, {Type: "output_text"}, {Type: "output_text", Text: last},
			}},
			{Type: responsesOutputTypeFunctionCall, ID: "fc", CallId: "call", Name: "lookup"},
		},
	}
	events := []dto.ResponsesStreamResponse{
		{Type: responsesEventReasoningSummaryDelta, OutputIndex: intPointer(0), SummaryIndex: intPointer(0), Delta: "Plan"},
		{Type: responsesEventReasoningSummaryDone, OutputIndex: intPointer(0), SummaryIndex: intPointer(0), Part: &dto.ResponsesReasoningSummaryPart{Text: "Plan first"}},
		{Type: responsesEventReasoningSummaryPartDone, OutputIndex: intPointer(0), SummaryIndex: intPointer(1), Part: &dto.ResponsesReasoningSummaryPart{Text: "Then answer"}},
		{Type: responsesEventOutputTextDelta, OutputIndex: intPointer(1), ContentIndex: intPointer(0), Delta: prefix},
		{Type: responsesEventOutputTextDone, OutputIndex: intPointer(1), ContentIndex: intPointer(0), Text: &text},
		{Type: responsesEventOutputItemDone, OutputIndex: intPointer(1), Item: &dto.ResponsesOutput{
			Type: responsesOutputTypeMessage, ID: "msg", Content: []dto.ResponsesOutputContent{
				{Type: "output_text", Text: text}, {Type: "output_text", Text: "From item. "},
			},
		}},
		{Type: responsesEventFunctionArgsDone, OutputIndex: intPointer(2), ItemID: "fc", Arguments: &toolArgs},
		{Type: responsesEventCompleted, Response: response},
	}

	state := newTestResponsesStreamState()
	buffered := NewResponsesBufferedAccumulator()
	var gotText, gotReasoning strings.Builder
	var tools []dto.ToolCallResponse
	for i := range events {
		event := &events[i]
		buffered.ProcessEvent(event)
		chunks := mustStreamChunks(t, state, event)
		for _, chunk := range chunks {
			for _, choice := range chunk.Choices {
				gotText.WriteString(choice.Delta.GetContentString())
				gotReasoning.WriteString(choice.Delta.GetReasoningContent())
				tools = append(tools, choice.Delta.ToolCalls...)
			}
		}
		if event.Type == responsesEventOutputTextDelta {
			assert.Equal(t, prefix, gotText.String()) // Still streams before done.
		}
	}
	assert.Equal(t, text+"From item. "+last, gotText.String())
	assert.Equal(t, "Plan first\n\nThen answer", gotReasoning.String())
	require.Len(t, tools, 1)
	assert.Equal(t, "call", tools[0].ID)
	assert.Equal(t, "lookup", tools[0].Function.Name)
	assert.Equal(t, toolArgs, tools[0].Function.Arguments)
	assert.Empty(t, mustStreamChunks(t, state, &events[len(events)-1]))

	buffered.SupplementResponseOutput(response)
	chat, _, err := ResponsesResponseToChatCompletionsResponse(response, "chatcmpl_1")
	require.NoError(t, err)
	message := chat.Choices[0].Message
	assert.Equal(t, gotText.String(), message.StringContent())
	assert.Equal(t, gotReasoning.String(), message.GetReasoningContent())
	calls := message.ParseToolCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, toolArgs, calls[0].Function.Arguments)
}

func bufferedOutputItemAdded(outputIndex int, itemID string, itemType string) dto.ResponsesStreamResponse {
	return dto.ResponsesStreamResponse{
		Type:        responsesEventOutputItemAdded,
		OutputIndex: &outputIndex,
		ItemID:      itemID,
		Item:        &dto.ResponsesOutput{ID: itemID, Type: itemType},
	}
}

func interleavedReasoningAndTextOutput() []dto.ResponsesOutput {
	return []dto.ResponsesOutput{
		{Type: responsesOutputTypeReasoning, Summary: []dto.ResponsesReasoningSummaryPart{{Type: "summary_text", Text: "**Planning file inspection**"}}},
		{Type: responsesOutputTypeMessage, Role: "assistant", Content: []dto.ResponsesOutputContent{{Type: "output_text", Text: "I’ll inspect the starter repository."}}},
		{Type: responsesOutputTypeReasoning, Summary: []dto.ResponsesReasoningSummaryPart{{Type: "summary_text", Text: "**Clarifying environment task requirements**"}}},
		{Type: responsesOutputTypeMessage, Role: "assistant", Content: []dto.ResponsesOutputContent{{Type: "output_text", Text: "What would you like me to build?"}}},
	}
}

func intPointer(value int) *int {
	return &value
}

func newTestResponsesStreamState() *ResponsesToChatStreamState {
	state := NewResponsesToChatStreamState("gpt-test", false)
	state.ID = "chatcmpl_test"
	state.Created = 123
	return state
}

func mustStreamChunks(t *testing.T, state *ResponsesToChatStreamState, event *dto.ResponsesStreamResponse) []dto.ChatCompletionsStreamResponse {
	t.Helper()
	chunks, err := ResponsesStreamEventToChatChunks(event, state)
	require.NoError(t, err)
	return chunks
}
