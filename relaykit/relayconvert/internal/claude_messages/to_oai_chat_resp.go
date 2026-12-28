package claudemessages

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/reasonmap"
	sharedclaude "github.com/QuantumNous/new-api/relaykit/relayconvert/internal/shared/claude"
	sharedopenai "github.com/QuantumNous/new-api/relaykit/relayconvert/internal/shared/openai"
	kitutil "github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
)

type ClaudeResponseInfo struct {
	ResponseId   string
	Created      int64
	Model        string
	ResponseText strings.Builder
	// ToolUseCount counts streamed tool_use blocks for the output-token fallback.
	ToolUseCount int
	Usage        *dto.Usage
	Done         bool
	// A received usage object may legitimately contain only zero counts.
	UsageReceived bool

	// Only snapshots synthesized from partial display usage may be refreshed by
	// later display deltas. Serialized BillingUsage always remains authoritative.
	billingUsageSynthesized bool
}

func StopReasonClaudeToOpenAI(reason string) string {
	return reasonmap.ClaudeStopReasonToOpenAIFinishReason(reason)
}

func StreamResponseClaude2OpenAI(claudeResponse *dto.ClaudeResponse) *dto.ChatCompletionsStreamResponse {
	response := dto.ChatCompletionsStreamResponse{Object: "chat.completion.chunk", Model: claudeResponse.Model}
	var choice dto.ChatCompletionsStreamResponseChoice
	switch claudeResponse.Type {
	case "message_start":
		if claudeResponse.Message != nil {
			response.Id = claudeResponse.Message.Id
			response.Model = claudeResponse.Message.Model
		}
		choice.Delta.SetContentString("")
		choice.Delta.Role = "assistant"
	case "content_block_start":
		block := claudeResponse.ContentBlock
		if block == nil {
			return nil
		}
		switch block.Type {
		case "text":
			choice.Delta.Content = block.Text
			annotations, err := claudeCitationsToChat(block.Citations, block.GetText(), 0)
			if err == nil {
				choice.Delta.Annotations, _ = marshalChatAnnotations(annotations)
			}
		case "thinking":
			choice.Delta.ReasoningContent = block.Thinking
		case "tool_use":
			return chatToolChunk(claudeResponse.Model, claudeResponse.GetIndex(), block.Id, block.Name, initialToolArguments(block.Input))
		}
	case "content_block_delta":
		delta := claudeResponse.Delta
		if delta == nil {
			return nil
		}
		choice.Delta.Content = delta.Text
		switch delta.Type {
		case "input_json_delta":
			if delta.PartialJson == nil || *delta.PartialJson == "" {
				return nil
			}
			return chatToolChunk(claudeResponse.Model, claudeResponse.GetIndex(), "", "", *delta.PartialJson)
		case "signature_delta":
			return nil
		case "thinking_delta":
			choice.Delta.ReasoningContent = delta.Thinking
		case "citations_delta":
			if len(delta.Citation) > 0 {
				raw, _ := kitutil.Marshal([]json.RawMessage{delta.Citation})
				annotations, err := claudeCitationsToChat(raw, "", 0)
				if err == nil {
					choice.Delta.Annotations, _ = marshalChatAnnotations(annotations)
				}
			}
		}
	case "message_delta":
		if claudeResponse.Delta != nil && claudeResponse.Delta.StopReason != nil {
			finishReason := StopReasonClaudeToOpenAI(*claudeResponse.Delta.StopReason)
			if finishReason != "" && finishReason != "null" {
				choice.FinishReason = &finishReason
			}
		}
	}
	if choice.Delta.Role == "" && choice.Delta.GetContentString() == "" && choice.Delta.GetReasoningContent() == "" &&
		len(choice.Delta.Annotations) == 0 && choice.FinishReason == nil {
		return nil
	}
	response.Choices = []dto.ChatCompletionsStreamResponseChoice{choice}
	return &response
}

func chatToolChunk(model string, index int, id, name, arguments string) *dto.ChatCompletionsStreamResponse {
	return &dto.ChatCompletionsStreamResponse{
		Object: "chat.completion.chunk",
		Model:  model,
		Choices: []dto.ChatCompletionsStreamResponseChoice{{Delta: dto.ChatCompletionsStreamResponseChoiceDelta{
			ToolCalls: []dto.ToolCallResponse{{
				Index: &index,
				ID:    id,
				Type:  "function",
				Function: dto.FunctionResponse{
					Name:      name,
					Arguments: arguments,
				},
			}},
		}}},
	}
}

func initialToolArguments(input any) string {
	if input == nil {
		return ""
	}
	// Anthropic's empty object is the placeholder for subsequent JSON deltas.
	if object, ok := input.(map[string]any); ok && len(object) == 0 {
		return ""
	}
	encoded, err := kitutil.Marshal(input)
	arguments := string(encoded)
	if err != nil || arguments == "{}" || arguments == "null" {
		return ""
	}
	return arguments
}

type claudeToolBlock struct {
	index     int
	id, name  string
	arguments strings.Builder
}

// ClaudeToChatStreamState translates Anthropic content block indexes into the
// independent, dense index space used by Chat Completions tool_calls. Text and
// thinking blocks therefore do not create holes in the downstream tool array.
type ClaudeToChatStreamState struct {
	openTools           map[int]*claudeToolBlock
	hostedContentBlocks map[int]struct{}
	toolBytes           int
	nextToolIndex       int
	invalidTool         bool
	hasOutput           bool
	finished            bool
}

func (s *ClaudeToChatStreamState) HasOutput() bool {
	return s.hasOutput
}

func NewClaudeToChatStreamState() *ClaudeToChatStreamState {
	return &ClaudeToChatStreamState{}
}

func (s *ClaudeToChatStreamState) ConvertChunk(claudeResponse *dto.ClaudeResponse) (*dto.ChatCompletionsStreamResponse, error) {
	if s == nil {
		return nil, fmt.Errorf("Claude-to-Chat stream state is required")
	}
	if claudeResponse == nil {
		return nil, nil
	}
	if s.finished {
		// A nil error lets the host account for the upstream block's usage.
		if claudeResponse.Type == "content_block_start" || claudeResponse.Type == "content_block_delta" {
			return nil, fmt.Errorf("Claude content block received after message completion")
		}
		return nil, nil
	}

	converted := *claudeResponse
	switch converted.Type {
	case "error":
		s.finished = true
		return nil, nil
	case "message_stop":
		// Explicit stop can stand in for a missing terminal delta, but EOF
		// and open or invalid tool blocks cannot confirm a tool invocation.
		s.finished = true
		if !s.hasOutput {
			return nil, nil
		}
		reason := "end_turn"
		if s.nextToolIndex > 0 {
			reason = "tool_use"
		}
		converted.Type = "message_delta"
		converted.Delta = &dto.ClaudeMediaMessage{StopReason: &reason}
	case "content_block_start":
		block := converted.ContentBlock
		if block == nil || block.Type == "" {
			break
		}
		if converted.Index == nil {
			return nil, fmt.Errorf("Claude content block stream start is missing index")
		}
		index := *converted.Index
		if isClaudeHostedToolStreamBlock(block.Type) {
			if s.hostedContentBlocks == nil {
				s.hostedContentBlocks = make(map[int]struct{})
			}
			s.hostedContentBlocks[index] = struct{}{}
			return nil, nil
		}
		if block.Type != "tool_use" {
			break
		}
		id, name := strings.TrimSpace(block.Id), strings.TrimSpace(block.Name)
		if tool := s.openTools[index]; tool != nil {
			s.invalidTool = s.invalidTool || tool.id != id || tool.name != name
			return nil, nil
		}
		args := initialToolArguments(block.Input)
		if len(args) > sharedopenai.MaxToolCallBufferBytes-s.toolBytes {
			return nil, fmt.Errorf("Claude tool call arguments exceed the buffer limit")
		}
		if s.openTools == nil {
			s.openTools = make(map[int]*claudeToolBlock)
		}
		tool := &claudeToolBlock{index: s.nextToolIndex, id: id, name: name}
		s.nextToolIndex++
		s.openTools[index] = tool
		s.invalidTool = s.invalidTool || id == "" || name == ""
		s.toolBytes += len(args)
		tool.arguments.WriteString(args)
		s.hasOutput = true
		return chatToolChunk(converted.Model, tool.index, block.Id, block.Name, args), nil
	case "content_block_delta":
		if converted.Delta == nil || converted.Delta.Type != "input_json_delta" {
			break
		}
		if converted.Index == nil {
			return nil, fmt.Errorf("Claude tool-use stream delta is missing content block index")
		}
		if converted.Delta.PartialJson == nil {
			return nil, fmt.Errorf("Claude tool-use stream delta is missing partial JSON")
		}
		index := *converted.Index
		tool := s.openTools[index]
		if tool == nil {
			if _, hosted := s.hostedContentBlocks[index]; hosted {
				return nil, nil
			}
			return nil, fmt.Errorf("Claude tool-use stream delta references unknown content block index %d", index)
		}
		args := *converted.Delta.PartialJson
		if args == "" {
			return nil, nil
		}
		if len(args) > sharedopenai.MaxToolCallBufferBytes-s.toolBytes {
			return nil, fmt.Errorf("Claude tool call arguments exceed the buffer limit")
		}
		s.toolBytes += len(args)
		tool.arguments.WriteString(args)
		return chatToolChunk(converted.Model, tool.index, "", "", args), nil
	case "content_block_stop":
		if converted.Index == nil {
			break
		}
		index := *converted.Index
		delete(s.hostedContentBlocks, index)
		if tool := s.openTools[index]; tool != nil {
			delete(s.openTools, index)
			s.toolBytes -= tool.arguments.Len()
			if tool.arguments.Len() == 0 {
				// Anthropic may omit JSON deltas for a parameterless call.
				return chatToolChunk(converted.Model, tool.index, "", "", "{}"), nil
			}
			s.invalidTool = s.invalidTool || !sharedopenai.IsToolArgumentObject(tool.arguments.String())
		}
	}

	chunk := StreamResponseClaude2OpenAI(&converted)
	if chunk == nil {
		return nil, nil
	}
	choice := chunk.Choices[0]
	if choice.FinishReason != nil {
		s.finished = true
		if *choice.FinishReason == "tool_calls" && (s.nextToolIndex == 0 || s.invalidTool || len(s.openTools) > 0) {
			return nil, nil
		}
	}
	s.hasOutput = s.hasOutput || choice.Delta.GetContentString() != "" || choice.Delta.GetReasoningContent() != "" || len(choice.Delta.Annotations) > 0
	return chunk, nil
}

func isClaudeHostedToolStreamBlock(blockType string) bool {
	switch blockType {
	case "server_tool_use", "mcp_tool_use", "web_search_tool_result", "mcp_tool_result", "code_execution_tool_result", "web_fetch_tool_result":
		return true
	default:
		return false
	}
}

func ResponseClaude2OpenAI(claudeResponse *dto.ClaudeResponse) *dto.OpenAITextResponse {
	choices := make([]dto.OpenAITextResponseChoice, 0)
	fullTextResponse := dto.OpenAITextResponse{
		Id:      fmt.Sprintf("chatcmpl-%s", kitutil.GetUUID()),
		Object:  "chat.completion",
		Created: kitutil.GetTimestamp(),
	}
	var responseText strings.Builder
	responseTextOffset := 0
	var thinking strings.Builder
	tools := make([]dto.ToolCallResponse, 0)
	annotations := make([]any, 0)

	fullTextResponse.Id = claudeResponse.Id
	for _, message := range claudeResponse.Content {
		switch message.Type {
		case "tool_use":
			args, _ := kitutil.Marshal(message.Input)
			tools = append(tools, dto.ToolCallResponse{
				ID:   message.Id,
				Type: "function",
				Function: dto.FunctionResponse{
					Name:      message.Name,
					Arguments: string(args),
				},
			})
		case "thinking":
			if message.Thinking != nil {
				thinking.WriteString(*message.Thinking)
			}
		case "text":
			text := message.GetText()
			offset := responseTextOffset
			responseText.WriteString(text)
			responseTextOffset += utf8.RuneCountInString(text)
			converted, err := claudeCitationsToChat(message.Citations, text, offset)
			if err == nil {
				annotations = append(annotations, converted...)
			}
		}
	}
	choice := dto.OpenAITextResponseChoice{
		Index: 0,
		Message: dto.Message{
			Role: "assistant",
		},
		FinishReason: StopReasonClaudeToOpenAI(claudeResponse.StopReason),
	}
	choice.SetStringContent(responseText.String())
	if encodedAnnotations, err := marshalChatAnnotations(annotations); err == nil && len(encodedAnnotations) > 0 {
		choice.Message.Annotations = encodedAnnotations
	}
	if thinking.Len() > 0 {
		choice.Message.ReasoningContent = kitutil.GetPointer(thinking.String())
	}
	if len(tools) > 0 {
		choice.Message.SetToolCalls(tools)
	}
	fullTextResponse.Model = claudeResponse.Model
	choices = append(choices, choice)
	fullTextResponse.Choices = choices
	return &fullTextResponse
}

func UsageFromClaudeAPIUsage(usage *dto.ClaudeUsage) *dto.Usage {
	if usage == nil {
		return &dto.Usage{}
	}
	semanticUsage := &dto.Usage{
		PromptTokens:     usage.InputTokens,
		CompletionTokens: usage.OutputTokens,
		UsageSemantic:    "anthropic",
		UsageSource:      "anthropic",
		BillingUsage:     dto.CloneBillingUsage(usage.BillingUsage),
	}
	if semanticUsage.BillingUsage == nil {
		semanticUsage.BillingUsage = dto.NewClaudeMessagesBillingUsage(usage)
	}
	semanticUsage.PromptTokensDetails.CachedTokens = usage.CacheReadInputTokens
	semanticUsage.PromptTokensDetails.CachedCreationTokens = usage.CacheCreationInputTokens
	semanticUsage.ClaudeCacheCreation5mTokens = usage.GetCacheCreation5mTokens()
	semanticUsage.ClaudeCacheCreation1hTokens = usage.GetCacheCreation1hTokens()
	semanticUsage.CompletionTokenDetails.ReasoningTokens = usage.GetThinkingTokens()
	return UsageFromClaudeUsage(semanticUsage)
}

func UsageFromClaudeUsage(usage *dto.Usage) *dto.Usage {
	mapped := buildOpenAIStyleUsageFromClaudeUsage(usage)
	return &mapped
}

func cacheCreationTokensForOpenAIUsage(usage *dto.Usage) int {
	if usage == nil {
		return 0
	}
	splitCacheCreationTokens := usage.ClaudeCacheCreation5mTokens + usage.ClaudeCacheCreation1hTokens
	if splitCacheCreationTokens == 0 {
		return usage.PromptTokensDetails.CachedCreationTokens
	}
	if usage.PromptTokensDetails.CachedCreationTokens > splitCacheCreationTokens {
		return usage.PromptTokensDetails.CachedCreationTokens
	}
	return splitCacheCreationTokens
}

func buildOpenAIStyleUsageFromClaudeUsage(usage *dto.Usage) dto.Usage {
	if usage == nil {
		return dto.Usage{}
	}
	clone := *usage
	clone.BillingUsage = dto.CloneBillingUsage(usage.BillingUsage)
	clone.ClaudeCacheCreation5mTokens, clone.ClaudeCacheCreation1hTokens = sharedclaude.NormalizeCacheCreationSplit(
		usage.PromptTokensDetails.CachedCreationTokens,
		usage.ClaudeCacheCreation5mTokens,
		usage.ClaudeCacheCreation1hTokens,
	)
	cacheCreationTokens := cacheCreationTokensForOpenAIUsage(usage)
	// Expose the standard OpenAI cache-write field alongside the legacy
	// cached_creation_tokens so OpenAI-format clients can bill cache writes.
	clone.PromptTokensDetails.CacheWriteTokens = cacheCreationTokens
	totalInputTokens := usage.PromptTokens + usage.PromptTokensDetails.CachedTokens + cacheCreationTokens
	clone.PromptTokens = totalInputTokens
	clone.InputTokens = totalInputTokens
	clone.TotalTokens = totalInputTokens + usage.CompletionTokens
	clone.UsageSemantic = "openai"
	clone.UsageSource = "anthropic"
	return clone
}

func BuildMessageDeltaPatchUsage(claudeResponse *dto.ClaudeResponse, claudeInfo *ClaudeResponseInfo) *dto.ClaudeUsage {
	usage := &dto.ClaudeUsage{}
	if claudeResponse != nil && claudeResponse.Usage != nil {
		*usage = *claudeResponse.Usage
	}

	if claudeInfo == nil || claudeInfo.Usage == nil {
		return usage
	}

	if usage.InputTokens == 0 && claudeInfo.Usage.PromptTokens > 0 {
		usage.InputTokens = claudeInfo.Usage.PromptTokens
	}
	if usage.CacheReadInputTokens == 0 && claudeInfo.Usage.PromptTokensDetails.CachedTokens > 0 {
		usage.CacheReadInputTokens = claudeInfo.Usage.PromptTokensDetails.CachedTokens
	}
	if usage.CacheCreationInputTokens == 0 && claudeInfo.Usage.PromptTokensDetails.CachedCreationTokens > 0 {
		usage.CacheCreationInputTokens = claudeInfo.Usage.PromptTokensDetails.CachedCreationTokens
	}
	cacheCreation5m := 0
	cacheCreation1h := 0
	if usage.CacheCreation != nil {
		cacheCreation5m = usage.CacheCreation.Ephemeral5mInputTokens
		cacheCreation1h = usage.CacheCreation.Ephemeral1hInputTokens
	} else {
		cacheCreation5m = claudeInfo.Usage.ClaudeCacheCreation5mTokens
		cacheCreation1h = claudeInfo.Usage.ClaudeCacheCreation1hTokens
	}
	cacheCreation5m, cacheCreation1h = sharedclaude.NormalizeCacheCreationSplit(
		usage.CacheCreationInputTokens,
		cacheCreation5m,
		cacheCreation1h,
	)
	if usage.CacheCreation == nil && (cacheCreation5m > 0 || cacheCreation1h > 0) {
		usage.CacheCreation = &dto.ClaudeCacheCreationUsage{}
	}
	if usage.CacheCreation != nil {
		usage.CacheCreation.Ephemeral5mInputTokens = cacheCreation5m
		usage.CacheCreation.Ephemeral1hInputTokens = cacheCreation1h
	}
	return usage
}

func claudeBillingUsageFromSemanticUsage(usage *dto.Usage) *dto.BillingUsage {
	if usage == nil {
		return nil
	}
	cacheCreation5m, cacheCreation1h := sharedclaude.NormalizeCacheCreationSplit(
		usage.PromptTokensDetails.CachedCreationTokens,
		usage.ClaudeCacheCreation5mTokens,
		usage.ClaudeCacheCreation1hTokens,
	)
	claudeUsage := &dto.ClaudeUsage{
		InputTokens:              usage.PromptTokens,
		CacheCreationInputTokens: usage.PromptTokensDetails.CachedCreationTokens,
		CacheReadInputTokens:     usage.PromptTokensDetails.CachedTokens,
		OutputTokens:             usage.CompletionTokens,
	}
	if cacheCreation5m > 0 || cacheCreation1h > 0 {
		claudeUsage.CacheCreation = &dto.ClaudeCacheCreationUsage{
			Ephemeral5mInputTokens: cacheCreation5m,
			Ephemeral1hInputTokens: cacheCreation1h,
		}
	}
	return dto.NewClaudeMessagesBillingUsage(claudeUsage)
}

func updateClaudeStreamBillingUsage(claudeUsage *dto.ClaudeUsage, claudeInfo *ClaudeResponseInfo, terminal bool) {
	if claudeUsage == nil || claudeInfo == nil || claudeInfo.Usage == nil {
		return
	}
	if billingUsage := dto.CloneBillingUsage(claudeUsage.BillingUsage); billingUsage != nil {
		claudeInfo.Usage.BillingUsage = billingUsage
		if terminal || claudeUsage.OutputTokens > 0 {
			claudeInfo.billingUsageSynthesized = false
			return
		}
		claudeInfo.billingUsageSynthesized = true
		return
	}
	if claudeInfo.Usage.BillingUsage != nil && !claudeInfo.billingUsageSynthesized {
		return
	}
	claudeInfo.Usage.BillingUsage = claudeBillingUsageFromSemanticUsage(claudeInfo.Usage)
	claudeInfo.billingUsageSynthesized = claudeInfo.Usage.BillingUsage != nil
}

// FinalizeClaudeStreamBillingUsage refreshes only a locally synthesized
// snapshot after the host has applied its missing-usage fallback. A snapshot
// received on the wire remains authoritative and is never rewritten.
func FinalizeClaudeStreamBillingUsage(claudeInfo *ClaudeResponseInfo) {
	if claudeInfo == nil || claudeInfo.Usage == nil {
		return
	}
	if claudeInfo.Usage.BillingUsage != nil && !claudeInfo.billingUsageSynthesized {
		return
	}

	billingUsage := claudeBillingUsageFromSemanticUsage(claudeInfo.Usage)
	if billingUsage != nil && !claudeInfo.Done {
		billingUsage.Estimated = true
	}
	claudeInfo.Usage.BillingUsage = billingUsage
	claudeInfo.billingUsageSynthesized = billingUsage != nil
}

func PatchClaudeMessageDeltaUsageData(data string, usage *dto.ClaudeUsage) string {
	if data == "" || usage == nil {
		return data
	}

	data = setMessageDeltaUsageInt(data, "usage.input_tokens", usage.InputTokens)
	data = setMessageDeltaUsageInt(data, "usage.cache_read_input_tokens", usage.CacheReadInputTokens)
	data = setMessageDeltaUsageInt(data, "usage.cache_creation_input_tokens", usage.CacheCreationInputTokens)

	if usage.CacheCreation != nil {
		data = setMessageDeltaUsageInt(data, "usage.cache_creation.ephemeral_5m_input_tokens", usage.CacheCreation.Ephemeral5mInputTokens)
		data = setMessageDeltaUsageInt(data, "usage.cache_creation.ephemeral_1h_input_tokens", usage.CacheCreation.Ephemeral1hInputTokens)
	}

	return data
}

func setMessageDeltaUsageInt(data string, path string, localValue int) string {
	if localValue <= 0 {
		return data
	}

	upstreamValue := ojson.Get(data, path)
	if upstreamValue.Exists() && upstreamValue.Int() > 0 {
		return data
	}

	patchedData, err := ojson.Set(data, path, localValue)
	if err != nil {
		return data
	}
	return patchedData
}

func FormatClaudeResponseInfo(claudeResponse *dto.ClaudeResponse, oaiResponse *dto.ChatCompletionsStreamResponse, claudeInfo *ClaudeResponseInfo) bool {
	if claudeInfo == nil {
		return false
	}
	if claudeInfo.Usage == nil {
		claudeInfo.Usage = &dto.Usage{}
	}
	if claudeResponse.Type == "message_start" {
		if claudeResponse.Message != nil {
			claudeInfo.ResponseId = claudeResponse.Message.Id
			claudeInfo.Model = claudeResponse.Message.Model
		}

		if claudeResponse.Message != nil && claudeResponse.Message.Usage != nil {
			messageUsage := claudeResponse.Message.Usage
			claudeInfo.UsageReceived = true
			claudeInfo.Usage.PromptTokens = messageUsage.InputTokens
			claudeInfo.Usage.UsageSemantic = "anthropic"
			claudeInfo.Usage.PromptTokensDetails.CachedTokens = messageUsage.CacheReadInputTokens
			claudeInfo.Usage.PromptTokensDetails.CachedCreationTokens = messageUsage.CacheCreationInputTokens
			claudeInfo.Usage.ClaudeCacheCreation5mTokens = messageUsage.GetCacheCreation5mTokens()
			claudeInfo.Usage.ClaudeCacheCreation1hTokens = messageUsage.GetCacheCreation1hTokens()
			claudeInfo.Usage.CompletionTokens = messageUsage.OutputTokens
			claudeInfo.Usage.CompletionTokenDetails.ReasoningTokens = messageUsage.GetThinkingTokens()
			updateClaudeStreamBillingUsage(messageUsage, claudeInfo, false)
		}
	} else if claudeResponse.Type == "content_block_delta" {
		if claudeResponse.Delta != nil {
			if claudeResponse.Delta.Text != nil {
				claudeInfo.ResponseText.WriteString(*claudeResponse.Delta.Text)
			}
			if claudeResponse.Delta.Thinking != nil {
				claudeInfo.ResponseText.WriteString(*claudeResponse.Delta.Thinking)
			}
			if claudeResponse.Delta.PartialJson != nil {
				claudeInfo.ResponseText.WriteString(*claudeResponse.Delta.PartialJson)
			}
		}
	} else if claudeResponse.Type == "message_delta" {
		if claudeResponse.Usage != nil {
			claudeInfo.UsageReceived = true
			claudeInfo.Usage.UsageSemantic = "anthropic"
			if claudeResponse.Usage.InputTokens > 0 {
				claudeInfo.Usage.PromptTokens = claudeResponse.Usage.InputTokens
			}
			if claudeResponse.Usage.CacheReadInputTokens > 0 {
				claudeInfo.Usage.PromptTokensDetails.CachedTokens = claudeResponse.Usage.CacheReadInputTokens
			}
			if claudeResponse.Usage.CacheCreationInputTokens > 0 {
				claudeInfo.Usage.PromptTokensDetails.CachedCreationTokens = claudeResponse.Usage.CacheCreationInputTokens
			}
			if cacheCreation5m := claudeResponse.Usage.GetCacheCreation5mTokens(); cacheCreation5m > 0 {
				claudeInfo.Usage.ClaudeCacheCreation5mTokens = cacheCreation5m
			}
			if cacheCreation1h := claudeResponse.Usage.GetCacheCreation1hTokens(); cacheCreation1h > 0 {
				claudeInfo.Usage.ClaudeCacheCreation1hTokens = cacheCreation1h
			}
			if claudeResponse.Usage.HasOutputTokens() {
				claudeInfo.Usage.CompletionTokens = claudeResponse.Usage.OutputTokens
			}
			// Both counters are cumulative. Keep an omitted count, but reasoning
			// can never exceed the latest reported completion total.
			reasoning := claudeInfo.Usage.CompletionTokenDetails.ReasoningTokens
			if details := claudeResponse.Usage.OutputTokensDetails; details != nil {
				reasoning = details.ThinkingTokens
			}
			claudeInfo.Usage.CompletionTokenDetails.ReasoningTokens = min(max(reasoning, 0), max(claudeInfo.Usage.CompletionTokens, 0))
			claudeInfo.Usage.TotalTokens = claudeInfo.Usage.PromptTokens + claudeInfo.Usage.CompletionTokens
			updateClaudeStreamBillingUsage(claudeResponse.Usage, claudeInfo, true)
		}

		claudeInfo.Done = true
	} else if claudeResponse.Type == "content_block_start" {
		// Some providers send the first text on the start frame itself.
		if block := claudeResponse.ContentBlock; block != nil {
			switch block.Type {
			case "text":
				claudeInfo.ResponseText.WriteString(block.GetText())
			case "thinking":
				if block.Thinking != nil {
					claudeInfo.ResponseText.WriteString(*block.Thinking)
				}
			case "tool_use":
				claudeInfo.ResponseText.WriteString(block.Name)
				if oaiResponse != nil {
					for _, choice := range oaiResponse.Choices {
						for _, call := range choice.Delta.ToolCalls {
							claudeInfo.ResponseText.WriteString(call.Function.Arguments)
						}
					}
				}
				claudeInfo.ToolUseCount++
			}
		}
	} else if claudeResponse.Type != "content_block_stop" || oaiResponse == nil {
		return false
	}
	if oaiResponse != nil {
		oaiResponse.Id = claudeInfo.ResponseId
		oaiResponse.Created = claudeInfo.Created
		oaiResponse.Model = claudeInfo.Model
	}
	return true
}
