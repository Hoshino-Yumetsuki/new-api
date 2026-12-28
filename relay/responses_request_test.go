package relay

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/request_plugin_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestPrepareResponsesRequestPersistent(t *testing.T) {
	disableGlobalPassThrough(t)
	const official = `{"experimental":{"persistent":{"deadline":"24h"},"other":false},"summary":"auto","context":"auto"}`
	const tools = `[{"type":"clock"},{"type":"function","name":"lookup","parameters":{"type":"object"}}]`
	const public = `{"experimental":{"persistent":{"deadline":"24h"}}}`
	const codex = `{"effort":"disabled"}`
	for _, tc := range []struct {
		name, reasoning, want, wantCodex, effort string
		modifier, mapped, override               string
		passthrough, conflict                    bool
	}{
		{name: "picker alias", reasoning: `{"effort":"persistent","summary":"auto"}`, want: `{"experimental":{"persistent":{"deadline":"24h"}},"summary":"auto"}`, wantCodex: `{"effort":"disabled","summary":"auto"}`, effort: "persistent"},
		{name: "Codex wire value", reasoning: codex, want: public, wantCodex: codex, effort: "persistent"},
		{name: "official persistent", reasoning: official, want: official, effort: "persistent"},
		{name: "ordinary disabled thinking", reasoning: `{"effort":"none"}`, want: `{"effort":"none"}`, effort: "none"},
		{name: "modifier selects persistent", modifier: "@effort:persistent", reasoning: `{"effort":"low"}`, want: public, wantCodex: codex, effort: "persistent"},
		{name: "mapped modifier beats legacy suffix", modifier: "-high", mapped: "gpt-6.3-astra@effort:persistent", reasoning: `{"effort":"low"}`, want: public, wantCodex: codex, effort: "persistent"},
		{name: "override selects persistent", override: "persistent", reasoning: `{"effort":"low"}`, want: public, wantCodex: codex, effort: "persistent"},
		{name: "override replaces persistent", override: "high", reasoning: codex, want: `{"effort":"high"}`, effort: "high"},
		{name: "override conflicts with official config", override: "high", reasoning: official, conflict: true},
		{name: "bare enable keeps mode", modifier: "@thinking:on", reasoning: codex, want: public, wantCodex: codex, effort: "persistent"},
		{name: "budget overrides wire alias", modifier: "@thinking:1024", reasoning: codex, want: `{"effort":"low"}`, effort: "low"},
		{name: "budget overrides official config", modifier: "@thinking:1024", reasoning: official, want: `{"effort":"low","experimental":{"other":false},"summary":"auto","context":"auto"}`, effort: "low"},
		{name: "modifier overrides wire alias", modifier: "@effort:high", reasoning: `{"effort":"disabled"}`, want: `{"effort":"high"}`, effort: "high"},
		{name: "modifier keeps official config", modifier: "@effort:persistent", reasoning: official, want: official, effort: "persistent"},
		{name: "modifier overrides official config", modifier: "@effort:high", reasoning: official, want: `{"effort":"high","experimental":{"other":false},"summary":"auto","context":"auto"}`, effort: "high"},
		{name: "conflicting controls", reasoning: `{"effort":"high","experimental":{"persistent":{"deadline":"24h"}}}`, conflict: true},
		{name: "passthrough keeps bytes", reasoning: `{"effort":"persistent"}`, passthrough: true},
	} {
		for channel, channelType := range map[string]int{"openai": constant.ChannelTypeOpenAI, "codex": constant.ChannelTypeCodex} {
			t.Run(channel+"/"+tc.name, func(t *testing.T) {
				model := "gpt-6.3-astra" + tc.modifier
				raw := `{"model":"` + model + `","input":"work","tools":` + tools + `,"reasoning":` + tc.reasoning + `}`
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(raw))
				c.Request.Header.Set("Content-Type", "application/json")
				t.Cleanup(func() { common.CleanupBodyStorage(c) })
				common.SetContextKey(c, constant.ContextKeyOriginalModel, model)
				common.SetContextKey(c, constant.ContextKeyChannelType, channelType)
				common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, constant.GetChannelBaseURL(channelType))
				common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PassThroughBodyEnabled: tc.passthrough})
				if tc.mapped != "" {
					c.Set("model_mapping", `{"`+model+`":"`+tc.mapped+`"}`)
				}
				if tc.override != "" {
					common.SetContextKey(c, constant.ContextKeyChannelParamOverride, map[string]any{"operations": []any{
						map[string]any{"path": "reasoning.effort", "mode": "set", "value": tc.override},
					}})
				}
				req, err := helper.GetAndValidateResponsesRequest(c)
				require.NoError(t, err)
				info := relaycommon.GenRelayInfoResponses(c, req)
				_, body, closer, apiErr := PrepareResponsesRequest(c, info, req)
				if tc.conflict {
					require.NotNil(t, apiErr)
					assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
					assert.True(t, types.IsSkipRetryError(apiErr))
					assert.ErrorContains(t, apiErr, "reasoning.experimental.persistent")
					return
				}
				require.Nil(t, apiErr)
				defer closer.Close()
				wire, err := io.ReadAll(body)
				require.NoError(t, err)
				if tc.passthrough {
					assert.Equal(t, raw, string(wire))
					return
				}
				want := tc.want
				if channelType == constant.ChannelTypeCodex && tc.wantCodex != "" {
					want = tc.wantCodex
				}
				assert.JSONEq(t, want, gjson.GetBytes(wire, "reasoning").Raw)
				assert.JSONEq(t, tools, gjson.GetBytes(wire, "tools").Raw)
				assert.Equal(t, tc.effort, info.ReasoningEffort)
				original, err := common.Marshal(req.Reasoning)
				require.NoError(t, err)
				assert.JSONEq(t, tc.reasoning, string(original), "retry must see the original request")
			})
		}
	}
}

func TestPersistentChatFinalProtocol(t *testing.T) {
	disableGlobalPassThrough(t)
	settings := model_setting.GetGlobalSettings()
	saved := settings.ChatCompletionsToResponsesPolicy
	t.Cleanup(func() { settings.ChatCompletionsToResponsesPolicy = saved })
	settings.ChatCompletionsToResponsesPolicy = model_setting.ChatCompletionsToResponsesPolicy{}
	channelSettings := dto.ChannelSettings{Proxy: "http://persistent-probe.invalid:8080"}
	client, err := service.GetHttpClientWithProxySettings(channelSettings.Proxy, channelSettings)
	require.NoError(t, err)
	t.Cleanup(func() { service.InvalidateProxyClient(channelSettings.Proxy) })
	for _, channel := range []int{constant.ChannelTypeOpenAI, constant.ChannelTypeNewAPI} {
		t.Run(constant.ChannelTypeNames[channel], func(t *testing.T) {
			probe := &cacheProbeTransport{}
			client.Transport = probe
			channelSettings.PreferResponses = channel == constant.ChannelTypeOpenAI
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			req := &dto.GeneralOpenAIRequest{Model: "gpt-6.3-astra", Messages: []dto.Message{{Role: "user", Content: "hello"}}}
			common.SetContextKey(c, constant.ContextKeyOriginalModel, req.Model)
			common.SetContextKey(c, constant.ContextKeyChannelType, channel)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://api.openai.com")
			common.SetContextKey(c, constant.ContextKeyChannelSetting, channelSettings)
			common.SetContextKey(c, constant.ContextKeyChannelParamOverride, map[string]any{"reasoning_effort": "persistent"})
			info := relaycommon.GenRelayInfoOpenAI(c, req)
			apiErr := TextHelper(c, info)
			if !channelSettings.PreferResponses {
				require.ErrorContains(t, apiErr, "Responses upstream")
				assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
				assert.True(t, types.IsSkipRetryError(apiErr))
				assert.Nil(t, probe.body)
				return
			}
			require.ErrorContains(t, apiErr, "end of capture")
			assert.JSONEq(t, `{"experimental":{"persistent":{"deadline":"24h"}}}`, gjson.GetBytes(probe.body, "reasoning").Raw)
			assert.JSONEq(t, `[{"type":"clock"}]`, gjson.GetBytes(probe.body, "tools").Raw)
			assert.Equal(t, "persistent", info.ReasoningEffort)
		})
	}
}

func TestPersistentResponsesDestination(t *testing.T) {
	disableGlobalPassThrough(t)
	const tool = `{"type":"function","name":"clock","parameters":{"type":"integer","const":9007199254740993}}`
	const public = `{"experimental":{"persistent":{"deadline":"24h"},"other":false}}`
	const disabled = `{"effort":"disabled"}`
	const alias = `{"effort":"persistent","experimental":{"other":false}}`
	for _, tc := range []struct {
		name                   string
		channel                int
		route, reasoning, want string
		addClock               bool
	}{
		{"OpenAI missing clock", constant.ChannelTypeOpenAI, "", public, public, true},
		{"public shorthand", constant.ChannelTypeOpenAI, "", alias, public, true},
		{"OpenRouter native effort", constant.ChannelTypeOpenRouter, "", disabled, disabled, false},
		{"third party route", constant.ChannelTypeAdvancedCustom, "https://api.openai.com.example/v1/responses", disabled, disabled, false},
		{"Codex route", constant.ChannelTypeAdvancedCustom, "https://chatgpt.com/backend-api/codex/responses", alias, `{"effort":"disabled","experimental":{"other":false}}`, false},
		{"public route", constant.ChannelTypeAdvancedCustom, "https://api.openai.com/v1/responses", disabled, `{"experimental":{"persistent":{"deadline":"24h"}}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"model":"gpt-6.3-astra","input":"work","tools":[` + tool + `],"reasoning":` + tc.reasoning + `}`
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(raw))
			var req dto.OpenAIResponsesRequest
			require.NoError(t, common.Unmarshal([]byte(raw), &req))
			common.SetContextKey(c, constant.ContextKeyOriginalModel, req.Model)
			common.SetContextKey(c, constant.ContextKeyChannelType, tc.channel)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, constant.GetChannelBaseURL(tc.channel))
			if tc.route != "" {
				common.SetContextKey(c, constant.ContextKeyChannelOtherSetting, dto.ChannelOtherSettings{AdvancedCustom: &dto.AdvancedCustomConfig{Routes: []dto.AdvancedCustomRoute{{
					IncomingPath: "/v1/responses", UpstreamPath: tc.route, Converter: relayconvert.ConverterNone,
				}}}})
			}
			info := relaycommon.GenRelayInfoResponses(c, &req)
			_, body, closer, apiErr := PrepareResponsesRequest(c, info, &req)
			require.Nil(t, apiErr)
			defer closer.Close()
			wire, err := io.ReadAll(body)
			require.NoError(t, err)
			assert.JSONEq(t, tc.want, gjson.GetBytes(wire, "reasoning").Raw)
			if tc.want == disabled {
				assert.Equal(t, "disabled", info.ReasoningEffort)
			}
			wantTools := tool
			if tc.addClock {
				wantTools += `,{"type":"clock"}`
			}
			assert.Equal(t, "["+wantTools+"]", gjson.GetBytes(wire, "tools").Raw)
		})
	}
}

func TestPersistentResponsesWebSocket(t *testing.T) {
	disableGlobalPassThrough(t)
	for _, tc := range []struct {
		channel             int
		effort, want, tools string
	}{
		{constant.ChannelTypeCodex, "persistent", `{"effort":"disabled"}`, ""},
		{constant.ChannelTypeCodex, "disabled", `{"effort":"disabled"}`, ""},
		{constant.ChannelTypeOpenAI, "disabled", `{"experimental":{"persistent":{"deadline":"24h"}}}`, `[{"type":"clock"}]`},
	} {
		t.Run(constant.ChannelTypeNames[tc.channel]+"/"+tc.effort, func(t *testing.T) {
			create, _, err := normalizeResponsesWSTestMessage([]byte(`{"type":"response.create","model":"gpt-6.3-astra","input":"hi","reasoning":{"effort":"` + tc.effort + `"}}`))
			require.NoError(t, err)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
			common.SetContextKey(c, constant.ContextKeyOriginalModel, create.Request.Model)
			common.SetContextKey(c, constant.ContextKeyChannelType, tc.channel)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, constant.GetChannelBaseURL(tc.channel))
			info := relaycommon.GenRelayInfoResponses(c, &create.Request)
			wire, apiErr := buildResponsesWSCreatePayload(c, info, create.Request, create.Generate, "")
			require.Nil(t, apiErr)
			assert.Equal(t, "response.create", gjson.GetBytes(wire, "type").Str)
			assert.JSONEq(t, tc.want, gjson.GetBytes(wire, "reasoning").Raw)
			assert.Equal(t, tc.tools, gjson.GetBytes(wire, "tools").Raw)
			assert.Equal(t, "persistent", info.ReasoningEffort)
		})
	}
}

func TestPrepareResponsesRequestCompactionInput(t *testing.T) {
	const history = `[
		{"type":"configuration_update","reasoning":{"effort":"high"}},
		{"role":"user","content":[{"type":"input_text","text":"configuration_update"}]},
		{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}"},
		{"type":"configuration_update","reasoning":{"effort":"low"}},
		{"type":"function_call_output","call_id":"call_1","output":"found"},
		{"type":"compaction","encrypted_content":"opaque-history"},
		{"type":"future_item","vendor":{"type":"configuration_update","value":9007199254740993}}
	]`
	const compactHistory = `[
		{"role":"user","content":[{"type":"input_text","text":"configuration_update"}]},
		{"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_1","output":"found"},
		{"type":"compaction","encrypted_content":"opaque-history"},
		{"type":"future_item","vendor":{"type":"configuration_update","value":9007199254740993}}
	]`
	for _, channelType := range []int{constant.ChannelTypeOpenAI, constant.ChannelTypeCodex} {
		channelName := "openai"
		if channelType == constant.ChannelTypeCodex {
			channelName = "codex"
		}
		t.Run(channelName, func(t *testing.T) {
			for _, tc := range []struct {
				name        string
				input       string
				want        string
				responses   bool
				passthrough bool
			}{
				{name: "compact history", input: history, want: compactHistory},
				{name: "only configuration updates", input: `[{"type":"configuration_update","reasoning":{"effort":"high"}}]`, want: `[]`},
				{name: "text input", input: `"configuration_update"`, want: `"configuration_update"`},
				{name: "empty history", input: `[]`, want: `[]`},
				{name: "null input", input: `null`, want: `null`},
				{name: "unchanged history", input: compactHistory, want: compactHistory},
				{name: "regular responses retains controls", input: history, want: history, responses: true},
				{name: "passthrough retains controls", input: history, want: history, passthrough: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					path := "/v1/responses/compact"
					if tc.responses {
						path = "/v1/responses"
					}
					request := &dto.OpenAIResponsesRequest{
						Model:        "gpt-5-codex",
						Input:        json.RawMessage(tc.input),
						Instructions: json.RawMessage(`"Keep the user instructions"`),
					}
					rawBody, err := common.Marshal(request)
					require.NoError(t, err)
					c, _ := gin.CreateTestContext(httptest.NewRecorder())
					c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(rawBody)))
					c.Request.Header.Set("Content-Type", "application/json")
					common.SetContextKey(c, constant.ContextKeyOriginalModel, request.Model)
					common.SetContextKey(c, constant.ContextKeyChannelType, channelType)
					common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PassThroughBodyEnabled: tc.passthrough})
					info := relaycommon.GenRelayInfoResponses(c, request)
					if !tc.responses {
						info.RelayMode = relayconstant.RelayModeResponsesCompact
					}
					_, body, closer, apiErr := PrepareResponsesRequest(c, info, request)
					require.Nil(t, apiErr)
					t.Cleanup(func() { assert.NoError(t, closer.Close()) })
					if tc.passthrough {
						storage, err := common.GetBodyStorage(c)
						require.NoError(t, err)
						t.Cleanup(func() { assert.NoError(t, storage.Close()) })
					}
					outbound, err := io.ReadAll(body)
					require.NoError(t, err)
					var converted dto.OpenAIResponsesRequest
					require.NoError(t, common.Unmarshal(outbound, &converted))
					assert.JSONEq(t, tc.want, string(converted.Input))
					if strings.Contains(tc.input, "9007199254740993") {
						assert.Contains(t, string(converted.Input), "9007199254740993", "unknown item payloads must retain numeric precision")
					}
					assert.Equal(t, request.Instructions, converted.Instructions)
					assert.Equal(t, json.RawMessage(tc.input), request.Input, "channel attempts must not mutate replay history")
				})
			}
		})
	}
}

func TestPrepareResponsesRequestDeepSeekEffectiveReasoning(t *testing.T) {
	disableGlobalPassThrough(t)
	settings := model_setting.GetGlobalSettings()
	const input = `[{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{}"}]`
	for _, tc := range []struct {
		name, effort, override, endpoint         string
		passthrough, replaceInput, wantReasoning bool
		globalPassthrough                        bool
	}{
		{name: "override enables thinking", effort: "none", override: "high", wantReasoning: true},
		{name: "override disables thinking", effort: "high", override: "none"},
		{name: "override replaces history", effort: "high", override: "high", replaceInput: true, wantReasoning: true},
		{name: "no override", effort: "high", wantReasoning: true},
		{name: "thinking disabled", effort: "none"},
		{name: "third party endpoint", effort: "none", override: "high", endpoint: "https://other.example"},
		{name: "passthrough bypasses overrides and normalization", effort: "none", override: "high", passthrough: true},
		{name: "global passthrough bypasses normalization", effort: "high", globalPassthrough: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings.PassThroughRequestEnabled = tc.globalPassthrough
			endpoint := tc.endpoint
			if endpoint == "" {
				endpoint = "https://API.DEEPSEEK.COM:443/v1"
			}
			raw := `{"model":"deepseek-flash","reasoning":{"effort":"` + tc.effort + `"},"input":` + input + `}`
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(raw))
			c.Request.Header.Set("Content-Type", "application/json")
			t.Cleanup(func() { common.CleanupBodyStorage(c) })
			common.SetContextKey(c, constant.ContextKeyOriginalModel, "deepseek-flash")
			common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeDeepSeek)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, endpoint)
			common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PassThroughBodyEnabled: tc.passthrough})
			if tc.override != "" {
				ops := []any{map[string]any{"path": "reasoning.effort", "mode": "set", "value": tc.override}, map[string]any{"path": "vendor_extension", "mode": "set", "value": "preserved"}}
				if tc.replaceInput {
					var replacement any
					require.NoError(t, common.Unmarshal([]byte(input), &replacement))
					ops = append(ops, map[string]any{"path": "input", "mode": "set", "value": replacement})
				}
				common.SetContextKey(c, constant.ContextKeyChannelParamOverride, map[string]any{"operations": ops})
			}
			var req dto.OpenAIResponsesRequest
			require.NoError(t, common.Unmarshal([]byte(raw), &req))
			info := relaycommon.GenRelayInfoResponses(c, &req)
			_, body, closer, apiErr := PrepareResponsesRequest(c, info, &req)
			require.Nil(t, apiErr)
			t.Cleanup(func() { require.NoError(t, closer.Close()) })
			wire, err := io.ReadAll(body)
			require.NoError(t, err)
			if tc.passthrough || tc.globalPassthrough {
				assert.JSONEq(t, raw, string(wire))
				return
			}
			wantEffort := tc.effort
			if tc.override != "" {
				wantEffort = tc.override
				assert.Equal(t, "preserved", gjson.GetBytes(wire, "vendor_extension").String())
			}
			assert.Equal(t, wantEffort, gjson.GetBytes(wire, "reasoning.effort").String())
			if tc.wantReasoning {
				assert.Equal(t, "reasoning", gjson.GetBytes(wire, "input.0.type").String())
				assert.Equal(t, " ", gjson.GetBytes(wire, "input.0.content.0.text").String())
				assert.Equal(t, "function_call", gjson.GetBytes(wire, "input.1.type").String())
			} else {
				assert.JSONEq(t, input, gjson.GetBytes(wire, "input").Raw)
			}
		})
	}
}

// finalizedEgressPlugin rejects a body whose first input item is reasoning,
// which only the DeepSeek finalizer adds to the test request.
const finalizedEgressPlugin = `export const meta = {apiVersion: 1, key: "rp-finalized-egress", name: "Finalized egress", version: "1.0.0", author: {name: "Test"}};
export function egress(ctx, req) {
  const input = req.body && req.body.input;
  if (Array.isArray(input) && input.length && input[0].type === "reasoning") {
    return {action: "reject", code: "finalized.seen", message: "Egress saw the finalized body"};
  }
  return {action: "continue"};
}`

func TestPrepareResponsesRequestEgressReadsTheFinalizedBody(t *testing.T) {
	disableGlobalPassThrough(t)
	require.NoError(t, i18n.Init())
	plugin, err := jsplugin.DefaultRegistry.Register(finalizedEgressPlugin, jsplugin.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = jsplugin.DefaultRegistry.Unregister(plugin.Meta.Key) })
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{request_plugin_setting.InstancesOption: `[{"id":"fe","name":"Finalized","plugin":"rp-finalized-egress","enabled":true,"global":true}]`}))
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{request_plugin_setting.InstancesOption: "[]"}))
	})

	raw := `{"model":"deepseek-flash","reasoning":{"effort":"high"},"input":[{"type":"function_call","call_id":"c1","name":"lookup","arguments":"{}"}]}`
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(raw))
	c.Request.Header.Set("Content-Type", "application/json")
	t.Cleanup(func() { common.CleanupBodyStorage(c) })
	common.SetContextKey(c, constant.ContextKeyOriginalModel, "deepseek-flash")
	common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeDeepSeek)
	common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://api.deepseek.com")
	common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{})
	_, _, apiErr := requestplugin.Ingress(c, types.RelayFormatOpenAIResponses)
	require.Nil(t, apiErr)
	var req dto.OpenAIResponsesRequest
	require.NoError(t, common.Unmarshal([]byte(raw), &req))
	info := relaycommon.GenRelayInfoResponses(c, &req)
	_, _, closer, apiErr := PrepareResponsesRequest(c, info, &req)
	if closer != nil {
		t.Cleanup(func() { _ = closer.Close() })
	}
	require.NotNil(t, apiErr, "egress must read the reasoning item the finalizer added")
	assert.Equal(t, types.ErrorCodeRequestRejected, apiErr.GetErrorCode())
}

func TestPrepareResponsesClaudeCacheBreakpoints(t *testing.T) {
	disableGlobalPassThrough(t)
	const marked = `[{"role":"developer","content":[{"type":"input_text","text":"rules","prompt_cache_breakpoint":{"mode":"explicit","ttl":"12h"}}]},
	{"role":"user","content":"run"},{"type":"function_call","call_id":"fc","name":"read","arguments":"{}"},
	{"type":"function_call_output","call_id":"fc","output":[{"type":"input_text","text":"result","prompt_cache_breakpoint":{"mode":"explicit"}}]}]`
	const plain = `[{"role":"user","content":"first"},{"role":"assistant","content":"ok"},{"role":"user","content":"again"}]`
	const five = `[{"role":"user","content":[{"type":"input_text","text":"a","prompt_cache_breakpoint":{"mode":"explicit"}},{"type":"input_text","text":"b","prompt_cache_breakpoint":{"mode":"explicit"}},{"type":"input_text","text":"c","prompt_cache_breakpoint":{"mode":"explicit"}},{"type":"input_text","text":"d","prompt_cache_breakpoint":{"mode":"explicit"}},{"type":"input_text","text":"e","prompt_cache_breakpoint":{"mode":"explicit"}}]}]`
	native := constant.GetChannelBaseURL(constant.ChannelTypeAnthropic)
	for _, tc := range []struct {
		name, endpoint, input, extra string
		count                        int
		pass                         bool
	}{
		{"active boundary", native + "/", marked, `,"prompt_cache_options":{"mode":"explicit"}`, 2, false},
		{"no inferred writes", native, plain, `,"prompt_cache_key":"shared"`, 0, false},
		{"no extra boundary", native, marked, "", 2, false},
		{"limit", native, five, "", 4, false},
		{"custom endpoint", "https://other.example", marked, "", 0, false},
		{"passthrough", native, marked, "", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"model":"claude-sonnet-4","input":` + tc.input + tc.extra + "}"
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(raw))
			c.Request.Header.Set("Content-Type", "application/json")
			t.Cleanup(func() { common.CleanupBodyStorage(c) })
			common.SetContextKey(c, constant.ContextKeyOriginalModel, "claude-sonnet-4")
			common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeAnthropic)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, tc.endpoint)
			common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PassThroughBodyEnabled: tc.pass})
			var req dto.OpenAIResponsesRequest
			require.NoError(t, common.Unmarshal([]byte(raw), &req))
			info := relaycommon.GenRelayInfoResponses(c, &req)
			_, body, closer, apiErr := PrepareResponsesRequest(c, info, &req)
			require.Nil(t, apiErr)
			defer closer.Close()
			wire, err := io.ReadAll(body)
			require.NoError(t, err)
			if tc.pass {
				assert.JSONEq(t, raw, string(wire))
				return
			}
			assert.False(t, gjson.GetBytes(wire, "cache_control").Exists())
			assert.NotContains(t, string(wire), "prompt_cache_")
			assert.Equal(t, tc.count, strings.Count(string(wire), `"cache_control"`))
			if tc.count == 2 {
				for _, path := range []string{"system.0", "messages.2.content.0"} {
					assert.JSONEq(t, `{"type":"ephemeral"}`, gjson.GetBytes(wire, path+".cache_control").Raw)
				}
				assert.False(t, gjson.GetBytes(wire, "messages.2.content.0.content.0.cache_control").Exists())
			}
		})
	}
}

func disableGlobalPassThrough(t *testing.T) {
	t.Helper()
	settings := model_setting.GetGlobalSettings()
	previous := settings.PassThroughRequestEnabled
	t.Cleanup(func() { settings.PassThroughRequestEnabled = previous })
	settings.PassThroughRequestEnabled = false
}

func TestResponsesPromptCacheByDestination(t *testing.T) {
	disableGlobalPassThrough(t)
	const marked = `{"mode":"explicit"}`
	const input = `[{"role":"user","content":[{"type":"input_text","text":"prefix","prompt_cache_breakpoint":` + marked + `}]},
		{"type":"function_call_output","call_id":"c","output":[{"type":"input_text","text":"result","prompt_cache_breakpoint":` + marked + `}]},
		{"type":"function_call_output","call_id":"d","output":[{"prompt_cache_breakpoint":"customer data","id":9007199254740993}]},
		{"type":"message","role":"user","content":"tail","prompt_cache_\u0062reakpoint":` + marked + `}]`
	const old, current = "gpt-5.5", "gpt-5.6-sol"
	for _, tc := range []struct {
		name                                           string
		channel                                        int
		model, mapped, override, base, options, policy string
		drop, pass                                     bool
		reject                                         string
	}{
		{name: "old snapshot", model: "gpt-4o-2024-08-06", drop: true},
		{name: "short snapshot", model: "gpt-4-0613", drop: true},
		{name: "preview snapshot", model: "gpt-4-1106-preview", drop: true},
		{name: "mapped down", model: current, mapped: old, drop: true, policy: "safe"},
		{name: "mapped up", model: old, mapped: current},
		{name: "override wins", model: old, override: current},
		{name: "override drops", model: current, override: "gpt-5.4-mini", drop: true},
		{name: "unknown variant", model: "gpt-5.5-vendor"},
		{name: "future version", model: "gpt-5.10"},
		{name: "custom endpoint", model: old, base: "https://api.openai.com.example"},
		{name: "azure deployment", model: old, channel: constant.ChannelTypeAzure, base: "https://test.openai.azure.com"},
		{name: "OpenRouter", model: old, channel: constant.ChannelTypeOpenRouter},
		{name: "Codex", model: current, channel: constant.ChannelTypeCodex, drop: true},
		{name: "Codex custom upstream", model: old, channel: constant.ChannelTypeCodex, base: "https://compatible.example"},
		{name: "Codex passthrough", model: old, channel: constant.ChannelTypeCodex, pass: true},
		{name: "strict", model: old, policy: "strict", reject: "prompt_cache"},
		{name: "prewarm", model: current, channel: constant.ChannelTypeCodex, options: `{"prewarm":true}`, reject: "prewarm"},
		{name: "last prewarm true", model: old, options: `{"prewarm":false,"prewarm":true}`, reject: "prewarm"},
		{name: "last prewarm false", model: old, options: `{"prewarm":true,"prewarm":false}`, drop: true},
		{name: "unknown option stays upstream", model: old, options: `{"action":"future"}`},
		{name: "native prewarm", model: current, options: `{"prewarm":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			channel := tc.channel
			if channel == 0 {
				channel = constant.ChannelTypeOpenAI
			}
			base := tc.base
			if base == "" {
				base = constant.GetChannelBaseURL(channel)
			}
			options := tc.options
			if options == "" {
				options = marked
			}
			raw := `{"model":"` + tc.model + `","input":` + input + `,"prompt_cache_options":` + options + `,"prompt_cache_key":"group","prompt_cache_retention":"24h","tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{"prompt_cache_breakpoint":{"type":"string"}}}}]}`
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(raw))
			c.Request.Header.Set("Content-Type", "application/json")
			t.Cleanup(func() { common.CleanupBodyStorage(c) })
			common.SetContextKey(c, constant.ContextKeyOriginalModel, tc.model)
			common.SetContextKey(c, constant.ContextKeyChannelType, channel)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, base)
			common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PassThroughBodyEnabled: tc.pass})
			common.SetContextKey(c, constant.ContextKeyChannelOtherSetting, dto.ChannelOtherSettings{ToolLossPolicy: tc.policy})
			if tc.mapped != "" {
				c.Set("model_mapping", `{"`+tc.model+`":"`+tc.mapped+`"}`)
			}
			if tc.override != "" {
				common.SetContextKey(c, constant.ContextKeyChannelParamOverride, map[string]any{"model": tc.override})
			}
			var req dto.OpenAIResponsesRequest
			require.NoError(t, common.Unmarshal([]byte(raw), &req))
			info := relaycommon.GenRelayInfoResponses(c, &req)
			_, body, closer, apiErr := PrepareResponsesRequest(c, info, &req)
			if tc.reject != "" {
				require.NotNil(t, apiErr)
				assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
				assert.ErrorContains(t, apiErr, tc.reject)
				assert.True(t, types.IsSkipRetryError(apiErr))
				assert.Nil(t, body)
				return
			}
			require.Nil(t, apiErr)
			defer closer.Close()
			wire, err := io.ReadAll(body)
			require.NoError(t, err)
			for _, path := range []string{"input.0.content.0.prompt_cache_breakpoint", "input.1.output.0.prompt_cache_breakpoint", "input.3.prompt_cache_breakpoint", "prompt_cache_options"} {
				assert.Equal(t, !tc.drop, gjson.GetBytes(wire, path).Exists(), path)
			}
			assert.Equal(t, tc.drop, len(info.ConversionDiagnostics()) > 0)
			assert.Equal(t, "group", gjson.GetBytes(wire, "prompt_cache_key").String())
			retention := gjson.GetBytes(wire, "prompt_cache_retention")
			if channel == constant.ChannelTypeCodex && tc.drop {
				assert.False(t, retention.Exists())
			} else {
				assert.Equal(t, "24h", retention.String())
			}
			assert.Equal(t, "string", gjson.GetBytes(wire, "tools.0.parameters.properties.prompt_cache_breakpoint.type").String())
			assert.Equal(t, `[{"prompt_cache_breakpoint":"customer data","id":9007199254740993}]`, gjson.GetBytes(wire, "input.2.output").Raw)
			assert.Equal(t, "result", gjson.GetBytes(wire, "input.1.output.0.text").String())
		})
	}
}

func TestChatPromptCachePreservesToolData(t *testing.T) {
	const toolData = `[{"prompt_cache_breakpoint":"application value","count":9007199254740993}]`
	const body = `{"model":"gpt-5.3-codex","messages":[
		{"role":"tool","tool_call_id":"c","content":` + toolData + `},
		{"role":"user","content":[{"type":"text","text":"question","prompt_cache_breakpoint":{"mode":"explicit","ttl":"12h"},"cache_control":{"type":"ephemeral"}}]}
	]}`
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	info := &relaycommon.RelayInfo{
		RelayFormat: types.RelayFormatOpenAI, RequestURLPath: c.Request.URL.Path,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelType:    constant.ChannelTypeOpenAI,
			ChannelBaseUrl: constant.GetChannelBaseURL(constant.ChannelTypeOpenAI),
		},
	}
	wire, apiErr := finalizeTextRequest(c, info, &openai.Adaptor{}, []byte(body))
	require.Nil(t, apiErr)
	assert.Equal(t, toolData, gjson.GetBytes(wire, "messages.0.content").Raw)
	assert.JSONEq(t, `{"type":"text","text":"question","cache_control":{"type":"ephemeral"}}`, gjson.GetBytes(wire, "messages.1.content.0").Raw)

	// An unknown marker can depend on the root options. Keep the pair intact.
	extended := strings.Replace(body, `"ttl":"12h"`, `"vendor":true`, 1)
	extended = strings.Replace(extended, `"messages":`, `"prompt_cache_options":{"mode":"explicit"},"messages":`, 1)
	wire, apiErr = finalizeTextRequest(c, info, &openai.Adaptor{}, []byte(extended))
	require.Nil(t, apiErr)
	assert.Equal(t, extended, string(wire))
}

// Inspect the wire body through a private test proxy client. Stop at the
// transport boundary so these cases cannot run inference or settlement.
type cacheProbeTransport struct {
	body []byte
}

func (p *cacheProbeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	data, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	p.body = data
	return &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"error":{"type":"invalid_request_error","message":"end of capture"}}`)),
	}, nil
}

func TestExplicitCacheOnConvertedRequests(t *testing.T) {
	disableGlobalPassThrough(t)
	const chat = `{"model":"gpt-5.5","messages":[{"role":"user","content":[{"type":"text","text":"hello","prompt_cache_breakpoint":{"mode":"explicit"}}]}]}`
	const messages = `{"model":"gpt-5.6-sol","max_tokens":32,"messages":[{"role":"user","content":[{"type":"text","text":"hello","cache_control":{"type":"ephemeral"}}]}]}`
	settings := model_setting.GetGlobalSettings()
	saved := settings.ChatCompletionsToResponsesPolicy
	t.Cleanup(func() { settings.ChatCompletionsToResponsesPolicy = saved })
	channelSettings := dto.ChannelSettings{Proxy: "http://cache-probe.invalid:8080"}
	client, err := service.GetHttpClientWithProxySettings(channelSettings.Proxy, channelSettings)
	require.NoError(t, err)
	t.Cleanup(func() { service.InvalidateProxyClient(channelSettings.Proxy) })
	native := constant.GetChannelBaseURL(constant.ChannelTypeOpenAI)
	for _, tc := range []struct {
		name, endpoint, path, raw, model, override, field string
		keep                                              bool
	}{
		{"chat via responses", native, "/v1/chat/completions", chat, "gpt-5.5", "", "input", false},
		{"compatible proxy", "https://compatible.example", "/v1/chat/completions", chat, "gpt-5.5", "", "input", true},
		{"messages native", native, "/v1/messages", messages, "gpt-5.6-sol", "", "messages", true},
		{"messages late downgrade", native, "/v1/messages", messages, "gpt-5.6-sol", "gpt-5.5", "messages", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := &cacheProbeTransport{}
			client.Transport = probe
			settings.ChatCompletionsToResponsesPolicy = model_setting.ChatCompletionsToResponsesPolicy{
				Enabled: tc.field == "input", AllChannels: true, ModelPatterns: []string{".*"},
			}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.raw))
			c.Request.Header.Set("Content-Type", "application/json")
			common.SetContextKey(c, constant.ContextKeyOriginalModel, tc.model)
			common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeOpenAI)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, tc.endpoint)
			common.SetContextKey(c, constant.ContextKeyChannelSetting, channelSettings)
			if tc.override != "" {
				common.SetContextKey(c, constant.ContextKeyChannelParamOverride, map[string]any{"model": tc.override})
			}
			var apiErr *types.NewAPIError
			if tc.path == "/v1/messages" {
				var req dto.ClaudeRequest
				require.NoError(t, common.Unmarshal([]byte(tc.raw), &req))
				apiErr = ClaudeHelper(c, relaycommon.GenRelayInfoClaude(c, &req))
			} else {
				var req dto.GeneralOpenAIRequest
				require.NoError(t, common.Unmarshal([]byte(tc.raw), &req))
				apiErr = TextHelper(c, relaycommon.GenRelayInfoOpenAI(c, &req))
			}
			require.ErrorContains(t, apiErr, "end of capture")
			if tc.override != "" {
				assert.Equal(t, tc.override, gjson.GetBytes(probe.body, "model").String())
			}
			assert.Equal(t, "hello", gjson.GetBytes(probe.body, tc.field+".0.content.0.text").String())
			assert.Equal(t, tc.keep, gjson.GetBytes(probe.body, tc.field+".0.content.0.prompt_cache_breakpoint").Exists())
		})
	}
}

func TestResponsesPromptCacheUsesResolvedChatRoute(t *testing.T) {
	disableGlobalPassThrough(t)
	const raw = `{"model":"gpt-5.4","input":[{"role":"user","content":[{"type":"input_text","text":"question","prompt_cache_breakpoint":{"mode":"explicit"}}]}]}`
	for _, tc := range []struct {
		base, route string
		keep        bool
	}{
		{"https://compatible.example", "https://api.openai.com/v1/chat/completions", false},
		{"https://api.openai.com", "https://compatible.example/v1/chat/completions", true},
	} {
		t.Run(tc.route, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(raw))
			var req dto.OpenAIResponsesRequest
			require.NoError(t, common.Unmarshal([]byte(raw), &req))
			common.SetContextKey(c, constant.ContextKeyOriginalModel, req.Model)
			common.SetContextKey(c, constant.ContextKeyChannelType, constant.ChannelTypeAdvancedCustom)
			common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, tc.base)
			common.SetContextKey(c, constant.ContextKeyChannelOtherSetting, dto.ChannelOtherSettings{AdvancedCustom: &dto.AdvancedCustomConfig{Routes: []dto.AdvancedCustomRoute{{
				IncomingPath: "/v1/responses", UpstreamPath: tc.route, Converter: relayconvert.ConverterOpenAIResponsesToOpenAIChat,
			}}}})
			info := relaycommon.GenRelayInfoResponses(c, &req)
			_, body, closer, apiErr := PrepareResponsesRequest(c, info, &req)
			require.Nil(t, apiErr)
			defer closer.Close()
			wire, err := io.ReadAll(body)
			require.NoError(t, err)
			assert.Equal(t, "question", gjson.GetBytes(wire, "messages.0.content.0.text").String())
			assert.Equal(t, tc.keep, gjson.GetBytes(wire, "messages.0.content.0.prompt_cache_breakpoint").Exists())
		})
	}
}
