package oairesponses

import (
	"cmp"
	"errors"
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/relaykit/dto"
	kitutil "github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
)

const (
	responsesEventCreated                   = "response.created"
	responsesEventCompleted                 = "response.completed"
	responsesEventDone                      = "response.done"
	responsesEventIncomplete                = "response.incomplete"
	responsesEventOutputTextDelta           = "response.output_text.delta"
	responsesEventOutputTextDone            = "response.output_text.done"
	responsesEventRefusalDelta              = "response.refusal.delta"
	responsesEventRefusalDone               = "response.refusal.done"
	responsesEventContentPartDone           = "response.content_part.done"
	responsesEventOutputTextAnnotationAdded = "response.output_text.annotation.added"
	responsesEventOutputItemAdded           = "response.output_item.added"
	responsesEventOutputItemDone            = "response.output_item.done"
	responsesEventFunctionArgsDelta         = "response.function_call_arguments.delta"
	responsesEventFunctionArgsDone          = "response.function_call_arguments.done"
	responsesEventCustomToolInputDelta      = "response.custom_tool_call_input.delta"
	responsesEventCustomToolInputDone       = "response.custom_tool_call_input.done"
	responsesEventReasoningSummaryDelta     = "response.reasoning_summary_text.delta"
	responsesEventReasoningSummaryDone      = "response.reasoning_summary_text.done"
	responsesEventReasoningSummaryPartDone  = "response.reasoning_summary_part.done"
	responsesEventReasoningTextDelta        = "response.reasoning_text.delta"
	responsesEventReasoningTextDone         = "response.reasoning_text.done"
	responsesOutputTypeFunctionCall         = "function_call"
	responsesOutputTypeCustomToolCall       = "custom_tool_call"
	responsesOutputTypeMessage              = "message"
	responsesOutputTypeReasoning            = "reasoning"
	responsesIncompleteReasonContentFilter  = "content_filter"
	responsesIncompleteReasonMaxTokens      = "max_output_tokens"
)

func ResponsesFinishReasonFromStatus(resp *dto.OpenAIResponsesResponse) (string, bool) {
	if resp == nil {
		return "", false
	}

	status := resp.StatusString()
	if status != "incomplete" {
		return "", false
	}

	reason := ""
	if resp.IncompleteDetails != nil {
		reason = strings.TrimSpace(resp.IncompleteDetails.Reason)
	}
	if reason == responsesIncompleteReasonContentFilter {
		return "content_filter", true
	}
	return "length", true
}

func ResponsesResponseToChatCompletionsResponse(resp *dto.OpenAIResponsesResponse, id string) (*dto.OpenAITextResponse, *dto.Usage, error) {
	if resp == nil {
		return nil, nil, errors.New("response is nil")
	}

	text := ExtractAssistantTextFromResponses(resp)
	reasoning := ExtractReasoningTextFromResponses(resp)

	usage := UsageFromResponsesUsage(resp.Usage)

	created := int64(resp.CreatedAt)

	var toolCalls []dto.ToolCallResponse
	if len(resp.Output) > 0 {
		for _, out := range resp.Output {
			if !isResponsesToolOutputType(out.Type) {
				continue
			}
			name := strings.TrimSpace(out.Name)
			if name == "" {
				continue
			}
			callId := responsesToolCallID(out.CallId, out.ID)
			if out.Type == responsesOutputTypeCustomToolCall {
				toolCalls = append(toolCalls, dto.ToolCallResponse{
					ID:   callId,
					Type: dto.CustomType,
					Custom: &dto.CustomToolCallResponse{
						Name:  name,
						Input: out.InputString(),
					},
				})
				continue
			}
			toolCalls = append(toolCalls, dto.ToolCallResponse{
				ID:   callId,
				Type: "function",
				Function: dto.FunctionResponse{
					Name:      name,
					Arguments: out.ArgumentsString(),
				},
			})
		}
	}

	finishReason := "stop"
	if mappedReason, ok := ResponsesFinishReasonFromStatus(resp); ok {
		finishReason = mappedReason
	} else if len(toolCalls) > 0 {
		finishReason = "tool_calls"
	}

	msg := dto.Message{
		Role:    "assistant",
		Content: text,
	}
	if annotations, err := responsesAnnotationsToChat(resp); err != nil {
		return nil, nil, err
	} else if len(annotations) > 0 {
		msg.Annotations = annotations
	}
	if reasoning != "" {
		msg.ReasoningContent = &reasoning
	}
	if len(toolCalls) > 0 {
		msg.SetToolCalls(toolCalls)
	}

	out := &dto.OpenAITextResponse{
		Id:      id,
		Object:  "chat.completion",
		Created: created,
		Model:   resp.Model,
		Choices: []dto.OpenAITextResponseChoice{
			{
				Index:        0,
				Message:      msg,
				FinishReason: finishReason,
			},
		},
		Usage: *usage,
	}

	return out, usage, nil
}

func responsesAnnotationsToChat(resp *dto.OpenAIResponsesResponse) ([]byte, error) {
	annotations := make([]any, 0)
	for i := range resp.Output {
		output := &resp.Output[i]
		if !isResponsesAssistantMessage(output) {
			continue
		}
		for _, content := range responsesOutputTextParts(output) {
			for _, annotation := range content.Annotations {
				converted, err := responseAnnotationToChat(annotation)
				if err != nil {
					return nil, err
				}
				annotations = append(annotations, converted)
			}
		}
	}
	if len(annotations) == 0 {
		return nil, nil
	}
	return kitutil.Marshal(annotations)
}

func responseAnnotationToChat(annotation any) (map[string]any, error) {
	value, ok := annotation.(map[string]any)
	if !ok {
		converted, err := kitutil.Any2Type[map[string]any](annotation)
		if err != nil {
			return nil, fmt.Errorf("invalid Responses annotation: %w", err)
		}
		value = converted
	}
	if strings.TrimSpace(kitutil.Interface2String(value["type"])) != "url_citation" {
		return value, nil
	}
	citation := make(map[string]any, len(value)-1)
	for key, item := range value {
		if key != "type" {
			citation[key] = item
		}
	}
	return map[string]any{
		"type":         "url_citation",
		"url_citation": citation,
	}, nil
}

func UsageFromResponsesUsage(src *dto.Usage) *dto.Usage {
	return usageFromResponsesUsage(src, true)
}

// NormalizeResponsesUsage maps Responses usage into the shared accounting
// shape without creating a BillingUsage snapshot. Native Responses handlers
// use it so passthrough traffic preserves an existing snapshot but does not
// introduce a conversion sidecar solely for local settlement.
func NormalizeResponsesUsage(src *dto.Usage) *dto.Usage {
	return usageFromResponsesUsage(src, false)
}

func usageFromResponsesUsage(src *dto.Usage, createBillingSnapshot bool) *dto.Usage {
	usage := &dto.Usage{}
	if src == nil {
		return usage
	}
	usage.UsageSemantic = src.UsageSemantic
	usage.UsageSource = src.UsageSource
	usage.BillingUsage = dto.CloneBillingUsage(src.BillingUsage)
	if usage.BillingUsage == nil && createBillingSnapshot {
		usage.BillingUsage = dto.NewOpenAIResponsesBillingUsage(src)
	}
	usage.Cost = src.Cost
	if src.InputTokens != 0 {
		usage.PromptTokens = src.InputTokens
		usage.InputTokens = src.InputTokens
	}
	if src.OutputTokens != 0 {
		usage.CompletionTokens = src.OutputTokens
		usage.OutputTokens = src.OutputTokens
	}
	if src.TotalTokens != 0 {
		usage.TotalTokens = src.TotalTokens
	} else {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}
	if src.InputTokensDetails != nil {
		usage.PromptTokensDetails = src.InputTokensDetails.Clone()
	}
	usage.CompletionTokenDetails = src.CompletionTokenDetails
	// Responses reports the reasoning breakdown under output_tokens_details.
	if details := src.OutputTokensDetails; details != nil {
		if details.ReasoningTokens != 0 {
			usage.CompletionTokenDetails.ReasoningTokens = details.ReasoningTokens
		}
		if details.TextTokens != 0 {
			usage.CompletionTokenDetails.TextTokens = details.TextTokens
		}
		if details.AudioTokens != 0 {
			usage.CompletionTokenDetails.AudioTokens = details.AudioTokens
		}
		if details.ImageTokens != 0 {
			usage.CompletionTokenDetails.ImageTokens = details.ImageTokens
		}
	}
	usage.ClaudeCacheCreation5mTokens = src.ClaudeCacheCreation5mTokens
	usage.ClaudeCacheCreation1hTokens = src.ClaudeCacheCreation1hTokens
	return usage
}

// ExtractAssistantTextFromResponses excludes reasoning, which can have its own deltas.
func ExtractAssistantTextFromResponses(resp *dto.OpenAIResponsesResponse) string {
	return extractOutputText(resp, false)
}

// ExtractOutputTextFromResponses keeps the full fallback for callers that
// estimate usage when the upstream omits it.
func ExtractOutputTextFromResponses(resp *dto.OpenAIResponsesResponse) string {
	return extractOutputText(resp, true)
}

func extractOutputText(resp *dto.OpenAIResponsesResponse, includeReasoning bool) string {
	if resp == nil || len(resp.Output) == 0 {
		return ""
	}

	var sb strings.Builder

	// Prefer assistant message outputs, including visible refusal text.
	for i := range resp.Output {
		out := &resp.Output[i]
		if !isResponsesAssistantMessage(out) {
			continue
		}
		var outputText strings.Builder
		for _, part := range responsesOutputTextParts(out) {
			outputText.WriteString(part.Text)
		}
		appendSeparatedText(&sb, outputText.String())
	}
	if sb.Len() > 0 {
		return sb.String()
	}
	for i := range resp.Output {
		out := &resp.Output[i]
		if out.Type == responsesOutputTypeReasoning {
			if includeReasoning {
				appendSeparatedText(&sb, reasoningOutputText(out))
			}
			continue
		}
		if out.Type == responsesOutputTypeMessage && !isResponsesAssistantMessage(out) {
			continue
		}
		var outputText strings.Builder
		for _, c := range out.Content {
			if !includeReasoning && c.Type == "reasoning_text" {
				continue
			}
			if c.Text != "" {
				outputText.WriteString(c.Text)
			}
		}
		appendSeparatedText(&sb, outputText.String())
	}
	return sb.String()
}

func ExtractReasoningTextFromResponses(resp *dto.OpenAIResponsesResponse) string {
	if resp == nil || len(resp.Output) == 0 {
		return ""
	}

	var sb strings.Builder
	for _, out := range resp.Output {
		if out.Type != responsesOutputTypeReasoning {
			continue
		}
		appendSeparatedText(&sb, reasoningOutputText(&out))
	}
	return sb.String()
}

func reasoningOutputText(output *dto.ResponsesOutput) string {
	if output == nil {
		return ""
	}
	var text strings.Builder
	for _, part := range responsesOutputTextParts(output) {
		appendSeparatedText(&text, part.Text)
	}
	return text.String()
}

// Responses text completion frames contain snapshots of one part, not of
// everything already emitted by the output item or response.
type responsesTextPart struct {
	value           strings.Builder
	annotationCount int
}

func (p *responsesTextPart) append(text string, snapshot bool) string {
	if snapshot {
		var ok bool
		text, ok = strings.CutPrefix(text, p.value.String())
		if !ok {
			// A conflicting snapshot cannot replace bytes already sent.
			return ""
		}
	}
	p.value.WriteString(text)
	return text
}

type responsesTextParts map[int]*responsesTextPart

func (p *responsesTextParts) part(index int) *responsesTextPart {
	if *p == nil {
		*p = make(responsesTextParts)
	}
	part := (*p)[index]
	if part == nil {
		part = &responsesTextPart{}
		(*p)[index] = part
	}
	return part
}

func responsesEventTextPart(event *dto.ResponsesStreamResponse) (kind string, index int, text string, snapshot bool) {
	partIndex := event.ContentIndex
	switch event.Type {
	case responsesEventOutputTextDelta, responsesEventOutputTextDone, responsesEventOutputTextAnnotationAdded, responsesEventRefusalDelta, responsesEventRefusalDone:
		kind = responsesOutputTypeMessage
	case responsesEventContentPartDone:
		if event.Part != nil && (event.Part.Type == "output_text" || event.Part.Type == "refusal") {
			kind = responsesOutputTypeMessage
		}
	case responsesEventReasoningSummaryDelta, responsesEventReasoningSummaryDone, responsesEventReasoningSummaryPartDone:
		kind = responsesOutputTypeReasoning
		partIndex = event.SummaryIndex
	case responsesEventReasoningTextDelta, responsesEventReasoningTextDone:
		kind = responsesOutputTypeReasoning
	}
	if partIndex != nil {
		index = *partIndex
	}
	switch event.Type {
	case responsesEventOutputTextDelta, responsesEventReasoningSummaryDelta, responsesEventReasoningTextDelta, responsesEventRefusalDelta:
		return kind, index, event.Delta, false
	}
	if event.Refusal != nil {
		text = *event.Refusal
	} else if event.Text != nil {
		text = *event.Text
	} else if event.Part != nil {
		text = event.Part.Text
		if event.Part.Type == "refusal" {
			text = event.Part.Refusal
		}
	}
	return kind, index, text, true
}

// Reasoning text and summary events index separate arrays. Once a stream has
// exposed one representation, use snapshots of that same representation.
func responsesReasoningEventSource(eventType string) string {
	switch eventType {
	case responsesEventReasoningTextDelta, responsesEventReasoningTextDone:
		return "content"
	case responsesEventReasoningSummaryDelta, responsesEventReasoningSummaryDone, responsesEventReasoningSummaryPartDone:
		return "summary"
	default:
		return ""
	}
}

func acceptsResponsesReasoning(current *string, source, text string) bool {
	if source == "" || text == "" {
		return true
	}
	if *current == "" {
		*current = source
	}
	return *current == source
}

func isResponsesTextOutput(output *dto.ResponsesOutput) bool {
	return output.Type == responsesOutputTypeReasoning || isResponsesAssistantMessage(output)
}

func isResponsesAssistantMessage(output *dto.ResponsesOutput) bool {
	return output.Type == responsesOutputTypeMessage && (output.Role == "" || output.Role == "assistant")
}

type responsesStreamItem struct {
	Type            string
	ID              string
	indexed         bool
	Parts           responsesTextParts
	reasoningSource string
	lastReasoning   *responsesTextPart
}

func (item *responsesStreamItem) reasoningDelta(part *responsesTextPart, delta string) string {
	if previous := item.lastReasoning; previous != nil && previous != part && part.value.Len() == len(delta) {
		delta = responsesReasoningSeparator(previous.value.String(), delta) + delta
	}
	item.lastReasoning = part
	return delta
}

type responsesStreamItems struct {
	items   []*responsesStreamItem
	byIndex map[int]*responsesStreamItem
	byID    map[string]*responsesStreamItem
}

func (s *responsesStreamItems) findItem(event *dto.ResponsesStreamResponse, kind string) *responsesStreamItem {
	id := responseStreamEventItemID(event)
	if item := s.byID[id]; item != nil {
		return item
	}
	if event.OutputIndex != nil {
		if item := s.byIndex[*event.OutputIndex]; item != nil && item.Type == kind && (id == "" || item.ID == "") {
			return item
		}
	}
	for i := len(s.items) - 1; i >= 0; i-- {
		item := s.items[i]
		if item.Type == kind && (!item.indexed || event.OutputIndex == nil) && (item.ID == "" || id == "") {
			return item
		}
	}
	return nil
}

func (s *responsesStreamItems) ensureItem(event *dto.ResponsesStreamResponse, kind string) *responsesStreamItem {
	item := s.findItem(event, kind)
	if item == nil {
		item = &responsesStreamItem{Type: kind}
		s.items = append(s.items, item)
	}
	if event.OutputIndex != nil {
		if s.byIndex == nil {
			s.byIndex = make(map[int]*responsesStreamItem)
		}
		item.indexed = true
		s.byIndex[*event.OutputIndex] = item
	}
	if id := responseStreamEventItemID(event); id != "" {
		if s.byID == nil {
			s.byID = make(map[string]*responsesStreamItem)
		}
		item.ID = id
		s.byID[id] = item
	}
	return item
}

func responsesOutputTextParts(output *dto.ResponsesOutput) func(func(int, dto.ResponsesOutputContent) bool) {
	if output.Type == responsesOutputTypeReasoning {
		return responsesReasoningOutputParts(output, responsesReasoningOutputSource(output))
	}
	return func(yield func(int, dto.ResponsesOutputContent) bool) {
		for i, part := range output.Content {
			if part.Type == "refusal" {
				part.Text = part.Refusal
			}
			if (part.Type == "output_text" || part.Type == "refusal") && !yield(i, part) {
				return
			}
		}
	}
}

func responsesReasoningOutputSource(output *dto.ResponsesOutput) string {
	for _, part := range output.Content {
		if part.Text != "" {
			return "content"
		}
	}
	return "summary"
}

func responsesReasoningOutputParts(output *dto.ResponsesOutput, source string) func(func(int, dto.ResponsesOutputContent) bool) {
	if source == "content" {
		return func(yield func(int, dto.ResponsesOutputContent) bool) {
			for i, part := range output.Content {
				if !yield(i, part) {
					return
				}
			}
		}
	}
	return func(yield func(int, dto.ResponsesOutputContent) bool) {
		for i, part := range output.Summary {
			if !yield(i, dto.ResponsesOutputContent{Type: part.Type, Text: part.Text}) {
				return
			}
		}
	}
}

func responsesStreamOutputParts(output *dto.ResponsesOutput, reasoningSource *string) func(func(int, dto.ResponsesOutputContent) bool) {
	if output.Type != responsesOutputTypeReasoning {
		return responsesOutputTextParts(output)
	}
	source := *reasoningSource
	if source == "" {
		source = responsesReasoningOutputSource(output)
	}
	parts := responsesReasoningOutputParts(output, source)
	return func(yield func(int, dto.ResponsesOutputContent) bool) {
		for i, part := range parts {
			if acceptsResponsesReasoning(reasoningSource, source, part.Text) && !yield(i, part) {
				return
			}
		}
	}
}

func responsesToolInput(item *dto.ResponsesOutput) string {
	if item.Type == responsesOutputTypeCustomToolCall {
		return item.InputString()
	}
	return item.ArgumentsString()
}

func responsesToolInputDone(event *dto.ResponsesStreamResponse) *string {
	if event.Type == responsesEventCustomToolInputDone {
		return event.Input
	}
	return event.Arguments
}

func appendSeparatedText(builder *strings.Builder, text string) {
	if builder == nil || text == "" {
		return
	}
	if builder.Len() > 0 {
		current := builder.String()
		builder.WriteString(responsesReasoningSeparator(current, text))
	}
	builder.WriteString(text)
}

func responsesReasoningSeparator(previous, next string) string {
	trailing := len(previous) - len(strings.TrimRight(previous, "\n"))
	leading := len(next) - len(strings.TrimLeft(next, "\n"))
	switch 2 - trailing - leading {
	case 2:
		return "\n\n"
	case 1:
		return "\n"
	default:
		return ""
	}
}

func responsesTerminalResponse(event *dto.ResponsesStreamResponse) *dto.OpenAIResponsesResponse {
	if event.Type != responsesEventIncomplete || (event.Response != nil && event.Response.StatusString() == "incomplete") {
		return event.Response
	}
	var response dto.OpenAIResponsesResponse
	if event.Response != nil {
		response = *event.Response
	}
	response.MarkIncomplete()
	return &response
}

func responsesStreamError(event *dto.ResponsesStreamResponse) error {
	message := strings.TrimSpace(event.Message)
	if message == "" && event.Response != nil {
		if upstream := event.Response.GetOpenAIError(); upstream != nil {
			message = strings.TrimSpace(upstream.Message)
		}
	}
	if message == "" {
		message = event.FailureType()
	}
	return fmt.Errorf("responses stream error: %s", message)
}

func responsesToolCallID(callID, itemID string) string {
	return cmp.Or(strings.TrimSpace(callID), strings.TrimSpace(itemID))
}

func isResponsesToolOutputType(outputType string) bool {
	return outputType == responsesOutputTypeFunctionCall || outputType == responsesOutputTypeCustomToolCall
}

func responseStreamEventItemID(event *dto.ResponsesStreamResponse) string {
	if event == nil {
		return ""
	}
	if event.Item != nil {
		if itemID := strings.TrimSpace(event.Item.ID); itemID != "" {
			return itemID
		}
	}
	return strings.TrimSpace(event.ItemID)
}

func fallbackToolKey(itemID string, callID string, outputIndex *int) string {
	if id := strings.TrimSpace(itemID); id != "" {
		return "item:" + id
	}
	if id := strings.TrimSpace(callID); id != "" {
		return "call:" + id
	}
	if outputIndex != nil {
		return fmt.Sprintf("output:%d", *outputIndex)
	}
	return ""
}

func fallbackCallID(event *dto.ResponsesStreamResponse) string {
	if event == nil {
		return ""
	}
	if strings.TrimSpace(event.ItemID) != "" {
		return strings.TrimSpace(event.ItemID)
	}
	if event.OutputIndex != nil {
		return fmt.Sprintf("call_output_%d", *event.OutputIndex)
	}
	return ""
}
