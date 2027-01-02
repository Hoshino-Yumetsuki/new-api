package controller

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	perfmetrics "github.com/QuantumNous/new-api/pkg/perf_metrics"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type listModelsResponse struct {
	Success bool               `json:"success"`
	Data    []dto.OpenAIModels `json:"data"`
	Object  string             `json:"object"`
}

type userModelsResponse struct {
	Success bool     `json:"success"`
	Data    []string `json:"data"`
}

func setupModelListControllerTestDB(t *testing.T) *gorm.DB {
	t.Helper()

	initModelListColumnNames(t)

	gin.SetMode(gin.TestMode)
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled = false

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	model.DB = db
	model.LOG_DB = db

	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Channel{}, &model.Ability{}, &model.Model{}, &model.Vendor{}))

	t.Cleanup(func() {
		sqlDB, err := db.DB()
		if err == nil {
			_ = sqlDB.Close()
		}
	})

	return db
}

func initModelListColumnNames(t *testing.T) {
	t.Helper()

	originalIsMasterNode := common.IsMasterNode
	originalSQLitePath := common.SQLitePath
	originalMainDatabaseType := common.MainDatabaseType()
	originalLogDatabaseType := common.LogDatabaseType()
	originalSQLDSN, hadSQLDSN := os.LookupEnv("SQL_DSN")
	defer func() {
		common.IsMasterNode = originalIsMasterNode
		common.SQLitePath = originalSQLitePath
		common.SetDatabaseTypes(originalMainDatabaseType, originalLogDatabaseType)
		if hadSQLDSN {
			require.NoError(t, os.Setenv("SQL_DSN", originalSQLDSN))
		} else {
			require.NoError(t, os.Unsetenv("SQL_DSN"))
		}
	}()

	common.IsMasterNode = false
	common.SQLitePath = fmt.Sprintf("file:%s_init?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	require.NoError(t, os.Setenv("SQL_DSN", "local"))

	require.NoError(t, model.InitDB())
	if model.DB != nil {
		sqlDB, err := model.DB.DB()
		if err == nil {
			_ = sqlDB.Close()
		}
	}
}

func withTieredBillingConfig(t *testing.T, modes map[string]string, exprs map[string]string) {
	t.Helper()

	saved := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(key, value string) error {
		if strings.HasPrefix(key, "billing_setting.") {
			saved[key] = value
		}
		return nil
	}))
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(saved))
		model.InvalidatePricingCache()
	})

	modeBytes, err := common.Marshal(modes)
	require.NoError(t, err)
	exprBytes, err := common.Marshal(exprs)
	require.NoError(t, err)

	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"billing_setting.billing_mode": string(modeBytes),
		"billing_setting.billing_expr": string(exprBytes),
	}))
	model.InvalidatePricingCache()
}

func withSelfUseModeDisabled(t *testing.T) {
	t.Helper()

	original := operation_setting.SelfUseModeEnabled
	operation_setting.SelfUseModeEnabled = false
	t.Cleanup(func() {
		operation_setting.SelfUseModeEnabled = original
	})
}

func withSelfUseModeEnabled(t *testing.T) {
	t.Helper()

	original := operation_setting.SelfUseModeEnabled
	operation_setting.SelfUseModeEnabled = true
	t.Cleanup(func() {
		operation_setting.SelfUseModeEnabled = original
	})
}

func decodeListModelsPayload(t *testing.T, recorder *httptest.ResponseRecorder) listModelsResponse {
	t.Helper()

	require.Equal(t, http.StatusOK, recorder.Code)
	var payload listModelsResponse
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &payload))
	require.True(t, payload.Success)
	require.Equal(t, "list", payload.Object)
	return payload
}

func decodeListModelsResponse(t *testing.T, recorder *httptest.ResponseRecorder) map[string]struct{} {
	t.Helper()

	payload := decodeListModelsPayload(t, recorder)
	ids := make(map[string]struct{}, len(payload.Data))
	for _, item := range payload.Data {
		ids[item.Id] = struct{}{}
	}
	return ids
}

func pricingByModelName(pricings []model.Pricing) map[string]model.Pricing {
	byName := make(map[string]model.Pricing, len(pricings))
	for _, pricing := range pricings {
		byName[pricing.ModelName] = pricing
	}
	return byName
}

func modelSquareData[T any](t *testing.T, handler gin.HandlerFunc, path, userGroup string) T {
	t.Helper()
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, path, nil)
	if userGroup != "" {
		common.SetContextKey(ctx, constant.ContextKeyUserGroup, userGroup)
	}
	handler(ctx)
	require.Equal(t, http.StatusOK, recorder.Code)
	var response struct {
		Success bool `json:"success"`
		Data    T    `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	require.True(t, response.Success)
	return response.Data
}

func TestModelSquareGroupVisibility(t *testing.T) {
	originalGroups := setting.UserUsableGroups2JSONString()
	originalRatios := ratio_setting.GroupRatio2JSONString()
	t.Cleanup(func() {
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(originalGroups))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(originalRatios))
	})

	for _, dialect := range []struct{ kind, env string }{{"sqlite", ""}, {"mysql", "TEST_MYSQL_DSN"}, {"postgres", "TEST_POSTGRES_DSN"}} {
		t.Run(dialect.kind, func(t *testing.T) {
			if dialect.env != "" && os.Getenv(dialect.env) == "" {
				t.Skip("set " + dialect.env + " to run this database")
			}
			db := modelManagementDB(t, dialect.kind, os.Getenv(dialect.env))
			require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Public"}`))
			require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"internal":2}`))
			require.NoError(t, db.Create(&[]model.Ability{
				{Model: "shared", Group: "default", ChannelId: 1, Enabled: true},
				{Model: "shared", Group: "internal", ChannelId: 1, Enabled: true},
				{Model: "private-only", Group: "internal", ChannelId: 1, Enabled: true},
				{Model: "wildcard", Group: "all", ChannelId: 1, Enabled: true},
				{Model: "wildcard", Group: "internal", ChannelId: 1, Enabled: true},
			}).Error)
			model.InvalidatePricingCache()
			t.Cleanup(model.InvalidatePricingCache)

			guest := pricingByModelName(modelSquareData[[]model.Pricing](t, GetPricing, "/api/pricing", ""))
			assert.Equal(t, []string{"default"}, guest["shared"].EnableGroup)
			assert.Equal(t, []string{"all"}, guest["wildcard"].EnableGroup)
			assert.NotContains(t, guest, "private-only")
			member := pricingByModelName(modelSquareData[[]model.Pricing](t, GetPricing, "/api/pricing", "internal"))
			assert.ElementsMatch(t, []string{"default", "internal"}, member["shared"].EnableGroup)
			assert.Equal(t, []string{"internal"}, member["private-only"].EnableGroup)

			require.NoError(t, db.AutoMigrate(&model.PerfMetric{}))
			ts := time.Now().Add(-time.Hour).Unix()
			require.NoError(t, db.Create(&[]model.PerfMetric{
				{ModelName: "shared", Group: "default", BucketTs: ts, RequestCount: 1, SuccessCount: 1},
				{ModelName: "shared", Group: "internal", BucketTs: ts, RequestCount: 1},
				{ModelName: "private-only", Group: "internal", BucketTs: ts, RequestCount: 1},
			}).Error)
			const detailPath = "/api/perf-metrics?model=shared"
			const summaryPath = "/api/perf-metrics/summary?recent_model=private-only"
			detail := modelSquareData[perfmetrics.QueryResult](t, GetPerfMetrics, detailPath, "")
			require.Len(t, detail.Groups, 1)
			assert.Equal(t, "default", detail.Groups[0].Group)
			denied := modelSquareData[perfmetrics.QueryResult](t, GetPerfMetrics, detailPath+"&group=internal", "")
			assert.Empty(t, denied.Groups)
			summary := modelSquareData[perfmetrics.SummaryAllResult](t, GetPerfMetricsSummary, summaryPath, "")
			require.Len(t, summary.Models, 1)
			assert.Equal(t, "shared", summary.Models[0].ModelName)
			assert.Equal(t, 100.0, summary.Models[0].SuccessRate)
			assert.NotContains(t, summary.RecentSuccessSeries, "private-only")
			allowed := modelSquareData[perfmetrics.QueryResult](t, GetPerfMetrics, detailPath+"&group=internal", "internal")
			require.Len(t, allowed.Groups, 1)
			assert.Equal(t, "internal", allowed.Groups[0].Group)

			require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{}`))
			assert.Empty(t, modelSquareData[[]model.Pricing](t, GetPricing, "/api/pricing", ""))
			assert.Empty(t, modelSquareData[perfmetrics.QueryResult](t, GetPerfMetrics, detailPath, "").Groups)
			assert.Empty(t, modelSquareData[perfmetrics.SummaryAllResult](t, GetPerfMetricsSummary, summaryPath, "").Models)
			dashboard := modelSquareData[perfmetrics.SummaryAllResult](t, GetDashboardPerfMetricsSummary, "/api/data/perf-metrics/summary", "")
			assert.Len(t, dashboard.Models, 2)
			require.NotNil(t, dashboard.Summary)
			assert.Equal(t, 33.33, dashboard.Summary.SuccessRate)
		})
	}
}

func TestModelSquareOrderFollowsSavedSetting(t *testing.T) {
	originalGroups := setting.UserUsableGroups2JSONString()
	originalOrder := *operation_setting.GetModelSquareSetting()
	originalDataExport := common.DataExportEnabled
	t.Cleanup(func() {
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(originalGroups))
		*operation_setting.GetModelSquareSetting() = originalOrder
		common.DataExportEnabled = originalDataExport
	})

	for _, dialect := range []struct{ kind, env string }{{"sqlite", ""}, {"mysql", "TEST_MYSQL_DSN"}, {"postgres", "TEST_POSTGRES_DSN"}} {
		t.Run(dialect.kind, func(t *testing.T) {
			if dialect.env != "" && os.Getenv(dialect.env) == "" {
				t.Skip("set " + dialect.env + " to run this database")
			}
			db := modelManagementDB(t, dialect.kind, os.Getenv(dialect.env))
			// The service caches usage across databases, so usage ordering is
			// covered in the service tests and the query is checked directly below.
			common.DataExportEnabled = false
			*operation_setting.GetModelSquareSetting() = operation_setting.ModelSquareSetting{SortMode: "manual", SortMetric: "tokens", SortDays: 7, SortModels: []string{}}
			require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Public"}`))
			vendor := model.Vendor{Name: "Acme", Icon: "Acme.Color"}
			require.NoError(t, db.Create(&vendor).Error)
			require.NoError(t, db.Create(&model.Model{ModelName: "vip-only", Icon: "Vip.Color", VendorID: vendor.Id, Status: 1}).Error)
			require.NoError(t, db.Create(&[]model.Ability{
				{Model: "alpha", Group: "default", ChannelId: 1, Enabled: true},
				{Model: "gamma", Group: "default", ChannelId: 1, Enabled: true},
				{Model: "vip-only", Group: "vip", ChannelId: 1, Enabled: true},
			}).Error)
			model.InvalidatePricingCache()
			t.Cleanup(model.InvalidatePricingCache)

			manual := []string{"gamma", "alpha"}
			for _, step := range []struct {
				key, value string
				rejected   bool
				want       []string
			}{
				{want: []string{}},
				{key: "model_square_setting.sort_models", value: `["gamma","vip-only","alpha","gamma"]`, want: manual},
				{key: "model_square_setting.sort_mode", value: "random", rejected: true, want: manual},
				{key: "model_square_setting.sort_metric", value: "cost", rejected: true, want: manual},
				{key: "model_square_setting.sort_days", value: "3", rejected: true, want: manual},
				{key: "model_square_setting.sort_models", value: `"gamma"`, rejected: true, want: manual},
			} {
				if step.key != "" {
					err := model.UpdateOption(step.key, step.value)
					if step.rejected {
						require.Error(t, err, step.key)
					} else {
						require.NoError(t, err, step.key)
					}
				}
				recorder := httptest.NewRecorder()
				ctx, _ := gin.CreateTestContext(recorder)
				ctx.Request = httptest.NewRequest(http.MethodGet, "/api/pricing", nil)
				GetPricing(ctx)
				require.Equal(t, http.StatusOK, recorder.Code)
				var response struct {
					ModelOrder map[string][]string `json:"model_order"`
				}
				require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
				assert.Equal(t, map[string][]string{"recommended": step.want, "requests": {}, "tokens": {}}, response.ModelOrder, step.key)
			}

			// The admin preview offers the models of every group.
			assert.ElementsMatch(t, []modelSquareUsage{
				{ModelName: "alpha"},
				{ModelName: "gamma"},
				{ModelName: "vip-only", Icon: "Vip.Color", VendorName: "Acme", VendorIcon: "Acme.Color"},
			}, modelSquareData[[]modelSquareUsage](t, GetModelSquareUsage, "/api/models/square_usage?days=7", ""))

			require.NoError(t, db.AutoMigrate(&model.QuotaData{}))
			now := time.Now().Unix()
			require.NoError(t, db.Create(&[]model.QuotaData{
				{UserID: 1, Username: "a", ModelName: "alpha", CreatedAt: now - 3600, Count: 3, TokenUsed: 100},
				{UserID: 2, Username: "b", ModelName: "alpha", CreatedAt: now - 7200, Count: 2},
				{UserID: 1, Username: "a", ModelName: "vip-only", CreatedAt: now - 3600, Count: 1},
				{UserID: 1, Username: "a", ModelName: "gamma", CreatedAt: now - 8*24*3600, Count: 9, TokenUsed: 900},
				{UserID: 1, Username: "a", ModelName: "", CreatedAt: now - 3600, Count: 4, TokenUsed: 40},
			}).Error)
			totals, err := model.GetModelUsageTotals(now-7*24*3600, now)
			require.NoError(t, err)
			assert.ElementsMatch(t, []model.ModelUsageTotal{
				{ModelName: "alpha", Requests: 5, Tokens: 100},
				{ModelName: "vip-only", Requests: 1},
			}, totals)
		})
	}
}

func decodeUserModelsResponse(t *testing.T, recorder *httptest.ResponseRecorder) []string {
	t.Helper()

	require.Equal(t, http.StatusOK, recorder.Code)
	var payload userModelsResponse
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &payload))
	require.True(t, payload.Success)
	return payload.Data
}

func TestGetUserModelsFiltersByRequestedGroup(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.Create(&model.User{
		Id:       1002,
		Username: "playground-model-user",
		Password: "password",
		Group:    "default",
		Status:   common.UserStatusEnabled,
	}).Error)
	require.NoError(t, db.Create(&[]model.Ability{
		{Group: "default", Model: "zz-default-only-model", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-disabled-model", ChannelId: 1, Enabled: false},
	}).Error)

	defaultRecorder := httptest.NewRecorder()
	defaultContext, _ := gin.CreateTestContext(defaultRecorder)
	defaultContext.Request = httptest.NewRequest(http.MethodGet, "/api/user/models?group=default", nil)
	defaultContext.Set("id", 1002)

	GetUserModels(defaultContext)

	defaultModels := decodeUserModelsResponse(t, defaultRecorder)
	require.ElementsMatch(t, []string{"zz-default-only-model"}, defaultModels)

	vipRecorder := httptest.NewRecorder()
	vipContext, _ := gin.CreateTestContext(vipRecorder)
	vipContext.Request = httptest.NewRequest(http.MethodGet, "/api/user/models?group=vip", nil)
	vipContext.Set("id", 1002)

	GetUserModels(vipContext)

	require.Empty(t, decodeUserModelsResponse(t, vipRecorder))
}

func TestGetUserModelsExpandsAutoGroupsInConfiguredOrder(t *testing.T) {
	originalAutoGroups := setting.AutoGroups2JsonString()
	originalUsableGroups := setting.UserUsableGroups2JSONString()
	originalRatios := ratio_setting.GroupRatio2JSONString()
	originalEnabled := setting.AutoGroupEnabled
	originalSpecialGroups := ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup.ReadAll()
	t.Cleanup(func() {
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(originalAutoGroups))
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(originalUsableGroups))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(originalRatios))
		setting.AutoGroupEnabled = originalEnabled
		specialGroups := ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup
		specialGroups.Clear()
		specialGroups.AddAll(originalSpecialGroups)
	})

	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["vip","default","unavailable"]`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"vip":2,"unavailable":1,"manual":1}`))
	specialGroups := ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup
	specialGroups.Clear()
	specialGroups.Set("default", map[string]string{
		"+:vip":         "VIP 分组",
		"-:unavailable": "",
	})

	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.Create(&model.User{
		Id:       1003,
		Username: "playground-auto-model-user",
		Password: "password",
		Group:    "default",
		Status:   common.UserStatusEnabled,
	}).Error)
	require.NoError(t, db.Create(&[]model.Ability{
		{Group: "vip", Model: "zz-vip-model", ChannelId: 1, Enabled: true},
		{Group: "vip", Model: "zz-shared-model", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-default-model", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-shared-model", ChannelId: 2, Enabled: true},
		{Group: "unavailable", Model: "zz-unavailable-model", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-disabled-model", ChannelId: 1, Enabled: false},
		{Group: "manual", Model: "zz-manual-model", ChannelId: 1, Enabled: true},
	}).Error)

	for _, test := range []struct {
		name         string
		enabled      bool
		usableGroups string
	}{
		{
			name:         "enabled without a literal auto group",
			enabled:      true,
			usableGroups: `{"default":"Default","unavailable":"Unavailable","manual":"Manual"}`,
		},
		{
			name:         "enabled with a legacy auto group",
			enabled:      true,
			usableGroups: `{"auto":"Auto","default":"Default","unavailable":"Unavailable","manual":"Manual"}`,
		},
		{
			name:         "disabled with a legacy auto group",
			enabled:      false,
			usableGroups: `{"auto":"Auto","default":"Default","unavailable":"Unavailable","manual":"Manual"}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			setting.AutoGroupEnabled = test.enabled
			require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(test.usableGroups))
			recorder := httptest.NewRecorder()
			context, _ := gin.CreateTestContext(recorder)
			context.Request = httptest.NewRequest(http.MethodGet, "/api/user/models?group=auto", nil)
			context.Set("id", 1003)

			GetUserModels(context)

			models := decodeUserModelsResponse(t, recorder)
			if !test.enabled {
				assert.Empty(t, models)
				return
			}
			require.Len(t, models, 3)
			assert.ElementsMatch(t, []string{"zz-vip-model", "zz-shared-model"}, models[:2])
			assert.Equal(t, "zz-default-model", models[2])
		})
	}
}

func TestListModelsIncludesTieredBillingModel(t *testing.T) {
	withSelfUseModeDisabled(t)
	withTieredBillingConfig(t, map[string]string{
		"zz-tiered-visible-model":      "tiered_expr",
		"zz-tiered-empty-expr-model":   "tiered_expr",
		"zz-tiered-missing-expr-model": "tiered_expr",
	}, map[string]string{
		"zz-tiered-visible-model":    `tier("base", p * 1 + c * 2)`,
		"zz-tiered-empty-expr-model": "   ",
	})

	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.Create(&model.User{
		Id:       1001,
		Username: "model-list-user",
		Password: "password",
		Group:    "default",
		Status:   common.UserStatusEnabled,
	}).Error)
	require.NoError(t, db.Create(&[]model.Ability{
		{Group: "default", Model: "zz-tiered-visible-model", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-tiered-empty-expr-model", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-tiered-missing-expr-model", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-unpriced-model", ChannelId: 1, Enabled: true},
	}).Error)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	ctx.Set("id", 1001)

	ListModels(ctx, constant.ChannelTypeOpenAI)

	ids := decodeListModelsResponse(t, recorder)
	require.Contains(t, ids, "zz-tiered-visible-model")
	require.NotContains(t, ids, "zz-tiered-empty-expr-model")
	require.NotContains(t, ids, "zz-tiered-missing-expr-model")
	require.NotContains(t, ids, "zz-unpriced-model")

	pricingByName := pricingByModelName(model.GetPricing())
	visiblePricing, ok := pricingByName["zz-tiered-visible-model"]
	require.True(t, ok)
	require.Equal(t, "tiered_expr", visiblePricing.BillingMode)
	require.NotEmpty(t, visiblePricing.BillingExpr)

	emptyExprPricing, ok := pricingByName["zz-tiered-empty-expr-model"]
	require.True(t, ok)
	require.Empty(t, emptyExprPricing.BillingMode)
	require.Empty(t, emptyExprPricing.BillingExpr)

	missingExprPricing, ok := pricingByName["zz-tiered-missing-expr-model"]
	require.True(t, ok)
	require.Empty(t, missingExprPricing.BillingMode)
	require.Empty(t, missingExprPricing.BillingExpr)
}

func TestListModelsUsesAdvancedCustomEndpointTypesFromPricingCache(t *testing.T) {
	withSelfUseModeEnabled(t)
	db := setupModelListControllerTestDB(t)

	originalMemoryCacheEnabled := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = true
	t.Cleanup(func() {
		common.MemoryCacheEnabled = originalMemoryCacheEnabled
		model.InvalidatePricingCache()
	})

	require.NoError(t, db.Create(&model.User{
		Id:       1003,
		Username: "advanced-custom-model-list-user",
		Password: "password",
		Group:    "default",
		Status:   common.UserStatusEnabled,
	}).Error)

	channel := &model.Channel{
		Id:     701,
		Type:   constant.ChannelTypeAdvancedCustom,
		Key:    "advanced-custom-key",
		Status: common.ChannelStatusEnabled,
		Name:   "advanced-custom-channel",
		Group:  "default",
		Models: "gemini-3.5-flash",
	}
	channel.SetOtherSettings(dto.ChannelOtherSettings{
		AdvancedCustom: &dto.AdvancedCustomConfig{
			Routes: []dto.AdvancedCustomRoute{
				{
					IncomingPath: "/v1/chat/completions",
					UpstreamPath: "/v1/chat/completions",
				},
				{
					IncomingPath: "/v1/responses",
					UpstreamPath: "/v1beta/models/{model}:generateContent",
					Converter:    "openai_responses_to_gemini_generate_content",
					Models:       []string{"re:^gemini-"},
				},
			},
		},
	})
	require.NoError(t, db.Create(channel).Error)
	require.NoError(t, db.Create(&model.Ability{
		Group:     "default",
		Model:     "gemini-3.5-flash",
		ChannelId: 701,
		Enabled:   true,
	}).Error)

	model.InitChannelCache()
	model.GetPricing()

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	ctx.Set("id", 1003)

	ListModels(ctx, constant.ChannelTypeOpenAI)

	payload := decodeListModelsPayload(t, recorder)
	require.Len(t, payload.Data, 1)
	require.Equal(t, "gemini-3.5-flash", payload.Data[0].Id)
	require.Equal(t, []constant.EndpointType{
		constant.EndpointTypeOpenAI,
		constant.EndpointTypeOpenAIResponse,
	}, payload.Data[0].SupportedEndpointTypes)
}

func TestListModelsTokenLimitIncludesTieredBillingModel(t *testing.T) {
	withSelfUseModeDisabled(t)
	withTieredBillingConfig(t, map[string]string{
		"zz-token-tiered-visible-model":      "tiered_expr",
		"zz-token-tiered-empty-expr-model":   "tiered_expr",
		"zz-token-tiered-missing-expr-model": "tiered_expr",
	}, map[string]string{
		"zz-token-tiered-visible-model":    `tier("base", p * 1 + c * 2)`,
		"zz-token-tiered-empty-expr-model": "",
	})
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.Create(&[]model.Ability{
		{Group: "default", Model: "zz-token-tiered-visible-model", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-token-tiered-empty-expr-model", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-token-tiered-missing-expr-model", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-token-unpriced-model", ChannelId: 1, Enabled: true},
	}).Error)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(ctx, constant.ContextKeyTokenModelLimitEnabled, true)
	common.SetContextKey(ctx, constant.ContextKeyTokenModelLimit, map[string]bool{
		"zz-token-tiered-visible-model":      true,
		"zz-token-tiered-empty-expr-model":   true,
		"zz-token-tiered-missing-expr-model": true,
		"zz-token-unpriced-model":            true,
	})

	ListModels(ctx, constant.ChannelTypeOpenAI)

	ids := decodeListModelsResponse(t, recorder)
	require.Contains(t, ids, "zz-token-tiered-visible-model")
	require.NotContains(t, ids, "zz-token-tiered-empty-expr-model")
	require.NotContains(t, ids, "zz-token-tiered-missing-expr-model")
	require.NotContains(t, ids, "zz-token-unpriced-model")
}

func TestListModelsTokenLimitUsesResolvedCustomAutoGroups(t *testing.T) {
	withSelfUseModeEnabled(t)
	originalMax := setting.GetMaxTokenAutoGroups()
	originalUsableGroups := setting.UserUsableGroups2JSONString()
	originalRatios := ratio_setting.GroupRatio2JSONString()
	require.NoError(t, setting.UpdateMaxTokenAutoGroups("5"))
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","vip":"VIP"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"vip":1}`))
	t.Cleanup(func() {
		require.NoError(t, setting.UpdateMaxTokenAutoGroups(fmt.Sprintf("%d", originalMax)))
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(originalUsableGroups))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(originalRatios))
	})

	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.Create(&[]model.Ability{
		{Group: "vip", Model: "zz-vip-allowed", ChannelId: 1, Enabled: true},
		{Group: "vip", Model: "zz-vip-denied", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-default-outside-snapshot", ChannelId: 1, Enabled: true},
	}).Error)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(ctx, constant.ContextKeyTokenGroup, "auto")
	common.SetContextKey(ctx, constant.ContextKeyTokenAutoGroups, []string{"vip"})
	common.SetContextKey(ctx, constant.ContextKeyTokenModelLimitEnabled, true)
	common.SetContextKey(ctx, constant.ContextKeyTokenModelLimit, map[string]bool{
		"zz-vip-allowed":              true,
		"zz-default-outside-snapshot": true,
		"zz-not-enabled":              true,
	})

	ListModels(ctx, constant.ChannelTypeOpenAI)
	ids := decodeListModelsResponse(t, recorder)
	require.Equal(t, map[string]struct{}{"zz-vip-allowed": {}}, ids)

	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default"}`))
	emptyRecorder := httptest.NewRecorder()
	emptyCtx, _ := gin.CreateTestContext(emptyRecorder)
	emptyCtx.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	common.SetContextKey(emptyCtx, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(emptyCtx, constant.ContextKeyTokenGroup, "auto")
	common.SetContextKey(emptyCtx, constant.ContextKeyTokenAutoGroups, []string{"vip"})
	common.SetContextKey(emptyCtx, constant.ContextKeyTokenModelLimitEnabled, true)
	common.SetContextKey(emptyCtx, constant.ContextKeyTokenModelLimit, map[string]bool{"zz-vip-allowed": true})

	require.NotPanics(t, func() {
		ListModels(emptyCtx, constant.ChannelTypeAnthropic)
	})
	var anthropicResponse struct {
		Data    []dto.AnthropicModel `json:"data"`
		FirstID string               `json:"first_id"`
		LastID  string               `json:"last_id"`
	}
	require.NoError(t, common.Unmarshal(emptyRecorder.Body.Bytes(), &anthropicResponse))
	require.Empty(t, anthropicResponse.Data)
	require.Empty(t, anthropicResponse.FirstID)
	require.Empty(t, anthropicResponse.LastID)
}

func TestSetupLoginDoesNotTouchPasswordWhenPasswordFieldOmitted(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Log{}, &model.AuditLog{}, &model.UserSession{}, &model.TwoFA{}, &model.PasskeyCredential{}))

	hashedPassword, err := common.Password2Hash("CurrentPassword123")
	require.NoError(t, err)
	user := &model.User{
		Username: "twofa-user",
		Password: hashedPassword,
		Role:     common.RoleCommonUser,
		Status:   common.UserStatusEnabled,
		Group:    "default",
	}
	require.NoError(t, db.Create(user).Error)

	router := gin.New()
	router.GET("/", func(c *gin.Context) {
		setupLogin(&model.User{
			Id:          user.Id,
			AuthVersion: user.AuthVersion,
			Username:    user.Username,
			Role:        user.Role,
			Status:      user.Status,
			Group:       user.Group,
		}, nil, c)
	})

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	router.ServeHTTP(recorder, request)

	require.Equal(t, http.StatusOK, recorder.Code)
	var stored model.User
	require.NoError(t, db.First(&stored, user.Id).Error)
	assert.Equal(t, hashedPassword, stored.Password)
}

type modelCapabilitiesTransport func(*http.Request) (*http.Response, error)

func (transport modelCapabilitiesTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestListModelsCodexRefreshesCapabilities(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := getHTTPClient()
		originalTransport, originalCatalog := client.Transport, modelsDevCatalog
		modelsDevCatalog = &modelsDevCapabilityCache{}
		defer func() {
			if timer := modelsDevCatalog.timer; timer != nil {
				timer.Stop()
			}
			client.Transport, modelsDevCatalog = originalTransport, originalCatalog
		}()

		var tags []string
		release := make(chan struct{})
		client.Transport = modelCapabilitiesTransport(func(req *http.Request) (*http.Response, error) {
			tags = append(tags, req.Header.Get("If-None-Match"))
			w := httptest.NewRecorder()
			switch len(tags) {
			case 1:
				w.Header().Set("ETag", `"v1"`)
				_, _ = w.WriteString(`{
					"lab":{"models":{"future":{"name":"First","capabilities":{"reasoning":{"supported":true,"effort":["low"]}}}}},
					"azure":{"models":{"deployment":{"name":"Azure model","capabilities":{}}}},
					"google-vertex":{"models":{"claude":{"canonical_id":"anthropic/claude","name":"Vertex model","capabilities":{}}}},
					"amazon-bedrock":{"models":{"us.amazon.nova":{"name":"Bedrock model","capabilities":{}}}}
				}`)
			case 2:
				w.WriteHeader(http.StatusNotModified)
			case 3:
				select {
				case <-release:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
				w.Header().Set("ETag", `"broken"`)
				_, _ = w.WriteString(`{"broken":`)
			case 4:
				w.Header().Set("ETag", `"v2"`)
				_, _ = w.WriteString(`{"lab":{"models":{"future":{"name":"Second","capabilities":{"reasoning":{"supported":true,"effort":["low"]}},"api":{"responses":{"capabilities":{"reasoning":{"supported":true,"effort":["medium","disabled"]}}}}}}}}`)
			default:
				w.WriteHeader(http.StatusServiceUnavailable)
			}
			return w.Result(), nil
		})

		first, err := getModelsDevCapabilities(t.Context())
		require.NoError(t, err)
		require.Equal(t, "First", first["future"].Name)
		for slug, name := range map[string]string{
			"azure-cognitive-services/deployment": "Azure model",
			"google-vertex-anthropic/claude":      "Vertex model",
			"amazon-bedrock/amazon.nova":          "Bedrock model",
			"amazon.nova":                         "Bedrock model",
		} {
			require.Contains(t, first, slug)
			assert.Equal(t, name, first[slug].Name)
		}
		time.Sleep(modelsDevRefreshInterval)
		synctest.Wait()
		require.Equal(t, []string{"", `"v1"`}, tags, "the catalog revalidates without a model request")
		time.Sleep(modelsDevRefreshInterval)
		synctest.Wait()
		during, err := getModelsDevCapabilities(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "First", during["future"].Name, "reads do not wait for an in-flight refresh")
		close(release)
		synctest.Wait()
		stale, err := getModelsDevCapabilities(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "First", stale["future"].Name)
		time.Sleep(modelsDevRetryInterval)
		synctest.Wait()
		updated, err := getModelsDevCapabilities(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "Second", updated["future"].Name)
		assert.NotContains(t, updated, "amazon.nova", "removed capabilities are not retained after a successful refresh")
		assert.Equal(t, "First", first["future"].Name, "published snapshots remain immutable")
		var entry codexModel
		entry.setReasoningLevels(updated["future"])
		require.Len(t, entry.SupportedReasoningLevels, 2)
		assert.Equal(t, "persistent", entry.SupportedReasoningLevels[1].Effort)
		assert.Equal(t, "medium", entry.DefaultReasoningLevel)
		time.Sleep(modelsDevRefreshInterval)
		synctest.Wait()
		retained, err := getModelsDevCapabilities(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "Second", retained["future"].Name)
		assert.Equal(t, []string{"", `"v1"`, `"v1"`, `"v1"`, `"v2"`}, tags)
	})
}

func TestListModelsCodexPreservesModelAvailability(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Token{}))
	require.NoError(t, i18n.Init())
	withSelfUseModeEnabled(t)
	withTieredBillingConfig(t, map[string]string{
		"gpt-6.2-astra":        "tiered_expr",
		"gpt-6.3-astra":        "tiered_expr",
		"openai/gpt-6.3-astra": "ratio",
		"canonical-only":       "tiered_expr",
		"health-deployment":    "tiered_expr",
		"explicit-mode":        "tiered_expr",
		"zz-plain-chat":        "tiered_expr",
	}, map[string]string{
		"gpt-6.2-astra":        `len >= 200000 ? tier("long", p * 2) : tier("short", p)`,
		"gpt-6.3-astra":        `len <= 192000 ? tier("short", p) : tier("long", p * 2)`,
		"openai/gpt-6.3-astra": `len <= 16000 ? tier("short", p) : tier("long", p * 2)`,
		"canonical-only":       `len < 32000 ? tier("short", p) : tier("long", p * 2)`,
		"health-deployment":    `v1:(len <= 64000 ? tier("short", p) : len <= 128000 ? tier("mid", p * 2) : tier("long", p * 3)) * (param("fast") == true ? 2 : 1)`,
		"explicit-mode":        `len >= 128000 ? tier("long", p * 3) : len > 32000 ? tier("mid", p * 2) : tier("short", p)`,
		"zz-plain-chat":        `p <= 1000 ? tier("base", p) : tier("other", p * 2)`,
	})
	originalCatalog := modelsDevCatalog
	modelsDevCatalog = &modelsDevCapabilityCache{}
	t.Cleanup(func() {
		if timer := modelsDevCatalog.timer; timer != nil {
			timer.Stop()
		}
		modelsDevCatalog = originalCatalog
	})

	var fetches, sourceMode atomic.Int32
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		if r.URL.Path != "/experimental/v2.0/api.json" || r.URL.Query().Get("include") != "openai-codex" {
			http.NotFound(w, r)
			return
		}
		switch sourceMode.Load() {
		case 0:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 1:
			_, _ = w.Write([]byte(`{"broken":`))
		default:
			_, _ = w.Write([]byte(`{
				"a-reseller":{"models":{
					"gpt-5.2-codex":{"id":"gpt-5.2-codex","canonical_id":"openai/gpt-5.2-codex","name":"Reseller Codex","capabilities":{"reasoning":{"supported":false}},"limit":{"context":1000}},
					"deployment-id":{"id":"deployment-id","canonical_id":"openai/canonical-only","name":"Canonical only","capabilities":{"reasoning":{"supported":true,"budget":{"min":1024}},"tools":{"supported":true}},"modalities":{"input":["text","audio/wav","audio/mp3","video/mp4"]},"limit":{"input":2048}}
				}},
				"openai":{"models":{
					"gpt-5.2-codex":{"id":"gpt-5.2-codex","canonical_id":"openai/gpt-5.2-codex","name":"GPT-5.2 Codex","description":"Coding model","capabilities":{"reasoning":{"supported":true,"effort":["low","medium","high","xhigh"]},"tools":{"supported":true}},"modalities":{"input":["text","image/png","image/jpeg","application/pdf"]},"limit":{"context":400000,"input":272000}},
					"gpt-6.2-astra":{"id":"gpt-6.2-astra","canonical_id":"openai/gpt-6.2-astra","capabilities":{"reasoning":{"supported":true,"effort":["low","medium","high","xhigh","max"]}},"api":{"chat-completions":{"capabilities":{"reasoning":{"supported":true,"effort":["disabled"]}}}},
						"limit":{"context":400000,"input":500000}},
					"gpt-6.3-astra":{"id":"gpt-6.3-astra","canonical_id":"openai/gpt-6.3-astra","capabilities":{"reasoning":{"supported":true,"effort":["low","medium","high","xhigh","max"]}},"api":{"responses":{"capabilities":{"reasoning":{"supported":true,"effort":["low","medium","high","xhigh","max","disabled"]}}}},
						"limit":{"context":1050000,"input":922000,"output":128000},
						"cost":{"text":{"input":{"price":8,"overrides":[{"when":{"context":{"gt":272000}},"price":16}]}}}},
					"health-deployment":{"id":"health-deployment","canonical_id":"openai/gpt-6.3-astra-healthcare","capabilities":{"reasoning":{"supported":true,"effort":["medium"]}},"api":{"responses":{"capabilities":{"reasoning":{"supported":true,"effort":["high","disabled"]}}}},
						"limit":{"context":256000}},
					"explicit-mode":{"id":"explicit-mode","capabilities":{"reasoning":{"supported":true,"effort":["disabled","persistent","high","persistent"]}}},
					"zz-plain-chat":{"id":"zz-plain-chat","name":"Plain Chat","capabilities":{"reasoning":{"supported":false},"tools":{"supported":false}},"modalities":{"input":["text"]},"limit":{"context":8192}}
				}}
			}`))
		}
	}))
	t.Cleanup(source.Close)
	client := getHTTPClient()
	originalTransport := client.Transport
	client.Transport = modelCapabilitiesTransport(func(request *http.Request) (*http.Response, error) {
		if request.URL.Scheme != "https" || request.URL.Host != "models.dev" {
			return nil, fmt.Errorf("unexpected model capability URL: %s", request.URL)
		}
		clone := request.Clone(request.Context())
		clone.URL.Scheme = "http"
		clone.URL.Host = strings.TrimPrefix(source.URL, "http://")
		return http.DefaultTransport.RoundTrip(clone)
	})
	t.Cleanup(func() { client.Transport = originalTransport })

	user := model.User{Username: "codex-models-user", Status: common.UserStatusEnabled, Group: "default", Quota: 100}
	require.NoError(t, model.DB.Create(&user).Error)
	require.NoError(t, model.DB.Create(&[]model.Ability{
		{Group: "default", Model: "gpt-5.2-codex", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "openai/gpt-5.2-codex", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "gpt-6.2-astra", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "gpt-6.3-astra", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "openai/gpt-6.3-astra", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "health-deployment", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "explicit-mode", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "canonical-only", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-plain-chat", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-custom-coding", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-custom-coding", ChannelId: 2, Enabled: true},
		{Group: "default", Model: "GPT-5.10", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "gpt-5.2", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "gpt_5.2", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "gpt/5.2", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-token-denied", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-disabled", ChannelId: 1, Enabled: false},
		{Group: "vip", Model: "zz-other-group", ChannelId: 1, Enabled: true},
	}).Error)
	require.NoError(t, model.DB.Create(&[]model.Token{
		{
			UserId: user.Id, Key: "codexmodelskey", Status: common.TokenStatusEnabled,
			ExpiredTime: -1, UnlimitedQuota: true, ModelLimitsEnabled: true,
			ModelLimits: "gpt-5.2-codex,openai/gpt-5.2-codex,gpt-6.2-astra,gpt-6.3-astra,openai/gpt-6.3-astra,health-deployment,explicit-mode,canonical-only,zz-plain-chat,zz-custom-coding,GPT-5.10,gpt-5.2,gpt_5.2,gpt/5.2,zz-disabled,zz-other-group,zz-missing",
		},
		{
			UserId: user.Id, Key: "codexemptymodelskey", Status: common.TokenStatusEnabled,
			ExpiredTime: -1, UnlimitedQuota: true, ModelLimitsEnabled: true, ModelLimits: "zz-missing",
		},
	}).Error)

	engine := gin.New()
	engine.GET("/v1/models", middleware.TokenAuth(), func(c *gin.Context) {
		ListModels(c, constant.ChannelTypeCodex)
	})
	formats := []struct {
		name      string
		modelType int
	}{
		{"openai", constant.ChannelTypeOpenAI},
		{"anthropic", constant.ChannelTypeAnthropic},
		{"gemini", constant.ChannelTypeGemini},
	}
	for _, format := range formats {
		engine.GET("/"+format.name+"/models", middleware.TokenAuth(), func(c *gin.Context) {
			ListModels(c, format.modelType)
		})
	}
	// Cold load failures must not poison the cache.
	for mode := range 2 {
		sourceMode.Store(int32(mode))
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "/v1/models?client_version=0.165.0", nil)
		request.Header.Set("Authorization", "Bearer codexmodelskey")
		request.Header.Set("Accept-Language", "en")
		engine.ServeHTTP(recorder, request)
		require.Equal(t, http.StatusBadGateway, recorder.Code)
		var payload struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &payload))
		assert.Equal(t, "model_capabilities_unavailable", payload.Error.Code)
		assert.Contains(t, payload.Error.Message, "Failed to load model capabilities")
	}
	sourceMode.Store(2)
	var callers sync.WaitGroup
	results := make(chan error, 2)
	for range 2 {
		callers.Go(func() {
			_, err := getModelsDevCapabilities(context.Background())
			results <- err
		})
	}
	callers.Wait()
	for range 2 {
		require.NoError(t, <-results)
	}
	require.Equal(t, int32(3), fetches.Load(), "concurrent callers share one successful catalog fetch")
	source.Close()

	for _, test := range []struct {
		name string
		key  string
		want []string
	}{
		{name: "cached models with upstream offline", key: "codexmodelskey", want: []string{
			"canonical-only", "explicit-mode", "gpt_5.2", "GPT-5.10", "gpt-5.2", "gpt-5.2-codex", "gpt-6.2-astra", "gpt-6.3-astra",
			"gpt/5.2", "health-deployment", "openai/gpt-5.2-codex", "openai/gpt-6.3-astra", "zz-custom-coding", "zz-plain-chat",
		}},
		{name: "empty catalog", key: "codexemptymodelskey", want: []string{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, "/v1/models?client_version=0.165.0", nil)
			request.Header.Set("Authorization", "Bearer "+test.key)
			engine.ServeHTTP(recorder, request)

			require.Equal(t, http.StatusOK, recorder.Code)
			var payload struct {
				Models []map[string]any `json:"models"`
			}
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &payload))
			require.NotNil(t, payload.Models, "Codex requires an array, including for an empty catalog")
			slugs := make([]string, 0, len(payload.Models))
			for i, item := range payload.Models {
				slug, ok := item["slug"].(string)
				require.True(t, ok)
				slugs = append(slugs, slug)
				assert.Equal(t, "list", item["visibility"])
				assert.Equal(t, true, item["supported_in_api"])
				assert.Equal(t, float64(i), item["priority"], "Codex priority follows the sorted model order")
				assert.NotEmpty(t, item["base_instructions"])
				levels, ok := item["supported_reasoning_levels"].([]any)
				require.True(t, ok)
				efforts := make([]any, 0, len(levels))
				for _, level := range levels {
					preset, ok := level.(map[string]any)
					require.True(t, ok)
					efforts = append(efforts, preset["effort"])
				}
				switch slug {
				case "gpt-5.2-codex", "openai/gpt-5.2-codex":
					assert.Equal(t, "GPT-5.2 Codex", item["display_name"])
					assert.Equal(t, "Coding model", item["description"])
					assert.Equal(t, "medium", item["default_reasoning_level"])
					assert.Equal(t, float64(272000), item["context_window"])
					assert.Equal(t, float64(272000), item["max_context_window"])
					assert.Equal(t, []any{"text", "image"}, item["input_modalities"])
					assert.Equal(t, "unified_exec", item["shell_type"])
					assert.Equal(t, []any{"low", "medium", "high", "xhigh"}, efforts)
				case "gpt-6.2-astra":
					assert.Equal(t, float64(199999), item["context_window"])
					assert.Equal(t, float64(400000), item["max_context_window"])
					assert.Equal(t, []any{"low", "medium", "high", "xhigh", "max"}, efforts)
				case "gpt-6.3-astra", "openai/gpt-6.3-astra":
					if slug == "gpt-6.3-astra" {
						assert.Equal(t, float64(192000), item["context_window"], "site pricing takes precedence over the catalog")
					} else {
						assert.Equal(t, float64(922000), item["context_window"], "ratio mode ignores both the inactive expression and catalog tiers")
					}
					assert.Equal(t, float64(922000), item["max_context_window"])
					assert.Equal(t, []any{"low", "medium", "high", "xhigh", "max", "persistent"}, efforts)
					assert.Equal(t, "medium", item["default_reasoning_level"])
				case "health-deployment", "explicit-mode":
					assert.Equal(t, []any{"high", "persistent"}, efforts)
					assert.Equal(t, "high", item["default_reasoning_level"])
					if slug == "health-deployment" {
						assert.Equal(t, float64(64000), item["context_window"])
						assert.Equal(t, float64(256000), item["max_context_window"])
					} else {
						assert.Equal(t, float64(32000), item["context_window"])
						assert.NotContains(t, item, "max_context_window")
					}
				case "canonical-only":
					assert.Equal(t, "Canonical only", item["display_name"])
					assert.Equal(t, float64(2048), item["context_window"])
					assert.Equal(t, float64(2048), item["max_context_window"])
					assert.Equal(t, []any{"text", "audio"}, item["input_modalities"])
					assert.Equal(t, []any{}, item["supported_reasoning_levels"], "token budgets are not effort levels")
				case "zz-plain-chat":
					assert.Equal(t, "disabled", item["shell_type"])
					assert.Equal(t, float64(8192), item["context_window"])
					assert.Equal(t, float64(8192), item["max_context_window"])
					assert.Equal(t, []any{}, item["supported_reasoning_levels"])
				case "zz-custom-coding":
					assert.Equal(t, slug, item["display_name"])
					assert.Equal(t, []any{}, item["supported_reasoning_levels"])
					assert.Equal(t, []any{"text"}, item["input_modalities"])
					assert.NotContains(t, item, "context_window")
					assert.NotContains(t, item, "max_context_window")
					assert.NotContains(t, item, "default_reasoning_level")
				}
				for _, capability := range []string{
					"supports_reasoning_summaries", "supports_reasoning_summary_parameter",
					"support_verbosity", "supports_parallel_tool_calls",
				} {
					assert.Equal(t, false, item[capability], "models.dev does not advertise %s", capability)
				}
			}
			assert.Equal(t, test.want, slugs)

			for _, format := range formats {
				t.Run(format.name, func(t *testing.T) {
					recorder := httptest.NewRecorder()
					request := httptest.NewRequest(http.MethodGet, "/"+format.name+"/models", nil)
					request.Header.Set("Authorization", "Bearer "+test.key)
					engine.ServeHTTP(recorder, request)

					require.Equal(t, http.StatusOK, recorder.Code)
					assert.NotContains(t, recorder.Body.String(), `"context_window"`)
					assert.NotContains(t, recorder.Body.String(), `"max_context_window"`)
					var response struct {
						Data []struct {
							ID string `json:"id"`
						} `json:"data"`
						Models []struct {
							Name string `json:"name"`
						} `json:"models"`
						FirstID string `json:"first_id"`
						LastID  string `json:"last_id"`
					}
					require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
					ids := make([]string, 0, len(test.want))
					if format.modelType == constant.ChannelTypeGemini {
						require.NotNil(t, response.Models)
						for _, item := range response.Models {
							ids = append(ids, item.Name)
						}
					} else {
						require.NotNil(t, response.Data)
						for _, item := range response.Data {
							ids = append(ids, item.ID)
						}
					}
					assert.Equal(t, test.want, ids, "all formats use the same model ordering")
					if format.modelType == constant.ChannelTypeAnthropic {
						if len(test.want) == 0 {
							assert.Empty(t, response.FirstID)
							assert.Empty(t, response.LastID)
						} else {
							assert.Equal(t, test.want[0], response.FirstID)
							assert.Equal(t, test.want[len(test.want)-1], response.LastID)
						}
					}
				})
			}
		})
	}
	assert.Equal(t, int32(3), fetches.Load(), "reads before the scheduled refresh reuse the catalog")
}
