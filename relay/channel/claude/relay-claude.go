package claude

import (
	"cmp"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/tokenkit"

	"github.com/gin-gonic/gin"
)

func stopReasonClaude2OpenAI(reason string) string {
	return relayconvert.StopReasonClaudeToOpenAI(reason)
}

func maybeMarkClaudeRefusal(c *gin.Context, info *relaycommon.RelayInfo, stopReason string) {
	if c == nil {
		return
	}
	if strings.EqualFold(stopReason, "refusal") {
		info.PerformanceBusinessRejection = true
		common.SetContextKey(c, constant.ContextKeyAdminRejectReason, "claude_stop_reason=refusal")
	}
}

func StreamResponseClaude2OpenAI(claudeResponse *dto.ClaudeResponse) *dto.ChatCompletionsStreamResponse {
	return relayconvert.StreamResponseClaude2OpenAI(claudeResponse)
}

func ResponseClaude2OpenAI(claudeResponse *dto.ClaudeResponse) *dto.OpenAITextResponse {
	return relayconvert.ResponseClaude2OpenAI(claudeResponse)
}

type ClaudeResponseInfo = relayconvert.ClaudeResponseInfo

func cacheCreationTokensForOpenAIUsage(usage *dto.Usage) int {
	if usage == nil {
		return 0
	}
	openAIUsage := relayconvert.UsageFromClaudeUsage(usage)
	if openAIUsage == nil {
		return 0
	}
	return openAIUsage.PromptTokens - usage.PromptTokens - usage.PromptTokensDetails.CachedTokens
}

func buildOpenAIStyleUsageFromClaudeUsage(usage *dto.Usage) dto.Usage {
	mapped := relayconvert.UsageFromClaudeUsage(usage)
	if mapped == nil {
		return dto.Usage{}
	}
	return *mapped
}

func buildMessageDeltaPatchUsage(claudeResponse *dto.ClaudeResponse, claudeInfo *ClaudeResponseInfo) *dto.ClaudeUsage {
	return relayconvert.BuildMessageDeltaPatchUsage(claudeResponse, claudeInfo)
}

func shouldSkipClaudeMessageDeltaUsagePatch(info *relaycommon.RelayInfo) bool {
	if model_setting.GetGlobalSettings().PassThroughRequestEnabled {
		return true
	}
	if info == nil {
		return false
	}
	return info.ChannelSetting.PassThroughBodyEnabled
}

func patchClaudeMessageDeltaUsageData(data string, usage *dto.ClaudeUsage) string {
	return relayconvert.PatchClaudeMessageDeltaUsageData(data, usage)
}

func FormatClaudeResponseInfo(claudeResponse *dto.ClaudeResponse, oaiResponse *dto.ChatCompletionsStreamResponse, claudeInfo *ClaudeResponseInfo) bool {
	return relayconvert.FormatClaudeResponseInfo(claudeResponse, oaiResponse, claudeInfo)
}

// Stream tracks what reached the client separately from the upstream usage
// estimate. A converter can buffer or drop a whole Claude content block.
type Stream struct {
	*ClaudeResponseInfo
	started           bool
	sentOutput        bool
	chatWriteFailed   bool
	pendingGeminiStop []relayconvert.ResponseResult
}

func NewStream(c *gin.Context, info *relaycommon.RelayInfo) *Stream {
	return &Stream{ClaudeResponseInfo: &ClaudeResponseInfo{
		ResponseId: helper.GetResponseID(c),
		Created:    common.GetTimestamp(),
		Model:      info.UpstreamModelName,
		Usage:      &dto.Usage{},
	}}
}

// decodeEvent 是 Claude 原生、Bedrock 和各转换路径共用的上游入口。
// 在任何转换前累计原始用量。sentOutput 只控制客户端报错和重试，
// 转换器隐藏的工具或补出的结束事件不能影响计费。
func (s *Stream) decodeEvent(c *gin.Context, info *relaycommon.RelayInfo, data string, event *dto.ClaudeResponse) *types.NewAPIError {
	if err := common.UnmarshalJsonStr(data, event); err != nil {
		if info.RelayFormat == types.RelayFormatOpenAIResponses {
			logger.LogError(c, common.LogText("failed to unmarshal Claude stream event: %s", err.Error()))
			return types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
		}
		common.SysLog(common.LogText("error unmarshalling stream response: %s", err.Error()))
		return types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	if upstream := event.GetClaudeError(); upstream != nil && upstream.Type != "" {
		return types.WithClaudeError(*upstream, http.StatusInternalServerError)
	}
	if event.Type == "message_start" && event.Message != nil {
		info.ObserveResponseModel(event.Message.Model)
	}
	if event.StopReason != "" {
		maybeMarkClaudeRefusal(c, info, event.StopReason)
	}
	if event.Delta != nil && event.Delta.StopReason != nil {
		maybeMarkClaudeRefusal(c, info, *event.Delta.StopReason)
	}
	if event.Type == "message_stop" {
		info.StreamStatus.MarkCompleted()
	}
	// 原始 usage 立即入账。内容块只用于估算和工具计次，先保留原始帧，
	// 等转换器接受该块后再提交。缺失 index 或孤立的参数不应增加费用。
	if event.Type == "content_block_start" || event.Type == "content_block_delta" {
		return nil
	}
	FormatClaudeResponseInfo(event, nil, s.ClaudeResponseInfo)
	countClaudeStreamBillableTools(info, event)
	return nil
}

// acceptBlock uses only the upstream block, even when a valid hosted tool
// produces no client-facing chunk. A rejected block is never committed.
func (s *Stream) acceptBlock(info *relaycommon.RelayInfo, event *dto.ClaudeResponse) {
	if event.Type != "content_block_start" && event.Type != "content_block_delta" {
		return
	}
	FormatClaudeResponseInfo(event, nil, s.ClaudeResponseInfo)
	countClaudeStreamBillableTools(info, event)
	info.Generation.HasOutput = info.Generation.HasOutput || s.ResponseText.Len() > 0 ||
		event.ContentBlock != nil && claudeBlockHasOutput(event.ContentBlock)
}

func claudeBlockHasOutput(block *dto.ClaudeMediaMessage) bool {
	switch block.Type {
	case "text", "thinking", "":
		return block.GetText() != "" || block.Thinking != nil && *block.Thinking != ""
	case "redacted_thinking":
		return block.Data != ""
	default:
		return true
	}
}

func (s *Stream) HandleData(c *gin.Context, info *relaycommon.RelayInfo, data string) *types.NewAPIError {
	var claudeResponse dto.ClaudeResponse
	if apiErr := s.decodeEvent(c, info, data, &claudeResponse); apiErr != nil {
		return apiErr
	}
	if info.RelayFormat == types.RelayFormatClaude {
		s.acceptBlock(info, &claudeResponse)
		if claudeResponse.Type == "message_start" {
			// message_start, 获取usage
			if claudeResponse.Message != nil {
				info.UpstreamModelName = claudeResponse.Message.Model
			}
		} else if claudeResponse.Type == "message_delta" {
			// 确保 message_delta 的 usage 包含完整的 input_tokens 和 cache 相关字段
			// 解决 AWS Bedrock 等上游返回的 message_delta 缺少这些字段的问题
			if !shouldSkipClaudeMessageDeltaUsagePatch(info) {
				data = patchClaudeMessageDeltaUsageData(data, buildMessageDeltaPatchUsage(&claudeResponse, s.ClaudeResponseInfo))
			}
		}
		if err := helper.ClaudeChunkData(c, claudeResponse, data); err != nil {
			return types.NewError(err, types.ErrorCodeBadResponse, types.ErrOptionWithSkipRetry())
		}
		s.started = true
		// In the native format the entire block is forwarded, including
		// server-side tool calls that are hidden in Chat Completions.
		s.sentOutput = s.sentOutput || s.ResponseText.Len() > 0
		if block := claudeResponse.ContentBlock; block != nil {
			switch block.Type {
			case "tool_use", "server_tool_use", "mcp_tool_use":
				s.sentOutput = s.sentOutput || block.Name != ""
			case "redacted_thinking":
				s.sentOutput = s.sentOutput || block.Data != ""
			}
		}
	} else if info.RelayFormat == types.RelayFormatOpenAI {
		state, err := claudeToChatStreamState(info)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		response, err := state.ConvertChunk(&claudeResponse)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}

		s.acceptBlock(info, &claudeResponse)
		if response == nil {
			return nil
		}
		response.Id, response.Created, response.Model = s.ResponseId, s.Created, s.Model
		if err := helper.ObjectData(c, response); err != nil {
			s.chatWriteFailed = true
			return types.NewError(err, types.ErrorCodeBadResponse, types.ErrOptionWithSkipRetry())
		}
		s.started = true
		s.sentOutput = state.HasOutput()
	} else if info.RelayFormat == types.RelayFormatGemini {
		state, err := claudeToGeminiStreamState(info)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		results, err := service.ConvertStreamResponseChunk(c, info, state, &claudeResponse)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		s.acceptBlock(info, &claudeResponse)
		// A Bedrock reader may report a transport error after message_stop.
		// Validate the stop now but release its fallback calls only on clean EOF.
		if claudeResponse.Type == "message_stop" && len(results) > 0 {
			s.pendingGeminiStop = results
			return nil
		}
		return s.sendGeminiStreamResults(c, results)
	}
	return nil
}

func claudeToChatStreamState(info *relaycommon.RelayInfo) (*relayconvert.ClaudeToChatStreamState, error) {
	if info != nil && info.ClaudeToChatStreamState != nil {
		state, ok := info.ClaudeToChatStreamState.(*relayconvert.ClaudeToChatStreamState)
		if !ok || state == nil {
			return nil, fmt.Errorf("invalid Claude-to-Chat stream state %T", info.ClaudeToChatStreamState)
		}
		return state, nil
	}

	state := relayconvert.NewClaudeToChatStreamState()
	if info != nil {
		info.ClaudeToChatStreamState = state
	}
	return state, nil
}

func claudeToGeminiStreamState(info *relaycommon.RelayInfo) (*relayconvert.ResponseStreamState, error) {
	if info != nil && info.ChatToGeminiStreamState != nil {
		state, ok := info.ChatToGeminiStreamState.(*relayconvert.ResponseStreamState)
		if !ok || state == nil {
			return nil, fmt.Errorf("invalid Claude-to-Gemini stream state %T", info.ChatToGeminiStreamState)
		}
		return state, nil
	}

	state, err := relayconvert.NewResponseStreamState(types.RelayFormatClaude, types.RelayFormatGemini, relayconvert.ResponseStreamOptions{})
	if err != nil {
		return nil, err
	}
	if info != nil {
		info.ChatToGeminiStreamState = state
	}
	return state, nil
}

func (s *Stream) sendGeminiStreamResults(c *gin.Context, results []relayconvert.ResponseResult) *types.NewAPIError {
	for _, result := range results {
		geminiResponse, ok := result.Value.(*dto.GeminiChatResponse)
		if !ok {
			return types.NewError(fmt.Errorf("expected Gemini stream response, got %T", result.Value), types.ErrorCodeBadResponseBody)
		}
		if geminiResponse == nil {
			continue
		}
		data, err := common.Marshal(geminiResponse)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		if err := helper.StringData(c, string(data)); err != nil {
			return types.NewError(err, types.ErrorCodeBadResponse, types.ErrOptionWithSkipRetry())
		}
		s.started = true
		for _, candidate := range geminiResponse.Candidates {
			if len(candidate.Content.Parts) > 0 {
				s.sentOutput = true
			}
		}
	}
	return nil
}

func countClaudeStreamBillableTools(info *relaycommon.RelayInfo, claudeResponse *dto.ClaudeResponse) {
	if claudeResponse == nil {
		return
	}
	if claudeResponse.Type == "content_block_start" && claudeResponse.ContentBlock != nil {
		countClaudeContentBlockTools(info, claudeResponse.ContentBlock)
	}
	if claudeResponse.Type == "message_delta" && claudeResponse.Usage != nil {
		// message_delta usage is cumulative, so the last report wins.
		recordClaudeServerToolUse(info, claudeResponse.Usage.ServerToolUse)
	}
}

// countClaudeContentBlockTools counts the billable tool calls of one content
// block. On a channel whose upstream prices search itself
// (WebSearchBillingKey), every web_search_tool_result that carries results
// bills one search: usage.server_tool_use replaces that count when reported,
// and it stands when a stream ends before message_delta.
func countClaudeContentBlockTools(info *relaycommon.RelayInfo, block *dto.ClaudeMediaMessage) {
	switch block.Type {
	case "tool_use":
		info.CountBillableToolCallOnce(dto.BuildInCallToolUse, block.Name, block.Id)
	case "web_search_tool_result":
		if _, delivered := block.Content.([]any); delivered && info.WebSearchBillingKey != "" {
			info.CountBillableToolCallOnce(dto.BuildInCallWebSearchCall, "", block.ToolUseId)
		}
	}
}

// recordClaudeServerToolUse bills the server tool requests Anthropic reports
// in usage.server_tool_use. Searches and fetches use the channel's own keys
// when its adaptor sets them; otherwise web_fetch, code_execution, and
// tool_search have no built-in price and bill only once an operator prices
// them.
func recordClaudeServerToolUse(info *relaycommon.RelayInfo, serverToolUse *dto.ClaudeServerToolUse) {
	if info == nil || serverToolUse == nil {
		return
	}
	for name, count := range map[string]int{
		cmp.Or(info.WebSearchBillingKey, dto.BuildInToolWebSearch): serverToolUse.WebSearchRequests,
		cmp.Or(info.WebFetchBillingKey, "web_fetch"):               serverToolUse.WebFetchRequests,
		"code_execution": serverToolUse.CodeExecutionRequests,
		"tool_search":    serverToolUse.ToolSearchRequests,
	} {
		if count > 0 {
			info.SetBillableToolCount(name, count)
		}
	}
}

// Finish handles a Claude or Bedrock stream exactly once. Once an event
// reaches the client, retrying would splice a second message into the first.
func (s *Stream) Finish(c *gin.Context, info *relaycommon.RelayInfo, streamErr *types.NewAPIError) (*dto.Usage, *types.NewAPIError) {
	clientGone := c.Request.Context().Err() != nil
	if info.RelayFormat == types.RelayFormatOpenAI && streamErr == nil && !clientGone &&
		!info.StreamStatus.EndedWithoutEvent() && info.StreamStatus.ResponseOutcome() != string(relaycommon.ResponseOutcomeCompleted) {
		// A finish reason in message_delta is not proof that the stream reached message_stop.
		streamErr = types.NewOpenAIError(fmt.Errorf("Claude stream ended before message_stop"), types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
		info.StreamStatus.MarkFailed(string(streamErr.GetErrorCode()), string(streamErr.GetErrorType()), streamErr.StatusCode)
		if !s.UsageReceived && !s.Done {
			return nil, streamErr // Do not charge an estimate for an unmetered truncated stream.
		}
	}
	// HTTP scanner failures and Bedrock reader failures both prohibit a deferred tool flush.
	if len(s.pendingGeminiStop) > 0 && streamErr == nil {
		if clientGone {
			completeClaudeStreamUsage(c, info, s.ClaudeResponseInfo)
			return s.Usage, nil
		}
		if info.StreamStatus != nil {
			switch reason := info.StreamStatus.EndReason; reason {
			case relaycommon.StreamEndReasonClientGone, relaycommon.StreamEndReasonPingFail:
				completeClaudeStreamUsage(c, info, s.ClaudeResponseInfo)
				return s.Usage, nil
			case relaycommon.StreamEndReasonScannerErr, relaycommon.StreamEndReasonTimeout, relaycommon.StreamEndReasonPanic:
				streamErr = types.NewError(fmt.Errorf("Claude stream interrupted: %s", reason), types.ErrorCodeBadResponse)
			}
		}
	}
	if streamErr != nil {
		if !s.started {
			return nil, streamErr
		}
		if !s.sentOutput {
			types.ErrOptionWithSkipRetry()(streamErr)
			return nil, streamErr
		}
		common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
		if !s.chatWriteFailed {
			helper.StreamErrorData(c, info.RelayFormat, streamErr)
		}
		completeClaudeStreamUsage(c, info, s.ClaudeResponseInfo)
		return s.Usage, nil
	}
	// A completely empty upstream response follows the channel's no-output
	// policy. A truncated event stream without usage must not bill an estimate.
	if !info.StreamStatus.EndedWithoutEvent() && !s.UsageReceived &&
		info.StreamStatus.ResponseOutcome() != string(relaycommon.ResponseOutcomeCompleted) && (!s.Done || !s.sentOutput) {
		return nil, types.NewOpenAIError(fmt.Errorf("upstream stream ended before usage was received"), types.ErrorCodeEmptyResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
	}
	completeClaudeStreamUsage(c, info, s.ClaudeResponseInfo)

	switch info.RelayFormat {
	case types.RelayFormatOpenAI:
		if clientGone {
			break
		}
		var err error
		if info.ShouldIncludeUsage {
			openAIUsage := buildOpenAIStyleUsageFromClaudeUsage(s.Usage)
			response := helper.GenerateFinalUsageResponse(s.ResponseId, s.Created, s.Model, openAIUsage)
			err = helper.ObjectData(c, response)
		}
		if err == nil {
			err = helper.StringData(c, "[DONE]")
		}
		if err != nil {
			writeErr := types.NewError(err, types.ErrorCodeBadResponse, types.ErrOptionWithSkipRetry())
			info.StreamStatus.MarkFailed(string(writeErr.GetErrorCode()), string(writeErr.GetErrorType()), writeErr.StatusCode)
			if !s.sentOutput {
				return nil, writeErr
			}
			common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, info.StreamStatus)
		}
	case types.RelayFormatGemini:
		state, err := claudeToGeminiStreamState(info)
		if err != nil {
			common.SysLog(common.LogText("error creating Gemini stream state: %s", err.Error()))
			break
		}
		// A usage-only message_delta need not produce a Chat chunk. Give
		// Gemini the final counters even when the intermediate event was skipped.
		usage := buildOpenAIStyleUsageFromClaudeUsage(s.Usage)
		state.SetUsage(&usage)
		results, err := service.FinalizeStreamResponse(c, info, state)
		if err != nil {
			common.SysLog(common.LogText("error finalizing Gemini stream response: %s", err.Error()))
			break
		}
		results = append(s.pendingGeminiStop, results...)
		s.pendingGeminiStop = nil
		if sendErr := s.sendGeminiStreamResults(c, results); sendErr != nil {
			common.SysLog(common.LogText("send final Gemini stream response failed: %s", sendErr.Error()))
		}
	}
	return s.Usage, nil
}

// completeClaudeStreamUsage fills the usage a stream left unreported from the
// streamed content and finalizes its billing usage.
func completeClaudeStreamUsage(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo) {
	// Claude input_tokens excludes cache reads and writes. A received usage
	// object, even one containing only zeros, is not missing input usage.
	// Estimate only output actually received before terminal usage, never an
	// empty stream or authoritative zero output in message_delta.
	if !claudeInfo.UsageReceived || (!claudeInfo.Done && claudeInfo.ResponseText.Len() > 0) {
		outputTokens := tokenkit.Estimate(info.UpstreamModelName, claudeInfo.ResponseText.String())
		// Include the tool_use framing beyond its name and JSON input.
		outputTokens += claudeInfo.ToolUseCount * 40
		if outputTokens > claudeInfo.Usage.CompletionTokens {
			claudeInfo.Usage.CompletionTokens = outputTokens
			common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
		}
		if !claudeInfo.UsageReceived {
			claudeInfo.Usage.PromptTokens = info.GetEstimatePromptTokens()
			common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
		}
	}
	claudeInfo.Usage.TotalTokens = claudeInfo.Usage.PromptTokens + claudeInfo.Usage.CompletionTokens
	claudeInfo.Usage.UsageSemantic = "anthropic"
	relayconvert.FinalizeClaudeStreamBillingUsage(claudeInfo)
}

func ClaudeStreamHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError) {
	stream := NewStream(c, info)
	var err *types.NewAPIError
	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		err = stream.HandleData(c, info, data)
		if err != nil {
			sr.Stop(err)
		} else if info.RelayFormat == types.RelayFormatOpenAI && info.StreamStatus.ResponseOutcome() == string(relaycommon.ResponseOutcomeCompleted) {
			sr.Done()
		}
	})
	info.StreamStatus.RequireTerminal()
	return stream.Finish(c, info, err)
}

func HandleClaudeResponseData(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo, httpResp *http.Response, data []byte) *types.NewAPIError {
	var claudeResponse dto.ClaudeResponse
	err := common.Unmarshal(data, &claudeResponse)
	if err != nil {
		return types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	if claudeError := claudeResponse.GetClaudeError(); claudeError != nil && claudeError.Type != "" {
		return types.WithClaudeError(*claudeError, http.StatusInternalServerError)
	}
	info.ObserveResponseModel(claudeResponse.Model)
	maybeMarkClaudeRefusal(c, info, claudeResponse.StopReason)
	if claudeInfo.Usage == nil {
		claudeInfo.Usage = &dto.Usage{}
	}
	if claudeResponse.Usage != nil {
		claudeInfo.Usage.PromptTokens = claudeResponse.Usage.InputTokens
		claudeInfo.Usage.CompletionTokens = claudeResponse.Usage.OutputTokens
		claudeInfo.Usage.TotalTokens = claudeResponse.Usage.InputTokens + claudeResponse.Usage.OutputTokens
		claudeInfo.Usage.UsageSemantic = "anthropic"
		claudeInfo.Usage.BillingUsage = dto.CloneBillingUsage(claudeResponse.Usage.BillingUsage)
		if claudeInfo.Usage.BillingUsage == nil {
			claudeInfo.Usage.BillingUsage = dto.NewClaudeMessagesBillingUsage(claudeResponse.Usage)
		}
		claudeInfo.Usage.PromptTokensDetails.CachedTokens = claudeResponse.Usage.CacheReadInputTokens
		claudeInfo.Usage.PromptTokensDetails.CachedCreationTokens = claudeResponse.Usage.CacheCreationInputTokens
		claudeInfo.Usage.ClaudeCacheCreation5mTokens = claudeResponse.Usage.GetCacheCreation5mTokens()
		claudeInfo.Usage.ClaudeCacheCreation1hTokens = claudeResponse.Usage.GetCacheCreation1hTokens()
		claudeInfo.Usage.CompletionTokenDetails.ReasoningTokens = claudeResponse.Usage.GetThinkingTokens()
	}
	info.Generation.HasOutput = claudeResponse.Completion != ""
	info.Generation.JSONUnfinished = claudeResponse.Type == "error" || claudeResponse.StopReason == "" || claudeResponse.StopReason == "error"
	for i := range claudeResponse.Content {
		block := &claudeResponse.Content[i]
		countClaudeContentBlockTools(info, block)
		info.Generation.HasOutput = info.Generation.HasOutput || claudeBlockHasOutput(block)
	}
	if claudeResponse.Usage != nil {
		recordClaudeServerToolUse(info, claudeResponse.Usage.ServerToolUse)
		if claudeResponse.Usage.BillingUsage != nil {
			service.EstimateForwardedOutput(info, claudeInfo.Usage, func() string {
				var text strings.Builder
				text.WriteString(claudeResponse.Completion)
				for i := range claudeResponse.Content {
					block := &claudeResponse.Content[i]
					text.WriteString(block.GetText())
					if block.Thinking != nil {
						text.WriteString(*block.Thinking)
					}
				}
				return text.String()
			})
		}
	}

	var responseData []byte
	switch info.RelayFormat {
	case types.RelayFormatOpenAI:
		openaiResponse := ResponseClaude2OpenAI(&claudeResponse)
		openaiResponse.Usage = buildOpenAIStyleUsageFromClaudeUsage(claudeInfo.Usage)
		responseData, err = common.Marshal(openaiResponse)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}
	case types.RelayFormatOpenAIResponses:
		convertResult, err := service.ConvertResponse(c, info, types.RelayFormatOpenAIResponses, &claudeResponse)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		responsesResponse, ok := convertResult.Value.(*dto.OpenAIResponsesResponse)
		if !ok {
			return types.NewError(fmt.Errorf("expected OpenAI Responses response, got %T", convertResult.Value), types.ErrorCodeBadResponseBody)
		}
		if responseID := helper.GetResponseID(c); responseID != "" {
			responsesResponse.ID = responseID
		}
		responseData, err = common.Marshal(responsesResponse)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}
	case types.RelayFormatClaude:
		responseData = data
	case types.RelayFormatGemini:
		{
			convertResult, convertErr := service.ConvertResponse(c, info, types.RelayFormatGemini, &claudeResponse)
			if convertErr != nil {
				return types.NewError(convertErr, types.ErrorCodeBadResponseBody)
			}
			geminiResponse, ok := convertResult.Value.(*dto.GeminiChatResponse)
			if !ok {
				return types.NewError(fmt.Errorf("expected Gemini generateContent response, got %T", convertResult.Value), types.ErrorCodeBadResponseBody)
			}
			responseData, err = common.Marshal(geminiResponse)
			if err != nil {
				return types.NewError(err, types.ErrorCodeBadResponseBody)
			}
		}
	}

	service.IOCopyBytesGracefully(c, httpResp, responseData)
	return nil
}

func ClaudeHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	claudeInfo := &ClaudeResponseInfo{
		ResponseId:   helper.GetResponseID(c),
		Created:      common.GetTimestamp(),
		Model:        info.UpstreamModelName,
		ResponseText: strings.Builder{},
		Usage:        &dto.Usage{},
	}
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	logger.LogDebug(c, "responseBody: %s", responseBody)
	handleErr := HandleClaudeResponseData(c, info, claudeInfo, resp, responseBody)
	if handleErr != nil {
		return nil, handleErr
	}
	return claudeInfo.Usage, nil
}
