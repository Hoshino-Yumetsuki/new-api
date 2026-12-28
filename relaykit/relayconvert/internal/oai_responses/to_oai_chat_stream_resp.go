package oairesponses

import (
	"cmp"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/relaykit/dto"
	sharedopenai "github.com/QuantumNous/new-api/relaykit/relayconvert/internal/shared/openai"
	kitutil "github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
)

type ResponsesToChatStreamState struct {
	ID           string
	Model        string
	Created      int64
	IncludeUsage bool

	Usage *dto.Usage

	sentStart                bool
	finalized                bool
	sawToolCall              bool
	textItems                responsesStreamItems
	nextToolIndex            int
	toolByKey                map[string]*responsesStreamTool
	outputIndexToKey         map[int]string
	itemIDToKey              map[string]string
	callIDToKey              map[string]string
	pendingArgsByOutputIndex map[int]string
	pendingArgsByItemID      map[string]string
	usageText                strings.Builder
}

type responsesStreamTool struct {
	Key        string
	CallID     string
	FallbackID string
	ItemID     string
	Name       string
	Arguments  string
	Index      int
	Custom     bool
	Sent       bool
	NameSent   bool
	ArgsSentAt int
}

func NewResponsesToChatStreamState(model string, includeUsage bool) *ResponsesToChatStreamState {
	return &ResponsesToChatStreamState{
		Model:                    model,
		Created:                  time.Now().Unix(),
		IncludeUsage:             includeUsage,
		Usage:                    &dto.Usage{},
		toolByKey:                make(map[string]*responsesStreamTool),
		outputIndexToKey:         make(map[int]string),
		itemIDToKey:              make(map[string]string),
		callIDToKey:              make(map[string]string),
		pendingArgsByOutputIndex: make(map[int]string),
		pendingArgsByItemID:      make(map[string]string),
	}
}

func (s *ResponsesToChatStreamState) StreamUsage() *dto.Usage {
	if s == nil {
		return nil
	}
	return s.Usage
}

func (s *ResponsesToChatStreamState) SetStreamUsage(usage *dto.Usage) {
	if s != nil && usage != nil {
		s.Usage = usage
	}
}

func (s *ResponsesToChatStreamState) UsageText() string {
	if s == nil {
		return ""
	}
	return s.usageText.String()
}

func ResponsesStreamEventToChatChunks(event *dto.ResponsesStreamResponse, state *ResponsesToChatStreamState) ([]dto.ChatCompletionsStreamResponse, error) {
	if event == nil || state == nil || state.finalized {
		return nil, nil
	}

	if event.IsFailure() {
		state.applyResponseMetadata(event.Response)
		state.finalized = true
		return nil, responsesStreamError(event)
	}
	switch event.Type {
	case responsesEventCreated:
		state.applyResponseMetadata(event.Response)
		return state.ensureStart(), nil
	case responsesEventOutputItemAdded, responsesEventOutputItemDone:
		return state.outputItemChunks(event)
	case responsesEventFunctionArgsDelta, responsesEventCustomToolInputDelta:
		return state.toolArgumentsDelta(event), nil
	case responsesEventFunctionArgsDone, responsesEventCustomToolInputDone:
		return state.flushPendingTool(event), nil
	case responsesEventCompleted, responsesEventDone, responsesEventIncomplete:
		response := responsesTerminalResponse(event)
		state.applyResponseMetadata(response)
		chunks, err := state.terminalOutputChunks(response)
		if err != nil {
			state.finalized = true
			return nil, err
		}
		chunks = append(chunks, state.finalize(response)...)
		return chunks, nil
	}
	kind, index, text, snapshot := responsesEventTextPart(event)
	if kind == "" {
		return nil, nil
	}
	item := state.textItems.ensureItem(event, kind)
	if !acceptsResponsesReasoning(&item.reasoningSource, responsesReasoningEventSource(event.Type), text) {
		return nil, nil
	}
	if event.Type == responsesEventOutputTextAnnotationAdded {
		return state.annotationRawDelta(item.Parts.part(index), event.Annotation)
	}
	chunks := state.textPartChunks(item, index, text, snapshot)
	if event.Type == responsesEventContentPartDone && len(event.Part.Annotations) > 0 {
		annotations, err := state.annotationSnapshot(item.Parts.part(index), event.Part.Annotations)
		if err != nil {
			return nil, err
		}
		chunks = append(chunks, annotations...)
	}
	return chunks, nil
}

func FinalizeResponsesToChatStream(state *ResponsesToChatStreamState) []dto.ChatCompletionsStreamResponse {
	if state == nil {
		return nil
	}
	return state.finalize(nil)
}

func (s *ResponsesToChatStreamState) applyResponseMetadata(response *dto.OpenAIResponsesResponse) {
	if response == nil {
		return
	}
	if response.ID != "" && s.ID == "" {
		s.ID = response.ID
	}
	if response.Model != "" {
		s.Model = response.Model
	}
	if response.CreatedAt != 0 {
		s.Created = int64(response.CreatedAt)
	}
	if response.Usage != nil {
		s.Usage = dto.MergeUsageNonZero(s.Usage, UsageFromResponsesUsage(response.Usage))
	}
}

func (s *ResponsesToChatStreamState) ensureStart() []dto.ChatCompletionsStreamResponse {
	if s.sentStart {
		return nil
	}
	s.sentStart = true
	return []dto.ChatCompletionsStreamResponse{s.makeChunk(dto.ChatCompletionsStreamResponseChoiceDelta{
		Role:    "assistant",
		Content: kitutil.GetPointer(""),
	}, nil)}
}

func (s *ResponsesToChatStreamState) textPartChunks(item *responsesStreamItem, index int, text string, snapshot bool) []dto.ChatCompletionsStreamResponse {
	if text == "" {
		return nil
	}
	part := item.Parts.part(index)
	delta := part.append(text, snapshot)
	if delta == "" {
		return nil
	}
	var choice dto.ChatCompletionsStreamResponseChoiceDelta
	if item.Type == responsesOutputTypeReasoning {
		delta = item.reasoningDelta(part, delta)
		choice.ReasoningContent = &delta
	} else {
		choice.Content = &delta
	}
	s.usageText.WriteString(delta)
	return append(s.ensureStart(), s.makeChunk(choice, nil))
}

func (s *ResponsesToChatStreamState) terminalOutputChunks(response *dto.OpenAIResponsesResponse) ([]dto.ChatCompletionsStreamResponse, error) {
	if response == nil {
		return nil, nil
	}
	var chunks []dto.ChatCompletionsStreamResponse
	_, incomplete := ResponsesFinishReasonFromStatus(response)
	for i := range response.Output {
		output := &response.Output[i]
		event := &dto.ResponsesStreamResponse{Item: output, OutputIndex: &i}
		if incomplete && isResponsesToolOutputType(output.Type) {
			// Don't announce a new call from a truncated terminal snapshot.
			if tool := s.toolByKey[s.keyForEvent(event)]; tool == nil || !tool.Sent {
				continue
			}
		}
		itemChunks, err := s.outputItemChunks(event)
		if err != nil {
			return nil, err
		}
		chunks = append(chunks, itemChunks...)
	}
	return chunks, nil
}

func (s *ResponsesToChatStreamState) outputItemChunks(event *dto.ResponsesStreamResponse) ([]dto.ChatCompletionsStreamResponse, error) {
	out := event.Item
	if out == nil {
		return nil, nil
	}
	if isResponsesToolOutputType(out.Type) {
		return s.toolItem(event), nil
	}
	if !isResponsesTextOutput(out) {
		return nil, nil
	}
	item := s.textItems.ensureItem(event, out.Type)
	var chunks []dto.ChatCompletionsStreamResponse
	for i, content := range responsesStreamOutputParts(out, &item.reasoningSource) {
		chunks = append(chunks, s.textPartChunks(item, i, content.Text, true)...)
		if len(content.Annotations) > 0 {
			annotations, err := s.annotationSnapshot(item.Parts.part(i), content.Annotations)
			if err != nil {
				return nil, err
			}
			chunks = append(chunks, annotations...)
		}
	}
	return chunks, nil
}

func (s *ResponsesToChatStreamState) annotationSnapshot(part *responsesTextPart, annotations []any) ([]dto.ChatCompletionsStreamResponse, error) {
	var chunks []dto.ChatCompletionsStreamResponse
	for _, annotation := range annotations[min(part.annotationCount, len(annotations)):] {
		converted, err := s.annotationDelta(part, annotation)
		if err != nil {
			return nil, err
		}
		chunks = append(chunks, converted...)
	}
	return chunks, nil
}

func (s *ResponsesToChatStreamState) annotationRawDelta(part *responsesTextPart, raw []byte) ([]dto.ChatCompletionsStreamResponse, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var annotation map[string]any
	if err := kitutil.Unmarshal(raw, &annotation); err != nil {
		return nil, fmt.Errorf("invalid Responses stream annotation: %w", err)
	}
	return s.annotationDelta(part, annotation)
}

func (s *ResponsesToChatStreamState) annotationDelta(part *responsesTextPart, annotation any) ([]dto.ChatCompletionsStreamResponse, error) {
	converted, err := responseAnnotationToChat(annotation)
	if err != nil {
		return nil, err
	}
	raw, err := kitutil.Marshal([]any{converted})
	if err != nil {
		return nil, fmt.Errorf("marshal Chat annotation: %w", err)
	}
	part.annotationCount++
	chunks := s.ensureStart()
	chunks = append(chunks, s.makeChunk(dto.ChatCompletionsStreamResponseChoiceDelta{
		Annotations: raw,
	}, nil))
	return chunks, nil
}

func (s *ResponsesToChatStreamState) toolItem(event *dto.ResponsesStreamResponse) []dto.ChatCompletionsStreamResponse {
	tool := s.ensureToolForEvent(event)
	if tool == nil {
		return nil
	}
	if args := responsesToolInput(event.Item); strings.HasPrefix(args, tool.Arguments) || (!tool.Sent && args != "" && event.Type != responsesEventOutputItemAdded) {
		tool.Arguments = args
	}
	if tool.Name == "" || tool.CallID == "" {
		return nil
	}
	return s.toolDelta(tool)
}

func (s *ResponsesToChatStreamState) toolArgumentsDelta(event *dto.ResponsesStreamResponse) []dto.ChatCompletionsStreamResponse {
	if event.Delta == "" {
		return nil
	}
	tool := s.findToolForEvent(event)
	if tool == nil {
		if event.OutputIndex != nil {
			s.pendingArgsByOutputIndex[*event.OutputIndex] += event.Delta
		} else if itemID := strings.TrimSpace(event.ItemID); itemID != "" {
			s.pendingArgsByItemID[itemID] += event.Delta
		}
		return nil
	}
	tool.Arguments += event.Delta
	if tool.Name == "" || tool.CallID == "" {
		return nil
	}
	return s.toolDelta(tool)
}

func (s *ResponsesToChatStreamState) flushPendingTool(event *dto.ResponsesStreamResponse) []dto.ChatCompletionsStreamResponse {
	tool := s.findToolForEvent(event)
	if tool == nil {
		tool = s.ensureFallbackToolForEvent(event)
	}
	if tool == nil {
		return nil
	}
	if event.Type == responsesEventCustomToolInputDone {
		tool.Custom = true
	}
	if input := responsesToolInputDone(event); input != nil && (strings.HasPrefix(*input, tool.Arguments) || (!tool.Sent && *input != "")) {
		tool.Arguments = *input
	}
	if !tool.Sent {
		if tool.Name == "" {
			tool.Name = strings.TrimSpace(event.Name)
		}
		return nil // Let the full item supply its call ID before emitting.
	}
	return s.toolDelta(tool)
}

func (s *ResponsesToChatStreamState) ensureToolForEvent(event *dto.ResponsesStreamResponse) *responsesStreamTool {
	if event == nil || event.Item == nil {
		return nil
	}
	key := s.keyForEvent(event)
	if key == "" {
		key = fallbackToolKey(responseStreamEventItemID(event), event.Item.CallId, event.OutputIndex)
	}
	if key == "" {
		return nil
	}

	tool := s.toolByKey[key]
	if tool == nil {
		if itemID := responseStreamEventItemID(event); itemID != "" {
			if existingKey := s.itemIDToKey[itemID]; existingKey != "" {
				tool = s.toolByKey[existingKey]
			}
		}
		if tool == nil {
			if callID := strings.TrimSpace(event.Item.CallId); callID != "" {
				if existingKey := s.callIDToKey[callID]; existingKey != "" {
					tool = s.toolByKey[existingKey]
				}
			}
		}
		if tool != nil {
			s.toolByKey[key] = tool
		}
	}
	if tool == nil {
		tool = &responsesStreamTool{Key: key, Index: s.nextToolIndex}
		s.nextToolIndex++
		s.toolByKey[key] = tool
	}

	if event.OutputIndex != nil {
		s.outputIndexToKey[*event.OutputIndex] = key
		if pending := s.pendingArgsByOutputIndex[*event.OutputIndex]; pending != "" {
			tool.Arguments += pending
			delete(s.pendingArgsByOutputIndex, *event.OutputIndex)
		}
	}
	if itemID := responseStreamEventItemID(event); itemID != "" {
		tool.ItemID = itemID
		s.itemIDToKey[itemID] = key
		if pending := s.pendingArgsByItemID[itemID]; pending != "" {
			tool.Arguments += pending
			delete(s.pendingArgsByItemID, itemID)
		}
	}
	if callID := strings.TrimSpace(event.Item.CallId); callID != "" {
		tool.CallID = callID
		s.callIDToKey[callID] = key
	}
	if name := strings.TrimSpace(event.Item.Name); name != "" {
		tool.Name = name
	}
	if event.Item.Type == responsesOutputTypeCustomToolCall {
		tool.Custom = true
	}
	return tool
}

func (s *ResponsesToChatStreamState) findToolForEvent(event *dto.ResponsesStreamResponse) *responsesStreamTool {
	if event == nil {
		return nil
	}
	if event.OutputIndex != nil {
		if key := s.outputIndexToKey[*event.OutputIndex]; key != "" {
			return s.toolByKey[key]
		}
	}
	if itemID := strings.TrimSpace(event.ItemID); itemID != "" {
		if key := s.itemIDToKey[itemID]; key != "" {
			return s.toolByKey[key]
		}
	}
	if event.Item != nil {
		if key := s.keyForEvent(event); key != "" {
			return s.toolByKey[key]
		}
	}
	return nil
}

func (s *ResponsesToChatStreamState) ensureFallbackToolForEvent(event *dto.ResponsesStreamResponse) *responsesStreamTool {
	if event == nil {
		return nil
	}
	key := ""
	if event.OutputIndex != nil {
		key = fmt.Sprintf("output:%d", *event.OutputIndex)
	}
	if key == "" && strings.TrimSpace(event.ItemID) != "" {
		key = "item:" + strings.TrimSpace(event.ItemID)
	}
	if key == "" {
		return nil
	}
	tool := s.toolByKey[key]
	if tool == nil {
		tool = &responsesStreamTool{
			Key:        key,
			Index:      s.nextToolIndex,
			FallbackID: fallbackCallID(event),
		}
		s.nextToolIndex++
		s.toolByKey[key] = tool
	}
	if event.OutputIndex != nil {
		s.outputIndexToKey[*event.OutputIndex] = key
		if pending := s.pendingArgsByOutputIndex[*event.OutputIndex]; pending != "" {
			tool.Arguments += pending
			delete(s.pendingArgsByOutputIndex, *event.OutputIndex)
		}
	}
	if itemID := responseStreamEventItemID(event); itemID != "" {
		tool.ItemID = itemID
		s.itemIDToKey[itemID] = key
		if pending := s.pendingArgsByItemID[itemID]; pending != "" {
			tool.Arguments += pending
			delete(s.pendingArgsByItemID, itemID)
		}
	}
	if event.Type == responsesEventCustomToolInputDelta || event.Type == responsesEventCustomToolInputDone {
		tool.Custom = true
	}
	return tool
}

func (s *ResponsesToChatStreamState) toolDelta(tool *responsesStreamTool) []dto.ChatCompletionsStreamResponse {
	argsDelta := tool.Arguments[tool.ArgsSentAt:]
	if tool.Sent && argsDelta == "" && (tool.Name == "" || tool.NameSent) {
		return nil
	}

	chunks := s.ensureStart()
	callID := tool.CallID
	if callID == "" {
		// Only finalization emits a call whose real ID never arrived.
		callID = tool.ItemID
		if callID == "" {
			callID = tool.FallbackID
		}
		if callID == "" {
			callID = tool.Key
		}
	}
	var responseTool dto.ToolCallResponse
	if tool.Custom {
		responseTool = dto.ToolCallResponse{
			ID:   callID,
			Type: dto.CustomType,
			Custom: &dto.CustomToolCallResponse{
				Input: argsDelta,
			},
		}
		responseTool.SetIndex(tool.Index)
		if !tool.NameSent && tool.Name != "" {
			responseTool.Custom.Name = tool.Name
			tool.NameSent = true
		}
	} else {
		responseTool = dto.ToolCallResponse{
			ID:   callID,
			Type: "function",
			Function: dto.FunctionResponse{
				Arguments: argsDelta,
			},
		}
		responseTool.SetIndex(tool.Index)
		if !tool.NameSent && tool.Name != "" {
			responseTool.Function.Name = tool.Name
			tool.NameSent = true
		}
	}
	if tool.Sent {
		// Chat clients concatenate delta strings, including the tool ID.
		responseTool.ID = ""
	}
	tool.Sent = true
	if argsDelta != "" {
		tool.ArgsSentAt += len(argsDelta)
		s.usageText.WriteString(argsDelta)
	}
	if responseTool.Custom != nil && responseTool.Custom.Name != "" {
		s.usageText.WriteString(responseTool.Custom.Name)
	} else if responseTool.Function.Name != "" {
		s.usageText.WriteString(responseTool.Function.Name)
	}

	chunks = append(chunks, s.makeChunk(dto.ChatCompletionsStreamResponseChoiceDelta{
		ToolCalls: []dto.ToolCallResponse{responseTool},
	}, nil))
	s.sawToolCall = true
	return chunks
}

func (s *ResponsesToChatStreamState) finalize(response *dto.OpenAIResponsesResponse) []dto.ChatCompletionsStreamResponse {
	if s.finalized {
		return nil
	}
	s.finalized = true

	var chunks []dto.ChatCompletionsStreamResponse
	finishReason, incomplete := ResponsesFinishReasonFromStatus(response)
	if !incomplete {
		chunks = s.flushAllPendingTools()
		finishReason = "stop"
		if s.sawToolCall {
			finishReason = "tool_calls"
		}
	}
	chunks = append(chunks, s.ensureStart()...)
	chunks = append(chunks, s.makeChunk(dto.ChatCompletionsStreamResponseChoiceDelta{}, &finishReason))
	if s.IncludeUsage && s.Usage != nil {
		chunks = append(chunks, dto.ChatCompletionsStreamResponse{
			Id:      s.ID,
			Object:  "chat.completion.chunk",
			Created: s.Created,
			Model:   s.Model,
			Choices: make([]dto.ChatCompletionsStreamResponseChoice, 0),
			Usage:   s.Usage,
		})
	}
	return chunks
}

func (s *ResponsesToChatStreamState) flushAllPendingTools() []dto.ChatCompletionsStreamResponse {
	keys := make([]string, 0, len(s.toolByKey)+len(s.pendingArgsByOutputIndex)+len(s.pendingArgsByItemID))
	seen := make(map[string]bool)
	for key := range s.toolByKey {
		keys = append(keys, key)
		seen[key] = true
	}
	for outputIndex := range s.pendingArgsByOutputIndex {
		key := fmt.Sprintf("output:%d", outputIndex)
		if !seen[key] {
			keys = append(keys, key)
			seen[key] = true
		}
	}
	for itemID := range s.pendingArgsByItemID {
		key := "item:" + itemID
		if !seen[key] {
			keys = append(keys, key)
			seen[key] = true
		}
	}
	sort.Strings(keys)

	var chunks []dto.ChatCompletionsStreamResponse
	for _, key := range keys {
		tool := s.toolByKey[key]
		if tool == nil {
			callID := strings.TrimPrefix(key, "item:")
			if after, ok := strings.CutPrefix(key, "output:"); ok {
				callID = "call_output_" + after
			}
			tool = &responsesStreamTool{
				Key:    key,
				Index:  s.nextToolIndex,
				CallID: callID,
			}
			s.nextToolIndex++
			s.toolByKey[key] = tool
		}
		if strings.HasPrefix(key, "output:") {
			var outputIndex int
			if _, err := fmt.Sscanf(key, "output:%d", &outputIndex); err == nil {
				tool.Arguments += s.pendingArgsByOutputIndex[outputIndex]
				delete(s.pendingArgsByOutputIndex, outputIndex)
			}
		}
		if after, ok := strings.CutPrefix(key, "item:"); ok {
			itemID := after
			tool.Arguments += s.pendingArgsByItemID[itemID]
			delete(s.pendingArgsByItemID, itemID)
		}
		chunks = append(chunks, s.toolDelta(tool)...)
	}
	return chunks
}

func (s *ResponsesToChatStreamState) makeChunk(delta dto.ChatCompletionsStreamResponseChoiceDelta, finishReason *string) dto.ChatCompletionsStreamResponse {
	return dto.ChatCompletionsStreamResponse{
		Id:      s.ID,
		Object:  "chat.completion.chunk",
		Created: s.Created,
		Model:   s.Model,
		Choices: []dto.ChatCompletionsStreamResponseChoice{
			{
				Index:        0,
				Delta:        delta,
				FinishReason: finishReason,
			},
		},
	}
}

func (s *ResponsesToChatStreamState) keyForEvent(event *dto.ResponsesStreamResponse) string {
	if event == nil {
		return ""
	}
	if itemID := responseStreamEventItemID(event); itemID != "" {
		if key := s.itemIDToKey[itemID]; key != "" {
			return key
		}
	}
	if event.Item != nil {
		if key := s.callIDToKey[strings.TrimSpace(event.Item.CallId)]; key != "" {
			return key
		}
	}
	if event.OutputIndex != nil {
		index := *event.OutputIndex
		key := s.outputIndexToKey[index]
		if tool := s.toolByKey[key]; tool != nil {
			itemID := responseStreamEventItemID(event)
			if itemID == "" || tool.ItemID == "" || itemID == tool.ItemID {
				return key
			}
			// A sparse terminal list can move a different tool into this
			// position. Let the caller fall back to its stable identity.
			return ""
		}
		return fmt.Sprintf("output:%d", index)
	}
	return ""
}

type ResponsesBufferedAccumulator struct {
	SkipCustomToolRecovery bool
	ambiguousOutput        bool
	items                  []*responsesBufferedItem
	outputIndexToItemIdx   map[int]int
	itemIDToItemIdx        map[string]int
	lastUnindexedItemIdx   int
	tools                  []*responsesBufferedTool
	outputIndexToToolIdx   map[int]int
	itemIDToToolIdx        map[string]int
	pendingByOutputIndex   map[int]string
	pendingByItemID        map[string]string
}

type responsesBufferedItem struct {
	Type            string
	ID              string
	OutputIndex     int
	Done            bool
	Status          string
	Parts           responsesTextParts
	Annotations     map[int][]any
	Refusals        map[int]bool
	ToolIndex       int
	ReasoningSource string
}

type responsesBufferedTool struct {
	CallID    string
	ItemID    string
	Name      string
	Arguments strings.Builder
}

func NewResponsesBufferedAccumulator() *ResponsesBufferedAccumulator {
	return &ResponsesBufferedAccumulator{
		outputIndexToItemIdx: make(map[int]int),
		itemIDToItemIdx:      make(map[string]int),
		lastUnindexedItemIdx: -1,
		outputIndexToToolIdx: make(map[int]int),
		itemIDToToolIdx:      make(map[string]int),
		pendingByOutputIndex: make(map[int]string),
		pendingByItemID:      make(map[string]string),
	}
}

func (a *ResponsesBufferedAccumulator) ProcessEvent(event *dto.ResponsesStreamResponse) {
	if a == nil || event == nil {
		return
	}
	switch event.Type {
	case responsesEventOutputItemAdded, responsesEventOutputItemDone:
		out := event.Item
		if out == nil {
			return
		}
		switch {
		case isResponsesTextOutput(out):
			item := a.ensureItem(event, out.Type)
			for i, content := range responsesStreamOutputParts(out, &item.ReasoningSource) {
				if out.Type == responsesOutputTypeMessage && content.Type == "refusal" {
					item.setRefusal(i)
				}
				item.Parts.part(i).append(content.Text, true)
				if len(content.Annotations) > len(item.Annotations[i]) {
					if item.Annotations == nil {
						item.Annotations = make(map[int][]any)
					}
					item.Annotations[i] = content.Annotations
				}
			}
		case isResponsesToolOutputType(out.Type):
			tool := a.ensureTool(event)
			if args := responsesToolInput(out); args != "" {
				tool.Arguments.Reset()
				tool.Arguments.WriteString(args)
			}
		case event.OutputIndex != nil && responseStreamEventItemID(event) != "":
			// Unknown and hosted items can anchor the terminal order. Keep
			// only the identity, never replay their payload as a new call.
			anchor := dto.ResponsesStreamResponse{OutputIndex: event.OutputIndex, ItemID: responseStreamEventItemID(event)}
			a.ensureItem(&anchor, event.Item.Type)
		}
	case responsesEventFunctionArgsDelta, responsesEventCustomToolInputDelta:
		if idx, ok := a.findToolIndex(event); ok {
			a.tools[idx].Arguments.WriteString(event.Delta)
			return
		}
		if event.OutputIndex != nil {
			a.pendingByOutputIndex[*event.OutputIndex] += event.Delta
		} else if itemID := strings.TrimSpace(event.ItemID); itemID != "" {
			a.pendingByItemID[itemID] += event.Delta
		}
	case responsesEventFunctionArgsDone, responsesEventCustomToolInputDone:
		input := responsesToolInputDone(event)
		if input == nil || *input == "" {
			return
		}
		if idx, ok := a.findToolIndex(event); ok {
			tool := a.tools[idx]
			tool.Arguments.Reset()
			tool.Arguments.WriteString(*input)
		} else if event.OutputIndex != nil {
			a.pendingByOutputIndex[*event.OutputIndex] = *input
		} else if itemID := responseStreamEventItemID(event); itemID != "" {
			a.pendingByItemID[itemID] = *input
		}
	default:
		kind, index, text, snapshot := responsesEventTextPart(event)
		if kind == "" {
			return
		}
		item := a.ensureItem(event, kind)
		if !acceptsResponsesReasoning(&item.ReasoningSource, responsesReasoningEventSource(event.Type), text) {
			return
		}
		if event.Type == responsesEventOutputTextAnnotationAdded {
			var annotation any
			if err := kitutil.Unmarshal(event.Annotation, &annotation); err == nil && annotation != nil {
				if item.Annotations == nil {
					item.Annotations = make(map[int][]any)
				}
				item.Annotations[index] = append(item.Annotations[index], annotation)
			}
		} else {
			if event.Type == responsesEventRefusalDelta || event.Type == responsesEventRefusalDone ||
				(event.Type == responsesEventContentPartDone && event.Part.Type == "refusal") {
				item.setRefusal(index)
			}
			item.Parts.part(index).append(text, snapshot)
			if event.Type == responsesEventContentPartDone && len(event.Part.Annotations) > len(item.Annotations[index]) {
				if item.Annotations == nil {
					item.Annotations = make(map[int][]any)
				}
				item.Annotations[index] = event.Part.Annotations
			}
		}
	}
}

func (a *ResponsesBufferedAccumulator) SupplementResponseOutput(resp *dto.OpenAIResponsesResponse) {
	if a == nil || resp == nil || len(a.items)+len(a.pendingByOutputIndex)+len(a.pendingByItemID) == 0 {
		return
	}
	status := resp.StatusString()
	if len(resp.Output) == 0 {
		// Keep partial text, but never promote failed or malformed calls to
		// executable output. Some compatible streams only supply deltas.
		output := slices.DeleteFunc(a.BuildOutput(), func(out dto.ResponsesOutput) bool {
			return isResponsesToolOutputType(out.Type) && (a.ambiguousOutput || !a.recoverableBufferedOutput(&out, status))
		})
		if conflictingOutputIDs(output) {
			output = slices.DeleteFunc(output, func(out dto.ResponsesOutput) bool {
				return isResponsesToolOutputType(out.Type)
			})
		}
		resp.Output = output
		return
	}
	if a.ambiguousOutput || (status != "" && status != "completed" && status != "incomplete") {
		return
	}
	resp.Output = a.restoreCallIDs(resp.Output)
	if conflictingOutputIDs(resp.Output) {
		return
	}

	// Reserve matches by item or call ID before consulting positions. Indexes
	// in a sparse terminal list need not match upstream output indexes.
	matches := make([]*responsesBufferedItem, len(resp.Output))
	matched := make(map[*responsesBufferedItem]bool, len(a.items))
	for i := range resp.Output {
		out := &resp.Output[i]
		if idx, ok := a.itemIDToItemIdx[strings.TrimSpace(out.ID)]; ok && a.items[idx].Type == out.Type {
			matches[i] = a.items[idx]
		} else if isResponsesToolOutputType(out.Type) && out.CallId != "" {
			for _, item := range a.items {
				if item.Type == out.Type && item.ToolIndex >= 0 && a.tools[item.ToolIndex].CallID == out.CallId {
					if matches[i] != nil {
						return // Conflicting call IDs make recovery ambiguous.
					}
					matches[i] = item
				}
			}
		}
		if item := matches[i]; item != nil {
			if matched[item] {
				return
			}
			matched[item] = true
		}
	}
	stableMatches := len(matched)
	unknownTerminal := stableMatches != len(resp.Output)
	canInsert := len(a.outputIndexToItemIdx) == len(a.items) &&
		(!unknownTerminal || (status == "" && stableMatches > 0))
	lastIndex := -1
	for i := range resp.Output {
		out := &resp.Output[i]
		item := matches[i]
		if item == nil && (isResponsesAssistantMessage(out) || out.Type == responsesOutputTypeReasoning) {
			// A delta can carry just an output index, with the ID first supplied at completion.
			if idx, ok := a.outputIndexToItemIdx[i]; ok && !matched[a.items[idx]] && a.items[idx].Type == out.Type && (out.ID == "" || a.items[idx].ID == "") {
				item = a.items[idx]
			} else if out.ID == "" && isResponsesAssistantMessage(out) {
				for _, candidate := range a.items {
					if !matched[candidate] && candidate.OutputIndex < 0 && candidate.Type == out.Type {
						item = candidate
						break
					}
				}
			}
		}
		if item == nil {
			if _, occupied := a.outputIndexToItemIdx[i]; !occupied && isResponsesToolOutputType(out.Type) && responsesToolInput(out) == "" {
				input := cmp.Or(a.pendingByItemID[out.ID], a.pendingByOutputIndex[i])
				if input != "" {
					fallback := *out
					if out.Type == responsesOutputTypeCustomToolCall {
						fallback.Input, _ = kitutil.Marshal(input)
					} else {
						fallback.Arguments, _ = kitutil.Marshal(input)
					}
					if a.recoverableBufferedOutput(&fallback, status) {
						*out = fallback
					}
				}
			}
			continue
		}
		matches[i], matched[item] = item, true
		if item.OutputIndex <= lastIndex {
			canInsert = false
		}
		lastIndex = item.OutputIndex
		a.supplementItem(out, item, status)
	}
	if !canInsert || len(matched) == len(a.items) {
		return
	}

	var missing []*responsesBufferedItem
	for _, item := range a.orderedItems() {
		if !matched[item] {
			missing = append(missing, item)
		}
	}
	merged := make([]dto.ResponsesOutput, 0, len(resp.Output)+len(missing))
	for i, terminal := range resp.Output {
		index := i
		if item := matches[i]; item != nil {
			index = item.OutputIndex
		}
		for len(missing) > 0 && missing[0].OutputIndex < index {
			merged = a.appendRecoveredItem(merged, missing[0], status)
			missing = missing[1:]
		}
		merged = append(merged, terminal)
	}
	for _, item := range missing {
		merged = a.appendRecoveredItem(merged, item, status)
	}
	if len(merged) > len(resp.Output) && !conflictingOutputIDs(merged) {
		resp.Output = merged
	}
}

func (a *ResponsesBufferedAccumulator) appendRecoveredItem(out []dto.ResponsesOutput, item *responsesBufferedItem, status string) []dto.ResponsesOutput {
	if isResponsesToolOutputType(item.Type) && !item.Done {
		return out
	}
	recovered := a.buildItem(item)
	if a.recoverableBufferedOutput(&recovered, status) {
		return append(out, recovered)
	}
	return out
}

func (a *ResponsesBufferedAccumulator) supplementItem(out *dto.ResponsesOutput, item *responsesBufferedItem, status string) {
	switch {
	case isResponsesAssistantMessage(out):
		for _, index := range item.partIndexes() {
			part := item.textContent(index)
			if part.Text == "" && part.Refusal == "" && len(part.Annotations) == 0 {
				continue
			}
			if index >= len(out.Content) {
				out.Content = append(out.Content, part)
				continue
			}
			content := &out.Content[index]
			switch content.Type {
			case "":
				*content = part
			case "output_text":
				if content.Text == "" {
					if part.Type == "refusal" {
						*content = part
					} else {
						content.Text = part.Text
					}
				}
				if len(content.Annotations) == 0 {
					content.Annotations = part.Annotations
				}
			case "refusal":
				if content.Refusal == "" {
					content.Refusal = part.Refusal
				}
			}
		}
	case out.Type == responsesOutputTypeReasoning:
		if item.ReasoningSource == "" || (item.ReasoningSource == "summary" && responsesReasoningOutputSource(out) == "content") {
			return
		}
		for _, index := range item.partIndexes() {
			part := item.textContent(index)
			if part.Text == "" {
				continue
			}
			if item.ReasoningSource == "content" {
				part.Type = "reasoning_text"
				if index >= len(out.Content) {
					out.Content = append(out.Content, part)
				} else if out.Content[index].Text == "" {
					out.Content[index] = part
				}
			} else {
				summary := dto.ResponsesReasoningSummaryPart{Type: "summary_text", Text: part.Text}
				if index >= len(out.Summary) {
					out.Summary = append(out.Summary, summary)
				} else if out.Summary[index].Text == "" {
					out.Summary[index] = summary
				}
			}
		}
	case isResponsesToolOutputType(out.Type):
		fallback := a.buildItem(item)
		if a.recoverableBufferedOutput(&fallback, status) {
			if out.Name == "" {
				out.Name = fallback.Name
			}
			if responsesToolInput(out) == "" {
				out.Arguments, out.Input = fallback.Arguments, fallback.Input
			}
		}
	}
}

// Match only by a stable item ID. Positions may shift in a sparse terminal
// list, and the same function can be called more than once.
func (a *ResponsesBufferedAccumulator) restoreCallIDs(output []dto.ResponsesOutput) []dto.ResponsesOutput {
	var restored []dto.ResponsesOutput
	for i := range output {
		out := &output[i]
		if !isResponsesToolOutputType(out.Type) || strings.TrimSpace(out.CallId) != "" {
			continue
		}
		index, ok := a.itemIDToItemIdx[strings.TrimSpace(out.ID)]
		if !ok {
			continue
		}
		item := a.items[index]
		if item.Type != out.Type || item.ToolIndex < 0 {
			continue
		}
		tool := a.tools[item.ToolIndex]
		if tool.CallID == "" || tool.Name != strings.TrimSpace(out.Name) {
			continue
		}
		if restored == nil {
			restored = slices.Clone(output)
		}
		restored[i].CallId = tool.CallID
	}
	if restored == nil || conflictingOutputIDs(restored) {
		return output
	}
	return restored
}

// Item and call IDs have distinct namespaces, but a missing call ID falls
// back to the item ID when emitting a Chat or Claude tool invocation.
func conflictingOutputIDs(output []dto.ResponsesOutput) bool {
	seenIDs := make(map[string]bool)
	seenCalls := make(map[string]bool)
	for i := range output {
		out := &output[i]
		if id := strings.TrimSpace(out.ID); id != "" {
			if seenIDs[id] {
				return true
			}
			seenIDs[id] = true
		}
		if isResponsesToolOutputType(out.Type) {
			id := responsesToolCallID(out.CallId, out.ID)
			if seenCalls[id] {
				return true
			}
			seenCalls[id] = true
		}
	}
	return false
}

// Filter only recovered annotations. Leave original events and authoritative
// terminal messages untouched, including their normal validation path.
func recoverableAnnotations(annotations []any) []any {
	return slices.DeleteFunc(slices.Clone(annotations), func(annotation any) bool {
		converted, err := responseAnnotationToChat(annotation)
		return err != nil || converted == nil
	})
}

func (a *ResponsesBufferedAccumulator) recoverableBufferedOutput(out *dto.ResponsesOutput, responseStatus string) bool {
	if out == nil || (strings.TrimSpace(out.ID) == "" && strings.TrimSpace(out.CallId) == "") {
		return false
	}
	// An incomplete response may still contain useful text, but it must
	// never gain an executable tool call from the buffer.
	if responseStatus != "" && responseStatus != "completed" && isResponsesToolOutputType(out.Type) {
		return false
	}
	partialText := responseStatus == "incomplete" && out.Type == responsesOutputTypeMessage && out.Status == "incomplete"
	if out.Status != "" && out.Status != "completed" && !partialText {
		return false
	}
	switch out.Type {
	case responsesOutputTypeMessage:
		return (out.Role == "" || out.Role == "assistant") && len(out.Content) > 0
	case responsesOutputTypeReasoning:
		return len(out.Content) > 0 || len(out.Summary) > 0
	case responsesOutputTypeFunctionCall:
		return strings.TrimSpace(out.Name) != "" && sharedopenai.IsToolArgumentObject(out.ArgumentsString())
	case responsesOutputTypeCustomToolCall:
		return !a.SkipCustomToolRecovery && strings.TrimSpace(out.Name) != "" && kitutil.GetJsonType(out.Input) == "string" && kitutil.Valid(out.Input)
	}
	return false
}

// Preserve arrival order when an upstream omits indexes. Never allocate
// by the largest provider-supplied index.
func (a *ResponsesBufferedAccumulator) orderedItems() []*responsesBufferedItem {
	if a.ambiguousOutput || len(a.outputIndexToItemIdx) != len(a.items) {
		return a.items
	}
	if len(a.items) < 2 {
		return a.items
	}
	ordered := slices.Clone(a.items)
	slices.SortFunc(ordered, func(left, right *responsesBufferedItem) int {
		return cmp.Compare(left.OutputIndex, right.OutputIndex)
	})
	return ordered
}

func (a *ResponsesBufferedAccumulator) BuildOutput() []dto.ResponsesOutput {
	if a == nil {
		return nil
	}
	out := make([]dto.ResponsesOutput, 0, len(a.items))
	for _, item := range a.orderedItems() {
		if output := a.buildItem(item); output.Type != "" {
			out = append(out, output)
		}
	}
	return out
}

func (a *ResponsesBufferedAccumulator) buildItem(item *responsesBufferedItem) dto.ResponsesOutput {
	output := dto.ResponsesOutput{Type: item.Type, ID: item.ID, Status: item.Status}
	switch item.Type {
	case responsesOutputTypeReasoning, responsesOutputTypeMessage:
		for _, index := range item.partIndexes() {
			part := item.textContent(index)
			if part.Text == "" && part.Refusal == "" && len(part.Annotations) == 0 {
				continue
			}
			if item.Type == responsesOutputTypeReasoning {
				if item.ReasoningSource == "content" {
					part.Type = "reasoning_text"
					output.Content = append(output.Content, part)
				} else {
					output.Summary = append(output.Summary, dto.ResponsesReasoningSummaryPart{Type: "summary_text", Text: part.Text})
				}
			} else {
				output.Role = "assistant"
				output.Content = append(output.Content, part)
			}
		}
		if len(output.Content) == 0 && len(output.Summary) == 0 {
			return dto.ResponsesOutput{}
		}
	case responsesOutputTypeFunctionCall, responsesOutputTypeCustomToolCall:
		if item.ToolIndex < 0 {
			return dto.ResponsesOutput{}
		}
		tool := a.tools[item.ToolIndex]
		payload, _ := kitutil.Marshal(tool.Arguments.String())
		output.ID, output.CallId, output.Name = tool.ItemID, responsesToolCallID(tool.CallID, tool.ItemID), tool.Name
		if item.Type == responsesOutputTypeCustomToolCall {
			output.Input = payload
		} else {
			output.Arguments = payload
		}
	default:
		return dto.ResponsesOutput{}
	}
	return output
}

func (item *responsesBufferedItem) partIndexes() []int {
	indexes := make([]int, 0, len(item.Parts))
	for index := range item.Parts {
		if index >= 0 {
			indexes = append(indexes, index)
		}
	}
	for index := range item.Annotations {
		if index >= 0 && item.Parts[index] == nil {
			indexes = append(indexes, index)
		}
	}
	slices.Sort(indexes)
	return indexes
}

func (item *responsesBufferedItem) setRefusal(index int) {
	if item.Refusals == nil {
		item.Refusals = make(map[int]bool)
	}
	item.Refusals[index] = true
}

func (item *responsesBufferedItem) textContent(index int) dto.ResponsesOutputContent {
	part := dto.ResponsesOutputContent{Type: "output_text", Annotations: recoverableAnnotations(item.Annotations[index])}
	if text := item.Parts[index]; text != nil {
		part.Text = text.value.String()
	}
	if item.Refusals[index] {
		part.Type, part.Refusal, part.Text = "refusal", part.Text, ""
	}
	return part
}

func (a *ResponsesBufferedAccumulator) ensureItem(event *dto.ResponsesStreamResponse, itemType string) *responsesBufferedItem {
	if idx, ok := a.findItemIndex(event); ok {
		item := a.items[idx]
		if item.Type == "" {
			item.Type = itemType
		} else if item.Type != itemType {
			a.ambiguousOutput = true
		}
		a.applyItemMetadata(idx, item, event)
		return item
	}
	if event != nil && event.OutputIndex == nil && responseStreamEventItemID(event) == "" && a.lastUnindexedItemIdx >= 0 {
		item := a.items[a.lastUnindexedItemIdx]
		if item != nil && item.Type == itemType {
			return item
		}
	}
	item := &responsesBufferedItem{Type: itemType, OutputIndex: -1, ToolIndex: -1}
	idx := len(a.items)
	a.items = append(a.items, item)
	a.lastUnindexedItemIdx = idx
	a.applyItemMetadata(idx, item, event)
	return item
}

func (a *ResponsesBufferedAccumulator) applyItemMetadata(idx int, item *responsesBufferedItem, event *dto.ResponsesStreamResponse) {
	if item == nil || event == nil {
		return
	}
	if event.Type == responsesEventOutputItemDone && event.Item != nil {
		item.Done = true
		item.Status = event.Item.Status
	}
	if event.OutputIndex != nil {
		if *event.OutputIndex < 0 || (item.OutputIndex >= 0 && item.OutputIndex != *event.OutputIndex) {
			a.ambiguousOutput = true
		}
		if prior, ok := a.outputIndexToItemIdx[*event.OutputIndex]; ok && prior != idx {
			a.ambiguousOutput = true
		}
		item.OutputIndex = *event.OutputIndex
		a.outputIndexToItemIdx[*event.OutputIndex] = idx
	}
	if itemID := responseStreamEventItemID(event); itemID != "" {
		if item.ID != "" && item.ID != itemID {
			a.ambiguousOutput = true
		}
		item.ID = itemID
		a.itemIDToItemIdx[itemID] = idx
	}
}

func (a *ResponsesBufferedAccumulator) findItemIndex(event *dto.ResponsesStreamResponse) (int, bool) {
	if event == nil {
		return 0, false
	}
	if itemID := responseStreamEventItemID(event); itemID != "" {
		if idx, ok := a.itemIDToItemIdx[itemID]; ok {
			return idx, true
		}
	}
	if event.OutputIndex != nil {
		idx, ok := a.outputIndexToItemIdx[*event.OutputIndex]
		return idx, ok
	}
	return 0, false
}

func (a *ResponsesBufferedAccumulator) ensureTool(event *dto.ResponsesStreamResponse) *responsesBufferedTool {
	idx, found := a.findToolIndex(event)
	if !found {
		idx = len(a.tools)
		a.tools = append(a.tools, &responsesBufferedTool{})
	}
	tool := a.tools[idx]
	a.applyToolMetadata(tool, event)
	item := a.ensureItem(event, event.Item.Type)
	item.ToolIndex = idx
	if event.OutputIndex != nil {
		a.outputIndexToToolIdx[*event.OutputIndex] = idx
		if pending := a.pendingByOutputIndex[*event.OutputIndex]; pending != "" {
			tool.Arguments.WriteString(pending)
			delete(a.pendingByOutputIndex, *event.OutputIndex)
		}
	}
	if tool.ItemID != "" {
		a.itemIDToToolIdx[tool.ItemID] = idx
		if pending := a.pendingByItemID[tool.ItemID]; pending != "" {
			tool.Arguments.WriteString(pending)
			delete(a.pendingByItemID, tool.ItemID)
		}
	}
	return tool
}

func (a *ResponsesBufferedAccumulator) applyToolMetadata(tool *responsesBufferedTool, event *dto.ResponsesStreamResponse) {
	if tool == nil || event == nil || event.Item == nil {
		return
	}
	if itemID := responseStreamEventItemID(event); itemID != "" {
		tool.ItemID = itemID
	}
	if callID := strings.TrimSpace(event.Item.CallId); callID != "" {
		if tool.CallID != "" && tool.CallID != callID {
			a.ambiguousOutput = true
		}
		tool.CallID = callID
	}
	if name := strings.TrimSpace(event.Item.Name); name != "" {
		tool.Name = name
	}
}

func (a *ResponsesBufferedAccumulator) findToolIndex(event *dto.ResponsesStreamResponse) (int, bool) {
	if event == nil {
		return 0, false
	}
	if event.OutputIndex != nil {
		if idx, ok := a.outputIndexToToolIdx[*event.OutputIndex]; ok {
			return idx, true
		}
	}
	itemID := strings.TrimSpace(event.ItemID)
	if itemID == "" && event.Item != nil {
		itemID = strings.TrimSpace(event.Item.ID)
	}
	if itemID != "" {
		idx, ok := a.itemIDToToolIdx[itemID]
		return idx, ok
	}
	return 0, false
}
