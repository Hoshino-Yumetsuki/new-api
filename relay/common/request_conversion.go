package common

import (
	"encoding/json"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/convmeta"
	"github.com/QuantumNous/new-api/relaykit/types"
)

// GuessRelayFormatFromRequest moved to convmeta with the converters; the
// delegation keeps host callers unchanged.
func GuessRelayFormatFromRequest(req any) (types.RelayFormat, bool) {
	return convmeta.GuessRelayFormatFromRequest(req)
}

func AppendRequestConversionFromRequest(info *RelayInfo, req any) {
	if info == nil {
		return
	}
	format, ok := GuessRelayFormatFromRequest(req)
	if !ok {
		return
	}
	info.AppendRequestConversion(format)
	if format != types.RelayFormatOpenAIResponses || info.RelayFormat == format {
		return
	}
	if info.WebSearchBillingKey != "" && info.WebSearchBillingKey != dto.BuildInToolWebSearchPreview {
		return
	}
	// Converted requests skip GenRelayInfoResponses. Use the declared search
	// variant for actual calls without counting a declaration as a call.
	var tools json.RawMessage
	switch r := req.(type) {
	case *dto.OpenAIResponsesRequest:
		tools = r.Tools
	case dto.OpenAIResponsesRequest:
		tools = r.Tools
	}
	if len(tools) > 0 && ojson.GetBytesNoCopy(tools, `#(type=="web_search")`).Exists() && !ojson.GetBytesNoCopy(tools, `#(type=="web_search_preview")`).Exists() {
		info.WebSearchBillingKey = dto.BuildInToolWebSearch
	}
}
