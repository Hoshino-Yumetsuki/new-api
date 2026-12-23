package channel_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/relay/channel"
	"github.com/QuantumNous/new-api/relay/channel/cloudflare"
	"github.com/QuantumNous/new-api/relay/channel/newapi"
	"github.com/QuantumNous/new-api/relay/channel/ollama"
	"github.com/QuantumNous/new-api/relay/channel/volcengine"
	"github.com/QuantumNous/new-api/relay/channel/xai"
	"github.com/QuantumNous/new-api/relay/channel/zhipu_4v"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProviderResponsesRouteForConvertedMessages(t *testing.T) {
	for _, tc := range []struct {
		name    string
		adaptor channel.Adaptor
		baseURL string
		wantURL string
	}{
		{"New API", &newapi.Adaptor{}, "https://newapi.invalid", "https://newapi.invalid/v1/responses"},
		{"Ollama", &ollama.Adaptor{}, "http://localhost:11434", "http://localhost:11434/v1/responses"},
		{"Ark", &volcengine.Adaptor{}, "https://ark.cn-beijing.volces.com", "https://ark.cn-beijing.volces.com/api/v3/responses"},
		{"Ark Coding Plan", &volcengine.Adaptor{}, "doubao-coding-plan", "https://ark.cn-beijing.volces.com/api/coding/v3/responses"},
		{"Zhipu Coding Plan", &zhipu_4v.Adaptor{}, "glm-coding-plan", "https://open.bigmodel.cn/api/v1/responses"},
		{"Z.AI Coding Plan", &zhipu_4v.Adaptor{}, "glm-coding-plan-international", "https://api.z.ai/api/v1/responses"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := &relaycommon.RelayInfo{
				RelayMode:      relayconstant.RelayModeResponses,
				RelayFormat:    types.RelayFormatClaude,
				RequestURLPath: "/v1/responses",
				ChannelMeta:    &relaycommon.ChannelMeta{ChannelBaseUrl: tc.baseURL, ApiKey: "test-key"},
			}
			url, err := tc.adaptor.GetRequestURL(info)
			require.NoError(t, err)
			assert.Equal(t, tc.wantURL, url)

			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages?beta=true", nil)
			c.Request.Header.Set("Anthropic-Version", "2023-06-01")
			c.Request.Header.Set("Anthropic-Beta", "test-beta")
			header := make(http.Header)
			require.NoError(t, tc.adaptor.SetupRequestHeader(c, &header, info))
			assert.Equal(t, "Bearer test-key", header.Get("Authorization"))
			assert.Empty(t, header.Get("Anthropic-Version"))
			assert.Empty(t, header.Get("Anthropic-Beta"))
			assert.Empty(t, header.Get("X-Api-Key"))
		})
	}
}

func TestCloudflareRejectsUnsupportedMessages(t *testing.T) {
	result, err := (&cloudflare.Adaptor{}).ConvertClaudeRequest(nil, &relaycommon.RelayInfo{}, &dto.ClaudeRequest{})
	require.ErrorContains(t, err, "/v1/messages endpoint not supported")
	assert.Nil(t, result)
}

func TestXAIResponsesDoesNotSendChatAliasesUpstream(t *testing.T) {
	for _, tc := range []struct {
		mappedModel string
		wantChat    bool
	}{
		{"grok-4-1-fast-reasoning-search", true},
		{"grok-3-mini-high", true},
		{"grok-3-mini-low", true},
		{"grok-3-mini", false},
		{"grok-4-1-fast-reasoning", false},
	} {
		info := &relaycommon.RelayInfo{
			OriginModelName: "mapped-grok",
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: tc.mappedModel},
		}
		assert.Equal(t, tc.wantChat, xai.RequiresChatCompletions(info), tc.mappedModel)
	}
}
