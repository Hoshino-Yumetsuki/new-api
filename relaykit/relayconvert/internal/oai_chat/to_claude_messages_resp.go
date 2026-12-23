package oaichat

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/reasonmap"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/convmeta"
	sharedclaude "github.com/QuantumNous/new-api/relaykit/relayconvert/internal/shared/claude"
	kitutil "github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
)

func generateStopBlock(index int) *dto.ClaudeResponse {
	return &dto.ClaudeResponse{
		Type:  "content_block_stop",
		Index: kitutil.GetPointer[int](index),
	}
}

func buildClaudeUsageFromOpenAIUsage(oaiUsage *dto.Usage) *dto.ClaudeUsage {
	return sharedclaude.UsageFromOpenAI(oaiUsage)
}

func NormalizeCacheCreationSplit(totalTokens int, tokens5m int, tokens1h int) (int, int) {
	return sharedclaude.NormalizeCacheCreationSplit(totalTokens, tokens5m, tokens1h)
}

func StreamResponseOpenAI2Claude(openAIResponse *dto.ChatCompletionsStreamResponse, info convmeta.Meta) []*dto.ClaudeResponse {
	if info == nil {
		info = &convmeta.Values{}
	}
	state := info.EnsureClaudeConvertInfo()
	if state.Done {
		return nil
	}

	var claudeResponses []*dto.ClaudeResponse
	// Text and thinking blocks close when their type changes. Tool blocks
	// stay open until the message ends so interleaved deltas can continue them.
	stopNarrativeBlock := func() {
		switch state.LastMessagesType {
		case convmeta.LastMessageTypeText, convmeta.LastMessageTypeThinking:
			claudeResponses = append(claudeResponses, generateStopBlock(state.Index))
			state.Index++
			state.LastMessagesType = convmeta.LastMessageTypeNone
		}
	}
	appendCitationDeltas := func(raw []byte) {
		citations := chatAnnotationsToClaude(raw, "")
		if len(citations) == 0 {
			return
		}
		if state.LastMessagesType != convmeta.LastMessageTypeText {
			stopNarrativeBlock()
			idx := state.Index
			claudeResponses = append(claudeResponses, &dto.ClaudeResponse{
				Index: &idx,
				Type:  "content_block_start",
				ContentBlock: &dto.ClaudeMediaMessage{
					Type: "text",
					Text: kitutil.GetPointer[string](""),
				},
			})
			state.LastMessagesType = convmeta.LastMessageTypeText
		}
		for _, citation := range citations {
			idx := state.Index
			claudeResponses = append(claudeResponses, &dto.ClaudeResponse{
				Index: &idx,
				Type:  "content_block_delta",
				Delta: &dto.ClaudeMediaMessage{
					Type:     "citations_delta",
					Citation: citation,
				},
			})
		}
	}
	// Usage is a cumulative snapshot, not a terminal signal. Some providers
	// report prompt/cache usage before the first choice or between deltas.
	if openAIResponse.Usage != nil {
		state.Usage = dto.MergeUsageNonZero(state.Usage, openAIResponse.Usage)
	}
	if info.GetSendResponseCount() == 1 {
		startUsage := &dto.ClaudeUsage{
			InputTokens:  info.GetEstimatePromptTokens(),
			OutputTokens: 0,
		}
		if dto.HasOpenAIUsageTokens(state.Usage) {
			startUsage = buildClaudeUsageFromOpenAIUsage(state.Usage)
		}
		msg := &dto.ClaudeMediaMessage{
			Id:    openAIResponse.Id,
			Model: openAIResponse.Model,
			Type:  "message",
			Role:  "assistant",
			Usage: startUsage,
		}
		msg.SetContent(make([]any, 0))
		claudeResponses = append(claudeResponses, &dto.ClaudeResponse{
			Type:    "message_start",
			Message: msg,
		})
	}

	if len(openAIResponse.Choices) > 0 {
		chosenChoice := openAIResponse.Choices[0]
		if openAIResponse.IsFinished() {
			state.FinishReason = *chosenChoice.FinishReason
		}

		// Providers may send reasoning, text, and tool calls in the same chunk.
		// Emit each in order rather than letting tool calls replace text or thinking.
		if reasoning := chosenChoice.Delta.GetReasoningContent(); reasoning != "" {
			if state.LastMessagesType != convmeta.LastMessageTypeThinking {
				stopNarrativeBlock()
				idx := state.Index
				claudeResponses = append(claudeResponses, &dto.ClaudeResponse{
					Index: &idx,
					Type:  "content_block_start",
					ContentBlock: &dto.ClaudeMediaMessage{
						Type:     "thinking",
						Thinking: kitutil.GetPointer[string](""),
					},
				})
				state.LastMessagesType = convmeta.LastMessageTypeThinking
			}
			claudeResponses = append(claudeResponses, &dto.ClaudeResponse{
				Index: kitutil.GetPointer[int](state.Index),
				Type:  "content_block_delta",
				Delta: &dto.ClaudeMediaMessage{
					Type:     "thinking_delta",
					Thinking: &reasoning,
				},
			})
		}
		if textContent := chosenChoice.Delta.GetContentString(); textContent != "" {
			if state.LastMessagesType != convmeta.LastMessageTypeText {
				stopNarrativeBlock()
				idx := state.Index
				claudeResponses = append(claudeResponses, &dto.ClaudeResponse{
					Index: &idx,
					Type:  "content_block_start",
					ContentBlock: &dto.ClaudeMediaMessage{
						Type: "text",
						Text: kitutil.GetPointer[string](""),
					},
				})
				state.LastMessagesType = convmeta.LastMessageTypeText
			}
			claudeResponses = append(claudeResponses, &dto.ClaudeResponse{
				Index: kitutil.GetPointer[int](state.Index),
				Type:  "content_block_delta",
				Delta: &dto.ClaudeMediaMessage{
					Type: "text_delta",
					Text: kitutil.GetPointer[string](textContent),
				},
			})
		}

		appendCitationDeltas(chosenChoice.Delta.Annotations)
		if len(chosenChoice.Delta.ToolCalls) > 0 {
			if state.ToolCallByIndex == nil {
				state.ToolCallByIndex = make(map[int]*convmeta.ClaudeStreamToolCall)
				state.ToolCallByID = make(map[string]*convmeta.ClaudeStreamToolCall)
			}
			for i, toolCall := range chosenChoice.Delta.ToolCalls {
				toolIndex := i
				if toolCall.Index != nil {
					toolIndex = *toolCall.Index
				}
				incomingID := strings.TrimSpace(toolCall.ID)
				tool := state.ToolCallByID[incomingID]
				if tool == nil {
					tool = state.ToolCallByIndex[toolIndex]
				}
				if tool == nil || (incomingID != "" && tool.ID != "" && tool.ID != incomingID) {
					tool = &convmeta.ClaudeStreamToolCall{}
				}
				state.ToolCallByIndex[toolIndex] = tool
				if incomingID != "" {
					tool.ID = incomingID
					state.ToolCallByID[incomingID] = tool
				}
				arguments := toolCall.Function.Arguments
				if !tool.Started {
					name := strings.TrimSpace(toolCall.Function.Name)
					if name == "" {
						tool.PendingArguments += arguments
						continue
					}
					id := tool.ID
					if id == "" {
						// Claude requires an ID at block start. Keep the Chat index
						// mapping so a real ID in a later chunk can still match.
						id = fmt.Sprintf("toolu_%s", kitutil.GetUUID())
					}
					stopNarrativeBlock()
					// Allocate indices in emitted order, not order of discovery:
					// an earlier call may still be waiting for its name.
					tool.BlockIndex = state.Index
					state.Index++
					tool.Started = true
					state.ToolCalls = append(state.ToolCalls, tool)
					claudeResponses = append(claudeResponses, &dto.ClaudeResponse{
						Index: &tool.BlockIndex,
						Type:  "content_block_start",
						ContentBlock: &dto.ClaudeMediaMessage{
							Id:    id,
							Type:  "tool_use",
							Name:  name,
							Input: map[string]any{},
						},
					})
					arguments = tool.PendingArguments + arguments
					tool.PendingArguments = ""
				}
				if arguments != "" {
					claudeResponses = append(claudeResponses, &dto.ClaudeResponse{
						Index: &tool.BlockIndex,
						Type:  "content_block_delta",
						Delta: &dto.ClaudeMediaMessage{
							Type:        "input_json_delta",
							PartialJson: &arguments,
						},
					})
				}
			}
		}
	}

	// A prior usage snapshot need not include the last delta. Wait for usage
	// on/after finish_reason, or let the caller finalize at the stream boundary.
	if state.FinishReason != "" && openAIResponse.Usage != nil {
		claudeResponses = append(claudeResponses, FinalizeStreamResponseOpenAI2Claude(info)...)
	}
	return claudeResponses
}

func FinalizeStreamResponseOpenAI2Claude(info convmeta.Meta) []*dto.ClaudeResponse {
	if info == nil {
		info = &convmeta.Values{}
	}
	state := info.EnsureClaudeConvertInfo()
	if state.Done {
		return nil
	}

	stopReason := stopReasonOpenAI2Claude(state.FinishReason)
	if stopReason == "" {
		stopReason = "end_turn"
	}
	usage := buildClaudeUsageFromOpenAIUsage(state.Usage)
	if usage == nil {
		usage = &dto.ClaudeUsage{
			InputTokens: info.GetEstimatePromptTokens(),
		}
	}
	responses := make([]*dto.ClaudeResponse, 0, len(state.ToolCalls)+3)
	for _, tool := range state.ToolCalls {
		responses = append(responses, generateStopBlock(tool.BlockIndex))
	}
	switch state.LastMessagesType {
	case convmeta.LastMessageTypeText, convmeta.LastMessageTypeThinking:
		responses = append(responses, generateStopBlock(state.Index))
	}
	responses = append(responses,
		&dto.ClaudeResponse{
			Type:  "message_delta",
			Usage: usage,
			Delta: &dto.ClaudeMediaMessage{
				StopReason: kitutil.GetPointer[string](stopReason),
			},
		},
		&dto.ClaudeResponse{Type: "message_stop"},
	)
	state.Done = true
	return responses
}

func ResponseOpenAI2Claude(openAIResponse *dto.OpenAITextResponse, info convmeta.Meta) *dto.ClaudeResponse {
	var stopReason string
	contents := make([]dto.ClaudeMediaMessage, 0)
	claudeResponse := &dto.ClaudeResponse{
		Id:    openAIResponse.Id,
		Type:  "message",
		Role:  "assistant",
		Model: openAIResponse.Model,
	}
	for _, choice := range openAIResponse.Choices {
		stopReason = stopReasonOpenAI2Claude(choice.FinishReason)
		reasoningContent := choice.Message.GetReasoningContent()
		textContent := choice.Message.StringContent()
		toolCalls := choice.Message.ParseToolCalls()
		if reasoningContent != "" {
			claudeContent := dto.ClaudeMediaMessage{Type: "thinking"}
			claudeContent.Thinking = kitutil.GetPointer(reasoningContent)
			contents = append(contents, claudeContent)
		}
		if textContent != "" || (reasoningContent == "" && len(toolCalls) == 0) {
			claudeContent := dto.ClaudeMediaMessage{}
			claudeContent.Type = "text"
			claudeContent.SetText(textContent)
			citations := chatAnnotationsToClaude(choice.Message.Annotations, textContent)
			if len(citations) > 0 {
				claudeContent.Citations, _ = kitutil.Marshal(citations)
			}
			contents = append(contents, claudeContent)
		}
		for _, toolUse := range toolCalls {
			claudeContent := dto.ClaudeMediaMessage{}
			claudeContent.Type = "tool_use"
			claudeContent.Id = toolUse.ID
			claudeContent.Name = toolUse.Function.Name
			mapParams := map[string]json.RawMessage{}
			if strings.TrimSpace(toolUse.Function.Arguments) != "" {
				var parsed map[string]json.RawMessage
				if err := kitutil.Unmarshal([]byte(toolUse.Function.Arguments), &parsed); err == nil && parsed != nil {
					mapParams = parsed
				}
			}
			claudeContent.Input = mapParams
			contents = append(contents, claudeContent)
		}
	}
	claudeResponse.Content = contents
	claudeResponse.StopReason = stopReason
	claudeResponse.Usage = buildClaudeUsageFromOpenAIUsage(&openAIResponse.Usage)

	return claudeResponse
}

func stopReasonOpenAI2Claude(reason string) string {
	return reasonmap.OpenAIFinishReasonToClaudeStopReason(reason)
}
