package router

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/plugins"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestListModelsSupportsOpenAIAndGeminiAuthentication(t *testing.T) {
	setupRelayRouterTestDB(t)

	user := model.User{
		Username: "models-user",
		Status:   common.UserStatusEnabled,
		Group:    "default",
		Quota:    100,
	}
	require.NoError(t, model.DB.Create(&user).Error)
	require.NoError(t, model.DB.Create(&model.Token{
		UserId:         user.Id,
		Key:            "modelstestkey",
		Status:         common.TokenStatusEnabled,
		ExpiredTime:    -1,
		UnlimitedQuota: true,
	}).Error)

	engine := gin.New()
	SetRelayRouter(engine)

	tests := []struct {
		name           string
		path           string
		headerName     string
		expectedObject string
		expectedField  string
	}{
		{
			name:           "OpenAI bearer token",
			path:           "/v1/models",
			headerName:     "Authorization",
			expectedObject: "list",
			expectedField:  "data",
		},
		{
			name:          "Codex client version",
			path:          "/v1/models?client_version=0.98.0",
			headerName:    "Authorization",
			expectedField: "models",
		},
		{
			name:          "Codex path without client version",
			path:          "/v1/codex/models",
			headerName:    "Authorization",
			expectedField: "models",
		},
		{
			name:           "Empty client version keeps OpenAI format",
			path:           "/v1/models?client_version=",
			headerName:     "Authorization",
			expectedObject: "list",
			expectedField:  "data",
		},
		{
			name:          "Gemini API key header",
			path:          "/v1/models",
			headerName:    "x-goog-api-key",
			expectedField: "models",
		},
		{
			name:          "Gemini API key query",
			path:          "/v1/models?key=modelstestkey",
			expectedField: "models",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, test.path, nil)
			if test.headerName != "" {
				value := "modelstestkey"
				if test.headerName == "Authorization" {
					value = "Bearer " + value
				}
				request.Header.Set(test.headerName, value)
			}

			engine.ServeHTTP(recorder, request)

			require.Equal(t, http.StatusOK, recorder.Code)
			var payload map[string]any
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &payload))
			assert.Contains(t, payload, test.expectedField)
			assert.NotContains(t, payload, "error")
			if test.expectedObject != "" {
				assert.Equal(t, test.expectedObject, payload["object"])
			}
		})
	}
}

func TestCodexRelayAliases(t *testing.T) {
	h := newRelayHarness(t)
	const body = `{"model":"` + relayTestModel + `","input":"work","reasoning":{"effort":"disabled"}}`
	const reply = `{"id":"resp_1","object":"response","status":"completed","output":[],"usage":{"input_tokens":1000,"output_tokens":200,"total_tokens":1200}}`
	h.upstream.respond = respondWith(http.StatusOK, "application/json", reply)
	h.install(t, h.newChannel(constant.ChannelTypeOpenAI, "upstream-key"))
	const query = "?trace=one%2Ftwo&trace=three"
	standard := h.post(t, "/v1/responses"+query, body)
	require.Equal(t, http.StatusOK, standard.status, standard.body)
	aliased := h.post(t, "/v1/codex/responses"+query, body)
	require.Equal(t, http.StatusOK, aliased.status, aliased.body)
	assert.Equal(t, "resp_1", gjson.Get(aliased.body, "id").Str)
	assert.Positive(t, aliased.quota)
	assertBilledAlike(t, standard, aliased)
	requests := h.upstream.captured()
	require.Len(t, requests, 2)
	assert.Equal(t, "/v1/responses"+query, requests[1].URL)
	assert.Equal(t, "Bearer upstream-key", requests[1].Header.Get("Authorization"))
	assert.Equal(t, "disabled", gjson.Get(requests[1].Body, "reasoning.effort").Str)

	h.install(t, h.newChannel(constant.ChannelTypeCodex, `{"access_token":"codex-key","account_id":"account"}`))
	const stream = `data: {"type":"response.completed","response":` + reply + "}\n\ndata: [DONE]\n\n"
	for _, tc := range []struct{ path, input, contentType, reply string }{
		{"/responses", `{"model":"` + relayTestModel + `","input":"work","reasoning":{"effort":"disabled"},"stream":true}`, "text/event-stream", stream},
		{"/responses/compact", `{"model":"` + relayTestModel + `","input":"work"}`, "application/json", `{"id":"resp_2","object":"response.compaction","output":[],"usage":{"input_tokens":1000,"output_tokens":200,"total_tokens":1200}}`},
		{"/alpha/search", `{"model":"` + relayTestModel + `","query":"weather"}`, "application/json", `{"results":[]}`},
	} {
		h.upstream.reset()
		h.upstream.respond = respondWith(http.StatusOK, tc.contentType, tc.reply)
		out := h.post(t, "/v1/codex"+tc.path, tc.input)
		require.Equal(t, http.StatusOK, out.status, "%s: %s", tc.path, out.body)
		requests := h.upstream.captured()
		require.Len(t, requests, 1)
		assert.Equal(t, "/backend-api/codex"+tc.path, requests[0].URL)
		if tc.path == "/responses" {
			assert.Contains(t, out.header.Get("Content-Type"), "text/event-stream")
			assert.Contains(t, out.body, "response.completed")
			assert.Equal(t, "disabled", gjson.Get(requests[0].Body, "reasoning.effort").Str)
		}
	}
}

func TestCodexWebSocketTransportNegotiation(t *testing.T) {
	const name = "gpt-6.3-astra"
	h := newRelayHarness(t)
	channel := h.newChannel(constant.ChannelTypeOpenAI, "http-key")
	channel.Models = name
	channel.Priority = common.GetPointer(int64(10))
	h.install(t, channel)
	url := "ws" + strings.TrimPrefix(h.gateway.URL, "http") + "/v1/codex/responses"
	headers := http.Header{"X-Codex-Routing-Hint": {"model=" + name + ";tier=priority"}}
	_, resp, err := websocket.DefaultDialer.Dial(url, headers)
	require.ErrorIs(t, err, websocket.ErrBadHandshake)
	require.NotNil(t, resp)
	resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)

	headers.Set("Authorization", "Bearer "+relayTestToken)
	for _, cache := range []bool{false, true} {
		common.MemoryCacheEnabled = cache
		_, resp, err = websocket.DefaultDialer.Dial(url, headers)
		require.ErrorIs(t, err, websocket.ErrBadHandshake)
		require.NotNil(t, resp)
		resp.Body.Close()
		assert.Equal(t, http.StatusUpgradeRequired, resp.StatusCode, "cache=%t", cache)
	}

	// Neither an unknown model nor a forbidden one should disclose a route
	// through the upgrade status. Authorization still applies to each create.
	limited := &model.Token{
		UserId: h.userID, Key: "limitedrelaytoken", Status: common.TokenStatusEnabled,
		ExpiredTime: -1, UnlimitedQuota: true, ModelLimitsEnabled: true, ModelLimits: relayTestModel,
	}
	require.NoError(t, model.DB.Create(limited).Error)
	for _, tc := range []struct {
		key, model string
		status     int
	}{
		{relayTestToken, "not-configured", http.StatusNotFound},
		{limited.Key, name, http.StatusForbidden},
	} {
		headers.Set("Authorization", "Bearer "+tc.key)
		headers.Set("X-Codex-Routing-Hint", "model="+tc.model)
		ws, _, err := websocket.DefaultDialer.Dial(url, headers)
		require.NoError(t, err)
		require.NoError(t, ws.SetReadDeadline(time.Now().Add(3*time.Second)))
		require.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"`+tc.model+`","input":"hi"}`)))
		_, event, err := ws.ReadMessage()
		require.NoError(t, err)
		assert.Equal(t, int64(tc.status), gjson.GetBytes(event, "status").Int())
		require.NoError(t, ws.Close())
		h.waitIdle(t)
	}

	// Even a lower-priority WebSocket route should keep the upgrade available.
	native := h.newChannel(constant.ChannelTypeOpenAI, "ws-key")
	native.Models = name
	native.SetSetting(dto.ChannelSettings{ResponsesWebSocketEnabled: true})
	require.NoError(t, native.Insert())
	model.InitChannelCache()
	headers.Set("Authorization", "Bearer "+relayTestToken)
	headers.Set("X-Codex-Routing-Hint", "model="+name)
	for _, cache := range []bool{false, true} {
		common.MemoryCacheEnabled = cache
		ws, _, err := websocket.DefaultDialer.Dial(url, headers)
		require.NoError(t, err)
		require.NoError(t, ws.Close())
		h.waitIdle(t)
	}
	assert.Empty(t, h.upstream.captured())
}

func TestCodexRelayAccess(t *testing.T) {
	h := newRelayHarness(t)
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/models"},
		{http.MethodGet, "/responses"},
		{http.MethodGet, "/responses/resp_1"},
		{http.MethodPost, "/responses"},
		{http.MethodPost, "/responses/compact"},
		{http.MethodPost, "/alpha/search"},
	} {
		req, err := http.NewRequest(tc.method, h.gateway.URL+"/v1/codex"+tc.path, nil)
		require.NoError(t, err)
		resp, err := h.gateway.Client().Do(req)
		require.NoError(t, err)
		resp.Body.Close()
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "%s %s", tc.method, tc.path)
	}

	req, err := http.NewRequest(http.MethodGet, h.gateway.URL+"/v1/codex/responses/resp_missing", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+relayTestToken)
	resp, err := h.gateway.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.Contains(t, gjson.GetBytes(body, "error.message").Str, "resp_missing")
	assert.Equal(t, http.StatusNotFound, h.post(t, "/v1/codex/chat/completions", relayTestBody).status)

	url := "ws" + strings.TrimPrefix(h.gateway.URL, "http") + "/v1/codex/responses"
	ws, _, err := websocket.DefaultDialer.Dial(url, http.Header{"Authorization": {"Bearer " + relayTestToken}})
	require.NoError(t, err)
	require.NoError(t, ws.Close())
	h.waitIdle(t)
	assert.Empty(t, h.upstream.captured())
}

func TestGeminiRelayHandsLongRunningPredictionToPluginRoute(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, i18n.Init())
	user := model.User{Username: "veo-user", Status: common.UserStatusEnabled, Group: "default", Quota: 100}
	require.NoError(t, model.DB.Create(&user).Error)
	require.NoError(t, model.DB.Create(&model.Token{UserId: user.Id, Key: "veotestkey", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}).Error)

	engine := gin.New()
	SetRelayRouter(engine)
	source, err := plugins.Source("google")
	require.NoError(t, err)
	registry := jsplugin.NewRegistry()
	_, err = registry.RegisterFactory(source, jsplugin.Options{Key: "google"})
	require.NoError(t, err)
	// The plugin route authenticates as in production, then names itself.
	handlers := func(generation *jsplugin.RoutingGeneration, group jsplugin.RouteGroup) []gin.HandlerFunc {
		production := productionPluginRouteHandlers(generation, group)
		return []gin.HandlerFunc{production[0], production[1], production[2], func(c *gin.Context) {
			c.String(http.StatusOK, "plugin %s for user %d", group.Bindings[0].Plugin.Meta.Key, c.GetInt("id"))
		}}
	}
	require.NoError(t, registry.SetGenerationPreparer(newPluginGenerationBuilder(engine.Routes(), nil, handlers).prepare))
	require.Empty(t, registry.RoutingErrors())
	previousRegistry := defaultPluginDispatcher.registry
	defaultPluginDispatcher.registry = registry
	t.Cleanup(func() { defaultPluginDispatcher.registry = previousRegistry })
	engine.NoRoute(defaultPluginDispatcher.dispatch)

	for _, testCase := range []struct {
		method   string
		path     string
		toPlugin bool
	}{
		{method: http.MethodPost, path: "/v1beta/models/veo-3.1-generate-preview:predictLongRunning", toPlugin: true},
		{method: http.MethodGet, path: "/v1beta/models/veo-3.1-generate-preview/operations/task_sample", toPlugin: true},
		{method: http.MethodPost, path: "/v1beta/models/gemini-2.5-flash:generateContent"},
	} {
		t.Run(testCase.path, func(t *testing.T) {
			request := httptest.NewRequest(testCase.method, testCase.path, strings.NewReader(`{}`))
			request.Header.Set("x-goog-api-key", "veotestkey")
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, request)

			if testCase.toPlugin {
				assert.Equal(t, fmt.Sprintf("plugin google for user %d", user.Id), recorder.Body.String())
				return
			}
			// The relay looks for a Gemini channel serving the model; there is none.
			assert.Equal(t, http.StatusNotFound, recorder.Code)
			assert.Contains(t, recorder.Body.String(), `"code":"model_not_found"`)
		})
	}
}

func TestFrontendBaseURLRedirectPreservesHost(t *testing.T) {
	gin.SetMode(gin.TestMode)
	originalIsMasterNode := common.IsMasterNode
	common.IsMasterNode = false
	t.Cleanup(func() { common.IsMasterNode = originalIsMasterNode })
	t.Setenv("FRONTEND_BASE_URL", "https://frontend.example.com/")

	engine := gin.New()
	SetRouter(engine, WebAssets{})

	tests := []struct {
		target       string
		wantLocation string
	}{
		{"/console/token?page=2", "https://frontend.example.com/console/token?page=2"},
		{"a.attacker.test://x/console/token?page=2", "https://frontend.example.com/console/token?page=2"},
		{"a.attacker.test:@evil.test/console", "https://frontend.example.com/"},
		{"//attacker.test/console", "https://frontend.example.com/attacker.test/console"},
	}
	for _, tt := range tests {
		t.Run(tt.target, func(t *testing.T) {
			parsedTarget, err := url.ParseRequestURI(tt.target)
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.URL = parsedTarget
			req.RequestURI = tt.target
			recorder := httptest.NewRecorder()

			engine.ServeHTTP(recorder, req)

			require.Equal(t, http.StatusMovedPermanently, recorder.Code)
			location := recorder.Header().Get("Location")
			assert.Equal(t, tt.wantLocation, location)
			parsedLocation, err := url.Parse(location)
			require.NoError(t, err)
			assert.Equal(t, "frontend.example.com", parsedLocation.Host)
		})
	}
}

func setupRelayRouterTestDB(t *testing.T) {
	t.Helper()

	gin.SetMode(gin.TestMode)
	originalIsMasterNode := common.IsMasterNode
	originalRedisEnabled := common.RedisEnabled
	originalSQLitePath := common.SQLitePath
	originalMainDatabaseType := common.MainDatabaseType()
	originalLogDatabaseType := common.LogDatabaseType()
	originalSQLDSN, hadSQLDSN := os.LookupEnv("SQL_DSN")

	common.IsMasterNode = false
	common.RedisEnabled = false
	common.SQLitePath = fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	require.NoError(t, os.Setenv("SQL_DSN", "local"))
	require.NoError(t, model.InitDB())
	model.LOG_DB = model.DB
	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Token{}, &model.Ability{}))

	t.Cleanup(func() {
		if sqlDB, err := model.DB.DB(); err == nil {
			_ = sqlDB.Close()
		}
		common.IsMasterNode = originalIsMasterNode
		common.RedisEnabled = originalRedisEnabled
		common.SQLitePath = originalSQLitePath
		common.SetDatabaseTypes(originalMainDatabaseType, originalLogDatabaseType)
		if hadSQLDSN {
			require.NoError(t, os.Setenv("SQL_DSN", originalSQLDSN))
		} else {
			require.NoError(t, os.Unsetenv("SQL_DSN"))
		}
	})
}
