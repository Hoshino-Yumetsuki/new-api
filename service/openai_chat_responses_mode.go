package service

import (
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/match"
	"github.com/QuantumNous/new-api/setting/model_setting"
)

// Chat→Responses upgrade policy is host routing logic (it decides *whether*
// to convert, reading host settings), so it lives here, not in relayconvert.

func ShouldChatCompletionsUseResponsesPolicy(policy model_setting.ChatCompletionsToResponsesPolicy, channelID int, channelType int, model string) bool {
	if !policy.IsChannelEnabled(channelID, channelType) {
		return false
	}
	return match.Regex.Any(model, policy.ModelPatterns)
}

func ShouldChatCompletionsUseResponses(channelID, channelType int, model string, settings dto.ChannelSettings) bool {
	global := model_setting.GetGlobalSettings()
	if global.PassThroughRequestEnabled || settings.PassThroughBodyEnabled {
		return false
	}
	if channelType == constant.ChannelTypeOpenAI && settings.PreferResponses {
		return true
	}
	return ShouldChatCompletionsUseResponsesPolicy(global.ChatCompletionsToResponsesPolicy, channelID, channelType, model)
}
