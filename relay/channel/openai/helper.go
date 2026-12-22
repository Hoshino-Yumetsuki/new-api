package openai

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

type openAIStreamOutputProbe struct {
	Choices []struct {
		Text  json.RawMessage `json:"text"`
		Delta struct {
			Content          json.RawMessage `json:"content"`
			ReasoningContent json.RawMessage `json:"reasoning_content"`
			Reasoning        json.RawMessage `json:"reasoning"`
			ReasoningDetails json.RawMessage `json:"reasoning_details"`
			Refusal          json.RawMessage `json:"refusal"`
			ToolCalls        json.RawMessage `json:"tool_calls"`
			FunctionCall     json.RawMessage `json:"function_call"`
			Audio            json.RawMessage `json:"audio"`
			Annotations      json.RawMessage `json:"annotations"`
			Images           json.RawMessage `json:"images"`
		} `json:"delta"`
	} `json:"choices"`
}

func hasNonEmptyJSONValue(raw json.RawMessage) bool {
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) || bytes.Equal(b, []byte(`""`)) {
		return false
	}
	if len(b) >= 2 && ((b[0] == '[' && b[len(b)-1] == ']') || (b[0] == '{' && b[len(b)-1] == '}')) {
		return len(bytes.TrimSpace(b[1:len(b)-1])) > 0
	}
	return true
}

// hasOpenAIStreamOutput reports whether an OpenAI Chat Completions or
// Completions SSE data payload carries generated output rather than role-only,
// empty-content, keepalive, or usage-only metadata.
func hasOpenAIStreamOutput(data string) bool {
	var chunk openAIStreamOutputProbe
	if err := common.UnmarshalJsonStr(data, &chunk); err != nil {
		return false
	}
	for _, choice := range chunk.Choices {
		if hasNonEmptyJSONValue(choice.Text) ||
			hasNonEmptyJSONValue(choice.Delta.Content) ||
			hasNonEmptyJSONValue(choice.Delta.ReasoningContent) ||
			hasNonEmptyJSONValue(choice.Delta.Reasoning) ||
			hasNonEmptyJSONValue(choice.Delta.ReasoningDetails) ||
			hasNonEmptyJSONValue(choice.Delta.Refusal) ||
			hasNonEmptyJSONValue(choice.Delta.ToolCalls) ||
			hasNonEmptyJSONValue(choice.Delta.FunctionCall) ||
			hasNonEmptyJSONValue(choice.Delta.Audio) ||
			hasNonEmptyJSONValue(choice.Delta.Annotations) ||
			hasNonEmptyJSONValue(choice.Delta.Images) {
			return true
		}
	}
	return false
}

// HandleStreamFormat sends a parsed Chat delta. Native Chat can keep the
// original wire payload, including provider extensions not in the DTO.
func HandleStreamFormat(c *gin.Context, info *relaycommon.RelayInfo, chunk *dto.ChatCompletionsStreamResponse, raw string) error {
	switch info.RelayFormat {
	case types.RelayFormatOpenAI:
		info.SendResponseCount++
		if raw != "" && !info.ChannelSetting.ForceFormat && !info.ChannelSetting.ThinkingToContent {
			return helper.StringData(c, raw)
		}
		return sendStreamData(c, info, chunk)
	case types.RelayFormatClaude:
		return handleClaudeFormat(c, chunk, info)
	case types.RelayFormatGemini:
		return handleGeminiFormat(c, chunk, info)
	}
	return nil
}

func handleClaudeFormat(c *gin.Context, streamResponse *dto.ChatCompletionsStreamResponse, info *relaycommon.RelayInfo) error {
	info.SendResponseCount++
	result, err := service.ConvertStreamResponse(c, info, types.RelayFormatClaude, streamResponse)
	if err != nil {
		return err
	}
	claudeResponses, ok := result.Value.([]*dto.ClaudeResponse)
	if !ok {
		return fmt.Errorf("expected Claude stream responses, got %T", result.Value)
	}
	for _, resp := range claudeResponses {
		if err := helper.ClaudeData(c, *resp); err != nil {
			return err
		}
	}
	return nil
}

func handleGeminiFormat(c *gin.Context, streamResponse *dto.ChatCompletionsStreamResponse, info *relaycommon.RelayInfo) error {
	state, err := chatToGeminiStreamState(info, streamResponse)
	if err != nil {
		return err
	}
	results, err := service.ConvertStreamResponseChunk(c, info, state, streamResponse)
	if err != nil {
		return err
	}
	return sendGeminiStreamResults(c, results)
}

func chatToGeminiStreamState(info *relaycommon.RelayInfo, streamResponse *dto.ChatCompletionsStreamResponse) (*relayconvert.ResponseStreamState, error) {
	if info != nil && info.ChatToGeminiStreamState != nil {
		state, ok := info.ChatToGeminiStreamState.(*relayconvert.ResponseStreamState)
		if !ok || state == nil {
			return nil, fmt.Errorf("invalid Chat-to-Gemini stream state %T", info.ChatToGeminiStreamState)
		}
		return state, nil
	}

	state, err := relayconvert.NewResponseStreamState(types.RelayFormatOpenAI, types.RelayFormatGemini, relayconvert.ResponseStreamOptions{
		ID:      streamResponse.Id,
		Model:   streamResponse.Model,
		Created: streamResponse.Created,
	})
	if err != nil {
		return nil, err
	}
	if info != nil {
		info.ChatToGeminiStreamState = state
	}
	return state, nil
}

func sendGeminiStreamResults(c *gin.Context, results []relayconvert.ResponseResult) error {
	for _, result := range results {
		geminiResponse, ok := result.Value.(*dto.GeminiChatResponse)
		if !ok {
			return fmt.Errorf("expected Gemini stream response, got %T", result.Value)
		}
		if geminiResponse == nil {
			continue
		}
		data, err := common.Marshal(geminiResponse)
		if err != nil {
			logger.LogError(c, common.LogText("failed to marshal gemini response: %s", err.Error()))
			return err
		}
		if err := helper.StringData(c, string(data)); err != nil {
			return err
		}
	}
	return nil
}

func ProcessStreamResponse(streamResponse dto.ChatCompletionsStreamResponse, responseTextBuilder *strings.Builder, toolCount *int) error {
	for _, choice := range streamResponse.Choices {
		responseTextBuilder.WriteString(choice.Delta.GetContentString())
		responseTextBuilder.WriteString(choice.Delta.GetReasoningContent())
		if choice.Delta.ToolCalls != nil {
			if len(choice.Delta.ToolCalls) > *toolCount {
				*toolCount = len(choice.Delta.ToolCalls)
			}
			for _, tool := range choice.Delta.ToolCalls {
				responseTextBuilder.WriteString(tool.Function.Name)
				responseTextBuilder.WriteString(tool.Function.Arguments)
			}
		}
	}
	return nil
}

// HandleFinalResponse closes a stream with a generated usage or stop chunk.
// All upstream deltas have already been sent by HandleStreamFormat.
func HandleFinalResponse(c *gin.Context, info *relaycommon.RelayInfo, final *dto.ChatCompletionsStreamResponse, containStreamUsage bool) error {
	switch info.RelayFormat {
	case types.RelayFormatOpenAI:
		if info.ShouldIncludeUsage && !containStreamUsage {
			if err := helper.ObjectData(c, final); err != nil {
				return err
			}
		}
		return helper.StringData(c, "[DONE]")
	case types.RelayFormatClaude:
		if info.EnsureClaudeConvertInfo().Done || info.SendResponseCount == 0 {
			return nil
		}
		return handleClaudeFormat(c, final, info)
	case types.RelayFormatGemini:
		if info.ChatToGeminiStreamState == nil {
			return nil
		}
		state, err := chatToGeminiStreamState(info, final)
		if err != nil {
			return err
		}
		state.SetUsage(final.Usage)
		results, err := service.FinalizeStreamResponse(c, info, state)
		if err != nil {
			return err
		}
		return sendGeminiStreamResults(c, results)
	}
	return nil
}
