package service

import (
	"cmp"
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/tokenkit"
)

// ResponsesToolUsage reconciles output_item.done with the final snapshot.
// Keep only call identities, not tool arguments or image payloads. Commit after
// conversion succeeds so an attempt that can be retried leaves no charges.
type ResponsesToolUsage struct {
	images    relaycommon.ImageGenerationCallCounter
	calls     []responsesToolCall
	ids       map[string]struct{}
	indexes   map[int]responsesToolIdentity
	anonymous map[responsesToolCall]int
	vendor    map[string]int
	terminal  bool
}

type responsesToolCall struct {
	kind, name string
}

type responsesToolIdentity struct {
	call responsesToolCall
	id   string
}

func (u *ResponsesToolUsage) observeItem(item *dto.ResponsesOutput, index *int, itemID string) {
	if item == nil {
		return
	}
	switch item.Type {
	case dto.ResponsesOutputTypeImageGenerationCall:
		u.images.Observe(item, index)
		return
	case dto.BuildInCallWebSearchCall, dto.BuildInCallFileSearchCall:
	case dto.BuildInCallFunctionCall:
		if item.Name == "" {
			return
		}
	default:
		return
	}
	call := responsesToolCall{item.Type, item.Name}
	id := cmp.Or(item.ID, itemID, item.CallId)
	if id != "" {
		if u.ids == nil {
			u.ids = make(map[string]struct{})
		}
		seen := false
		for _, alias := range [...]string{item.ID, itemID, item.CallId} {
			if alias == "" {
				continue
			}
			if _, ok := u.ids[alias]; ok {
				seen = true
			}
		}
		for _, alias := range [...]string{item.ID, itemID, item.CallId} {
			if alias != "" {
				u.ids[alias] = struct{}{}
			}
		}
		if seen {
			return
		}
	}
	if index != nil && *index >= 0 {
		// A partial final snapshot may be reindexed. Distinct IDs always win.
		if prev, ok := u.indexes[*index]; ok && prev.call == call && (prev.id == "" || id == "") {
			return
		}
		if !u.terminal {
			if u.indexes == nil {
				u.indexes = make(map[int]responsesToolIdentity)
			}
			u.indexes[*index] = responsesToolIdentity{call: call, id: id}
		}
	} else if id == "" {
		if u.anonymous == nil {
			u.anonymous = make(map[responsesToolCall]int)
		}
		u.anonymous[call]++
	}
	if u.terminal && u.anonymous[call] > 0 {
		u.anonymous[call]--
		return
	}
	u.calls = append(u.calls, call)
}

func (u *ResponsesToolUsage) Observe(info *relaycommon.RelayInfo, event *dto.ResponsesStreamResponse, raw []byte) {
	if u.terminal {
		return
	}
	switch event.Type {
	case dto.ResponsesOutputTypeItemDone:
		u.observeItem(event.Item, event.OutputIndex, event.ItemID)
	case "response.completed", "response.done", "response.failed", "response.incomplete", "response.cancelled", "response.canceled":
		u.terminal = true
		if event.Response != nil {
			for i := range event.Response.Output {
				u.observeItem(&event.Response.Output[i], &i, "")
			}
		}
		if info.VendorToolUsage != nil && len(raw) != 0 {
			u.vendor = info.VendorToolUsage(raw)
		}
	}
}

func (u *ResponsesToolUsage) Commit(info *relaycommon.RelayInfo) {
	for _, call := range u.calls {
		info.CountBillableToolCall(call.kind, call.name)
	}
	for key, count := range u.vendor {
		info.SetBillableToolCount(key, count)
	}
	u.images.Commit(info)
}

// ApplyResponsesToolUsage handles a complete, non-streaming Responses body.
func ApplyResponsesToolUsage(info *relaycommon.RelayInfo, response *dto.OpenAIResponsesResponse, raw []byte) {
	var tools ResponsesToolUsage
	tools.Observe(info, &dto.ResponsesStreamResponse{Type: "response.completed", Response: response}, raw)
	tools.Commit(info)
}

// ResponsesUsageAccumulator owns the accounting facts for one Responses stream.
// HTTP SSE and WebSocket transports feed the same events into it, then settle
// Finish's usage through the normal text billing path, including interrupted
// streams. Observe and Finish must be called by the same stream owner.
type ResponsesUsageAccumulator struct {
	info       *relaycommon.RelayInfo
	usage      *dto.Usage
	outputText strings.Builder
	tools      ResponsesToolUsage
	started    bool
	finished   bool
}

func NewResponsesUsageAccumulator(info *relaycommon.RelayInfo) *ResponsesUsageAccumulator {
	return &ResponsesUsageAccumulator{info: info, usage: &dto.Usage{}}
}

// Observe feeds one decoded stream event. raw is the same event's wire bytes;
// the vendor tool-usage reader runs on it once, at the terminal event.
func (a *ResponsesUsageAccumulator) Observe(event *dto.ResponsesStreamResponse, raw []byte) {
	if a == nil || event == nil || a.finished {
		return
	}
	if event.Response != nil {
		a.info.ObserveResponseModel(event.Response.Model)
	}
	a.started = true
	ObserveResponsesOutcome(a.info, event)
	a.tools.Observe(a.info, event, raw)
	switch event.Type {
	case "response.completed", "response.done", "response.failed", "response.incomplete", "response.cancelled", "response.canceled":
		if event.Response != nil {
			ApplyResponsesUsage(a.usage, event.Response.Usage)
			if a.outputText.Len() == 0 {
				// Some upstreams carry the output only on the terminal event.
				a.outputText.WriteString(relayconvert.ExtractOutputTextFromResponses(event.Response))
			}
		}
	case "response.output_text.delta", "response.function_call_arguments.delta",
		"response.reasoning_summary_text.delta", "response.reasoning_text.delta", "response.refusal.delta":
		// Every delta kind here is generated output that upstream bills as
		// output tokens, so all of them feed the missing-usage estimate.
		a.outputText.WriteString(event.Delta)
	}
}

func (a *ResponsesUsageAccumulator) Finish() *dto.Usage {
	if a.finished {
		return a.usage
	}
	a.finished = true
	// Keep completed calls even if the stream disconnected before its terminal.
	a.tools.Commit(a.info)
	if a.usage.CompletionTokens == 0 {
		if output := a.outputText.String(); output != "" {
			a.usage.CompletionTokens = tokenkit.Count(a.info.GetUpstreamModelName(), output)
		}
	}
	// Upstream bills the prompt as soon as it starts generating, so a stream
	// that produced any event but no usage still owes its input tokens unless
	// upstream reported an explicit failure.
	billsPrompt := a.usage.CompletionTokens != 0 || (a.started && !a.info.StreamStatus.ResponseFailed())
	if a.usage.PromptTokens == 0 && billsPrompt {
		a.usage.PromptTokens = a.info.GetEstimatePromptTokens()
	}
	a.usage.TotalTokens = a.usage.PromptTokens + a.usage.CompletionTokens
	if a.usage.BillingUsage != nil {
		a.usage.BillingUsage = dto.CloneBillingUsageWithEstimatedCompletion(a.usage.BillingUsage, a.usage.CompletionTokens)
	}
	return a.usage
}

// ObserveResponsesOutcome records the protocol outcome of one Responses event
// on the stream status for health classification. Only codes and types are
// kept; messages never leave the event.
func ObserveResponsesOutcome(info *relaycommon.RelayInfo, event *dto.ResponsesStreamResponse) {
	if info == nil || info.StreamStatus == nil || event == nil {
		return
	}
	var responseStatus string
	if event.Response != nil {
		_ = common.Unmarshal(event.Response.Status, &responseStatus)
	}
	switch {
	case event.Type == "error" || event.Type == "response.failed" || event.Type == "response.error" || responseStatus == "failed":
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
	case event.Type == "response.incomplete" || responseStatus == "incomplete":
		reason := ""
		if event.Response != nil && event.Response.IncompleteDetails != nil {
			reason = event.Response.IncompleteDetails.Reason
		}
		info.StreamStatus.MarkIncomplete(reason)
	case event.Type == "response.cancelled" || event.Type == "response.canceled" || responseStatus == "cancelled":
		info.StreamStatus.MarkCancelled()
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
