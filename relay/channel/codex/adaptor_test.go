package codex

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetRequestURLAlphaSearch(t *testing.T) {
	adaptor := &Adaptor{}
	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:    constant.ChannelTypeCodex,
			ChannelBaseUrl: "https://chatgpt.com",
		},
		RelayMode: relayconstant.RelayModeAlphaSearch,
	}

	url, err := adaptor.GetRequestURL(info)
	require.NoError(t, err)
	assert.Equal(t, "https://chatgpt.com/backend-api/codex/alpha/search", url)
}

// The Codex backend rejects these fields, so the adaptor clears them rather
// than forwarding what the client sent.
func TestConvertOpenAIResponsesRequestDropsUnsupportedFields(t *testing.T) {
	adaptor := &Adaptor{}
	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{ChannelType: constant.ChannelTypeCodex},
		RelayMode:   relayconstant.RelayModeResponses,
	}

	converted, err := adaptor.ConvertOpenAIResponsesRequest(nil, info, dto.OpenAIResponsesRequest{
		Model:                "gpt-5-codex",
		Input:                json.RawMessage(`"hello"`),
		MaxOutputTokens:      lo.ToPtr(uint(128)),
		Temperature:          lo.ToPtr(1.0),
		TopP:                 lo.ToPtr(0.9),
		FrequencyPenalty:     json.RawMessage(`1.5`),
		PresencePenalty:      json.RawMessage(`1.5`),
		Metadata:             json.RawMessage(`{"request":"example"}`),
		PromptCacheRetention: json.RawMessage(`"24h"`),
		PromptCacheKey:       json.RawMessage(`"cache-route"`),
		PromptCacheOptions:   json.RawMessage(`{"foo":true}`),
		SafetyIdentifier:     json.RawMessage(`"example"`),
		TopLogProbs:          lo.ToPtr(1),
	})
	require.NoError(t, err)

	request, ok := converted.(dto.OpenAIResponsesRequest)
	require.True(t, ok)
	assert.Nil(t, request.MaxOutputTokens)
	assert.Nil(t, request.Temperature)
	assert.Nil(t, request.TopP)
	assert.Nil(t, request.FrequencyPenalty)
	assert.Nil(t, request.PresencePenalty)
	assert.Nil(t, request.Metadata)
	// Cache policy depends on the final destination and must still see prewarm.
	assert.JSONEq(t, `"24h"`, string(request.PromptCacheRetention))
	assert.JSONEq(t, `{"foo":true}`, string(request.PromptCacheOptions))
	assert.JSONEq(t, `"cache-route"`, string(request.PromptCacheKey))
	assert.Nil(t, request.SafetyIdentifier)
	assert.Nil(t, request.TopLogProbs)
}

func TestConvertedTextUsesCodexSSEWithoutDuplicatingPrompt(t *testing.T) {
	for _, format := range []types.RelayFormat{types.RelayFormatOpenAI, types.RelayFormatClaude} {
		t.Run(string(format), func(t *testing.T) {
			info := &relaycommon.RelayInfo{
				RelayMode:   relayconstant.RelayModeResponses,
				RelayFormat: format,
				ChannelMeta: &relaycommon.ChannelMeta{
					ChannelType:    constant.ChannelTypeCodex,
					ApiKey:         `{"access_token":"test-key","account_id":"test-account"}`,
					ChannelSetting: dto.ChannelSettings{SystemPrompt: "Channel prompt", SystemPromptOverride: true},
				},
			}
			adaptor := &Adaptor{}
			instructions := json.RawMessage(`"Channel prompt\nClient prompt"`)
			converted, err := adaptor.ConvertOpenAIResponsesRequest(nil, info, dto.OpenAIResponsesRequest{
				Model: "gpt-5-codex", Instructions: instructions, Stream: lo.ToPtr(false),
				PromptCacheKey: json.RawMessage(`"session-1"`),
			})
			require.NoError(t, err)
			request := converted.(dto.OpenAIResponsesRequest)
			assert.Equal(t, instructions, request.Instructions)
			assert.JSONEq(t, `"session-1"`, string(request.PromptCacheKey))
			require.NotNil(t, request.Stream)
			assert.True(t, *request.Stream)
			assert.False(t, info.IsStream, "the client requested a non-streaming response")

			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
			c.Request.Header.Set("Accept", "application/json")
			header := make(http.Header)
			require.NoError(t, adaptor.SetupRequestHeader(c, &header, info))
			assert.Equal(t, "text/event-stream", header.Get("Accept"))
		})
	}
}
