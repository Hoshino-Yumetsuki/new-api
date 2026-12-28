package claudemessages

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/convmeta"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/internal/convdiag"
	relaymedia "github.com/QuantumNous/new-api/relaykit/relayconvert/internal/media"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/internal/oaicache"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/internal/toolconv"
	kitutil "github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/reasoning"
	"github.com/QuantumNous/new-api/relaykit/types"
)

func ClaudeMessagesRequestToOpenAIResponses(ctx context.Context, claudeRequest dto.ClaudeRequest, info convmeta.Meta) (*dto.OpenAIResponsesRequest, error) {
	if strings.TrimSpace(claudeRequest.Model) == "" {
		return nil, errors.New("model is required")
	}

	options := convmeta.OptionsOf(info)
	breakpoints := openAIBreakpoints(info, types.RelayFormatOpenAIResponses)
	instructions, err := claudeSystemToResponsesInstructions(&claudeRequest, breakpoints)
	if err != nil {
		return nil, err
	}
	var prefix oaicache.Prefix
	input, err := claudeMessagesToResponsesInput(ctx, claudeRequest.Messages, options.EffectiveToolLossPolicy(), breakpoints, &prefix)
	if err != nil {
		return nil, err
	}
	if err := prefix.Check(ctx, info, types.RelayFormatClaude, types.RelayFormatOpenAIResponses); err != nil {
		return nil, err
	}
	text, err := claudeOutputFormatToResponsesText(claudeRequest.OutputConfig, claudeRequest.OutputFormat)
	if err != nil {
		return nil, err
	}
	tools, err := claudeToolsToResponsesTools(claudeRequest.Tools)
	if err != nil {
		return nil, err
	}
	toolChoice, parallelToolCalls, err := claudeToolChoiceToResponses(claudeRequest.ToolChoice)
	if err != nil {
		return nil, err
	}

	serviceTier := claudeRequest.ServiceTier
	if serviceTier == "standard_only" {
		serviceTier = "default"
	}

	// Claude context_management is an object containing protocol-specific edit
	// strategies. Responses expects an array of compaction entries, so copying
	// the raw Claude value would produce an invalid upstream request.
	responsesRequest := &dto.OpenAIResponsesRequest{
		Model:                claudeRequest.Model,
		Input:                input,
		Instructions:         instructions,
		Metadata:             claudeRequest.Metadata,
		PromptCacheRetention: claudeRequest.PromptCacheRetention,
		PromptCacheOptions:   claudeRequest.PromptCacheOptions,
		ServiceTier:          serviceTier,
		Stream:               claudeRequest.Stream,
		Temperature:          claudeRequest.Temperature,
		Text:                 text,
		Tools:                tools,
		ToolChoice:           toolChoice,
		ParallelToolCalls:    parallelToolCalls,
		ChatTemplateKwargs:   claudeRequest.ChatTemplateKwargs,
		TopP:                 claudeRequest.TopP,
	}
	if key := claudePromptCacheKey(&claudeRequest, options.Claude.SessionID); key != "" {
		responsesRequest.PromptCacheKey, err = kitutil.Marshal(key)
		if err != nil {
			return nil, fmt.Errorf("marshal prompt_cache_key: %w", err)
		}
	}
	if info != nil && !options.OpenRouterDialect {
		// A cascaded relay can recover an identity alias. Do not append it to
		// an unrelated mapped model (such as claude-*-thinking → gpt-5.2).
		const suffix = "-thinking"
		origin, ok := strings.CutSuffix(info.GetOriginModelName(), suffix)
		if ok && responsesRequest.Model == origin {
			responsesRequest.Model += suffix
		}
	}
	if claudeRequest.MaxTokens != nil {
		maxOutputTokens := *claudeRequest.MaxTokens
		responsesRequest.MaxOutputTokens = &maxOutputTokens
	} else if claudeRequest.MaxTokensToSample != nil {
		maxOutputTokens := *claudeRequest.MaxTokensToSample
		responsesRequest.MaxOutputTokens = &maxOutputTokens
	}

	reasoningIntent, effectiveEffort, err := claudeRequestReasoningIntent(ctx, &claudeRequest, info)
	if err != nil {
		return nil, reasoning.AsClientError(err)
	}
	if err := reasoning.ApplyToOpenAIResponses(responsesRequest, reasoningIntent); err != nil {
		return nil, reasoning.AsClientError(err)
	}
	if effectiveEffort == reasoning.EffortNone && responsesRequest.Reasoning != nil {
		// A model that cannot turn reasoning off may coerce none to a low
		// effort. Do not request visible thinking for a disabled source.
		responsesRequest.Reasoning.Summary = ""
	}
	if info != nil && effectiveEffort != "" {
		info.SetReasoningEffort(string(effectiveEffort))
	}

	return responsesRequest, nil
}

// Claude Code has used both a JSON-encoded user_id and a legacy
// user_…_account_…_session_… string. Neither the growing conversation nor
// per-turn request IDs belong in the cache routing key.
func claudePromptCacheKey(request *dto.ClaudeRequest, sessionID string) string {
	if request.PromptCacheKey != nil {
		return *request.PromptCacheKey
	}
	var metadata struct {
		Key       string `json:"prompt_cache_key"`
		SessionID string `json:"session_id"`
		UserID    string `json:"user_id"`
	}
	if len(request.Metadata) > 0 {
		_ = kitutil.Unmarshal(request.Metadata, &metadata)
	}
	if metadata.Key != "" {
		return metadata.Key
	}
	if metadata.SessionID != "" {
		return metadata.SessionID
	}
	user := strings.TrimSpace(metadata.UserID)
	if strings.HasPrefix(user, "{") {
		var identity struct {
			SessionID string `json:"session_id"`
		}
		if kitutil.UnmarshalJsonStr(user, &identity) == nil && identity.SessionID != "" {
			return identity.SessionID
		}
	} else if _, id, ok := strings.Cut(user, "_session_"); ok && id != "" {
		return id
	}
	if sessionID != "" || user == "" {
		return sessionID
	}
	// Plain user IDs can contain personal data and exceed the key size limit.
	digest := sha256.Sum256([]byte(user))
	return hex.EncodeToString(digest[:])
}

func claudeRequestReasoningIntent(ctx context.Context, claudeRequest *dto.ClaudeRequest, info convmeta.Meta) (reasoning.Intent, reasoning.Effort, error) {
	reasoningIntent, diagnostics, err := reasoning.FromClaude(claudeRequest)
	if err != nil {
		return reasoning.Intent{}, "", err
	}
	convdiag.Add(ctx, diagnostics...)
	sourceModel := claudeRequest.Model
	if info != nil && info.GetOriginModelName() != "" {
		sourceModel = info.GetOriginModelName()
	}
	if suffix := reasoning.IntentFromState(convmeta.ReasoningStateOf(info)); !suffix.IsEmpty() {
		reasoningIntent, diagnostics, err = reasoning.MergeExplicitAndSuffix(reasoningIntent, suffix, sourceModel)
		if err != nil {
			return reasoning.Intent{}, "", err
		}
		convdiag.Add(ctx, diagnostics...)
	}
	reasoningIntent = reasoning.ResolveClaudeDefault(sourceModel, reasoningIntent)
	return reasoningIntent, reasoning.EffectiveEffort(reasoningIntent), nil
}

func claudeSystemToResponsesInstructions(request *dto.ClaudeRequest, breakpoints breakpointTarget) (json.RawMessage, error) {
	if request == nil || request.System == nil {
		return nil, nil
	}
	if request.IsStringSystem() {
		return kitutil.Marshal(request.GetStringSystem())
	}

	var instructions strings.Builder
	systemBlocks, err := kitutil.Any2Type[[]dto.ClaudeMediaMessage](request.System)
	if err != nil {
		return nil, fmt.Errorf("invalid Claude system content: %w", err)
	}
	// Top-level instructions cannot carry a breakpoint. A developer
	// message keeps the exact boundary and the unmarked suffix together.
	if breakpoints.hasMarker(systemBlocks) {
		request.Messages = append([]dto.ClaudeMessage{{Role: "developer", Content: systemBlocks}}, request.Messages...)
		return nil, nil
	}
	for _, block := range systemBlocks {
		text := block.GetText()
		if text == "" || (block.Type != "text" && block.Type != "input_text" && block.Type != "") {
			continue
		}
		if n := instructions.Len(); n > 0 && instructions.String()[n-1] > ' ' && text[0] > ' ' {
			instructions.WriteByte('\n')
		}
		instructions.WriteString(text)
	}
	if instructions.Len() == 0 {
		return nil, nil
	}
	return kitutil.Marshal(instructions.String())
}

func claudeOutputFormatToResponsesText(config, legacyFormat json.RawMessage) (json.RawMessage, error) {
	format := kitutil.ObjectMember(config, "format")
	path := "output_config.format"
	if len(format) == 0 {
		format, path = legacyFormat, "output_format"
	}
	if len(format) == 0 || kitutil.GetJsonType(format) == "null" {
		return nil, nil
	}
	var requested struct {
		Type   string          `json:"type"`
		Schema json.RawMessage `json:"schema"`
	}
	if err := kitutil.UnmarshalNoCopy(format, &requested); err != nil {
		return nil, fmt.Errorf("invalid Claude %s: %w", path, err)
	}
	if requested.Type != "json_schema" || kitutil.GetJsonType(requested.Schema) != "object" {
		return nil, fmt.Errorf("Claude %s requires type json_schema and a schema object", path)
	}
	// Claude distinguishes omission from null. Don't make optional fields
	// required or nullable just to satisfy Responses strict mode.
	strict := supportsStrictResponsesSchema(ojson.ParseBytes(requested.Schema), 0)
	return kitutil.Marshal(map[string]any{"format": map[string]any{
		"type": "json_schema", "name": "response", "schema": requested.Schema, "strict": strict,
	}})
}

func supportsStrictResponsesSchema(schema ojson.Result, depth int) bool {
	// Responses accepts at most ten levels of nesting.
	if !schema.IsObject() || depth > 10 {
		return false
	}
	var typ, properties, required ojson.Result
	closed := false
	for key, value := range schema.All() {
		switch key.Str {
		case "type":
			typ = value
		case "properties":
			properties = value
		case "required":
			required = value
		case "additionalProperties":
			closed = value.Type == ojson.False
		case "items":
			if !supportsStrictResponsesSchema(value, depth+1) {
				return false
			}
		case "$defs", "definitions", "anyOf":
			if key.Str == "anyOf" && depth == 0 {
				return false
			}
			// Visit definitions once rather than following potentially cyclic $refs.
			for child := range value.Values() {
				if !supportsStrictResponsesSchema(child, depth+1) {
					return false
				}
			}
		case "allOf", "oneOf", "not", "if", "then", "else", "dependentRequired", "dependentSchemas":
			return false
		}
	}
	if depth == 0 && typ.Str != "object" {
		return false
	}
	if !properties.Exists() {
		for kind := range typ.Values() {
			if kind.Str == "object" {
				return false
			}
		}
		return true
	}
	if !closed || !properties.IsObject() || (required.Exists() && !required.IsArray()) {
		return false
	}
	names := make(map[string]bool)
	for name := range required.Values() {
		if name.Type != ojson.String || names[name.Str] {
			return false
		}
		names[name.Str] = true
	}
	for name, field := range properties.All() {
		if !names[name.Str] || !supportsStrictResponsesSchema(field, depth+1) {
			return false
		}
		delete(names, name.Str)
	}
	return len(names) == 0
}

// Keep tool arguments raw so rendering Responses' argument string does not
// round numbers or reorder keys in a block that still has its original JSON.
type claudeResponsesBlock struct {
	Type         string                 `json:"type"`
	Text         string                 `json:"text"`
	Source       *claudeResponsesSource `json:"source"`
	ID           string                 `json:"id"`
	Name         string                 `json:"name"`
	Input        json.RawMessage        `json:"input"`
	ToolUseID    string                 `json:"tool_use_id"`
	Content      json.RawMessage        `json:"content"`
	IsError      bool                   `json:"is_error"`
	CacheControl json.RawMessage        `json:"cache_control"`
}

type claudeResponsesSource struct {
	Type      string          `json:"type"`
	MediaType string          `json:"media_type"`
	Data      string          `json:"data"`
	URL       string          `json:"url"`
	Content   json.RawMessage `json:"content"`
}

func claudeMessagesToResponsesInput(ctx context.Context, messages []dto.ClaudeMessage, policy types.ConversionLossPolicy, breakpoints breakpointTarget, prefix *oaicache.Prefix) (json.RawMessage, error) {
	input := make([]map[string]any, 0, len(messages))
	var hosted map[[2]int]map[string]any
	for messageIndex, message := range messages {
		role := strings.TrimSpace(message.Role)
		switch role {
		case "user", "assistant", "system", "developer":
		default:
			return nil, fmt.Errorf("messages[%d].role: unsupported Claude role %q", messageIndex, role)
		}
		if message.IsStringContent() {
			text := message.GetStringContent()
			if role != "system" || text != "" {
				input = append(input, map[string]any{"role": role, "content": text})
			}
			continue
		}

		var blocks []claudeResponsesBlock
		var err error
		if raw, ok := message.Content.(json.RawMessage); ok {
			err = kitutil.Unmarshal(raw, &blocks)
		} else {
			blocks, err = kitutil.Any2Type[[]claudeResponsesBlock](message.Content)
		}
		if err != nil {
			return nil, fmt.Errorf("messages[%d].content: %w", messageIndex, err)
		}
		var contentParts []map[string]any
		flushContent := func() {
			if len(contentParts) > 0 {
				input = append(input, map[string]any{"role": role, "content": contentParts})
				contentParts = nil
			}
		}
		for blockIndex, block := range blocks {
			if block.Type == "" && role == "developer" {
				block.Type = "text"
			}
			mark := breakpoints.marker(dto.ClaudeMediaMessage{Type: block.Type, Text: &block.Text, CacheControl: block.CacheControl})
			switch block.Type {
			case "text", "input_text":
				if role == "assistant" {
					part := map[string]any{"type": "output_text", "text": block.Text, "annotations": []any{}}
					breakpoints.markResponsesPart(prefix, part, role, prefix.Keep(mark))
					contentParts = append(contentParts, part)
				} else if role != "system" || block.Text != "" {
					part := responsesInputText(block.Text)
					breakpoints.markResponsesPart(prefix, part, role, prefix.Keep(mark))
					contentParts = append(contentParts, part)
				}
			case "thinking", "redacted_thinking":
				// Claude signatures and redacted payloads cannot resume OpenAI reasoning.
				prefix.OmitContent(nil)
			case "tool_use":
				flushContent()
				arguments := "{}"
				switch kitutil.GetJsonType(block.Input) {
				case "object":
					arguments = string(block.Input)
				case "unknown", "null":
				default:
					return nil, fmt.Errorf("messages[%d].content[%d].input: expected an object", messageIndex, blockIndex)
				}
				input = append(input, map[string]any{
					"type": "function_call", "call_id": block.ID, "name": block.Name, "arguments": arguments,
				})
			case "tool_result":
				flushContent()
				path := fmt.Sprintf("messages[%d].content[%d].content", messageIndex, blockIndex)
				output, err := claudeToolResultToResponsesOutput(ctx, path, block.Content, block.IsError, breakpoints, prefix)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", path, err)
				}
				result := dto.ClaudeMediaMessage{Type: block.Type, Content: output, CacheControl: block.CacheControl}
				if marker := breakpoints.toolResultMarker(result, prefix); len(marker) > 0 {
					var last map[string]any
					switch v := output.(type) {
					case string:
						last = map[string]any{"type": "input_text", "text": v}
						output = []map[string]any{last}
					case []map[string]any:
						if len(v) > 0 {
							last = v[len(v)-1]
						}
					}
					breakpoints.markResponsesPart(prefix, last, "tool", marker)
				}
				input = append(input, map[string]any{
					"type": "function_call_output", "call_id": block.ToolUseID, "output": output,
				})
			default:
				if block.Type == "server_tool_use" || block.Type == "mcp_tool_use" || strings.HasSuffix(block.Type, "_tool_result") {
					if hosted == nil {
						var diagnostics []types.ConversionDiagnostic
						hosted, diagnostics, err = toolconv.ClaudeHostedResponsesInput(messages, policy)
						if err != nil {
							return nil, err
						}
						convdiag.Add(ctx, diagnostics...)
					}
					if item := hosted[[2]int{messageIndex, blockIndex}]; item != nil {
						flushContent()
						input = append(input, item)
					} else {
						prefix.OmitContent(nil)
					}
					continue
				}
				partStart := len(contentParts)
				if role == "user" || role == "assistant" {
					contentParts, err = appendClaudeResponsesMedia(contentParts, block, prefix)
					if err != nil {
						return nil, fmt.Errorf("messages[%d].content[%d].source: %w", messageIndex, blockIndex, err)
					}
				}
				if len(contentParts) == partStart {
					unsupportedClaudeResponsesBlock(ctx, fmt.Sprintf("messages[%d].content[%d]", messageIndex, blockIndex), block.Type)
					prefix.OmitContent(mark)
				} else {
					breakpoints.markResponsesPart(prefix, contentParts[len(contentParts)-1], role, prefix.Keep(mark))
				}
			}
		}
		flushContent()
	}
	return kitutil.Marshal(input)
}

func claudeToolResultToResponsesOutput(ctx context.Context, path string, content json.RawMessage, isError bool, breakpoints breakpointTarget, prefix *oaicache.Prefix) (any, error) {
	// Responses function_call_output has no is_error flag. Carry it in the
	// output itself instead of sending a non-standard field or status.
	const errorLabel = "Tool execution failed."
	switch kitutil.GetJsonType(content) {
	case "unknown", "null":
		if isError {
			return errorLabel, nil
		}
		return "", nil
	case "string":
		var text string
		if err := kitutil.Unmarshal(content, &text); err != nil {
			return nil, err
		}
		if isError {
			if text == "" {
				return errorLabel, nil
			}
			return errorLabel + "\n" + text, nil
		}
		return text, nil
	case "array":
		var blocks []json.RawMessage
		if err := kitutil.Unmarshal(content, &blocks); err != nil {
			return nil, err
		}
		var parts []map[string]any
		if isError {
			parts = append(parts, responsesInputText(errorLabel))
		}
		for index, raw := range blocks {
			var block claudeResponsesBlock
			if err := kitutil.Unmarshal(raw, &block); err != nil {
				return nil, fmt.Errorf("block %d: %w", index, err)
			}
			mark := breakpoints.marker(dto.ClaudeMediaMessage{Type: block.Type, Text: &block.Text, CacheControl: block.CacheControl})
			partStart := len(parts)
			switch block.Type {
			case "text", "input_text":
				parts = append(parts, responsesInputText(block.Text))
			case "image", "document":
				var err error
				parts, err = appendClaudeResponsesMedia(parts, block, prefix)
				if err != nil {
					return nil, fmt.Errorf("block %d source: %w", index, err)
				}
				if len(parts) == partStart {
					unsupportedClaudeResponsesBlock(ctx, fmt.Sprintf("%s[%d]", path, index), block.Type)
				}
			default:
				// A tool's data can still be useful as text even if its block type
				// (for example, search_result) has no native Responses equivalent.
				parts = append(parts, responsesInputText(string(raw)))
			}
			if len(parts) == partStart {
				prefix.OmitContent(mark)
			} else {
				breakpoints.markResponsesPart(prefix, parts[len(parts)-1], "tool", prefix.Keep(mark))
			}
		}
		if len(parts) == 0 {
			return "", nil
		}
		return parts, nil
	default:
		return nil, errors.New("expected a string or array of content blocks")
	}
}

func claudeToolsToResponsesTools(value any) (json.RawMessage, error) {
	if value == nil {
		return nil, nil
	}
	tools, err := kitutil.Any2Type[[]dto.Tool](value)
	if err != nil {
		return nil, fmt.Errorf("invalid Claude tools: %w", err)
	}
	converted := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		function := map[string]any{"type": "function", "name": tool.Name, "description": tool.Description, "parameters": tool.InputSchema}
		if tool.Strict != nil {
			function["strict"] = *tool.Strict
		}
		converted = append(converted, function)
	}
	return kitutil.Marshal(converted)
}

func claudeToolChoiceToResponses(value any) (toolChoice, parallelToolCalls json.RawMessage, err error) {
	if value == nil {
		return nil, nil, nil
	}
	choice, err := kitutil.Any2Type[dto.ClaudeToolChoice](value)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid Claude tool_choice: %w", err)
	}
	var converted any
	switch choice.Type {
	case "", "auto":
		converted = "auto"
	case "any":
		converted = "required"
	case "none":
		converted = "none"
	case "tool":
		converted = map[string]any{"type": "function", "name": choice.Name}
	default:
		return nil, nil, fmt.Errorf("unsupported Claude tool_choice type %q", choice.Type)
	}
	toolChoice, err = kitutil.Marshal(converted)
	if err == nil && choice.DisableParallelToolUse && choice.Type != "none" {
		parallelToolCalls = json.RawMessage("false")
	}
	return toolChoice, parallelToolCalls, err
}

func responsesInputText(text string) map[string]any {
	return map[string]any{"type": "input_text", "text": text}
}

func appendClaudeResponsesMedia(parts []map[string]any, block claudeResponsesBlock, prefix *oaicache.Prefix) ([]map[string]any, error) {
	source := block.Source
	if source == nil {
		return parts, nil
	}
	switch block.Type {
	case "image":
		parts = appendClaudeResponsesImage(parts, source)
	case "document":
		switch source.Type {
		case "text":
			parts = append(parts, responsesInputText(source.Data))
		case "url":
			if source.URL != "" {
				parts = append(parts, map[string]any{"type": "input_file", "file_url": source.URL})
			}
		case "base64":
			if source.MediaType == "application/pdf" && source.Data != "" {
				parts = append(parts, map[string]any{"type": "input_file", "file_data": source.dataURL(), "filename": "document.pdf"})
			}
		case "content":
			if kitutil.GetJsonType(source.Content) == "string" {
				var text string
				if err := kitutil.Unmarshal(source.Content, &text); err != nil {
					return nil, err
				}
				return append(parts, responsesInputText(text)), nil
			}
			var children []claudeResponsesBlock
			if err := kitutil.Unmarshal(source.Content, &children); err != nil {
				return nil, err
			}
			for _, child := range children {
				start := len(parts)
				switch child.Type {
				case "text", "input_text":
					parts = append(parts, responsesInputText(child.Text))
				case "image":
					parts = appendClaudeResponsesImage(parts, child.Source)
				}
				if len(parts) == start {
					prefix.OmitContent(nil)
				}
			}
		}
	}
	return parts, nil
}

func appendClaudeResponsesImage(parts []map[string]any, source *claudeResponsesSource) []map[string]any {
	if source == nil {
		return parts
	}
	var url string
	switch source.Type {
	case "url":
		url = source.URL
	case "base64":
		url = source.dataURL()
	}
	if url == "" {
		return parts
	}
	return append(parts, map[string]any{
		"type": "input_image", "image_url": url, "detail": relaymedia.DefaultResponsesImageDetail,
	})
}

func (source *claudeResponsesSource) dataURL() string {
	if strings.HasPrefix(source.Data, "data:") {
		return source.Data
	}
	if source.Data == "" || source.MediaType == "" {
		return ""
	}
	return "data:" + source.MediaType + ";base64," + source.Data
}

func unsupportedClaudeResponsesBlock(ctx context.Context, path, blockType string) {
	convdiag.Add(ctx, types.ConversionDiagnostic{
		Code: "unsupported_content_block", Path: path,
		Message:  fmt.Sprintf("Claude %q content has no equivalent in this Responses message and was omitted", blockType),
		Severity: types.ConversionDiagnosticError,
	})
}
