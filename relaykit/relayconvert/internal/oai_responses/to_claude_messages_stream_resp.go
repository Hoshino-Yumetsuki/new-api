package oairesponses

import (
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/convmeta"
	sharedclaude "github.com/QuantumNous/new-api/relaykit/relayconvert/internal/shared/claude"
	kitutil "github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
)

type ResponsesToClaudeStreamState struct {
	ID    string
	Model string
	Usage *dto.Usage

	sentMessageStart bool
	done             bool
	sawToolCall      bool
	nextBlockIndex   int
	blocks           []*responsesClaudeStreamBlock
	items            responsesStreamItems
	itemBlocks       map[*responsesStreamItem]map[int]*responsesClaudeStreamBlock
	usageText        strings.Builder
}

type responsesClaudeStreamBlock struct {
	Index           int
	Kind            string
	ItemID          string
	CallID          string
	Name            string
	Custom          bool
	Started         bool
	Stopped         bool
	Value           strings.Builder
	SentBytes       int
	AnnotationCount int
}

func NewResponsesToClaudeStreamState(id string, model string) *ResponsesToClaudeStreamState {
	return &ResponsesToClaudeStreamState{
		ID:         strings.TrimSpace(id),
		Model:      strings.TrimSpace(model),
		itemBlocks: make(map[*responsesStreamItem]map[int]*responsesClaudeStreamBlock),
	}
}

func (s *ResponsesToClaudeStreamState) UsageText() string {
	if s == nil {
		return ""
	}
	return s.usageText.String()
}

func (s *ResponsesToClaudeStreamState) Done() bool {
	return s != nil && s.done
}

func (s *ResponsesToClaudeStreamState) SetUsage(usage *dto.Usage) {
	if s != nil && usage != nil {
		s.Usage = usage
	}
}

func (s *ResponsesToClaudeStreamState) StreamUsage() *dto.Usage {
	if s == nil {
		return nil
	}
	return s.Usage
}

func (s *ResponsesToClaudeStreamState) SetStreamUsage(usage *dto.Usage) {
	s.SetUsage(usage)
}

func (s *ResponsesToClaudeStreamState) ConvertChunk(event *dto.ResponsesStreamResponse, estimatedInputTokens int) ([]*dto.ClaudeResponse, *dto.Usage, error) {
	if s == nil {
		return nil, nil, nil
	}
	if event == nil || s.done {
		return nil, s.Usage, nil
	}

	s.applyResponseMetadata(event.Response)
	if event.IsFailure() {
		s.done = true
		return nil, s.Usage, responsesStreamError(event)
	}
	switch event.Type {
	case responsesEventCreated:
		return s.ensureMessageStart(estimatedInputTokens), s.Usage, nil
	case responsesEventOutputItemAdded, responsesEventOutputItemDone:
		responses := s.applyOutputItem(event, estimatedInputTokens, event.Type == responsesEventOutputItemDone)
		return responses, s.Usage, nil
	case responsesEventFunctionArgsDelta, responsesEventCustomToolInputDelta, responsesEventFunctionArgsDone, responsesEventCustomToolInputDone:
		item := s.items.ensureItem(event, "tool_use")
		block := s.ensureBlock(item, "tool_use", 0)
		block.ItemID = item.ID
		if event.Type == responsesEventCustomToolInputDelta || event.Type == responsesEventCustomToolInputDone {
			block.Custom = true
		}
		delta := event.Delta
		snapshot := event.Type == responsesEventFunctionArgsDone || event.Type == responsesEventCustomToolInputDone
		if snapshot {
			if block.Name == "" {
				block.Name = strings.TrimSpace(event.Name)
			}
			if input := responsesToolInputDone(event); input != nil {
				delta = *input
			}
		}
		return s.updateTool(block, delta, snapshot, estimatedInputTokens), s.Usage, nil
	case responsesEventCompleted, responsesEventDone, responsesEventIncomplete:
		return s.finish(responsesTerminalResponse(event), estimatedInputTokens), s.Usage, nil
	}
	kind, index, text, snapshot := responsesEventTextPart(event)
	if kind == "" {
		return nil, s.Usage, nil
	}
	item := s.items.ensureItem(event, kind)
	if !acceptsResponsesReasoning(&item.reasoningSource, responsesReasoningEventSource(event.Type), text) {
		return nil, s.Usage, nil
	}
	if event.Type == responsesEventOutputTextAnnotationAdded {
		if len(event.Annotation) == 0 {
			return nil, s.Usage, nil
		}
		var annotation any
		if err := kitutil.Unmarshal(event.Annotation, &annotation); err != nil {
			return nil, s.Usage, fmt.Errorf("invalid Responses stream annotation: %w", err)
		}
		block := s.ensureBlock(item, "text", index)
		return s.appendAnnotations(block, []any{annotation}, estimatedInputTokens, false), s.Usage, nil
	}
	responses := s.updateText(item, index, text, snapshot, estimatedInputTokens)
	if event.Type == responsesEventContentPartDone && len(event.Part.Annotations) > 0 {
		block := s.ensureBlock(item, "text", index)
		responses = append(responses, s.appendAnnotations(block, event.Part.Annotations, estimatedInputTokens, true)...)
	}
	return responses, s.Usage, nil
}

func (s *ResponsesToClaudeStreamState) Finalize(estimatedInputTokens int) ([]*dto.ClaudeResponse, error) {
	if s == nil || s.done {
		return nil, nil
	}
	return s.finish(nil, estimatedInputTokens), nil
}

func (s *ResponsesToClaudeStreamState) applyResponseMetadata(response *dto.OpenAIResponsesResponse) {
	if s == nil || response == nil {
		return
	}
	if response.ID != "" {
		s.ID = response.ID
	}
	if response.Model != "" {
		s.Model = response.Model
	}
	if response.Usage != nil {
		s.Usage = dto.MergeUsageNonZero(s.Usage, UsageFromResponsesUsage(response.Usage))
	}
}

func (s *ResponsesToClaudeStreamState) ensureMessageStart(estimatedInputTokens int) []*dto.ClaudeResponse {
	if s.sentMessageStart {
		return nil
	}
	s.sentMessageStart = true
	usage := sharedclaude.UsageFromOpenAI(s.Usage)
	if usage == nil {
		usage = &dto.ClaudeUsage{InputTokens: estimatedInputTokens}
	} else {
		usage.OutputTokens = 0
	}
	message := &dto.ClaudeMediaMessage{
		Id:    s.ID,
		Type:  "message",
		Role:  "assistant",
		Model: s.Model,
		Usage: usage,
	}
	message.SetContent(make([]any, 0))
	return []*dto.ClaudeResponse{{Type: "message_start", Message: message}}
}

func (s *ResponsesToClaudeStreamState) ensureBlock(item *responsesStreamItem, kind string, index int) *responsesClaudeStreamBlock {
	blocks := s.itemBlocks[item]
	if blocks == nil {
		blocks = make(map[int]*responsesClaudeStreamBlock)
		s.itemBlocks[item] = blocks
	}
	block := blocks[index]
	if block == nil {
		block = &responsesClaudeStreamBlock{Kind: kind}
		blocks[index] = block
		s.blocks = append(s.blocks, block)
	}
	return block
}

func (s *ResponsesToClaudeStreamState) updateText(item *responsesStreamItem, index int, text string, snapshot bool, estimatedInputTokens int) []*dto.ClaudeResponse {
	if text == "" {
		return nil
	}
	kind := "text"
	blockIndex := index
	if item.Type == responsesOutputTypeReasoning {
		kind = "thinking"
		blockIndex = 0
	}
	block := s.ensureBlock(item, kind, blockIndex)
	if block.Stopped {
		return nil
	}
	part := item.Parts.part(index)
	delta := part.append(text, snapshot)
	if delta == "" {
		return nil
	}
	if kind == "thinking" {
		delta = item.reasoningDelta(part, delta)
	}
	block.Value.WriteString(delta)
	return s.flushBlock(block, estimatedInputTokens)
}

func (s *ResponsesToClaudeStreamState) updateTool(block *responsesClaudeStreamBlock, input string, snapshot bool, estimatedInputTokens int) []*dto.ClaudeResponse {
	if block.Stopped {
		return nil
	}
	if snapshot {
		if suffix, ok := strings.CutPrefix(input, block.Value.String()); ok {
			block.Value.WriteString(suffix)
		} else if !block.Started && input != "" {
			block.Value.Reset()
			block.Value.WriteString(input)
		}
	} else {
		block.Value.WriteString(input)
	}
	return s.flushBlock(block, estimatedInputTokens)
}

func (s *ResponsesToClaudeStreamState) startBlock(block *responsesClaudeStreamBlock, estimatedInputTokens int) []*dto.ClaudeResponse {
	if block == nil || block.Started || block.Stopped {
		return nil
	}
	var content dto.ClaudeMediaMessage
	switch block.Kind {
	case "text":
		content = dto.ClaudeMediaMessage{Type: "text", Text: kitutil.GetPointer("")}
	case "thinking":
		content = dto.ClaudeMediaMessage{Type: "thinking", Thinking: kitutil.GetPointer("")}
	case "tool_use":
		// An added item can carry only its item ID. Wait for the actual
		// call ID before exposing an immutable tool_use ID to the client.
		if block.Name == "" || block.CallID == "" {
			return nil
		}
		content = dto.ClaudeMediaMessage{Type: "tool_use", Id: block.CallID, Name: block.Name, Input: map[string]any{}}
		s.sawToolCall = true
		s.usageText.WriteString(block.Name)
	default:
		return nil
	}
	responses := s.ensureMessageStart(estimatedInputTokens)
	block.Started = true
	block.Index = s.nextBlockIndex
	s.nextBlockIndex++
	index := block.Index
	responses = append(responses, &dto.ClaudeResponse{Type: "content_block_start", Index: &index, ContentBlock: &content})
	if block.Custom {
		prefix := `{"` + convmeta.CustomToolInputArgument + `":"`
		responses = append(responses, claudeToolInputDelta(index, prefix))
	}
	return responses
}

func (s *ResponsesToClaudeStreamState) flushBlock(block *responsesClaudeStreamBlock, estimatedInputTokens int) []*dto.ClaudeResponse {
	if block == nil || block.Stopped {
		return nil
	}
	responses := s.startBlock(block, estimatedInputTokens)
	if !block.Started {
		return responses
	}
	value := block.Value.String()
	if block.SentBytes >= len(value) {
		return responses
	}
	delta := value[block.SentBytes:]
	block.SentBytes = len(value)
	s.usageText.WriteString(delta)
	index := block.Index
	media := &dto.ClaudeMediaMessage{}
	switch block.Kind {
	case "text":
		media.Type = "text_delta"
		media.Text = &delta
	case "thinking":
		media.Type = "thinking_delta"
		media.Thinking = &delta
	case "tool_use":
		if block.Custom {
			quoted, _ := kitutil.Marshal(delta)
			delta = string(quoted[1 : len(quoted)-1])
		}
		return append(responses, claudeToolInputDelta(index, delta))
	}
	responses = append(responses, &dto.ClaudeResponse{Type: "content_block_delta", Index: &index, Delta: media})
	return responses
}

func claudeToolInputDelta(index int, delta string) *dto.ClaudeResponse {
	return &dto.ClaudeResponse{Type: "content_block_delta", Index: &index, Delta: &dto.ClaudeMediaMessage{Type: "input_json_delta", PartialJson: &delta}}
}

func (s *ResponsesToClaudeStreamState) stopBlock(block *responsesClaudeStreamBlock, estimatedInputTokens int) []*dto.ClaudeResponse {
	if block == nil || block.Stopped || !block.Started {
		return nil
	}
	responses := s.flushBlock(block, estimatedInputTokens)
	block.Stopped = true
	index := block.Index
	if block.Custom {
		responses = append(responses, claudeToolInputDelta(index, `"}`))
	}
	return append(responses, &dto.ClaudeResponse{Type: "content_block_stop", Index: &index})
}

func (s *ResponsesToClaudeStreamState) applyOutputItem(event *dto.ResponsesStreamResponse, estimatedInputTokens int, stop bool) []*dto.ClaudeResponse {
	out := event.Item
	if out == nil {
		return nil
	}
	var responses []*dto.ClaudeResponse
	switch {
	case isResponsesToolOutputType(out.Type):
		item := s.items.ensureItem(event, "tool_use")
		block := s.ensureBlock(item, "tool_use", 0)
		block.ItemID = item.ID
		if id := strings.TrimSpace(out.CallId); id != "" {
			block.CallID = id
		}
		if name := strings.TrimSpace(out.Name); name != "" {
			block.Name = name
		}
		block.Custom = out.Type == responsesOutputTypeCustomToolCall
		input := responsesToolInput(out)
		responses = s.updateTool(block, input, true, estimatedInputTokens)
		if stop && input != "" {
			responses = append(responses, s.stopBlock(block, estimatedInputTokens)...)
		}
	case isResponsesTextOutput(out):
		item := s.items.ensureItem(event, out.Type)
		hasReasoning := false
		for i, part := range responsesStreamOutputParts(out, &item.reasoningSource) {
			responses = append(responses, s.updateText(item, i, part.Text, true, estimatedInputTokens)...)
			if out.Type == responsesOutputTypeReasoning {
				hasReasoning = hasReasoning || part.Text != ""
				continue
			}
			if len(part.Annotations) > 0 {
				block := s.ensureBlock(item, "text", i)
				responses = append(responses, s.appendAnnotations(block, part.Annotations, estimatedInputTokens, true)...)
			}
			if stop && (part.Text != "" || len(part.Annotations) > 0) {
				responses = append(responses, s.stopBlock(s.itemBlocks[item][i], estimatedInputTokens)...)
			}
		}
		if stop && hasReasoning {
			responses = append(responses, s.stopBlock(s.itemBlocks[item][0], estimatedInputTokens)...)
		}
	}
	return responses
}

func (s *ResponsesToClaudeStreamState) appendAnnotations(block *responsesClaudeStreamBlock, annotations []any, estimatedInputTokens int, snapshot bool) []*dto.ClaudeResponse {
	if block == nil || block.Kind != "text" || block.Stopped || len(annotations) == 0 {
		return nil
	}
	remaining := annotations
	if snapshot {
		if len(annotations) <= block.AnnotationCount {
			return nil
		}
		remaining = annotations[block.AnnotationCount:]
		block.AnnotationCount = len(annotations)
	} else {
		block.AnnotationCount += len(annotations)
	}
	citations := responsesAnnotationsToClaude(remaining, block.Value.String())
	if len(citations) == 0 {
		return nil
	}
	responses := s.startBlock(block, estimatedInputTokens)
	index := block.Index
	for _, citation := range citations {
		responses = append(responses, &dto.ClaudeResponse{
			Type:  "content_block_delta",
			Index: &index,
			Delta: &dto.ClaudeMediaMessage{Type: "citations_delta", Citation: citation},
		})
	}
	return responses
}

func (s *ResponsesToClaudeStreamState) finish(response *dto.OpenAIResponsesResponse, estimatedInputTokens int) []*dto.ClaudeResponse {
	responses := make([]*dto.ClaudeResponse, 0)
	_, incomplete := ResponsesFinishReasonFromStatus(response)
	if response != nil {
		for outputIndex := range response.Output {
			event := &dto.ResponsesStreamResponse{OutputIndex: &outputIndex, Item: &response.Output[outputIndex]}
			if incomplete && isResponsesToolOutputType(event.Item.Type) {
				item := s.items.findItem(event, "tool_use")
				if block := s.itemBlocks[item][0]; block == nil || !block.Started {
					continue
				}
			}
			responses = append(responses, s.applyOutputItem(event, estimatedInputTokens, true)...)
		}
	}
	for _, block := range s.blocks {
		if block.Kind == "tool_use" && !block.Started && !incomplete {
			if block.CallID == "" {
				block.CallID = block.ItemID
			}
			responses = append(responses, s.flushBlock(block, estimatedInputTokens)...)
		}
		responses = append(responses, s.stopBlock(block, estimatedInputTokens)...)
	}
	responses = append(responses, s.ensureMessageStart(estimatedInputTokens)...)
	stopReason := responsesClaudeStopReason(response, s.sawToolCall)
	usage := sharedclaude.UsageFromOpenAI(s.Usage)
	responses = append(responses,
		&dto.ClaudeResponse{
			Type:  "message_delta",
			Usage: usage,
			Delta: &dto.ClaudeMediaMessage{StopReason: &stopReason},
		},
		&dto.ClaudeResponse{Type: "message_stop"},
	)
	s.done = true
	return responses
}
