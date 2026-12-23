package oaichat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/internal/convdiag"
	relaymedia "github.com/QuantumNous/new-api/relaykit/relayconvert/internal/media"
	kitutil "github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/reasoning"
	"github.com/samber/lo"
)

func normalizeChatImageURLToString(v any) any {
	switch vv := v.(type) {
	case string:
		return vv
	case map[string]any:
		if url := kitutil.Interface2String(vv["url"]); url != "" {
			return url
		}
		return v
	case dto.MessageImageUrl:
		if vv.Url != "" {
			return vv.Url
		}
		return v
	case *dto.MessageImageUrl:
		if vv != nil && vv.Url != "" {
			return vv.Url
		}
		return v
	default:
		return v
	}
}

func convertChatResponseFormatToResponsesText(reqFormat *dto.ResponseFormat, verbosity json.RawMessage) json.RawMessage {
	text := make(map[string]any, 2)
	if kitutil.GetJsonType(verbosity) == "string" {
		text["verbosity"] = verbosity
	}
	if reqFormat != nil && strings.TrimSpace(reqFormat.Type) != "" {
		text["format"] = convertChatResponseFormat(reqFormat)
	}
	if len(text) == 0 {
		return nil
	}
	textRaw, _ := kitutil.Marshal(text)
	return textRaw
}

func convertChatResponseFormat(reqFormat *dto.ResponseFormat) map[string]any {
	format := map[string]any{
		"type": reqFormat.Type,
	}

	if reqFormat.Type == "json_schema" && len(reqFormat.JsonSchema) > 0 {
		// Members stay raw JSON: the model fills the schema properties in
		// their order, and a decoded map would sort them.
		var chatSchema map[string]json.RawMessage
		if err := kitutil.Unmarshal(reqFormat.JsonSchema, &chatSchema); err == nil {
			for key, value := range chatSchema {
				if key == "type" {
					continue
				}
				format[key] = value
			}

			var nested map[string]json.RawMessage
			if err := kitutil.Unmarshal(chatSchema["json_schema"], &nested); err == nil && nested != nil {
				for key, value := range nested {
					if _, exists := format[key]; !exists {
						format[key] = value
					}
				}
				delete(format, "json_schema")
			}
		} else {
			format["json_schema"] = reqFormat.JsonSchema
		}
	}

	return format
}

func ChatCompletionsRequestToResponsesRequest(ctx context.Context, req *dto.GeneralOpenAIRequest) (*dto.OpenAIResponsesRequest, error) {
	if req == nil {
		return nil, errors.New("request is nil")
	}
	if req.Model == "" {
		return nil, errors.New("model is required")
	}
	if lo.FromPtrOr(req.N, 1) > 1 {
		return nil, fmt.Errorf("n>1 is not supported in responses compatibility mode")
	}

	var instructionsParts []string
	leadingInstructions := true
	inputItems := make([]map[string]any, 0, len(req.Messages))
	var customCallIDs map[string]struct{}
	var legacyID, legacyName string
	var reservedIDs map[string]bool
	nextLegacyID := 0

	for _, msg := range req.Messages {
		role := strings.TrimSpace(msg.Role)
		if role == "" {
			continue
		}

		instructionRole := role == "system" || role == "developer"
		leadingInstructions = leadingInstructions && instructionRole
		if role == "tool" || role == "function" {
			callID := strings.TrimSpace(msg.ToolCallId)
			if role == "function" && callID == "" && legacyID != "" && (msg.Name == nil || *msg.Name == legacyName) {
				callID, legacyID = legacyID, ""
			}

			var output any
			if msg.Content == nil {
				output = ""
			} else if msg.IsStringContent() {
				output = msg.StringContent()
			} else if parts := chatToolOutputParts(&msg); len(parts) > 0 && callID != "" {
				output = parts
			} else {
				if b, err := kitutil.Marshal(msg.Content); err == nil {
					output = string(b)
				} else {
					output = fmt.Sprintf("%v", msg.Content)
				}
			}

			if callID == "" {
				inputItems = append(inputItems, map[string]any{
					"role":    "user",
					"content": fmt.Sprintf("[tool_output_missing_call_id] %v", output),
				})
				continue
			}

			outputType := "function_call_output"
			if _, ok := customCallIDs[callID]; ok {
				outputType = "custom_tool_call_output"
			}
			inputItems = append(inputItems, map[string]any{
				"type":    outputType,
				"call_id": callID,
				"output":  output,
			})
			continue
		}

		// Only lift leading instructions. Later updates must stay in history
		// so they do not retroactively apply to earlier turns.
		if leadingInstructions {
			if msg.Content == nil {
				continue
			}
			if msg.IsStringContent() {
				if s := strings.TrimSpace(msg.StringContent()); s != "" {
					instructionsParts = append(instructionsParts, s)
				}
				continue
			}
			parts := msg.ParseContent()
			var sb strings.Builder
			for _, part := range parts {
				if part.Type == dto.ContentTypeText && strings.TrimSpace(part.Text) != "" {
					if sb.Len() > 0 {
						sb.WriteString("\n")
					}
					sb.WriteString(part.Text)
				}
			}
			if s := strings.TrimSpace(sb.String()); s != "" {
				instructionsParts = append(instructionsParts, s)
			}
			continue
		}

		var content any
		if msg.Content == nil || msg.IsStringContent() {
			if text := msg.StringContent(); text != "" {
				content = text
			}
		} else {
			parts := msg.ParseContent()
			contentParts := make([]map[string]any, 0, len(parts))
			for _, part := range parts {
				switch part.Type {
				case dto.ContentTypeText:
					if role == "assistant" {
						contentParts = append(contentParts, map[string]any{"type": "output_text", "text": part.Text, "annotations": []any{}})
					} else {
						contentParts = append(contentParts, map[string]any{"type": "input_text", "text": part.Text})
					}
				case dto.ContentTypeImageURL, dto.ContentTypeFile:
					contentParts = append(contentParts, chatMediaToResponsesInput(part))
				case dto.ContentTypeInputAudio:
					contentParts = append(contentParts, map[string]any{
						"type":        "input_audio",
						"input_audio": part.InputAudio,
					})
				case dto.ContentTypeVideoUrl:
					contentParts = append(contentParts, map[string]any{
						"type":      "input_video",
						"video_url": part.VideoUrl,
					})
				default:
					contentParts = append(contentParts, map[string]any{
						"type": part.Type,
					})
				}
			}
			if len(contentParts) > 0 {
				content = contentParts
			}
		}
		if content != nil || role != "assistant" || (len(msg.ToolCalls) == 0 && msg.FunctionCall == nil) {
			if content == nil {
				content = ""
			}
			inputItems = append(inputItems, map[string]any{"role": role, "content": content})
		}

		if role == "assistant" {
			if fn := msg.FunctionCall; fn != nil && fn.Name != "" {
				// Legacy functions are serial and have no IDs. Allocate stable IDs
				// without colliding with modern calls anywhere in a mixed history.
				if reservedIDs == nil {
					reservedIDs = make(map[string]bool)
					for i := range req.Messages {
						for _, call := range req.Messages[i].ParseToolCalls() {
							reservedIDs[strings.TrimSpace(call.ID)] = true
						}
					}
				}
				for {
					nextLegacyID++
					legacyID = fmt.Sprintf("call_legacy_%d", nextLegacyID)
					if !reservedIDs[legacyID] {
						break
					}
				}
				legacyName = fn.Name
				inputItems = append(inputItems, map[string]any{
					"type": "function_call", "call_id": legacyID, "name": fn.Name, "arguments": fn.Arguments,
				})
			}
			for _, tc := range msg.ParseToolCalls() {
				callID := strings.TrimSpace(tc.ID)
				if callID == "" {
					continue
				}
				if tc.Type == "" || tc.Type == "function" {
					name := strings.TrimSpace(tc.Function.Name)
					if name == "" {
						continue
					}
					inputItems = append(inputItems, map[string]any{
						"type":      "function_call",
						"call_id":   callID,
						"name":      name,
						"arguments": tc.Function.Arguments,
					})
					continue
				}
				if tc.Type == dto.CustomType && len(tc.Custom) > 0 {
					var custom struct {
						Name  string `json:"name"`
						Input string `json:"input"`
					}
					if err := kitutil.Unmarshal(tc.Custom, &custom); err != nil {
						continue
					}
					name := strings.TrimSpace(custom.Name)
					if name == "" {
						continue
					}
					if customCallIDs == nil {
						customCallIDs = make(map[string]struct{})
					}
					customCallIDs[callID] = struct{}{}
					inputItems = append(inputItems, map[string]any{
						"type":    "custom_tool_call",
						"call_id": callID,
						"name":    name,
						"input":   custom.Input,
					})
				}
			}
		}
	}

	inputRaw, err := kitutil.Marshal(inputItems)
	if err != nil {
		return nil, err
	}

	var instructionsRaw json.RawMessage
	if len(instructionsParts) > 0 {
		instructions := strings.Join(instructionsParts, "\n\n")
		instructionsRaw, _ = kitutil.Marshal(instructions)
	}

	var toolsRaw json.RawMessage
	if req.Tools != nil {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, tool := range req.Tools {
			switch tool.Type {
			case "function", "":
				tools = append(tools, map[string]any{
					"type":        "function",
					"name":        tool.Function.Name,
					"description": tool.Function.Description,
					"parameters":  tool.Function.Parameters,
					"strict":      lo.FromPtr(tool.Function.Strict),
				})
			case dto.CustomType:
				if len(tool.Custom) > 0 {
					var custom map[string]any
					if err := kitutil.Unmarshal(tool.Custom, &custom); err == nil && len(custom) > 0 {
						m := make(map[string]any, len(custom)+1)
						for key, value := range custom {
							if key == "format" {
								if formatMap, ok := value.(map[string]any); ok && strings.TrimSpace(kitutil.Interface2String(formatMap["type"])) == "grammar" {
									if grammarMap, ok := formatMap["grammar"].(map[string]any); ok {
										flattened := make(map[string]any, len(grammarMap)+1)
										maps.Copy(flattened, grammarMap)
										flattened["type"] = "grammar"
										m[key] = flattened
										continue
									}
								}
							}
							m[key] = value
						}
						m["type"] = dto.CustomType
						tools = append(tools, m)
						continue
					}
				}
				var m map[string]any
				if b, err := kitutil.Marshal(tool); err == nil {
					_ = kitutil.Unmarshal(b, &m)
				}
				if len(m) == 0 {
					m = map[string]any{"type": tool.Type}
				}
				tools = append(tools, m)
			default:
				// Best-effort: keep original tool shape for unknown types.
				var m map[string]any
				if b, err := kitutil.Marshal(tool); err == nil {
					_ = kitutil.Unmarshal(b, &m)
				}
				if len(m) == 0 {
					m = map[string]any{"type": tool.Type}
				}
				tools = append(tools, m)
			}
		}
		toolsRaw, _ = kitutil.Marshal(tools)
	}

	var toolChoiceRaw json.RawMessage
	if req.ToolChoice != nil {
		switch v := req.ToolChoice.(type) {
		case string:
			toolChoiceRaw, _ = kitutil.Marshal(v)
		default:
			var m map[string]any
			if b, err := kitutil.Marshal(v); err == nil {
				_ = kitutil.Unmarshal(b, &m)
			}
			if m == nil {
				toolChoiceRaw, _ = kitutil.Marshal(v)
			} else if t, _ := m["type"].(string); t == "function" {
				// Chat: {"type":"function","function":{"name":"..."}}
				// Responses: {"type":"function","name":"..."}
				if name, ok := m["name"].(string); ok && name != "" {
					toolChoiceRaw, _ = kitutil.Marshal(map[string]any{
						"type": "function",
						"name": name,
					})
				} else if fn, ok := m["function"].(map[string]any); ok {
					if name, ok := fn["name"].(string); ok && name != "" {
						toolChoiceRaw, _ = kitutil.Marshal(map[string]any{
							"type": "function",
							"name": name,
						})
					} else {
						toolChoiceRaw, _ = kitutil.Marshal(v)
					}
				} else {
					toolChoiceRaw, _ = kitutil.Marshal(v)
				}
			} else if t, _ := m["type"].(string); t == dto.CustomType {
				if name, ok := m["name"].(string); ok && name != "" {
					toolChoiceRaw, _ = kitutil.Marshal(map[string]any{
						"type": dto.CustomType,
						"name": name,
					})
				} else if custom, ok := m["custom"].(map[string]any); ok {
					if name, ok := custom["name"].(string); ok && name != "" {
						toolChoiceRaw, _ = kitutil.Marshal(map[string]any{
							"type": dto.CustomType,
							"name": name,
						})
					} else {
						toolChoiceRaw, _ = kitutil.Marshal(v)
					}
				} else {
					toolChoiceRaw, _ = kitutil.Marshal(v)
				}
			} else {
				toolChoiceRaw, _ = kitutil.Marshal(v)
			}
		}
	}

	var parallelToolCallsRaw json.RawMessage
	if req.ParallelTooCalls != nil {
		parallelToolCallsRaw, _ = kitutil.Marshal(*req.ParallelTooCalls)
	}

	maxOutputTokens := req.MaxCompletionTokens
	if maxOutputTokens == nil {
		maxOutputTokens = req.MaxTokens
	}

	// Responses always sends usage in its terminal event. Chat's include_usage
	// controls whether the relay emits a downstream usage chunk, not the upstream request.
	var streamOptions *dto.StreamOptions
	if lo.FromPtr(req.Stream) && req.StreamOptions != nil && req.StreamOptions.IncludeObfuscation != nil {
		streamOptions = &dto.StreamOptions{IncludeObfuscation: req.StreamOptions.IncludeObfuscation}
	}

	var serviceTier string
	if kitutil.GetJsonType(req.ServiceTier) == "string" {
		serviceTier = kitutil.JsonRawMessageToString(req.ServiceTier)
	}

	var frequencyPenaltyRaw, presencePenaltyRaw json.RawMessage
	if req.FrequencyPenalty != nil {
		frequencyPenaltyRaw, _ = kitutil.Marshal(req.FrequencyPenalty)
	}
	if req.PresencePenalty != nil {
		presencePenaltyRaw, _ = kitutil.Marshal(req.PresencePenalty)
	}

	var promptCacheKeyRaw json.RawMessage
	if req.PromptCacheKey != "" {
		promptCacheKeyRaw, err = kitutil.Marshal(req.PromptCacheKey)
		if err != nil {
			return nil, fmt.Errorf("marshal prompt_cache_key: %w", err)
		}
	}

	out := &dto.OpenAIResponsesRequest{
		Model:                req.Model,
		Input:                inputRaw,
		Instructions:         instructionsRaw,
		Stream:               req.Stream,
		StreamOptions:        streamOptions,
		MaxOutputTokens:      maxOutputTokens,
		Temperature:          req.Temperature,
		Text:                 convertChatResponseFormatToResponsesText(req.ResponseFormat, req.Verbosity),
		ToolChoice:           toolChoiceRaw,
		Tools:                toolsRaw,
		TopP:                 req.TopP,
		FrequencyPenalty:     frequencyPenaltyRaw,
		PresencePenalty:      presencePenaltyRaw,
		User:                 req.User,
		ServiceTier:          serviceTier,
		SafetyIdentifier:     req.SafetyIdentifier,
		ParallelToolCalls:    parallelToolCallsRaw,
		Store:                req.Store,
		Metadata:             req.Metadata,
		PromptCacheKey:       promptCacheKeyRaw,
		PromptCacheOptions:   req.PromptCacheOptions,
		PromptCacheRetention: req.PromptCacheRetention,
		EnableThinking:       req.EnableThinking,
		ThinkingBudget:       req.ThinkingBudget,
	}

	reasoningIntent, diagnostics, err := reasoning.FromOpenAIChat(req)
	if err != nil {
		return nil, reasoning.AsClientError(err)
	}
	convdiag.Add(ctx, diagnostics...)
	if err := reasoning.ApplyToOpenAIResponses(out, reasoningIntent); err != nil {
		return nil, reasoning.AsClientError(err)
	}

	return out, nil
}

func chatMediaToResponsesInput(part dto.MediaContent) map[string]any {
	if part.Type == dto.ContentTypeImageURL {
		var detail string
		if img := part.GetImageMedia(); img != nil {
			detail = img.Detail
		}
		return map[string]any{
			"type": "input_image", "image_url": normalizeChatImageURLToString(part.ImageUrl),
			"detail": relaymedia.ResponsesImageDetail(detail),
		}
	}
	input := map[string]any{"type": "input_file"}
	if file := part.GetFile(); file != nil {
		if file.FileName != "" {
			input["filename"] = file.FileName
		}
		if file.FileData != "" {
			input["file_data"] = file.FileData
		}
		if file.FileId != "" {
			input["file_id"] = file.FileId
		}
		if file.FileURL != "" {
			input["file_url"] = file.FileURL
		}
	}
	return input
}

// Preserve structured tool output instead of JSON-encoding it as model text.
func chatToolOutputParts(msg *dto.Message) []map[string]any {
	content := msg.ParseContent()
	if raw, ok := msg.Content.([]any); ok && len(raw) != len(content) {
		return nil
	}
	if len(content) == 0 {
		return nil
	}
	parts := make([]map[string]any, 0, len(content))
	for _, part := range content {
		switch part.Type {
		case dto.ContentTypeText:
			parts = append(parts, map[string]any{"type": "input_text", "text": part.Text})
		case dto.ContentTypeImageURL, dto.ContentTypeFile:
			parts = append(parts, chatMediaToResponsesInput(part))
		default:
			return nil
		}
	}
	return parts
}
