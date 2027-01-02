package controller

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay"
	"github.com/QuantumNous/new-api/relay/channel/ai360"
	"github.com/QuantumNous/new-api/relay/channel/lingyiwanwu"
	"github.com/QuantumNous/new-api/relay/channel/minimax"
	"github.com/QuantumNous/new-api/relay/channel/moonshot"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

// https://platform.openai.com/docs/api-reference/models/list

var openAIModels []dto.OpenAIModels
var openAIModelsMap map[string]dto.OpenAIModels
var channelId2Models map[int][]string

func init() {
	// https://platform.openai.com/docs/models/model-endpoint-compatibility
	for i := range constant.APITypeDummy {
		if i == constant.APITypeAIProxyLibrary {
			continue
		}
		adaptor := relay.GetAdaptor(i)
		channelName := adaptor.GetChannelName()
		modelNames := adaptor.GetModelList()
		for _, modelName := range modelNames {
			openAIModels = append(openAIModels, dto.OpenAIModels{
				Id:      modelName,
				Object:  "model",
				Created: 1626777600,
				OwnedBy: channelName,
			})
		}
	}
	for _, modelName := range ai360.ModelList {
		openAIModels = append(openAIModels, dto.OpenAIModels{
			Id:      modelName,
			Object:  "model",
			Created: 1626777600,
			OwnedBy: ai360.ChannelName,
		})
	}
	for _, modelName := range moonshot.ModelList {
		openAIModels = append(openAIModels, dto.OpenAIModels{
			Id:      modelName,
			Object:  "model",
			Created: 1626777600,
			OwnedBy: moonshot.ChannelName,
		})
	}
	for _, modelName := range lingyiwanwu.ModelList {
		openAIModels = append(openAIModels, dto.OpenAIModels{
			Id:      modelName,
			Object:  "model",
			Created: 1626777600,
			OwnedBy: lingyiwanwu.ChannelName,
		})
	}
	for _, modelName := range minimax.ModelList {
		openAIModels = append(openAIModels, dto.OpenAIModels{
			Id:      modelName,
			Object:  "model",
			Created: 1626777600,
			OwnedBy: minimax.ChannelName,
		})
	}
	for modelName, _ := range constant.MidjourneyModel2Action {
		openAIModels = append(openAIModels, dto.OpenAIModels{
			Id:      modelName,
			Object:  "model",
			Created: 1626777600,
			OwnedBy: "midjourney",
		})
	}
	openAIModelsMap = make(map[string]dto.OpenAIModels)
	for _, aiModel := range openAIModels {
		openAIModelsMap[aiModel.Id] = aiModel
	}
	channelId2Models = make(map[int][]string)
	for i := 1; i <= constant.ChannelTypeDummy; i++ {
		apiType, success := common.ChannelType2APIType(i)
		if !success || apiType == constant.APITypeAIProxyLibrary {
			if models := channelTypePluginModels(i); len(models) > 0 {
				channelId2Models[i] = models
			}
			continue
		}
		meta := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType: i,
		}}
		adaptor := relay.GetAdaptor(apiType)
		adaptor.Init(meta)
		channelId2Models[i] = adaptor.GetModelList()
		if len(channelId2Models[i]) == 0 {
			if models := channelTypePluginModels(i); len(models) > 0 {
				channelId2Models[i] = models
			}
		}
	}
	openAIModels = lo.UniqBy(openAIModels, func(m dto.OpenAIModels) string {
		return m.Id
	})
}

// channelTypePluginModels lists the models of every plugin declaring a
// built-in channel type, each once, in plugin key order.
func channelTypePluginModels(channelType int) []string {
	var models []string
	for _, plugin := range jsplugin.DefaultRegistry.PluginsByChannelType(channelType) {
		for _, name := range plugin.Meta.Models {
			if !slices.Contains(models, name) {
				models = append(models, name)
			}
		}
	}
	return models
}

func channelOwnerName(channelType int) string {
	apiType, success := common.ChannelType2APIType(channelType)
	if !success {
		return strings.ToLower(constant.GetChannelTypeName(channelType))
	}
	adaptor := relay.GetAdaptor(apiType)
	if adaptor == nil {
		return strings.ToLower(constant.GetChannelTypeName(channelType))
	}
	adaptor.Init(&relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{
		ChannelType: channelType,
	}})
	if name := strings.TrimSpace(adaptor.GetChannelName()); name != "" {
		return name
	}
	return strings.ToLower(constant.GetChannelTypeName(channelType))
}

func getPreferredModelOwners(modelNames []string, groups []string) map[string]string {
	channelTypes, err := model.GetPreferredModelOwnerChannelTypes(modelNames, groups)
	if err != nil {
		common.SysLog(common.LogText("GetPreferredModelOwnerChannelTypes error: %v", err))
		return map[string]string{}
	}

	ownerByChannelType := make(map[int]string)
	owners := make(map[string]string, len(channelTypes))
	for modelName, channelType := range channelTypes {
		owner, ok := ownerByChannelType[channelType]
		if !ok {
			owner = channelOwnerName(channelType)
			ownerByChannelType[channelType] = owner
		}
		if owner != "" {
			owners[modelName] = owner
		}
	}
	return owners
}

func buildOpenAIModel(modelName string, ownerByModel map[string]string) dto.OpenAIModels {
	var oaiModel dto.OpenAIModels
	if staticModel, ok := openAIModelsMap[modelName]; ok {
		oaiModel = staticModel
	} else {
		oaiModel = dto.OpenAIModels{
			Id:      modelName,
			Object:  "model",
			Created: 1626777600,
			OwnedBy: "custom",
		}
	}
	if owner, ok := ownerByModel[modelName]; ok && owner != "" {
		oaiModel.OwnedBy = owner
	}
	oaiModel.SupportedEndpointTypes = model.GetModelSupportEndpointTypes(modelName)
	return oaiModel
}

// codexModel is the ModelInfo wire format consumed by Codex's /models endpoint.
// Capabilities come from models.dev, with Responses-specific overrides.
type codexModel struct {
	Slug                              string                `json:"slug"`
	DisplayName                       string                `json:"display_name"`
	Description                       string                `json:"description"`
	DefaultReasoningLevel             string                `json:"default_reasoning_level,omitempty"`
	SupportedReasoningLevels          []codexReasoningLevel `json:"supported_reasoning_levels"`
	ShellType                         string                `json:"shell_type"`
	Visibility                        string                `json:"visibility"`
	SupportedInAPI                    bool                  `json:"supported_in_api"`
	Priority                          int                   `json:"priority"`
	BaseInstructions                  string                `json:"base_instructions"`
	SupportsReasoningSummaries        bool                  `json:"supports_reasoning_summaries"`
	SupportsReasoningSummaryParameter bool                  `json:"supports_reasoning_summary_parameter"`
	SupportVerbosity                  bool                  `json:"support_verbosity"`
	TruncationPolicy                  codexTruncationPolicy `json:"truncation_policy"`
	SupportsParallelToolCalls         bool                  `json:"supports_parallel_tool_calls"`
	ExperimentalSupportedTools        []string              `json:"experimental_supported_tools"`
	InputModalities                   []string              `json:"input_modalities"`
	ContextWindow                     int64                 `json:"context_window,omitempty"`
	MaxContextWindow                  int64                 `json:"max_context_window,omitempty"`
}

type codexReasoningLevel struct {
	Effort      string `json:"effort"`
	Description string `json:"description"`
}

func (m *codexModel) setReasoningLevels(capability *modelsDevCapabilities) {
	responses := capability.API.Responses.Capabilities.Reasoning
	reasoning := cmp.Or(responses, capability.Capabilities.Reasoning)
	if reasoning == nil || !reasoning.Supported {
		return
	}
	// Codex advertises "persistent" but sends "disabled" on the Responses API.
	// https://github.com/openai/codex/blob/main/codex-rs/protocol/src/openai_models/reasoning_effort.rs
	persistent := false
	for _, effort := range reasoning.Effort {
		switch effort {
		case "", "default":
			continue
		case "persistent", "disabled":
			if effort == "persistent" || responses != nil {
				persistent = true
			}
			continue
		}
		m.SupportedReasoningLevels = append(m.SupportedReasoningLevels, codexReasoningLevel{
			Effort: effort, Description: "Reasoning effort: " + effort,
		})
		if m.DefaultReasoningLevel == "" || effort == "medium" {
			m.DefaultReasoningLevel = effort
		}
	}
	if persistent {
		m.SupportedReasoningLevels = append(m.SupportedReasoningLevels, codexReasoningLevel{
			Effort: "persistent", Description: "Keep working toward the goal across multiple attempts",
		})
	}
}

type codexTruncationPolicy struct {
	Mode  string `json:"mode"`
	Limit int    `json:"limit"`
}

type modelListGroups struct {
	userGroup   string
	tokenGroup  string
	ownerGroups []string
}

func getModelListGroups(c *gin.Context) (modelListGroups, error) {
	tokenGroup := common.GetContextKeyString(c, constant.ContextKeyTokenGroup)
	userGroup := common.GetContextKeyString(c, constant.ContextKeyUserGroup)
	if userGroup == "" && (tokenGroup == "" || tokenGroup == "auto") {
		var err error
		userGroup, err = model.GetUserGroup(c.GetInt("id"), false)
		if err != nil {
			return modelListGroups{}, err
		}
	}

	if tokenGroup == "auto" {
		return modelListGroups{
			userGroup:   userGroup,
			tokenGroup:  tokenGroup,
			ownerGroups: service.GetRequestAutoGroups(c, userGroup),
		}, nil
	}

	group := userGroup
	if tokenGroup != "" {
		group = tokenGroup
	}
	return modelListGroups{
		userGroup:   userGroup,
		tokenGroup:  tokenGroup,
		ownerGroups: []string{group},
	}, nil
}

// modelListPolicy applies the same token and pricing visibility rules to
// the host model lists and to plugin-native model discovery.
type modelListPolicy struct {
	acceptUnsetPrice bool
	limited          bool
	models           map[string]bool
}

func requestModelListPolicy(c *gin.Context) modelListPolicy {
	acceptUnsetRatioModel := operation_setting.SelfUseModeEnabled
	if !acceptUnsetRatioModel {
		userId := c.GetInt("id")
		if userId > 0 {
			userSettings, _ := model.GetUserSetting(userId, false)
			if userSettings.AcceptUnsetRatioModel {
				acceptUnsetRatioModel = true
			}
		}
	}

	limits, _ := common.GetContextKeyType[map[string]bool](c, constant.ContextKeyTokenModelLimit)
	return modelListPolicy{
		acceptUnsetPrice: acceptUnsetRatioModel,
		limited:          common.GetContextKeyBool(c, constant.ContextKeyTokenModelLimitEnabled),
		models:           limits,
	}
}

func (p modelListPolicy) allows(name string, priced bool) bool {
	if p.limited && !p.models[name] && !p.models[ratio_setting.RoutingMatchModelName(name)] {
		return false
	}
	return p.acceptUnsetPrice || priced
}

func ListModels(c *gin.Context, modelType int) {
	policy := requestModelListPolicy(c)
	userModelNames := make([]string, 0)
	groups, err := getModelListGroups(c)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{
			"success": false,
			"message": "get user group failed",
		})
		return
	}
	ownerGroups := groups.ownerGroups
	models := service.GetGroupsEnabledModels(ownerGroups)
	var prices map[string]bool
	if !policy.acceptUnsetPrice {
		pin, _, _ := service.GetChannelConstraints(c).ResolvedPin()
		prices, err = model.PricedTaskModels(models, ownerGroups, pin.ChannelId)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"success": false, "message": "get model pricing failed"})
			return
		}
	}
	for _, modelName := range models {
		priced, scoped := prices[modelName]
		if !scoped && !policy.acceptUnsetPrice {
			priced = helper.HasModelBillingConfig(modelName)
		}
		if !policy.allows(modelName, priced) {
			continue
		}
		userModelNames = append(userModelNames, modelName)
	}

	// Match the model square's default localeCompare ordering by model name.
	slices.SortFunc(userModelNames, collate.New(language.Und).CompareString)

	if modelType == constant.ChannelTypeCodex {
		var capabilities map[string]*modelsDevCapabilities
		if len(userModelNames) > 0 {
			capabilities, err = getModelsDevCapabilities(c.Request.Context())
			if err != nil {
				c.JSON(http.StatusBadGateway, gin.H{"error": gin.H{
					"type":    "server_error",
					"code":    "model_capabilities_unavailable",
					"message": i18n.T(c, i18n.MsgModelCapabilitiesUnavailable, map[string]any{"Error": err.Error()}),
				}})
				return
			}
		}
		models := make([]codexModel, 0, len(userModelNames))
		for i, modelName := range userModelNames {
			entry := codexModel{
				Slug:                       modelName,
				DisplayName:                modelName,
				SupportedReasoningLevels:   []codexReasoningLevel{},
				ShellType:                  "unified_exec",
				Visibility:                 "list",
				SupportedInAPI:             true,
				Priority:                   i,
				BaseInstructions:           "You are a helpful coding assistant.",
				TruncationPolicy:           codexTruncationPolicy{Mode: "bytes", Limit: 10000},
				ExperimentalSupportedTools: []string{},
				InputModalities:            []string{"text"},
			}
			if capability, ok := capabilities[modelName]; ok {
				if capability.Name != "" {
					entry.DisplayName = capability.Name
				}
				entry.Description = capability.Description
				limits := capability.Limit
				entry.MaxContextWindow = max(limits.Context, limits.Input, 0)
				if limits.Context > 0 && limits.Input > 0 {
					entry.MaxContextWindow = min(limits.Context, limits.Input)
				}
				if !capability.Capabilities.Tools.Supported {
					entry.ShellType = "disabled"
				}
				if capability.Modalities.Input != nil {
					entry.InputModalities = capability.Modalities.Input
				}
				entry.setReasoningLevels(capability)
			}
			entry.ContextWindow = entry.MaxContextWindow
			if limit := helper.ModelContextTierLimit(modelName); limit > 0 && (entry.MaxContextWindow == 0 || limit < entry.MaxContextWindow) {
				entry.ContextWindow = limit
			}
			models = append(models, entry)
		}
		c.JSON(http.StatusOK, gin.H{"models": models})
		return
	}

	ownerByModel := map[string]string{}
	if len(ownerGroups) > 0 {
		ownerByModel = getPreferredModelOwners(userModelNames, ownerGroups)
	}
	userOpenAiModels := make([]dto.OpenAIModels, 0, len(userModelNames))
	for _, modelName := range userModelNames {
		userOpenAiModels = append(userOpenAiModels, buildOpenAIModel(modelName, ownerByModel))
	}

	switch modelType {
	case constant.ChannelTypeAnthropic:
		useranthropicModels := make([]dto.AnthropicModel, len(userOpenAiModels))
		for i, model := range userOpenAiModels {
			useranthropicModels[i] = dto.AnthropicModel{
				ID:          model.Id,
				CreatedAt:   time.Unix(int64(model.Created), 0).UTC().Format(time.RFC3339),
				DisplayName: model.Id,
				Type:        "model",
			}
		}
		firstID := ""
		lastID := ""
		if len(useranthropicModels) > 0 {
			firstID = useranthropicModels[0].ID
			lastID = useranthropicModels[len(useranthropicModels)-1].ID
		}
		c.JSON(200, gin.H{
			"data":     useranthropicModels,
			"first_id": firstID,
			"has_more": false,
			"last_id":  lastID,
		})
	case constant.ChannelTypeGemini:
		userGeminiModels := make([]dto.GeminiModel, len(userOpenAiModels))
		for i, model := range userOpenAiModels {
			userGeminiModels[i] = dto.GeminiModel{
				Name:        model.Id,
				DisplayName: model.Id,
			}
		}
		c.JSON(200, gin.H{
			"models":        userGeminiModels,
			"nextPageToken": nil,
		})
	default:
		c.JSON(200, gin.H{
			"success": true,
			"data":    userOpenAiModels,
			"object":  "list",
		})
	}
}

func ChannelListModels(c *gin.Context) {
	c.JSON(200, gin.H{
		"success": true,
		"data":    openAIModels,
	})
}

func DashboardListModels(c *gin.Context) {
	modelsByChannel := make(map[int][]string, len(channelId2Models))
	for channelType, models := range channelId2Models {
		modelsByChannel[channelType] = append([]string(nil), models...)
	}
	for channelType := 1; channelType <= constant.ChannelTypeDummy; channelType++ {
		if models := channelTypePluginModels(channelType); len(models) > 0 {
			modelsByChannel[channelType] = models
		}
	}
	c.JSON(200, gin.H{
		"success": true,
		"data":    modelsByChannel,
	})
}

func EnabledListModels(c *gin.Context) {
	c.JSON(200, gin.H{
		"success": true,
		"data":    model.GetEnabledModels(),
	})
}

func RetrieveModel(c *gin.Context, modelType int) {
	modelId := c.Param("model")
	if aiModel, ok := openAIModelsMap[modelId]; ok {
		switch modelType {
		case constant.ChannelTypeAnthropic:
			c.JSON(200, dto.AnthropicModel{
				ID:          aiModel.Id,
				CreatedAt:   time.Unix(int64(aiModel.Created), 0).UTC().Format(time.RFC3339),
				DisplayName: aiModel.Id,
				Type:        "model",
			})
		default:
			c.JSON(200, aiModel)
		}
	} else {
		openAIError := types.OpenAIError{
			Message: fmt.Sprintf("The model '%s' does not exist", modelId),
			Type:    "invalid_request_error",
			Param:   "model",
			Code:    "model_not_found",
		}
		c.JSON(200, gin.H{
			"error": openAIError,
		})
	}
}
