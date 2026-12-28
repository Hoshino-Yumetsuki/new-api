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
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusBadGateway)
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
	usage := completeConvertedResponsesUsage(c, info, info.Generation.Usage, func() string {
		return service.ExtractOutputTextFromResponses(frame.Response)
	})
	if apiErr := writeConvertedResponsesJSON(c, info, resp, frame.Response, usage); apiErr != nil {
		return nil, apiErr
	}
	service.ApplyResponsesToolUsage(info, frame.Response, raw)
	return usage, nil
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
	service.ObserveResponsesJSONUsage(info, &reply.OpenAIResponsesResponse, body)
	frame := &responsesFrame{ResponsesStreamResponse: dto.ResponsesStreamResponse{
		Type: "response.completed", Response: &reply.OpenAIResponsesResponse,
	}, StatusCode: reply.StatusCode}
	return frame, body, frame.validate(c)
}

func writeConvertedResponsesJSON(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response, response *dto.OpenAIResponsesResponse, usage *dto.Usage) *types.NewAPIError {
	if responseID := helper.GetResponseID(c); responseID != "" {
		response.ID = responseID
	}
	response.Usage = relayconvert.UsageFromChatUsage(usage)
	if details := usage.OutputTokensDetails; details != nil {
		response.Usage.OutputTokensDetails = details
	}
	result, err := service.ConvertResponse(c, info, info.RelayFormat, response)
	if err != nil {
		return types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusBadGateway)
	}
	if message, ok := result.Value.(*dto.ClaudeResponse); ok && message.StopReason == "end_turn" && len(message.Content) == 1 && message.Content[0].Type == "text" && message.Content[0].GetText() == "" {
		return types.NewOpenAIError(fmt.Errorf("%s", i18n.T(c, i18n.MsgRelayUpstreamNoOutput)), types.ErrorCodeEmptyResponse, http.StatusBadGateway)
	}
	body, err := common.Marshal(result.Value)
	if err != nil {
		return types.NewOpenAIError(err, types.ErrorCodeJsonMarshalFailed, http.StatusInternalServerError)
	}
	resp.Header.Del("Content-Type")
	c.Header("Content-Type", "application/json")
	service.IOCopyBytesGracefully(c, resp, body)
	return nil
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

// A cancelled generation must not be restarted on another channel.
func cancelledResponsesError() *types.NewAPIError {
	return types.NewOpenAIError(fmt.Errorf("upstream response cancelled"), types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
}

func responsesStreamAPIError(event *dto.ResponsesStreamResponse) *types.NewAPIError {
	kind := event.FailureType()
	if kind == dto.ResponsesEventCancelled {
		return cancelledResponsesError()
	}
	detail := types.OpenAIError{Code: event.Code, Message: event.Message, Param: event.Param}
	status := http.StatusInternalServerError
	if kind != "error" {
		status = http.StatusBadGateway
	}
	if event.Response != nil {
		if nested := event.Response.GetOpenAIError(); nested != nil && (nested.Type != "" || nested.Message != "") {
			if nested.Type != "" && kind != "error" {
				return types.WithOpenAIError(*nested, status)
			}
			detail = *nested
		}
	}
	// Provider diagnostics are for the client, not for fee or retry policy.
	failure := fmt.Errorf("responses stream error: %s", kind)
	if detail.Code == nil || detail.Code == "" {
		detail.Code = string(types.ErrorCodeBadResponse)
	}
	if detail.Message == "" {
		detail.Message = failure.Error()
	}
	return types.NewOpenAIError(failure, types.ErrorCodeBadResponse, status, types.ErrOptionWithClientDetail(detail))
}

func (f *responsesFrame) validate(c *gin.Context) *types.NewAPIError {
	if f.FailureType() == dto.ResponsesEventCancelled {
		return cancelledResponsesError()
	}
	upstream := dto.GetOpenAIError(f.Error)
	if upstream == nil && f.Response != nil && !f.IsFailure() {
		upstream = f.Response.GetOpenAIError()
	}
	if upstream != nil || f.Type == "upstream_error" {
		if upstream == nil {
			upstream = &types.OpenAIError{Type: f.Type, Code: f.Code, Message: f.Message}
		}
		if upstream.Message == "" {
			upstream.Message = i18n.T(c, i18n.MsgRelayUpstreamStreamInterrupted)
		}
		status := f.StatusCode
		if status < 400 || status > 599 {
			status = http.StatusBadGateway
		}
		return types.WithOpenAIError(*upstream, status)
	}
	if f.IsFailure() {
		err := responsesStreamAPIError(&f.ResponsesStreamResponse)
		if f.StatusCode >= 400 && f.StatusCode <= 599 {
			err.StatusCode = f.StatusCode
		}
		return err
	}
	var status string
	if f.Response != nil && len(f.Response.Status) != 0 && common.Unmarshal(f.Response.Status, &status) != nil {
		return interruptedResponsesError(c)
	}
	if f.Type == "" {
		return interruptedResponsesError(c)
	}
	if f.IsTerminal() {
		if f.Response == nil && f.Type != "response.incomplete" {
			return interruptedResponsesError(c)
		}
		if status != "" && status != "completed" && status != "incomplete" {
			return interruptedResponsesError(c)
		}
	}
	if f.Type == "response.incomplete" && f.Response != nil {
		f.Response.MarkIncomplete()
	}
	return nil
}

func decodeResponsesFrame(c *gin.Context, info *relaycommon.RelayInfo, billing *service.ResponsesUsageAccumulator, data string) (*responsesFrame, *types.NewAPIError) {
	var frame responsesFrame
	if err := common.UnmarshalJsonStr(data, &frame); err != nil {
		return nil, interruptedResponsesError(c)
	}
	apiErr := frame.validate(c)
	if apiErr == nil || frame.IsFailure() || frame.Error != nil {
		if frame.Usage != nil && (frame.Response == nil || frame.Response.Usage == nil) {
			if frame.Response == nil {
				frame.Response = &dto.OpenAIResponsesResponse{}
			}
			frame.Response.Usage = frame.Usage
		}
		event := &frame.ResponsesStreamResponse
		if apiErr != nil && !event.IsFailure() {
			// Compatible gateways may send a Chat-style SSE error envelope.
			failure := *event
			failure.Type = "error"
			event = &failure
		}
		billing.Observe(event, common.StringToByteSlice(data))
	}
	if apiErr != nil && frame.FailureType() != dto.ResponsesEventCancelled {
		info.StreamStatus.MarkFailed(string(apiErr.GetErrorCode()), apiErr.ToOpenAIError().Type, apiErr.StatusCode)
	}
	return &frame, apiErr
}

func OaiResponsesToChatBufferedStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusBadGateway)
	}
	defer service.CloseResponseBodyGracefully(resp)
	info.StreamStatus = relaycommon.NewStreamStatus()
	info.StreamStatus.RequireTerminal()
	output := relayconvert.NewResponsesBufferedAccumulator()
	// Only Chat can return a custom invocation and its result as custom.
	output.SkipCustomToolRecovery = info.RelayFormat != types.RelayFormatOpenAI
	billing := service.NewBufferedResponsesUsageAccumulator(info)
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
		frame, apiErr := decodeResponsesFrame(c, info, billing, data)
		if apiErr != nil {
			var partial *dto.OpenAIResponsesResponse
			if frame != nil {
				partial = frame.Response
			}
			if partial == nil {
				partial = &dto.OpenAIResponsesResponse{}
			}
			output.SupplementResponseOutput(partial)
			billing.BufferedUsage(partial)
			return nil, apiErr
		}
		if frame.IsTerminal() {
			if frame.Response == nil { // An incomplete event can omit its snapshot.
				frame.Response = &dto.OpenAIResponsesResponse{}
				frame.Response.MarkIncomplete()
			}
			output.SupplementResponseOutput(frame.Response)
			usage := billing.BufferedUsage(frame.Response)
			if billing.OutputEstimated {
				common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
			}
			if apiErr := writeConvertedResponsesJSON(c, info, resp, frame.Response, usage); apiErr != nil {
				return nil, apiErr
			}
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonDone, nil)
			return billing.Finish(), nil
		}
		output.ProcessEvent(&frame.ResponsesStreamResponse)
	}
	// [DONE] is a transport sentinel, not a Responses completion.
	info.StreamStatus.MarkFailed(string(types.ErrorCodeBadResponse), "", http.StatusBadGateway)
	partial := &dto.OpenAIResponsesResponse{}
	output.SupplementResponseOutput(partial)
	billing.BufferedUsage(partial)
	if err := scanner.Err(); err != nil {
		info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonScannerErr, err)
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusBadGateway)
	}
	info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonEOF, nil)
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
	var terminal, writeFailed, sent bool
	var usage *dto.Usage
	billing := service.NewResponsesUsageAccumulator(info)
	jsonResponse := strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "json")
	settledUsage := func() *dto.Usage {
		if !jsonResponse {
			usage = billing.BufferedUsage(nil)
			if billing.OutputEstimated {
				common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
			}
		} else {
			usage = info.Generation.Usage
		}
		return completeConvertedResponsesUsage(c, info, usage, state.UsageText)
	}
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
		terminal = frame.IsTerminal()
		if terminal {
			if info.RelayFormat == types.RelayFormatClaude && state.UsageText() == "" && info.StreamStatus.ResponseOutcome() != string(relaycommon.ResponseOutcomeIncomplete) {
				streamErr = types.NewOpenAIError(fmt.Errorf("%s", i18n.T(c, i18n.MsgRelayUpstreamNoOutput)), types.ErrorCodeEmptyResponse, http.StatusBadGateway)
				return false
			}
			usage = settledUsage()
			state.SetUsage(usage)
		}
		return write(results)
	}
	if jsonResponse {
		// A provider may ignore stream:true. Deliver its snapshot using the
		// requested wire protocol, never JSON after an SSE keepalive.
		frame, raw, apiErr := readResponsesJSON(c, info, resp)
		if apiErr != nil {
			return nil, apiErr
		}
		info.StreamStatus = relaycommon.NewStreamStatus()
		service.ObserveResponsesOutcome(info, &frame.ResponsesStreamResponse)
		helper.SetEventStreamHeaders(c)
		if hasResponsesOutputItem(frame.Response) {
			info.SetFirstResponseTime()
		}
		if consume(frame) {
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonDone, nil)
			service.ApplyResponsesToolUsage(info, frame.Response, raw)
		}
	} else {
		helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
			frame, apiErr := decodeResponsesFrame(c, info, billing, data)
			if apiErr != nil {
				streamErr = apiErr
				if info.StreamStatus.ResponseOutcome() == string(relaycommon.ResponseOutcomeCancelled) {
					sr.Done()
				} else {
					sr.Stop(apiErr)
				}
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
		if status.ResponseOutcome() != string(relaycommon.ResponseOutcomeCancelled) {
			status.MarkFailed(string(streamErr.GetErrorCode()), streamErr.ToOpenAIError().Type, streamErr.StatusCode)
		}
		if !chargeEmpty && (!sent || state.UsageText() == "") {
			if !jsonResponse {
				// Record the snapshot for diagnostics without billing any tool calls.
				billing.BufferedUsage(nil)
			}
			if sent || clientGone {
				types.ErrOptionWithSkipRetry()(streamErr)
			}
			return nil, streamErr
		}
		// Never retry a partial answer or append a successful finish to it.
		if !clientGone {
			helper.StreamErrorEvent(c, info.RelayFormat, streamErr.ForClient())
		}
		usage = settledUsage()
		if !jsonResponse {
			billing.Finish()
		}
		return usage, nil
	}
	if !jsonResponse {
		billing.Finish()
	}
	if clientGone {
		if usage == nil {
			usage = settledUsage()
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
		var err error
		if info.ShouldIncludeUsage {
			err = helper.ObjectData(c, helper.GenerateFinalUsageResponse(id, created, info.UpstreamModelName, *usage))
		}
		if err == nil {
			err = helper.StringData(c, "[DONE]")
		}
		if err != nil && c.Request.Context().Err() == nil {
			return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponse, http.StatusInternalServerError, types.ErrOptionWithSkipRetry())
		}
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

func completeConvertedResponsesUsage(c *gin.Context, info *relaycommon.RelayInfo, usage *dto.Usage, outputText func() string) *dto.Usage {
	if usage == nil {
		return service.ResponseText2Usage(c, outputText(), info.UpstreamModelName, info.GetEstimatePromptTokens())
	}
	if usage.CompletionTokens != 0 && usage.PromptTokens != 0 {
		return usage
	}
	out := *usage
	if out.CompletionTokens == 0 {
		if text := outputText(); text != "" {
			if native, ok := out.BillingUsage.CanonicalUsage(); ok && native.CompletionTokens > 0 {
				out.CompletionTokens = native.CompletionTokens
			} else {
				estimate := service.ResponseText2Usage(c, text, info.UpstreamModelName, info.GetEstimatePromptTokens())
				out.CompletionTokens = estimate.CompletionTokens
				out.BillingUsage = dto.CloneBillingUsageWithEstimatedCompletion(out.BillingUsage, out.CompletionTokens)
			}
		}
	}
	if out.PromptTokens == 0 {
		out.PromptTokens = info.GetEstimatePromptTokens()
	}
	out.TotalTokens = max(out.TotalTokens, out.PromptTokens+out.CompletionTokens)
	return &out
}
