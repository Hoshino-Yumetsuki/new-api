package openai

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

func OaiResponsesToChatHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	if info.IsStream {
		return OaiResponsesToChatStreamHandler(c, info, resp)
	}
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		return OaiResponsesToChatBufferedStreamHandler(c, info, resp)
	}
	defer service.CloseResponseBodyGracefully(resp)
	frame, raw, apiErr := readResponsesJSON(c, info, resp)
	if apiErr != nil {
		return nil, apiErr
	}
	usage, apiErr := writeConvertedResponsesJSON(c, info, resp, frame.Response)
	if apiErr == nil {
		service.ApplyResponsesToolUsage(info, frame.Response, raw)
	}
	return usage, apiErr
}

func readResponsesJSON(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*responsesFrame, []byte, *types.NewAPIError) {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusBadGateway)
	}
	var reply struct {
		dto.OpenAIResponsesResponse
		StatusCode int `json:"status_code"`
	}
	if err := common.Unmarshal(body, &reply); err != nil {
		return nil, nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusBadGateway)
	}
	info.ObserveResponseModel(reply.Model)
	frame := &responsesFrame{ResponsesStreamResponse: dto.ResponsesStreamResponse{
		Type: "response.completed", Response: &reply.OpenAIResponsesResponse,
	}, StatusCode: reply.StatusCode}
	return frame, body, frame.validate(c)
}

func writeConvertedResponsesJSON(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response, response *dto.OpenAIResponsesResponse) (*dto.Usage, *types.NewAPIError) {
	if responseID := helper.GetResponseID(c); responseID != "" {
		response.ID = responseID
	}

	usage := relayconvert.UsageFromResponsesUsage(response.Usage)
	if usage == nil || usage.TotalTokens == 0 {
		text := service.ExtractOutputTextFromResponses(response)
		usage = service.ResponseText2Usage(c, text, info.UpstreamModelName, info.GetEstimatePromptTokens())
		response.Usage = relayconvert.UsageFromChatUsage(usage)
	}

	result, err := service.ConvertResponse(c, info, info.RelayFormat, response)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusBadGateway)
	}
	if message, ok := result.Value.(*dto.ClaudeResponse); ok && message.StopReason == "end_turn" && len(message.Content) == 1 && message.Content[0].Type == "text" && message.Content[0].GetText() == "" {
		return nil, types.NewOpenAIError(fmt.Errorf("%s", i18n.T(c, i18n.MsgRelayUpstreamNoOutput)), types.ErrorCodeEmptyResponse, http.StatusBadGateway)
	}
	if result.Usage != nil && result.Usage.TotalTokens != 0 {
		usage = result.Usage
	}
	body, err := common.Marshal(result.Value)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeJsonMarshalFailed, http.StatusInternalServerError)
	}
	resp.Header.Del("Content-Type")
	c.Header("Content-Type", "application/json")
	service.IOCopyBytesGracefully(c, resp, body)
	return usage, nil
}

type responsesFrame struct {
	dto.ResponsesStreamResponse
	Error      any        `json:"error"`
	StatusCode int        `json:"status_code"`
	Usage      *dto.Usage `json:"usage"`
}

func interruptedResponsesError(c *gin.Context) *types.NewAPIError {
	return types.NewOpenAIError(fmt.Errorf("%s", i18n.T(c, i18n.MsgRelayUpstreamStreamInterrupted)), types.ErrorCodeBadResponse, http.StatusBadGateway)
}

func (f *responsesFrame) terminal() bool {
	return f.Type == "response.completed" || f.Type == "response.done" || f.Type == "response.incomplete"
}

func (f *responsesFrame) validate(c *gin.Context) *types.NewAPIError {
	upstream := dto.GetOpenAIError(f.Error)
	var status string
	if f.Response != nil {
		if upstream == nil {
			upstream = f.Response.GetOpenAIError()
		}
		if len(f.Response.Status) != 0 && common.Unmarshal(f.Response.Status, &status) != nil {
			return interruptedResponsesError(c)
		}
	}
	if upstream == nil && (status == "failed" || status == "cancelled" || status == "canceled") {
		upstream = &types.OpenAIError{Type: "response." + status, Code: f.Code, Message: f.Message}
	}
	if upstream == nil {
		switch f.Type {
		case "error", "upstream_error", "response.error", "response.failed", "response.cancelled", "response.canceled":
			upstream = &types.OpenAIError{Type: f.Type, Code: f.Code, Message: f.Message}
		case "":
			return interruptedResponsesError(c)
		default:
			if !f.terminal() {
				return nil
			}
			if f.Response == nil || (status != "" && status != "completed" && status != "incomplete") {
				return interruptedResponsesError(c)
			}
			if f.Type == "response.incomplete" && status == "" {
				f.Response.Status = []byte(`"incomplete"`)
			}
			return nil
		}
	}
	if upstream.Message == "" {
		upstream.Message = i18n.T(c, i18n.MsgRelayUpstreamStreamInterrupted)
	}
	statusCode := f.StatusCode
	if statusCode < 400 || statusCode > 599 {
		statusCode = http.StatusBadGateway
	}
	return types.WithOpenAIError(*upstream, statusCode)
}

func decodeResponsesFrame(c *gin.Context, info *relaycommon.RelayInfo, data string) (*responsesFrame, *types.NewAPIError) {
	var frame responsesFrame
	if err := common.UnmarshalJsonStr(data, &frame); err != nil {
		return nil, interruptedResponsesError(c)
	}
	if frame.Response != nil {
		info.ObserveResponseModel(frame.Response.Model)
	}
	apiErr := frame.validate(c)
	service.ObserveResponsesOutcome(info, &frame.ResponsesStreamResponse)
	return &frame, apiErr
}

func OaiResponsesToChatBufferedStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusBadGateway)
	}
	defer service.CloseResponseBodyGracefully(resp)
	info.StreamStatus = relaycommon.NewStreamStatus()
	info.StreamStatus.RequireTerminal()
	accumulator := relayconvert.NewResponsesBufferedAccumulator()
	var tools service.ResponsesToolUsage
	scanner := helper.NewStreamScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "event:") {
			_, line, _ = strings.Cut(line, "data:")
		} else if data, ok := strings.CutPrefix(line, "data:"); ok {
			line = data
		} else {
			continue
		}
		data := strings.TrimSpace(line)
		if data == "" {
			continue
		}
		if data == "[DONE]" {
			break
		}
		frame, apiErr := decodeResponsesFrame(c, info, data)
		if apiErr != nil {
			info.StreamStatus.MarkFailed(string(apiErr.GetErrorCode()), apiErr.ToOpenAIError().Type, apiErr.StatusCode)
			return nil, apiErr
		}
		tools.Observe(info, &frame.ResponsesStreamResponse, common.StringToByteSlice(data))
		if frame.terminal() {
			accumulator.SupplementResponseOutput(frame.Response)
			usage, apiErr := writeConvertedResponsesJSON(c, info, resp, frame.Response)
			if apiErr == nil {
				tools.Commit(info)
			}
			return usage, apiErr
		}
		accumulator.ProcessEvent(&frame.ResponsesStreamResponse)
	}
	// [DONE] is a transport sentinel, not a Responses completion.
	info.StreamStatus.MarkFailed(string(types.ErrorCodeBadResponse), "", http.StatusBadGateway)
	if err := scanner.Err(); err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusBadGateway)
	}
	return nil, interruptedResponsesError(c)
}

func OaiResponsesToChatStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusBadGateway)
	}
	defer service.CloseResponseBodyGracefully(resp)
	id, created := helper.GetResponseID(c), time.Now().Unix()
	state, err := relayconvert.NewResponseStreamState(types.RelayFormatOpenAIResponses, info.RelayFormat, relayconvert.ResponseStreamOptions{
		ID: id, Model: info.UpstreamModelName, Created: created, IncludeUsage: info.RelayFormat == types.RelayFormatGemini,
	})
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}
	var streamErr *types.NewAPIError
	var failedUsage *dto.Usage
	var tools service.ResponsesToolUsage
	var terminal, writeFailed, sent bool
	var usage *dto.Usage
	write := func(results []relayconvert.ResponseResult) bool {
		for _, result := range results {
			var err error
			switch value := result.Value.(type) {
			case dto.ChatCompletionsStreamResponse:
				err = sendStreamData(c, info, &value)
			case *dto.ChatCompletionsStreamResponse:
				err = sendStreamData(c, info, value)
			case *dto.ClaudeResponse:
				if value.Type == "message_delta" && usage != nil && (value.Usage == nil || value.Usage.OutputTokens == 0) {
					value.Usage = relayconvert.ClaudeUsageFromOpenAI(usage)
				}
				err = helper.ClaudeData(c, *value)
			case dto.ClaudeResponse:
				err = helper.ClaudeData(c, value)
			case dto.GeminiChatResponse, *dto.GeminiChatResponse:
				err = helper.ObjectData(c, value)
			default:
				err = fmt.Errorf("unsupported converted stream response type %T", result.Value)
			}
			if err != nil {
				writeFailed = true
				if c.Request.Context().Err() != nil {
					info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, err)
				} else {
					streamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError, types.ErrOptionWithSkipRetry())
				}
				return false
			}
			sent = true
		}
		return true
	}
	consume := func(frame *responsesFrame) bool {
		results, err := service.ConvertStreamResponseChunk(c, info, state, &frame.ResponsesStreamResponse)
		if err != nil {
			streamErr = types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusBadGateway)
			return false
		}
		terminal = frame.terminal()
		if terminal {
			if info.RelayFormat == types.RelayFormatClaude && state.UsageText() == "" && info.StreamStatus.ResponseOutcome() != string(relaycommon.ResponseOutcomeIncomplete) {
				streamErr = types.NewOpenAIError(fmt.Errorf("%s", i18n.T(c, i18n.MsgRelayUpstreamNoOutput)), types.ErrorCodeEmptyResponse, http.StatusBadGateway)
				return false
			}
			usage = convertedResponsesUsage(c, info, state, nil)
			state.SetUsage(usage)
		}
		return write(results)
	}
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "json") {
		// A provider may ignore stream:true. Deliver its single snapshot using
		// the requested wire protocol, never JSON after an SSE keepalive.
		frame, raw, apiErr := readResponsesJSON(c, info, resp)
		if apiErr != nil {
			return nil, apiErr
		}
		info.StreamStatus = relaycommon.NewStreamStatus()
		service.ObserveResponsesOutcome(info, &frame.ResponsesStreamResponse)
		tools.Observe(info, &frame.ResponsesStreamResponse, raw)
		helper.SetEventStreamHeaders(c)
		if hasResponsesOutputItem(frame.Response) {
			info.SetFirstResponseTime()
		}
		if consume(frame) {
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonDone, nil)
		}
	} else {
		helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
			frame, apiErr := decodeResponsesFrame(c, info, data)
			if frame != nil {
				tools.Observe(info, &frame.ResponsesStreamResponse, common.StringToByteSlice(data))
			}
			if apiErr != nil {
				streamErr = apiErr
				if frame != nil {
					failedUsage = frame.Usage
					if frame.Response != nil && frame.Response.Usage != nil {
						failedUsage = frame.Response.Usage
					}
				}
				sr.Stop(apiErr)
				return
			}
			if !consume(frame) {
				stopStream(sr, streamErr)
			} else if terminal {
				sr.Done()
			}
		}, helper.WithFirstResponsePredicate(hasResponsesOutput))
	}
	status := info.StreamStatus
	status.RequireTerminal()
	common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, status)
	if writeFailed && streamErr != nil {
		return nil, streamErr
	}
	clientGone := status.EndReason == relaycommon.StreamEndReasonClientGone || c.Request.Context().Err() != nil
	var chargeEmpty bool
	if !terminal && streamErr == nil && !clientGone {
		if status.EndedWithoutEvent() {
			var frame chatStreamFrame
			if text := status.NonEventText(); text != "" && common.UnmarshalJsonStr(text, &frame) == nil {
				streamErr = frame.upstreamError()
			}
			if streamErr == nil {
				if info.ChannelSetting.NoChargeEmptyFailure {
					return &dto.Usage{}, nil // WaiveEmptyStreamFailure handles the channel's refund policy.
				}
				chargeEmpty = true
				streamErr = types.NewOpenAIError(fmt.Errorf("%s", i18n.T(c, i18n.MsgRelayUpstreamNoOutput)), types.ErrorCodeEmptyResponse, http.StatusBadGateway)
			}
		}
		if streamErr == nil {
			streamErr = interruptedResponsesError(c)
		}
	}
	if streamErr != nil {
		status.MarkFailed(string(streamErr.GetErrorCode()), streamErr.ToOpenAIError().Type, streamErr.StatusCode)
		if state.UsageText() == "" && !chargeEmpty {
			if sent || clientGone {
				types.ErrOptionWithSkipRetry()(streamErr)
			}
			return nil, streamErr
		}
		// Never retry a partial answer or append a successful finish to it.
		if !clientGone {
			helper.StreamErrorData(c, info.RelayFormat, streamErr)
		}
		tools.Commit(info)
		return convertedResponsesUsage(c, info, state, failedUsage), nil
	}
	tools.Commit(info)
	if clientGone {
		if usage == nil {
			usage = convertedResponsesUsage(c, info, state, nil)
		}
		return usage, nil
	}
	final, err := service.FinalizeStreamResponse(c, info, state)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError, types.ErrOptionWithSkipRetry())
	}
	if !write(final) {
		return usage, streamErr
	}
	if info.RelayFormat == types.RelayFormatOpenAI {
		if info.ShouldIncludeUsage {
			if err := helper.ObjectData(c, helper.GenerateFinalUsageResponse(id, created, info.UpstreamModelName, *usage)); err != nil {
				if c.Request.Context().Err() != nil {
					return usage, nil
				}
				return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError, types.ErrOptionWithSkipRetry())
			}
		}
		helper.Done(c)
	}
	return usage, nil
}

func hasResponsesOutput(data string) bool {
	var event dto.ResponsesStreamResponse
	if common.UnmarshalJsonStr(data, &event) != nil {
		return false
	}
	if event.Delta != "" || (event.Text != nil && *event.Text != "") || (event.Refusal != nil && *event.Refusal != "") {
		return true
	}
	if (event.Arguments != nil && *event.Arguments != "") || (event.Input != nil && *event.Input != "") || hasNonEmptyJSONValue(event.Annotation) {
		return true
	}
	if event.Part != nil && (event.Part.Text != "" || event.Part.Refusal != "" || len(event.Part.Annotations) > 0) {
		return true
	}
	if event.Item != nil && hasResponsesItemOutput(event.Item) {
		return true
	}
	return event.Response != nil && hasResponsesOutputItem(event.Response)
}

func hasResponsesOutputItem(response *dto.OpenAIResponsesResponse) bool {
	for i := range response.Output {
		if hasResponsesItemOutput(&response.Output[i]) {
			return true
		}
	}
	return false
}

func hasResponsesItemOutput(item *dto.ResponsesOutput) bool {
	if item.Name != "" || item.Result != "" || hasNonEmptyJSONValue(item.Arguments) || hasNonEmptyJSONValue(item.Input) {
		return true
	}
	for _, part := range item.Content {
		if part.Text != "" || part.Refusal != "" || len(part.Annotations) > 0 {
			return true
		}
	}
	for _, part := range item.Summary {
		if part.Text != "" {
			return true
		}
	}
	return false
}

func convertedResponsesUsage(c *gin.Context, info *relaycommon.RelayInfo, state *relayconvert.ResponseStreamState, failed *dto.Usage) *dto.Usage {
	usage := state.Usage()
	if failed != nil {
		usage = dto.MergeUsageNonZero(usage, relayconvert.UsageFromResponsesUsage(failed))
	}
	if usage == nil || usage.TotalTokens == 0 {
		return service.ResponseText2Usage(c, state.UsageText(), info.UpstreamModelName, info.GetEstimatePromptTokens())
	}
	if usage.CompletionTokens == 0 && state.UsageText() != "" {
		estimate := service.ResponseText2Usage(c, state.UsageText(), info.UpstreamModelName, info.GetEstimatePromptTokens())
		usage.CompletionTokens = estimate.CompletionTokens
		usage.BillingUsage = dto.CloneBillingUsageWithEstimatedCompletion(usage.BillingUsage, usage.CompletionTokens)
	}
	if usage.PromptTokens == 0 && usage.CompletionTokens != 0 {
		usage.PromptTokens = info.GetEstimatePromptTokens()
	}
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	return usage
}
