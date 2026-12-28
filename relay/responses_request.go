package relay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaychannel "github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/reasoning"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// PrepareResponsesRequest applies the same model, conversion and channel rules
// for HTTP and WebSocket requests. The caller closes closer after the attempt;
// passthrough bodies remain owned by the incoming request's BodyStorage.
// The returned adaptor retains route/conversion state for DoRequest/DoResponse.
func PrepareResponsesRequest(c *gin.Context, info *relaycommon.RelayInfo, req *dto.OpenAIResponsesRequest) (relaychannel.Adaptor, common.ReplayableBody, io.Closer, *types.NewAPIError) {
	info.InitChannelMeta(c)
	if info.RelayMode == relayconstant.RelayModeResponsesCompact &&
		!common.SupportsResponsesCompact(info.ChannelType, info.ApiType) {
		return nil, nil, nil, types.NewErrorWithStatusCode(
			fmt.Errorf("unsupported endpoint %q for api type %d", "/v1/responses/compact", info.ApiType),
			types.ErrorCodeInvalidRequest,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}

	request, err := common.DeepCopy(req)
	if err != nil {
		return nil, nil, nil, types.NewError(fmt.Errorf("failed to copy responses request: %w", err), types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
	}
	if err := helper.ModelMappedHelper(c, info, request); err != nil {
		return nil, nil, nil, types.NewError(err, types.ErrorCodeChannelModelMappedError, types.ErrOptionWithSkipRetry())
	}
	if err := helper.ApplyReasoningModelSuffix(c, info, request); err != nil {
		return nil, nil, nil, newConvertRequestFailedError(c, info, err)
	}

	adaptor := GetAdaptor(info.ApiType)
	if adaptor == nil {
		return nil, nil, nil, types.NewError(fmt.Errorf("invalid api type: %d", info.ApiType), types.ErrorCodeInvalidApiType, types.ErrOptionWithSkipRetry())
	}
	adaptor.Init(info)
	if model_setting.GetGlobalSettings().PassThroughRequestEnabled || info.ChannelSetting.PassThroughBodyEnabled {
		storage, err := common.GetBodyStorage(c)
		if err != nil {
			return nil, nil, nil, types.NewError(err, types.ErrorCodeReadRequestBodyFailed, types.ErrOptionWithSkipRetry())
		}
		if apiErr := requestplugin.PassThrough(c, info, storage); apiErr != nil {
			return nil, nil, nil, apiErr
		}
		body := common.NewReplayableBodyReader(storage)
		return adaptor, body, io.NopCloser(body), nil
	}

	// Compaction does not support durable reasoning configuration updates.
	// Filter only the channel-attempt copy; normal Responses replay keeps them.
	if info.RelayMode == relayconstant.RelayModeResponsesCompact && gjson.GetBytes(request.Input, `#(type=="configuration_update")`).Exists() {
		var input []json.RawMessage
		if err := common.Unmarshal(request.Input, &input); err != nil {
			return nil, nil, nil, newConvertRequestFailedError(c, info, err)
		}
		input = slices.DeleteFunc(input, func(item json.RawMessage) bool {
			return gjson.GetBytes(item, "type").Str == "configuration_update"
		})
		request.Input, err = common.Marshal(input)
		if err != nil {
			return nil, nil, nil, newConvertRequestFailedError(c, info, err)
		}
	}

	body, closer, apiErr := prepareResponsesBody(c, info, adaptor, request, false)
	if apiErr != nil {
		return nil, nil, nil, apiErr
	}
	return adaptor, body, closer, nil
}

func prepareResponsesBody(c *gin.Context, info *relaycommon.RelayInfo, adaptor relaychannel.Adaptor, request *dto.OpenAIResponsesRequest, outboundApplied bool) (common.ReplayableBody, io.Closer, *types.NewAPIError) {
	convertedRequest, err := adaptor.ConvertOpenAIResponsesRequest(c, info, *request)
	if err != nil {
		return nil, nil, newConvertRequestFailedError(c, info, err)
	}
	relaycommon.AppendRequestConversionFromRequest(info, convertedRequest)
	jsonData, err := common.Marshal(convertedRequest)
	if err != nil {
		return nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	jsonData, err = relaycommon.RemoveDisabledFields(jsonData, info.ChannelOtherSettings, info.ChannelSetting.PassThroughBodyEnabled)
	if err != nil {
		return nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	if !outboundApplied {
		var apiErr *types.NewAPIError
		jsonData, apiErr = requestplugin.Outbound(c, info, jsonData)
		if apiErr != nil {
			return nil, nil, apiErr
		}
		if len(info.ParamOverride) > 0 {
			jsonData, err = relaycommon.ApplyParamOverrideWithRelayInfo(jsonData, info)
			if err != nil {
				return nil, nil, newAPIErrorFromParamOverride(err)
			}
		}
	}
	if finalizer, ok := adaptor.(relaychannel.ResponsesRequestFinalizer); ok {
		jsonData, err = finalizer.FinalizeResponsesRequest(info, jsonData)
		if err != nil {
			return nil, nil, newConvertRequestFailedError(c, info, err)
		}
	}
	jsonData, apiErr := finalizeTextRequest(c, info, adaptor, jsonData)
	if apiErr != nil {
		return nil, nil, apiErr
	}
	logger.LogDebug(c, "requestBody: %s", jsonData)
	body, closer, err := relaycommon.NewOutboundJSONBody(jsonData)
	if err != nil {
		return nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	return body, closer, nil
}

// Persistent is a mode, not a fixed effort. Resolve its wire representation
// only after the final protocol, route and parameter overrides are known.
func finalizePersistentReasoning(info *relaycommon.RelayInfo, adaptor relaychannel.Adaptor, body []byte) ([]byte, *types.NewAPIError) {
	format := info.GetFinalRequestRelayFormat()
	if format != types.RelayFormatOpenAIResponses && format != types.RelayFormatOpenAI {
		return body, nil
	}
	const persistent = string(reasoning.EffortPersistent)
	if info.GetReasoningEffort() != persistent && !bytes.Contains(body, []byte(`"reasoning`)) && !bytes.Contains(body, []byte(`\u`)) {
		return body, nil
	}
	if format == types.RelayFormatOpenAI {
		effort, _ := relaycommon.ReasoningEffortFromJSON(format, body)
		if strings.EqualFold(effort, persistent) {
			return nil, types.NewErrorWithStatusCode(reasoning.ErrPersistentRequiresResponses, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
		}
		return body, nil
	}

	control := ojson.GetBytesNoCopy(body, "reasoning")
	effort := control.Get("effort")
	config := control.Get("experimental.persistent").IsObject()
	if config && effort.Exists() {
		return nil, types.NewErrorWithStatusCode(
			fmt.Errorf("reasoning.experimental.persistent and reasoning.effort cannot be used together"),
			types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry(),
		)
	}
	rawEffort := strings.TrimSpace(effort.Str)
	alias := strings.EqualFold(rawEffort, persistent)
	codexWire := strings.EqualFold(rawEffort, "disabled")
	if !config && !alias && !codexWire {
		if info.GetReasoningEffort() == persistent {
			info.SetReasoningEffort(effort.Str)
		}
		return body, nil
	}

	destination := info.GetChannelType()
	if destination != constant.ChannelTypeCodex {
		destination = officialOpenAIDestination(info, adaptor)
	}
	// A third-party endpoint may give "disabled" a different meaning.
	if codexWire && destination == constant.ChannelTypeUnknown {
		info.SetReasoningEffort(effort.Str)
		return body, nil
	}
	info.SetReasoningEffort(persistent)
	if !alias && destination != constant.ChannelTypeOpenAI {
		return body, nil
	}
	doc := ojson.NewDoc(body)
	if destination == constant.ChannelTypeCodex {
		if err := relaycommon.SetJSONMember(doc, "reasoning", "effort", "disabled"); err != nil {
			return nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
		}
		return doc.Bytes(), nil
	}
	tools := doc.Get("tools")
	if tools.Exists() && !tools.IsArray() && tools.Type != ojson.Null {
		return nil, types.NewErrorWithStatusCode(fmt.Errorf("persistent reasoning requires tools to be an array"), types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	hasClock := tools.Get(`#(type=="clock")`).Exists()
	if config && hasClock {
		return body, nil
	}
	if !config {
		if err := relaycommon.DeleteJSONMember(doc, "reasoning.effort"); err != nil {
			return nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
		}
		if err := doc.Set("reasoning.experimental.persistent.deadline", "24h"); err != nil {
			return nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
		}
	}
	if !hasClock {
		if err := doc.SetRaw("tools.-1", `{"type":"clock"}`); err != nil {
			return nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
		}
	}
	return doc.Bytes(), nil
}
