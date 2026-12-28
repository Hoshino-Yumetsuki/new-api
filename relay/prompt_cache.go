package relay

import (
	"bytes"
	"net/url"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
)

// An Advanced Custom route can override its base URL. Model aliases and
// compatible third-party endpoints don't establish official API semantics.
func officialOpenAIDestination(info *relaycommon.RelayInfo, adaptor channel.Adaptor) int {
	target, err := adaptor.GetRequestURL(info)
	if err != nil {
		return constant.ChannelTypeUnknown
	}
	endpoint, err := url.Parse(target)
	if err != nil || endpoint.Scheme != "https" || (endpoint.Port() != "" && endpoint.Port() != "443") {
		return constant.ChannelTypeUnknown
	}
	path := "/" + strings.Trim(endpoint.EscapedPath(), "/")
	switch strings.ToLower(endpoint.Hostname()) {
	case "chatgpt.com":
		if path == "/backend-api/codex/responses" || path == "/backend-api/codex/responses/compact" {
			return constant.ChannelTypeCodex
		}
	case "api.openai.com":
		if path == "/v1/chat/completions" || path == "/v1/responses" || path == "/v1/responses/compact" {
			return constant.ChannelTypeOpenAI
		}
	}
	return constant.ChannelTypeUnknown
}

func unsupportedPromptCacheHints(info *relaycommon.RelayInfo, adaptor channel.Adaptor, body []byte) ([]string, error) {
	format := info.GetFinalRequestRelayFormat()
	if format != types.RelayFormatOpenAI && format != types.RelayFormatOpenAIResponses {
		return nil, nil
	}
	switch info.ChannelType {
	case constant.ChannelTypeOpenAI, constant.ChannelTypeCodex, constant.ChannelTypeAdvancedCustom:
	default:
		return nil, nil
	}
	if !bytes.Contains(body, []byte("prompt_cache_")) && !bytes.Contains(body, []byte(`\u`)) {
		return nil, nil
	}
	switch officialOpenAIDestination(info, adaptor) {
	case constant.ChannelTypeCodex:
		paths, err := relayconvert.OpenAIPromptCacheHintPaths(body, format)
		if err == nil && ojson.GetBytesNoCopy(body, "prompt_cache_retention").Exists() {
			paths = append(paths, "prompt_cache_retention")
		}
		return paths, err
	case constant.ChannelTypeOpenAI:
		if !dto.RejectsOpenAIPromptCacheBreakpoints(ojson.GetBytesNoCopy(body, "model").String()) {
			return nil, nil
		}
	default:
		return nil, nil
	}
	return relayconvert.OpenAIPromptCacheHintPaths(body, format)
}

// finalizeTextRequest runs after conversion and parameter overrides. Egress
// must inspect exactly the body that will be sent, including any downgrade.
func finalizeTextRequest(c *gin.Context, info *relaycommon.RelayInfo, adaptor channel.Adaptor, body []byte) ([]byte, *types.NewAPIError) {
	paths, err := unsupportedPromptCacheHints(info, adaptor, body)
	if err != nil {
		return nil, newConvertRequestFailedError(c, info, err)
	}
	if len(paths) > 0 {
		diagnostics := []types.ConversionDiagnostic{{
			Code:     "explicit_cache_unsupported",
			Path:     paths[0],
			From:     info.RelayFormat,
			To:       info.GetFinalRequestRelayFormat(),
			Severity: types.ConversionDiagnosticWarning,
			Message:  "The upstream does not support the requested prompt cache settings",
		}}
		if err := types.RejectConversionLoss(info.ConvOptions().EffectiveToolLossPolicy(), diagnostics); err != nil {
			return nil, newConvertRequestFailedError(c, info, err)
		}
		doc := ojson.NewDoc(body)
		for _, path := range paths {
			if err := relaycommon.DeleteJSONMember(doc, path); err != nil {
				return nil, newConvertRequestFailedError(c, info, err)
			}
		}
		body = doc.Bytes()
		info.RecordConversionDiagnostics(c, diagnostics)
	}
	body, apiErr := finalizePersistentReasoning(info, adaptor, body)
	if apiErr != nil {
		return nil, apiErr
	}
	return body, requestplugin.Egress(c, info, body)
}
