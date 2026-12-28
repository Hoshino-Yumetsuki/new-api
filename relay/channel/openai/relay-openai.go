package openai

import (
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relay/channel/openrouter"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/tokenkit"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
)

func sendStreamData(c *gin.Context, info *relaycommon.RelayInfo, lastStreamResponse *dto.ChatCompletionsStreamResponse) error {
	if !info.ChannelSetting.ThinkingToContent {
		return helper.ObjectData(c, lastStreamResponse)
	}

	hasThinkingContent := false
	hasContent := false
	var thinkingContent strings.Builder
	for _, choice := range lastStreamResponse.Choices {
		if len(choice.Delta.GetReasoningContent()) > 0 {
			hasThinkingContent = true
			thinkingContent.WriteString(choice.Delta.GetReasoningContent())
		}
		if len(choice.Delta.GetContentString()) > 0 {
			hasContent = true
		}
	}

	// Handle think to content conversion
	if info.ThinkingContentInfo.IsFirstThinkingContent {
		if hasThinkingContent {
			response := lastStreamResponse.Copy()
			for i := range response.Choices {
				// send `think` tag with thinking content
				response.Choices[i].Delta.SetContentString("<think>\n" + thinkingContent.String())
				response.Choices[i].Delta.ReasoningContent = nil
				response.Choices[i].Delta.Reasoning = nil
			}
			info.ThinkingContentInfo.IsFirstThinkingContent = false
			info.ThinkingContentInfo.HasSentThinkingContent = true
			return helper.ObjectData(c, response)
		}
	}

	if lastStreamResponse.Choices == nil || len(lastStreamResponse.Choices) == 0 {
		return helper.ObjectData(c, lastStreamResponse)
	}

	// Process each choice
	for i, choice := range lastStreamResponse.Choices {
		// Handle transition from thinking to content
		// only send `</think>` tag when previous thinking content has been sent
		if hasContent && !info.ThinkingContentInfo.SendLastThinkingContent && info.ThinkingContentInfo.HasSentThinkingContent {
			response := lastStreamResponse.Copy()
			for j := range response.Choices {
				response.Choices[j].Delta.SetContentString("\n</think>\n")
				response.Choices[j].Delta.ReasoningContent = nil
				response.Choices[j].Delta.Reasoning = nil
			}
			info.ThinkingContentInfo.SendLastThinkingContent = true
			if err := helper.ObjectData(c, response); err != nil {
				return err
			}
		}

		// Convert reasoning content to regular content if any
		if len(choice.Delta.GetReasoningContent()) > 0 {
			lastStreamResponse.Choices[i].Delta.SetContentString(choice.Delta.GetReasoningContent())
			lastStreamResponse.Choices[i].Delta.ReasoningContent = nil
			lastStreamResponse.Choices[i].Delta.Reasoning = nil
		} else if !hasThinkingContent && !hasContent {
			// flush thinking content
			lastStreamResponse.Choices[i].Delta.ReasoningContent = nil
			lastStreamResponse.Choices[i].Delta.Reasoning = nil
		}
	}

	return helper.ObjectData(c, lastStreamResponse)
}

type chatStreamFrame struct {
	dto.ChatCompletionsStreamResponse
	Error      any    `json:"error"`
	Type       string `json:"type"`
	Message    string `json:"message"`
	StatusCode int    `json:"status_code"`
}

func (f *chatStreamFrame) upstreamError() *types.NewAPIError {
	upstream := dto.GetOpenAIError(f.Error)
	if upstream == nil {
		if f.Type != "error" && f.Type != "upstream_error" {
			return nil
		}
		upstream = &types.OpenAIError{Type: f.Type, Message: f.Message}
	}
	if upstream.Code == nil {
		upstream.Code = string(types.ErrorTypeUpstreamError)
	}
	status := f.StatusCode
	if status < 400 || status > 599 {
		status = http.StatusBadGateway
	}
	return types.WithOpenAIError(*upstream, status)
}

// Chat providers may report prompt usage before any output, then send
// cumulative or partial snapshots, including one after finish_reason.
type chatStreamUsage struct {
	usage     *dto.Usage
	frame     string
	terminal  bool
	text      strings.Builder
	toolCount int
}

func (s *chatStreamUsage) settle(c *gin.Context, info *relaycommon.RelayInfo) (*dto.Usage, bool) {
	usage := s.usage
	reported := service.ValidUsage(usage)
	if !reported || (!s.terminal && usage.CompletionTokens == 0 && usage.OutputTokens == 0 && s.text.Len() > 0) {
		estimate := service.ResponseText2Usage(c, s.text.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
		estimate.CompletionTokens += s.toolCount * 7
		estimate.TotalTokens = estimate.PromptTokens + estimate.CompletionTokens
		if !reported {
			usage = estimate
		} else {
			usage.CompletionTokens = estimate.CompletionTokens
			usage.TotalTokens = max(usage.TotalTokens, usage.PromptTokens+usage.CompletionTokens)
			usage.BillingUsage = dto.CloneBillingUsageWithEstimatedCompletion(usage.BillingUsage, usage.CompletionTokens)
		}
		reported = false
	}
	applyUsagePostProcessing(info, usage, common.StringToByteSlice(s.frame))
	return usage, reported
}

func OaiStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		logger.LogError(c, common.LogText("invalid response or response body"))
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}

	defer service.CloseResponseBodyGracefully(resp)

	var accounting chatStreamUsage
	var lastResponse dto.ChatCompletionsStreamResponse
	var finishReason string
	var streamErr *types.NewAPIError
	var hasOutput, writeFailed bool
	seenStreamToolCalls := make(map[string]struct{})
	var streamFunctionCallNames []string

	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		var frame chatStreamFrame
		if err := common.UnmarshalJsonStr(data, &frame); err != nil {
			// Native passthrough accepts provider extensions such as array
			// content that the typed Chat delta cannot represent.
			if info.RelayFormat != types.RelayFormatOpenAI || info.ChannelSetting.ForceFormat || info.ChannelSetting.ThinkingToContent || !hasOpenAIStreamOutput(data) {
				streamErr = types.NewOpenAIError(fmt.Errorf("%s", i18n.T(c, i18n.MsgRelayUpstreamStreamInterrupted)), types.ErrorCodeBadResponseBody, http.StatusBadGateway)
				sr.Stop(streamErr)
				return
			}
		}
		chunk := &frame.ChatCompletionsStreamResponse
		// Some providers put cache counts outside usage on the last frame.
		if chunk.Usage != nil || accounting.usage == nil {
			accounting.frame = data
		}
		if chunk.Usage != nil {
			service.ObserveChatUsage(info, chunk.Usage, ojson.Get(data, "usage"))
			accounting.usage = dto.MergeUsageNonZero(accounting.usage, chunk.Usage)
			if service.ValidUsage(chunk.Usage) && (chunk.IsFinished() || finishReason != "") {
				accounting.terminal = true
			}
		}
		if streamErr = frame.upstreamError(); streamErr != nil {
			info.StreamStatus.MarkFailed(string(streamErr.GetErrorCode()), streamErr.ToOpenAIError().Type, streamErr.StatusCode)
			sr.Stop(streamErr)
			return
		}
		failedFinish := observeChatFinish(info, chunk)
		if failedFinish && info.RelayFormat == types.RelayFormatClaude && chunk.IsFinished() && *chunk.Choices[0].FinishReason == "error" {
			// Forward any final partial delta, but never a successful stop.
			chunk.Choices[0].FinishReason = nil
		}
		info.ObserveResponseModel(chunk.Model)
		observeStreamChoices(info, chunk, seenStreamToolCalls, &streamFunctionCallNames)
		if chunk.Id != "" {
			lastResponse.Id = chunk.Id
		}
		if chunk.Model != "" {
			lastResponse.Model = chunk.Model
		}
		if chunk.Created != 0 {
			lastResponse.Created = chunk.Created
		}
		if chunk.SystemFingerprint != nil {
			lastResponse.SystemFingerprint = chunk.SystemFingerprint
		}
		if chunk.IsFinished() {
			finishReason = *chunk.Choices[0].FinishReason
		}
		if info.RelayMode == relayconstant.RelayModeCompletions {
			var completion dto.CompletionsStreamResponse
			if err := common.UnmarshalJsonStr(data, &completion); err != nil {
				sr.Error(err)
			} else {
				for _, choice := range completion.Choices {
					accounting.text.WriteString(choice.Text)
				}
			}
		} else {
			// The inbound mode can be unknown for /v1/messages. These are
			// still Chat deltas, including when only an estimate is available.
			_ = ProcessStreamResponse(*chunk, &accounting.text, &accounting.toolCount)
		}

		switch info.RelayFormat {
		case types.RelayFormatClaude:
			// Do not turn metadata into an empty assistant message. Keep the
			// finish reason until the trailing usage or error has been read.
			if len(chunk.Choices) == 0 {
				return
			}
			chunk.Choices[0].FinishReason = nil
			chunk.Usage = nil
			if info.SendResponseCount == 0 {
				chunk.Id, chunk.Model = lastResponse.Id, lastResponse.Model
				chunk.Usage = accounting.usage
			}
		case types.RelayFormatOpenAI:
			if !info.ShouldIncludeUsage && chunk.Usage != nil {
				if len(chunk.Choices) == 0 {
					return
				}
				chunk.Usage = nil
				if !info.ChannelSetting.ForceFormat && !info.ChannelSetting.ThinkingToContent {
					filtered, err := ojson.DeleteBytes([]byte(data), "usage")
					if err != nil {
						streamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusBadGateway)
						sr.Stop(streamErr)
						return
					}
					data = string(filtered)
				}
			}
		}
		if err := HandleStreamFormat(c, info, chunk, data); err != nil {
			if c.Request.Context().Err() != nil {
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, err)
				sr.Stop(nil)
				return
			}
			writeFailed = true
			streamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError, types.ErrOptionWithSkipRetry())
			sr.Stop(streamErr)
			return
		}
		if !hasOutput {
			if info.RelayFormat == types.RelayFormatClaude {
				state := info.ClaudeConvertInfo
				hasOutput = state.LastMessagesType == relaycommon.LastMessageTypeText || state.LastMessagesType == relaycommon.LastMessageTypeThinking || len(state.ToolCalls) > 0
			} else {
				hasOutput = accounting.text.Len() > 0 || hasOpenAIStreamOutput(data)
			}
		}
		info.Generation.HasOutput = info.Generation.HasOutput || hasOutput
		if failedFinish {
			streamErr = types.NewOpenAIError(fmt.Errorf("%s", i18n.T(c, i18n.MsgRelayUpstreamStreamInterrupted)), types.ErrorCodeBadResponse, http.StatusBadGateway)
			sr.Stop(streamErr)
		}
	}, helper.WithFirstResponsePredicate(hasOpenAIStreamOutput))

	status := info.StreamStatus
	status.RequireTerminal()
	if streamErr == nil && !status.HasErrors() && status.EndReason == relaycommon.StreamEndReasonDone && !status.EndedWithoutEvent() {
		status.MarkCompleted()
	}
	if writeFailed {
		return nil, streamErr
	}
	clientGone := status.EndReason == relaycommon.StreamEndReasonClientGone || c.Request.Context().Err() != nil
	var chargeEmpty bool
	if !clientGone && streamErr == nil {
		switch {
		case status.EndedWithoutEvent():
			// Respect the channel's no-event refund policy. A JSON error
			// returned instead of SSE is an explicit failure, not silence.
			var frame chatStreamFrame
			if text := status.NonEventText(); text != "" && common.UnmarshalJsonStr(text, &frame) == nil {
				streamErr = frame.upstreamError()
			}
			if streamErr == nil {
				if info.ChannelSetting.NoChargeEmptyFailure {
					return &dto.Usage{}, nil // WaiveEmptyStreamFailure decides retry and refund.
				}
				chargeEmpty = true
				streamErr = types.NewOpenAIError(fmt.Errorf("%s", i18n.T(c, i18n.MsgRelayUpstreamNoOutput)), types.ErrorCodeEmptyResponse, http.StatusBadGateway)
			}
		case !status.IsNormalEnd() || (status.EndReason == relaycommon.StreamEndReasonEOF && finishReason == ""):
			streamErr = types.NewOpenAIError(fmt.Errorf("%s", i18n.T(c, i18n.MsgRelayUpstreamStreamInterrupted)), types.ErrorCodeBadResponse, http.StatusBadGateway)
		case info.RelayFormat == types.RelayFormatClaude && !hasOutput && !info.PerformanceBusinessRejection:
			streamErr = types.NewOpenAIError(fmt.Errorf("%s", i18n.T(c, i18n.MsgRelayUpstreamNoOutput)), types.ErrorCodeEmptyResponse, http.StatusBadGateway)
		}
		if streamErr != nil {
			status.MarkFailed(string(streamErr.GetErrorCode()), streamErr.ToOpenAIError().Type, streamErr.StatusCode)
		}
	}
	if streamErr != nil && !hasOutput && !chargeEmpty {
		started := info.SendResponseCount > 0
		if info.RelayFormat == types.RelayFormatClaude {
			started = info.EnsureClaudeConvertInfo().MessageStarted
		}
		if started || clientGone {
			types.ErrOptionWithSkipRetry()(streamErr)
		}
		return nil, streamErr
	}

	usage, reported := accounting.settle(c, info)
	service.EstimateForwardedOutput(info, info.Generation.Usage, accounting.text.String)
	for _, name := range streamFunctionCallNames {
		info.CountBillableToolCall(dto.BuildInCallFunctionCall, name)
	}
	if clientGone {
		return usage, nil
	}
	if streamErr != nil {
		common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, status)
		helper.StreamErrorData(c, info.RelayFormat, streamErr)
		return usage, nil
	}

	var final *dto.ChatCompletionsStreamResponse
	if info.RelayFormat == types.RelayFormatClaude {
		if finishReason == "" {
			if status.HasErrors() || status.EndReason != relaycommon.StreamEndReasonDone {
				return usage, nil
			}
			if len(info.EnsureClaudeConvertInfo().ToolCalls) > 0 {
				finishReason = "tool_calls"
			} else {
				finishReason = constant.FinishReasonStop
			}
		}
		final = helper.GenerateStopResponse(lastResponse.Id, lastResponse.Created, lastResponse.Model, finishReason)
		final.Usage = usage
	} else {
		final = helper.GenerateFinalUsageResponse(lastResponse.Id, lastResponse.Created, lastResponse.Model, *usage)
		final.SystemFingerprint = lastResponse.SystemFingerprint
	}
	if err := HandleFinalResponse(c, info, final, reported); err != nil && c.Request.Context().Err() == nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError, types.ErrOptionWithSkipRetry())
	}
	return usage, nil
}

func observeChatFinish(info *relaycommon.RelayInfo, chunk *dto.ChatCompletionsStreamResponse) (failed bool) {
	for _, choice := range chunk.Choices {
		if choice.FinishReason == nil || *choice.FinishReason == "" {
			continue
		}
		switch *choice.FinishReason {
		case "error":
			failed = true
			info.StreamStatus.MarkFailed("", "", 0)
		case constant.FinishReasonContentFilter:
			info.PerformanceBusinessRejection = true
			info.StreamStatus.MarkCompleted()
		default:
			info.StreamStatus.MarkCompleted()
		}
	}
	return failed
}

// ObserveChatStreamOutcome reads the original Chat frame before a provider
// rewrites it. Adaptors with their own token accounting can ignore the frame.
func ObserveChatStreamOutcome(info *relaycommon.RelayInfo, data string) *chatStreamFrame {
	var frame chatStreamFrame
	if err := common.UnmarshalJsonStr(data, &frame); err != nil {
		info.Generation.HasOutput = info.Generation.HasOutput || hasOpenAIStreamOutput(data)
		return nil
	}
	observeChatFinish(info, &frame.ChatCompletionsStreamResponse)
	if upstream := frame.upstreamError(); upstream != nil {
		info.StreamStatus.MarkFailed(string(upstream.GetErrorCode()), upstream.ToOpenAIError().Type, upstream.StatusCode)
	}
	info.Generation.HasOutput = info.Generation.HasOutput || service.UsageHasOutputTokens(frame.Usage) || hasOpenAIStreamOutput(data)
	return &frame
}

// observeStreamChoices collects billable function call names from a parsed chunk.
func observeStreamChoices(info *relaycommon.RelayInfo, streamResponse *dto.ChatCompletionsStreamResponse, seen map[string]struct{}, names *[]string) {
	info.Generation.HasOutput = info.Generation.HasOutput || service.UsageHasOutputTokens(streamResponse.Usage)
	for _, choice := range streamResponse.Choices {
		for i, tc := range choice.Delta.ToolCalls {
			name := strings.TrimSpace(tc.Function.Name)
			if name == "" {
				continue
			}
			toolIdx := i
			if tc.Index != nil {
				toolIdx = *tc.Index
			}
			fallbackKey := fmt.Sprintf("index\x00%d\x00%d\x00%s", choice.Index, toolIdx, name)
			activeKey := fmt.Sprintf("active\x00%d\x00%d\x00%s", choice.Index, toolIdx, name)
			callID := strings.TrimSpace(tc.ID)
			if callID != "" {
				idKey := fmt.Sprintf("id\x00%d\x00%s", choice.Index, callID)
				if _, ok := seen[idKey]; ok {
					continue
				}
				seen[idKey] = struct{}{}
				seen[activeKey] = struct{}{}
				if _, delayedID := seen[fallbackKey]; delayedID {
					delete(seen, fallbackKey)
					continue
				}
			} else {
				if _, ok := seen[fallbackKey]; ok {
					continue
				}
				if _, ok := seen[activeKey]; ok {
					continue
				}
				seen[fallbackKey] = struct{}{}
				seen[activeKey] = struct{}{}
			}
			*names = append(*names, name)
		}
	}
}

func decodeChatResponse(c *gin.Context, info *relaycommon.RelayInfo, status int, responseBody []byte, response *dto.OpenAITextResponse) *types.NewAPIError {
	err := common.Unmarshal(responseBody, response)
	if err != nil {
		return types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	if oaiError := response.GetOpenAIError(); oaiError != nil && oaiError.Type != "" {
		return types.WithOpenAIError(*oaiError, status)
	}

	info.ObserveResponseModel(response.Model)
	// Preserve usage before prompt estimation or protocol conversion can replace it.
	service.ObserveChatUsage(info, &response.Usage, ojson.GetBytes(responseBody, "usage"))
	service.EstimateForwardedOutput(info, info.Generation.Usage, func() string {
		var text strings.Builder
		for i := range response.Choices {
			message := &response.Choices[i].Message
			text.WriteString(message.StringContent())
			text.WriteString(message.GetReasoningContent())
		}
		return text.String()
	})
	ObserveChatOutcome(c, info, responseBody, response.Choices, &response.Usage)
	for _, choice := range response.Choices {
		for _, tc := range choice.Message.ParseToolCalls() {
			info.CountBillableToolCallOnce(dto.BuildInCallFunctionCall, tc.Function.Name, tc.ID)
		}
	}
	info.ApplyVendorToolUsage(responseBody)
	return nil
}

// ObserveChatOutcome records output and completion before provider-specific
// usage normalization. It never writes a response or decides whether to retry.
func ObserveChatOutcome(c *gin.Context, info *relaycommon.RelayInfo, responseBody []byte, choices []dto.OpenAITextResponseChoice, usage *dto.Usage) {
	info.Generation.JSONUnfinished = true
	info.Generation.HasOutput = service.UsageHasOutputTokens(usage)
	for _, choice := range choices {
		if text, _ := choice.Message.Content.(string); text != "" || choice.Message.GetReasoningContent() != "" {
			info.Generation.HasOutput = true
		}
		if choice.FinishReason != "" && choice.FinishReason != "error" {
			info.Generation.JSONUnfinished = false
		}
		if choice.FinishReason == constant.FinishReasonContentFilter {
			info.PerformanceBusinessRejection = true
			common.SetContextKey(c, constant.ContextKeyAdminRejectReason, "openai_finish_reason=content_filter")
		}
	}
	if !info.Generation.HasOutput && len(choices) > 0 {
		info.Generation.HasOutput = chatHasOutput(responseBody)
	}
}

func OpenaiHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	var simpleResponse dto.OpenAITextResponse
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}
	logger.LogDebug(c, "upstream response body: %s", responseBody)
	// Unmarshal to simpleResponse
	if info.ChannelType == constant.ChannelTypeOpenRouter && info.ChannelOtherSettings.IsOpenRouterEnterprise() {
		// 尝试解析为 openrouter enterprise
		var enterpriseResponse openrouter.OpenRouterEnterpriseResponse
		err = common.Unmarshal(responseBody, &enterpriseResponse)
		if err != nil {
			return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
		}
		if enterpriseResponse.Success {
			responseBody = enterpriseResponse.Data
		} else {
			logger.LogError(c, common.LogText("openrouter enterprise response success=false, data: %s", enterpriseResponse.Data))
			return nil, types.NewOpenAIError(fmt.Errorf("openrouter response success=false"), types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
		}
	}

	if apiErr := decodeChatResponse(c, info, resp.StatusCode, responseBody, &simpleResponse); apiErr != nil {
		return nil, apiErr
	}

	forceFormat := false
	if info.ChannelSetting.ForceFormat {
		forceFormat = true
	}

	usageModified := false
	if simpleResponse.Usage.PromptTokens == 0 {
		completionTokens := simpleResponse.Usage.CompletionTokens
		if completionTokens == 0 {
			for _, choice := range simpleResponse.Choices {
				ctkm := tokenkit.Count(info.UpstreamModelName, choice.Message.StringContent()+choice.Message.GetReasoningContent())
				completionTokens += ctkm
			}
		}
		fallbackUsage := &dto.Usage{
			PromptTokens:     info.GetEstimatePromptTokens(),
			CompletionTokens: completionTokens,
			TotalTokens:      info.GetEstimatePromptTokens() + completionTokens,
		}
		simpleResponse.Usage = *fallbackUsage
		usageModified = true
	}

	applyUsagePostProcessing(info, &simpleResponse.Usage, responseBody)

	switch info.RelayFormat {
	case types.RelayFormatOpenAI:
		if usageModified {
			usageJSON, err := common.Marshal(simpleResponse.Usage)
			if err != nil {
				return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
			}
			responseBody, err = ojson.SetRawBytes(responseBody, "usage", usageJSON)
			if err != nil {
				return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
			}
		}
		if forceFormat {
			responseBody, err = common.Marshal(simpleResponse)
			if err != nil {
				return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
			}
		} else {
			break
		}
	case types.RelayFormatClaude:
		convertResult, err := service.ConvertResponse(c, info, types.RelayFormatClaude, &simpleResponse)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		claudeRespStr, err := common.Marshal(convertResult.Value)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		responseBody = claudeRespStr
	case types.RelayFormatGemini:
		convertResult, err := service.ConvertResponse(c, info, types.RelayFormatGemini, &simpleResponse)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		geminiRespStr, err := common.Marshal(convertResult.Value)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		responseBody = geminiRespStr
	}

	service.IOCopyBytesGracefully(c, resp, responseBody)

	return &simpleResponse.Usage, nil
}
