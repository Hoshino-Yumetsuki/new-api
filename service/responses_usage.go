package service

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/tokenkit"
	"github.com/samber/lo"
)

// ResponsesUsageAccumulator owns the accounting facts for one Responses stream.
// HTTP SSE and WebSocket transports feed the same events into it, then settle
// Finish's usage through the normal text billing path, including interrupted
// streams. Observe and Finish must be called by the same stream owner.
type ResponsesUsageAccumulator struct {
	info       *relaycommon.RelayInfo
	usage      *dto.Usage
	outputText strings.Builder
	buffered   *bufferedResponseDeltas
	tools      ResponsesToolUsage
	started    bool
	failed     bool
	finished   bool
	// OutputEstimated distinguishes a local stream count from a reported
	// snapshot when the terminal response omitted usage.
	OutputEstimated bool
}

func NewResponsesUsageAccumulator(info *relaycommon.RelayInfo) *ResponsesUsageAccumulator {
	return &ResponsesUsageAccumulator{info: info, usage: &dto.Usage{}}
}

// Buffered streams can supply answer text only in output_item.done. Keep the
// other generated deltas separate so replacing the answer never loses them.
type bufferedResponseDeltas struct {
	reasoning         strings.Builder
	other             strings.Builder
	terminalReasoning string
}

func NewBufferedResponsesUsageAccumulator(info *relaycommon.RelayInfo) *ResponsesUsageAccumulator {
	a := NewResponsesUsageAccumulator(info)
	a.buffered = &bufferedResponseDeltas{}
	return a
}

// Decode 先记录原始 Responses 事件再交给转换器。WebSocket 已解析外层信封，
// 直接调用同一个 Observe，不能根据转换器补出的 completed 事件结算。
func (a *ResponsesUsageAccumulator) Decode(data string) (*dto.ResponsesStreamResponse, error) {
	var event dto.ResponsesStreamResponse
	if err := common.UnmarshalJsonStr(data, &event); err != nil {
		return nil, err
	}
	a.Observe(&event, common.StringToByteSlice(data))
	return &event, nil
}

// ObserveResponsesJSON 在下游转换前记录原生用量、工具调用和输出。
func ObserveResponsesJSON(info *relaycommon.RelayInfo, response *dto.OpenAIResponsesResponse, raw []byte) {
	ObserveResponsesJSONUsage(info, response, raw)
	ApplyResponsesToolUsage(info, response, raw)
}

// ObserveResponsesJSONUsage records usage and generation facts without committing
// tools, so an upstream error can be classified before deciding whether to retry.
func ObserveResponsesJSONUsage(info *relaycommon.RelayInfo, response *dto.OpenAIResponsesResponse, raw []byte) {
	info.ObserveResponseModel(response.Model)
	// Background requests can return empty output while queued or in progress.
	status := response.StatusString()
	info.Generation.JSONUnfinished = status == "" || status == "failed" || status == "incomplete"
	info.Generation.HasOutput = responsesHaveOutput(response, raw, "output.")
	if responsesRejected(response) {
		info.PerformanceBusinessRejection = true
	}
	info.Generation.Usage = &dto.Usage{}
	ApplyResponsesUsage(info.Generation.Usage, response.Usage)
	if response.Usage != nil {
		observeOpenAIUsageFields(&info.Generation.OpenAIFields, info.Generation.Usage, ojson.GetBytes(raw, "usage"))
		EstimateForwardedOutput(info, info.Generation.Usage, func() string {
			return relayconvert.ExtractOutputTextFromResponses(response)
		})
	}
}

// ApplyResponsesToolUsage records the tool charges for a complete Responses body.
// ObserveResponsesJSON already includes this accounting.
func ApplyResponsesToolUsage(info *relaycommon.RelayInfo, response *dto.OpenAIResponsesResponse, raw []byte) {
	var tools ResponsesToolUsage
	tools.Observe(info, &dto.ResponsesStreamResponse{Type: "response.completed", Response: response}, raw)
	tools.Commit(info)
}

// ResponsesToolUsage reconciles output_item.done with the final snapshot.
// Keep only call identities, not tool arguments or image payloads. Commit after
// conversion succeeds so an attempt that can be retried leaves no tool charges.
type ResponsesToolUsage struct {
	images    relaycommon.ImageGenerationCallCounter
	byID      map[responsesToolAlias]*responsesCall
	byIndex   map[int]*responsesCall
	calls     []*responsesCall
	vendor    map[string]int
	terminal  bool
	committed bool
}

type responsesToolKind struct {
	kind, name string
}

type responsesToolAlias struct {
	tool responsesToolKind
	id   string
}

type responsesCall struct {
	tool       responsesToolKind
	id, callID string
	joined     *responsesCall
	done       bool
	terminal   bool
}

func (c *responsesCall) identity() *responsesCall {
	for c != nil && c.joined != nil {
		c = c.joined
	}
	return c
}

func (t *ResponsesToolUsage) observeItem(info *relaycommon.RelayInfo, item *dto.ResponsesOutput, index *int, eventID string, added, terminal bool) {
	if item == nil {
		return
	}
	tool := responsesToolKind{kind: item.Type}
	switch item.Type {
	case dto.ResponsesOutputTypeImageGenerationCall:
		if !added {
			if item.ID == "" && eventID != "" {
				withID := *item
				withID.ID = eventID
				item = &withID
			}
			// The terminal list can be compacted. An identified terminal
			// image must not be hidden by an unrelated stream output index.
			if terminal && (item.ID != "" || item.CallId != "") {
				index = nil
			}
			t.images.Observe(item, index)
		}
		return
	case dto.BuildInCallWebSearchCall:
		if !added && !info.ShouldCountResponsesWebSearch(item) {
			return
		}
	case dto.BuildInCallFunctionCall, dto.BuildInCallToolUse:
		if item.Name == "" {
			return
		}
		tool.name = item.Name
		fallthrough
	case dto.BuildInCallFileSearchCall:
		if !added && item.Status != "" && item.Status != "completed" {
			return
		}
	default:
		return
	}

	id := item.ID
	if id == "" {
		id = eventID
	}
	if added && (id == "" || item.CallId == "" && (item.ID == "" || eventID == "" || item.ID == eventID)) {
		return // No alias pair to associate yet.
	}
	aliases := [...]string{item.ID, eventID, item.CallId}
	var call *responsesCall
	for _, id := range aliases {
		if id == "" {
			continue
		}
		prev := t.byID[responsesToolAlias{tool, id}].identity()
		if prev == nil || prev == call {
			continue
		}
		if call == nil {
			call = prev
			continue
		}
		// A later frame can prove that two formerly separate aliases
		// belonged to one call. Combine their evidence before counting.
		prev.joined = call
		call.done = call.done || prev.done
		call.terminal = call.terminal || prev.terminal
	}
	positioned := index != nil && *index >= 0
	if call == nil && positioned {
		prev := t.byIndex[*index].identity()
		if prev != nil && !prev.terminal && prev.tool == tool &&
			(prev.id == "" || id == "" || prev.id == id) &&
			(prev.callID == "" || item.CallId == "" || prev.callID == item.CallId) {
			call = prev
		}
	}
	if call == nil {
		call = &responsesCall{tool: tool}
		t.calls = append(t.calls, call)
	}
	if id != "" {
		call.id = id
	}
	if item.CallId != "" {
		call.callID = item.CallId
	}
	for _, id := range aliases {
		if id != "" {
			if t.byID == nil {
				t.byID = make(map[responsesToolAlias]*responsesCall)
			}
			t.byID[responsesToolAlias{tool, id}] = call
		}
	}
	if positioned && !terminal {
		if t.byIndex == nil {
			t.byIndex = make(map[int]*responsesCall)
		}
		t.byIndex[*index] = call
	}
	if !added {
		if terminal {
			call.terminal = true
		} else {
			call.done = true
		}
	}
}

func (t *ResponsesToolUsage) Observe(info *relaycommon.RelayInfo, event *dto.ResponsesStreamResponse, raw []byte) {
	if t.terminal || t.committed || event == nil {
		return
	}
	if event.IsTerminal() || event.IsFailure() && event.Response != nil {
		t.terminal = true
		if event.Response != nil {
			for i := range event.Response.Output {
				t.observeItem(info, &event.Response.Output[i], &i, "", false, true)
			}
		}
		if info.VendorToolUsage != nil && len(raw) != 0 {
			t.vendor = info.VendorToolUsage(raw)
		}
		return
	}
	switch event.Type {
	case dto.ResponsesOutputTypeItemAdded, dto.ResponsesOutputTypeItemDone:
		t.observeItem(info, event.Item, event.OutputIndex, event.ItemID, event.Type == dto.ResponsesOutputTypeItemAdded, false)
	}
}

func (t *ResponsesToolUsage) Commit(info *relaycommon.RelayInfo) {
	if t.committed {
		return
	}
	t.committed = true
	type counts struct {
		done, terminal, identified int
	}
	var tools map[responsesToolKind]counts
	for _, call := range t.calls {
		if call.joined != nil || !call.done && !call.terminal {
			continue
		}
		if tools == nil {
			tools = make(map[responsesToolKind]counts)
		}
		count := tools[call.tool]
		if call.done {
			count.done++
		}
		if call.terminal {
			count.terminal++
		}
		if call.id != "" || call.callID != "" {
			count.identified++
		}
		tools[call.tool] = count
	}
	for tool, count := range tools {
		// Pair anonymous calls across the two views by multiplicity.
		// Distinct identified calls remain distinct even across views.
		for range max(count.done, count.terminal, count.identified) {
			info.CountBillableToolCall(tool.kind, tool.name)
		}
	}
	t.images.Commit(info)
	// Explicit vendor counts, including zero, override item evidence.
	for key, count := range t.vendor {
		info.SetBillableToolCount(key, count)
	}
}

func responsesRejected(response *dto.OpenAIResponsesResponse) bool {
	if response == nil || response.IncompleteDetails == nil {
		return false
	}
	switch response.IncompleteDetails.Reason {
	case "content_filter", "safety", "content_policy_violation":
		return true
	}
	return false
}

func responsesEventHasOutput(event *dto.ResponsesStreamResponse, raw []byte) bool {
	if event.Delta != "" || lo.FromPtr(event.Text) != "" || lo.FromPtr(event.Arguments) != "" || lo.FromPtr(event.Input) != "" {
		return true
	}
	if event.Type == "response.image_generation_call.partial_image" || event.Type == "response.refusal.done" ||
		event.Part != nil && event.Part.Text != "" {
		return true
	}
	if item := event.Item; item != nil && (responsesItemHasOutput(item) ||
		item.Type == "reasoning" && ojson.GetBytes(raw, "item.encrypted_content").Str != "") {
		return true
	}
	return responsesHaveOutput(event.Response, raw, "response.output.")
}

func responsesHaveOutput(response *dto.OpenAIResponsesResponse, raw []byte, path string) bool {
	if response == nil {
		return false
	}
	if UsageHasOutputTokens(response.Usage) {
		return true
	}
	for i := range response.Output {
		item := &response.Output[i]
		// The converter DTO omits opaque reasoning. Inspect its presence
		// on the wire without storing it or copying it into another format.
		if responsesItemHasOutput(item) || item.Type == "reasoning" &&
			ojson.GetBytes(raw, path+strconv.Itoa(i)+".encrypted_content").Str != "" {
			return true
		}
	}
	return false
}

// Message and reasoning items may start as empty placeholders. A tool call
// already carries output before the first argument delta arrives.
func responsesItemHasOutput(item *dto.ResponsesOutput) bool {
	switch item.Type {
	case "message", "reasoning":
		for _, part := range item.Content {
			if part.Text != "" || part.Type == "refusal" || len(part.Annotations) > 0 {
				return true
			}
		}
		for _, part := range item.Summary {
			if part.Text != "" {
				return true
			}
		}
		return false
	case dto.ResponsesOutputTypeImageGenerationCall:
		return item.Result != ""
	case dto.BuildInCallWebSearchCall, dto.BuildInCallFileSearchCall:
		// 仅声明搜索正在准备，尚未执行且没有实际输出。
		return item.Status == "completed" || ojson.GetBytes(item.Action, "type").Str != "" ||
			ojson.GetBytes(item.Queries, "0").Exists() || ojson.GetBytes(item.Results, "0").Exists()
	default:
		return item.Type != ""
	}
}

// Observe feeds one decoded stream event. raw is the same event's wire bytes;
// the vendor tool-usage reader runs on it once, at the terminal event.
func (a *ResponsesUsageAccumulator) Observe(event *dto.ResponsesStreamResponse, raw []byte) {
	if a == nil || event == nil || a.finished || a.tools.terminal {
		return
	}
	if event.Response != nil {
		a.info.ObserveResponseModel(event.Response.Model)
		// Usage snapshots are cumulative. Some providers report the
		// prompt before a terminal event that omits usage or never arrives.
		if src := event.Response.Usage; src != nil {
			ApplyResponsesUsage(a.usage, src)
			observeOpenAIUsageFields(&a.info.Generation.OpenAIFields, a.usage, ojson.GetBytes(raw, "response.usage"))
		}
	}
	a.started = true
	ObserveResponsesOutcome(a.info, event)
	if kind := event.FailureType(); kind != "" && kind != dto.ResponsesEventCancelled {
		a.failed = true
	}
	a.info.Generation.HasOutput = a.info.Generation.HasOutput || responsesEventHasOutput(event, raw)
	if responsesRejected(event.Response) {
		a.info.PerformanceBusinessRejection = true
	}
	a.tools.Observe(a.info, event, raw)
	if a.tools.terminal {
		if a.outputText.Len() == 0 {
			// Some upstreams carry the answer only on the terminal event.
			if a.buffered == nil {
				a.outputText.WriteString(relayconvert.ExtractOutputTextFromResponses(event.Response))
			} else {
				a.outputText.WriteString(relayconvert.ExtractAssistantTextFromResponses(event.Response))
				if a.outputText.Len() == 0 && a.buffered.reasoning.Len() == 0 {
					a.buffered.terminalReasoning = relayconvert.ExtractReasoningTextFromResponses(event.Response)
				}
			}
		}
		return
	}
	switch event.Type {
	case "response.output_text.delta", "response.refusal.delta":
		a.outputText.WriteString(event.Delta)
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		if a.buffered != nil {
			a.buffered.reasoning.WriteString(event.Delta)
		} else {
			a.outputText.WriteString(event.Delta)
		}
	case "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
		if a.buffered != nil {
			a.buffered.other.WriteString(event.Delta)
		} else {
			a.outputText.WriteString(event.Delta)
		}
	}
}

// Finish 为断流等缺少输出计数的情况补算已收到的内容。估算只用于计费，不改写上游事件。
func (a *ResponsesUsageAccumulator) Finish() *dto.Usage {
	return a.FinishBuffered(nil)
}

// FinishBuffered finalizes usage and commits completed tool calls, even if the
// stream ended without a terminal event.
func (a *ResponsesUsageAccumulator) FinishBuffered(buffered *dto.OpenAIResponsesResponse) *dto.Usage {
	usage := a.BufferedUsage(buffered)
	a.tools.Commit(a.info)
	return usage
}

// BufferedUsage finalizes and publishes usage without committing tools. Pass the
// assembled response when available: it can recover messages that arrived in
// output_item.done without counting deltas and the item snapshot twice.
func (a *ResponsesUsageAccumulator) BufferedUsage(buffered *dto.OpenAIResponsesResponse) *dto.Usage {
	if a.finished {
		return a.usage
	}
	a.finished = true
	if a.usage.CompletionTokens == 0 {
		output := a.outputText.String()
		if d := a.buffered; d != nil {
			if answer := relayconvert.ExtractAssistantTextFromResponses(buffered); answer != "" {
				output = answer
			}
			if output == "" && d.reasoning.Len() == 0 {
				output = relayconvert.ExtractReasoningTextFromResponses(buffered)
				if output == "" {
					output = d.terminalReasoning
				}
			}
			output = d.reasoning.String() + output + d.other.String()
		}
		if output != "" {
			native, ok := a.usage.BillingUsage.CanonicalUsage()
			if !ok || native.CompletionTokens == 0 {
				a.usage.CompletionTokens = tokenkit.Count(a.info.GetUpstreamModelName(), output)
				a.OutputEstimated = true
				if native, ok := usageFromBillingUsage(a.usage); ok {
					a.usage.BillingUsage = native.BillingUsage
				}
			}
		}
	}
	// Upstream bills the prompt as soon as it starts generating, so a stream
	// that produced any event but no usage still owes its input tokens unless
	// upstream reported an explicit failure.
	billsPrompt := a.usage.CompletionTokens != 0 || a.started && !a.failed && !a.info.StreamStatus.ResponseFailed()
	if a.usage.PromptTokens == 0 && billsPrompt {
		a.usage.PromptTokens = a.info.GetEstimatePromptTokens()
	}
	a.usage.TotalTokens = a.usage.PromptTokens + a.usage.CompletionTokens
	a.info.Generation.Usage = a.usage
	return a.usage
}

// ObserveResponsesOutcome records the protocol outcome of one Responses event
// on the stream status for health classification. Only codes and types are
// kept; messages never leave the event.
func ObserveResponsesOutcome(info *relaycommon.RelayInfo, event *dto.ResponsesStreamResponse) {
	if info == nil || info.StreamStatus == nil || event == nil {
		return
	}
	if kind := event.FailureType(); kind != "" {
		if kind == dto.ResponsesEventCancelled {
			info.StreamStatus.MarkCancelled()
			return
		}
		code, errorType := event.Code, ""
		if event.Response != nil {
			if oaiErr := event.Response.GetOpenAIError(); oaiErr != nil {
				if oaiErr.Code != nil {
					code = fmt.Sprint(oaiErr.Code)
				}
				errorType = oaiErr.Type
			}
		}
		info.StreamStatus.MarkFailed(code, errorType, 0)
		return
	}
	responseStatus := event.Response.StatusString()
	switch {
	case event.Type == "response.incomplete" || responseStatus == "incomplete":
		reason := ""
		if event.Response != nil && event.Response.IncompleteDetails != nil {
			reason = event.Response.IncompleteDetails.Reason
		}
		info.StreamStatus.MarkIncomplete(reason)
	case event.Type == "response.completed" || event.Type == "response.done" || responseStatus == "completed":
		info.StreamStatus.MarkCompleted()
	}
}

func ApplyResponsesUsage(dst *dto.Usage, src *dto.Usage) {
	if dst == nil || src == nil {
		return
	}
	incoming := relayconvert.NormalizeResponsesUsage(src)
	if src.InputTokensDetails != nil {
		inputDetails := src.InputTokensDetails.Clone()
		incoming.InputTokensDetails = &inputDetails
	}
	if src.OutputTokensDetails != nil {
		incoming.CompletionTokenDetails = *src.OutputTokensDetails
	}
	incoming.PromptCacheHitTokens = src.PromptCacheHitTokens
	dto.MergeUsageNonZero(dst, incoming)
	outputDetails := dst.CompletionTokenDetails
	if outputDetails != (dto.OutputTokenDetails{}) {
		dst.OutputTokensDetails = &outputDetails
	}
}
