package oairesponses

import (
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/relaykit/dto"
	kitutil "github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResponsesToClaudeStreamDoesNotRepeatBlocksFromDoneAndCompletedEvents(t *testing.T) {
	state := NewResponsesToClaudeStreamState("", "")
	arguments := `{"q":"x"}`
	argumentRaw, err := kitutil.Marshal(arguments)
	require.NoError(t, err)
	statusRaw, err := kitutil.Marshal("completed")
	require.NoError(t, err)

	reasoningItem := dto.ResponsesOutput{
		Type:    responsesOutputTypeReasoning,
		ID:      "rs_1",
		Summary: []dto.ResponsesReasoningSummaryPart{{Type: "summary_text", Text: "plan"}},
	}
	messageItem := dto.ResponsesOutput{
		Type:    responsesOutputTypeMessage,
		ID:      "msg_1",
		Role:    "assistant",
		Content: []dto.ResponsesOutputContent{{Type: "output_text", Text: "hello"}},
	}
	toolItem := dto.ResponsesOutput{
		Type:      responsesOutputTypeFunctionCall,
		ID:        "fc_1",
		CallId:    "call_1",
		Name:      "lookup",
		Arguments: argumentRaw,
	}

	events := []*dto.ResponsesStreamResponse{
		{Type: responsesEventCreated, Response: &dto.OpenAIResponsesResponse{ID: "resp_1", Model: "gpt-test", Usage: &dto.Usage{InputTokens: 11, InputTokensDetails: &dto.InputTokenDetails{CachedTokens: 8}}}},
		{Type: responsesEventOutputItemAdded, OutputIndex: kitutil.GetPointer(0), ItemID: reasoningItem.ID, Item: &dto.ResponsesOutput{Type: reasoningItem.Type, ID: reasoningItem.ID}},
		{Type: responsesEventReasoningSummaryDelta, OutputIndex: kitutil.GetPointer(0), ItemID: reasoningItem.ID, Delta: "plan"},
		{Type: responsesEventReasoningSummaryDone, OutputIndex: kitutil.GetPointer(0), ItemID: reasoningItem.ID, Text: kitutil.GetPointer("plan")},
		{Type: responsesEventOutputItemDone, OutputIndex: kitutil.GetPointer(0), ItemID: reasoningItem.ID, Item: &reasoningItem},
		{Type: responsesEventOutputItemAdded, OutputIndex: kitutil.GetPointer(1), ItemID: messageItem.ID, Item: &dto.ResponsesOutput{Type: messageItem.Type, ID: messageItem.ID, Role: "assistant"}},
		{Type: responsesEventOutputTextDelta, OutputIndex: kitutil.GetPointer(1), ItemID: messageItem.ID, Delta: "hello"},
		{Type: responsesEventOutputTextDone, OutputIndex: kitutil.GetPointer(1), ItemID: messageItem.ID, Text: kitutil.GetPointer("hello")},
		{Type: responsesEventOutputItemDone, OutputIndex: kitutil.GetPointer(1), ItemID: messageItem.ID, Item: &messageItem},
		{Type: responsesEventOutputItemAdded, OutputIndex: kitutil.GetPointer(2), ItemID: toolItem.ID, Item: &dto.ResponsesOutput{Type: toolItem.Type, ID: toolItem.ID, CallId: toolItem.CallId, Name: toolItem.Name}},
		{Type: responsesEventFunctionArgsDelta, OutputIndex: kitutil.GetPointer(2), ItemID: toolItem.ID, Delta: `{"q":`},
		{Type: responsesEventFunctionArgsDelta, OutputIndex: kitutil.GetPointer(2), ItemID: toolItem.ID, Delta: `"x"}`},
		{Type: responsesEventFunctionArgsDone, OutputIndex: kitutil.GetPointer(2), ItemID: toolItem.ID, Arguments: &arguments},
		{Type: responsesEventOutputItemDone, OutputIndex: kitutil.GetPointer(2), ItemID: toolItem.ID, Item: &toolItem},
		{
			Type: responsesEventCompleted,
			Response: &dto.OpenAIResponsesResponse{
				ID:     "resp_1",
				Model:  "gpt-test",
				Status: statusRaw,
				Output: []dto.ResponsesOutput{reasoningItem, messageItem, toolItem},
				Usage:  &dto.Usage{InputTokens: 11, OutputTokens: 7, TotalTokens: 18},
			},
		},
	}

	var output []*dto.ClaudeResponse
	for _, event := range events {
		converted, _, err := state.ConvertChunk(event, 9)
		require.NoError(t, err)
		output = append(output, converted...)
	}

	starts := responsesOfType(output, "content_block_start")
	stops := responsesOfType(output, "content_block_stop")
	require.Len(t, responsesOfType(output, "message_start"), 1)
	startUsage := responsesOfType(output, "message_start")[0].Message.Usage
	require.NotNil(t, startUsage)
	assert.Equal(t, 3, startUsage.InputTokens)
	assert.Equal(t, 8, startUsage.CacheReadInputTokens)
	require.Len(t, starts, 3)
	require.Len(t, stops, 3)
	require.Len(t, responsesOfType(output, "message_delta"), 1)
	require.Len(t, responsesOfType(output, "message_stop"), 1)
	assert.Equal(t, []int{0, 1, 2}, []int{starts[0].GetIndex(), starts[1].GetIndex(), starts[2].GetIndex()})
	assert.Equal(t, []string{"thinking", "text", "tool_use"}, []string{starts[0].ContentBlock.Type, starts[1].ContentBlock.Type, starts[2].ContentBlock.Type})
	assert.Equal(t, "plan", joinedClaudeDeltas(output, "thinking_delta"))
	assert.Equal(t, "hello", joinedClaudeDeltas(output, "text_delta"))
	assert.Equal(t, arguments, joinedClaudeDeltas(output, "input_json_delta"))
	messageDelta := responsesOfType(output, "message_delta")[0]
	require.NotNil(t, messageDelta.Delta.StopReason)
	assert.Equal(t, "tool_use", *messageDelta.Delta.StopReason)

	finalized, err := state.Finalize(9)
	require.NoError(t, err)
	assert.Empty(t, finalized)
	repeated, _, err := state.ConvertChunk(events[len(events)-1], 9)
	require.NoError(t, err)
	assert.Empty(t, repeated)
}

func TestResponsesToClaudeStreamCompletesIndexedTextAndCustomTool(t *testing.T) {
	customInput := "a \"quote\"\nand a \\ slash"
	inputJSON, err := kitutil.Marshal(customInput)
	require.NoError(t, err)
	message := dto.ResponsesOutput{Type: responsesOutputTypeMessage, ID: "msg", Role: "assistant", Content: []dto.ResponsesOutputContent{
		{Type: "output_text", Text: "first"}, {Type: "output_text", Text: "second"}, {Type: "output_text", Text: "terminal"},
	}}
	tool := dto.ResponsesOutput{Type: responsesOutputTypeCustomToolCall, ID: "ct", CallId: "call", Name: "edit", Input: inputJSON}
	response := &dto.OpenAIResponsesResponse{Output: []dto.ResponsesOutput{message, tool}}
	events := []dto.ResponsesStreamResponse{
		{Type: responsesEventOutputTextDelta, OutputIndex: intPointer(0), ContentIndex: intPointer(0), Delta: "fir"},
		{Type: responsesEventOutputTextDone, OutputIndex: intPointer(0), ContentIndex: intPointer(0), Text: &message.Content[0].Text},
		{Type: responsesEventOutputTextDone, OutputIndex: intPointer(0), ContentIndex: intPointer(1), Text: &message.Content[1].Text},
		{Type: responsesEventOutputItemDone, OutputIndex: intPointer(0), Item: &message},
		{Type: responsesEventOutputItemAdded, OutputIndex: intPointer(1), Item: &dto.ResponsesOutput{Type: tool.Type, ID: tool.ID, CallId: tool.CallId, Name: tool.Name}},
		{Type: responsesEventCustomToolInputDelta, OutputIndex: intPointer(1), Delta: `a "quote"`},
		{Type: responsesEventCustomToolInputDone, OutputIndex: intPointer(1), Input: &customInput},
		{Type: responsesEventCompleted, Response: response},
	}
	state := NewResponsesToClaudeStreamState("msg", "gpt-test")
	var output []*dto.ClaudeResponse
	for i := range events {
		converted, _, err := state.ConvertChunk(&events[i], 0)
		require.NoError(t, err)
		output = append(output, converted...)
		if i == 0 {
			assert.Equal(t, "fir", joinedClaudeDeltas(converted, "text_delta"))
		}
	}
	assert.Equal(t, "firstsecondterminal", joinedClaudeDeltas(output, "text_delta"))
	starts := responsesOfType(output, "content_block_start")
	require.Len(t, starts, 4)
	assert.Equal(t, "call", starts[3].ContentBlock.Id)
	assert.Equal(t, "edit", starts[3].ContentBlock.Name)
	assert.Len(t, responsesOfType(output, "content_block_stop"), 4)
	messageDeltas := responsesOfType(output, "message_delta")
	require.Len(t, messageDeltas, 1)
	require.NotNil(t, messageDeltas[0].Delta.StopReason)
	assert.Equal(t, "tool_use", *messageDeltas[0].Delta.StopReason)

	var input map[string]any
	require.NoError(t, kitutil.Unmarshal([]byte(joinedClaudeDeltas(output, "input_json_delta")), &input))
	assert.Equal(t, map[string]any{"input": customInput}, input)

	messageResponse, _, err := ResponsesResponseToClaudeMessagesResponse(response)
	require.NoError(t, err)
	require.Len(t, messageResponse.Content, 4)
	assert.Equal(t, "call", messageResponse.Content[3].Id)
	assert.Equal(t, "edit", messageResponse.Content[3].Name)
	assert.Equal(t, input, messageResponse.Content[3].Input)
}

func TestResponsesToClaudeToolArgumentsKeepPrecisionAcrossTransports(t *testing.T) {
	const arguments = `{"z":9007199254740993,"a":[0.123456789012345678901]}`
	encoded, err := kitutil.Marshal(arguments)
	require.NoError(t, err)
	response := &dto.OpenAIResponsesResponse{Output: []dto.ResponsesOutput{{
		Type: "function_call", CallId: "call_1", Name: "lookup", Arguments: encoded,
	}}}
	message, _, err := ResponsesResponseToClaudeMessagesResponse(response)
	require.NoError(t, err)
	require.Len(t, message.Content, 1)
	input, err := kitutil.Marshal(message.Content[0].Input)
	require.NoError(t, err)
	assert.Equal(t, arguments, string(input))
	state := NewResponsesToClaudeStreamState("msg", "test")
	events, _, err := state.ConvertChunk(&dto.ResponsesStreamResponse{Type: responsesEventCompleted, Response: response}, 0)
	require.NoError(t, err)
	assert.Equal(t, arguments, joinedClaudeDeltas(events, "input_json_delta"))
}

func TestClaudeToolCallKeepsLateCallID(t *testing.T) {
	state := NewResponsesToClaudeStreamState("msg", "test")
	item := dto.ResponsesOutput{Type: "function_call", ID: "fc_1", Name: "lookup"}
	event := dto.ResponsesStreamResponse{Type: responsesEventOutputItemAdded, Item: &item, OutputIndex: intPointer(0)}
	start, _, err := state.ConvertChunk(&event, 0)
	require.NoError(t, err)
	args, _, err := state.ConvertChunk(&dto.ResponsesStreamResponse{Type: responsesEventFunctionArgsDelta, ItemID: item.ID, Delta: `{"q":0}`}, 0)
	require.NoError(t, err)
	arguments := `{"q":1}`
	argsDone, _, err := state.ConvertChunk(&dto.ResponsesStreamResponse{Type: responsesEventFunctionArgsDone, ItemID: item.ID, Arguments: &arguments}, 0)
	require.NoError(t, err)
	event.Type = responsesEventOutputItemDone
	done, _, err := state.ConvertChunk(&event, 0)
	require.NoError(t, err)
	all := append(append(append(start, args...), argsDone...), done...)
	assert.Empty(t, responsesOfType(all, "content_block_start"))
	item.CallId = "call_1"
	end, _, err := state.ConvertChunk(&dto.ResponsesStreamResponse{
		Type: responsesEventCompleted, Response: &dto.OpenAIResponsesResponse{Output: []dto.ResponsesOutput{item}},
	}, 0)
	require.NoError(t, err)
	all = append(all, end...)
	starts := responsesOfType(all, "content_block_start")
	require.Len(t, starts, 1)
	assert.Equal(t, "call_1", starts[0].ContentBlock.Id)
	assert.JSONEq(t, `{"q":1}`, joinedClaudeDeltas(all, "input_json_delta"))
}

func responsesOfType(responses []*dto.ClaudeResponse, responseType string) []*dto.ClaudeResponse {
	filtered := make([]*dto.ClaudeResponse, 0)
	for _, response := range responses {
		if response != nil && response.Type == responseType {
			filtered = append(filtered, response)
		}
	}
	return filtered
}

func joinedClaudeDeltas(responses []*dto.ClaudeResponse, deltaType string) string {
	var result strings.Builder
	for _, response := range responses {
		if response == nil || response.Type != "content_block_delta" || response.Delta == nil || response.Delta.Type != deltaType {
			continue
		}
		switch deltaType {
		case "thinking_delta":
			if response.Delta.Thinking != nil {
				result.WriteString(*response.Delta.Thinking)
			}
		case "text_delta":
			if response.Delta.Text != nil {
				result.WriteString(*response.Delta.Text)
			}
		case "input_json_delta":
			if response.Delta.PartialJson != nil {
				result.WriteString(*response.Delta.PartialJson)
			}
		}
	}
	return result.String()
}
