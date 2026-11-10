package relay

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupAutoFunding(t *testing.T) *gorm.DB {
	t.Helper()
	require.NoError(t, i18n.Init())
	previousDB, previousType := model.DB, common.MainDatabaseType()
	previousMaster, previousMemory, previousSQLite := common.IsMasterNode, common.MemoryCacheEnabled, common.SQLitePath
	t.Setenv("SQL_DSN", "")
	common.IsMasterNode, common.MemoryCacheEnabled = false, false
	common.SQLitePath = filepath.Join(t.TempDir(), "auto-funding.db")
	require.NoError(t, model.InitDB())
	db := model.DB
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() {
		model.DB = previousDB
		common.SetMainDatabaseType(previousType)
		common.IsMasterNode, common.MemoryCacheEnabled, common.SQLitePath = previousMaster, previousMemory, previousSQLite
		require.NoError(t, sqlDB.Close())
	})
	require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.Ability{}, &model.User{}, &model.Token{}, &model.SubscriptionPlan{}, &model.UserSubscription{}, &model.SubscriptionPreConsumeRecord{}))
	previousConfig := config.GlobalConfig.ExportAllConfigs()
	previousGroups, previousUsable := setting.AutoGroups2JsonString(), setting.UserUsableGroups2JSONString()
	previousRatios, previousSpecial := ratio_setting.GroupRatio2JSONString(), ratio_setting.GroupGroupRatio2JSONString()
	previousModelRatios, previousPrices := ratio_setting.ModelRatio2JSONString(), ratio_setting.ModelPrice2JSONString()
	previousRedis, previousBatch, previousCount := common.RedisEnabled, common.BatchUpdateEnabled, constant.CountToken
	previousUnit := common.QuotaPerUnit
	common.RedisEnabled, common.BatchUpdateEnabled, constant.CountToken = false, false, false
	common.QuotaPerUnit = 500000
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["paid","default"]`))
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"paid":"Paid","default":"Free"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"paid":1,"default":0}`))
	require.NoError(t, ratio_setting.UpdateGroupGroupRatioByJSONString(`{}`))
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"funded":1,"legacy-free":0,"free-price":1,"tiered-zero":0,"tiered-output":0}`))
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"free-price":0,"funded":0.001}`))
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"billing_setting.billing_mode": `{"tiered-zero":"tiered_expr","tiered-output":"tiered_expr"}`,
		"billing_setting.billing_expr": `{"tiered-zero":"tier(\"base\", p * 0 + c * 0)","tiered-output":"tier(\"base\", c * 5)"}`,
	}))
	operation_setting.GetQuotaSetting().EnableFreeModelPreConsume = false
	operation_setting.GetQuotaSetting().PreConsumeMultiplier = 1
	operation_setting.GetChannelAffinitySetting().Enabled = false
	t.Cleanup(func() {
		common.RedisEnabled, common.BatchUpdateEnabled, constant.CountToken = previousRedis, previousBatch, previousCount
		common.QuotaPerUnit = previousUnit
		require.NoError(t, config.GlobalConfig.LoadFromDB(previousConfig))
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(previousGroups))
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(previousUsable))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(previousRatios))
		require.NoError(t, ratio_setting.UpdateGroupGroupRatioByJSONString(previousSpecial))
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(previousModelRatios))
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(previousPrices))
	})
	require.NoError(t, db.Create(&model.User{Id: 101, Username: "auto-funding", Group: "default", Status: common.UserStatusEnabled}).Error)
	require.NoError(t, db.Create(&model.Token{Id: 101, UserId: 101, Key: "auto-funding-test", Status: common.TokenStatusEnabled, RemainQuota: 100000, UnlimitedQuota: false}).Error)
	return db
}

func autoFundingChannel(t *testing.T, db *gorm.DB, group, modelName string) *model.Channel {
	t.Helper()
	channel := &model.Channel{Type: constant.ChannelTypeOpenAI, Key: "test-key", Name: group, Group: group, Models: modelName, Status: common.ChannelStatusEnabled, Priority: common.GetPointer(int64(0)), Weight: common.GetPointer(uint(100))}
	channel.SetSetting(dto.ChannelSettings{ResponsesWebSocketEnabled: true})
	require.NoError(t, db.Create(channel).Error)
	require.NoError(t, db.Create(&model.Ability{ChannelId: channel.Id, Group: group, Model: modelName, Enabled: true, Priority: channel.Priority, Weight: 100}).Error)
	return channel
}

func autoFundingContext(modelName, preference string, quotaKnown bool) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":%q,"messages":[]}`, modelName)))
	c.Request.Header.Set("Content-Type", "application/json")
	common.SetContextKey(c, constant.ContextKeyUserId, 101)
	common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(c, constant.ContextKeyUsingGroup, "auto")
	common.SetContextKey(c, constant.ContextKeyTokenGroup, "auto")
	common.SetContextKey(c, constant.ContextKeyTokenId, 101)
	common.SetContextKey(c, constant.ContextKeyTokenKey, "auto-funding-test")
	common.SetContextKey(c, constant.ContextKeyUserSetting, dto.UserSetting{BillingPreference: preference})
	if quotaKnown {
		common.SetContextKey(c, constant.ContextKeyUserQuota, 0)
	}
	return c
}

func selectAutoFunding(t *testing.T, c *gin.Context, modelName string) (*model.Channel, string, *service.ChannelSelectError) {
	t.Helper()
	return service.SelectChannelForRequest(c, modelName, &service.RetryParam{Ctx: c, TokenGroup: "auto", ModelName: modelName, RequestPath: c.Request.URL.Path})
}

func autoFundingInfo(c *gin.Context, modelName, group, preference string) *relaycommon.RelayInfo {
	return &relaycommon.RelayInfo{UserId: 101, TokenId: 101, TokenKey: "auto-funding-test", RequestId: common.NewRequestId(), TokenGroup: "auto", UserGroup: "default", UsingGroup: group, OriginModelName: modelName, UserSetting: dto.UserSetting{BillingPreference: preference}, ForcePreConsume: true, BillingRequestInput: &billingexpr.RequestInput{}}
}

func addAutoFundingSubscription(t *testing.T, db *gorm.DB, total, used int64, reset string, due, overflow bool) *model.UserSubscription {
	t.Helper()
	plan := &model.SubscriptionPlan{Id: 91001, Title: "Funding test", QuotaResetPeriod: reset, QuotaResetCustomSeconds: 60}
	require.NoError(t, db.Create(plan).Error)
	model.InvalidateSubscriptionPlanCache(plan.Id)
	t.Cleanup(func() { model.InvalidateSubscriptionPlanCache(plan.Id) })
	now := common.GetTimestamp()
	sub := &model.UserSubscription{UserId: 101, PlanId: plan.Id, Status: "active", StartTime: now - 120, EndTime: now + 3600, AmountTotal: total, AmountUsed: used, LastResetTime: now - 120, NextResetTime: now + 60, AllowWalletOverflow: overflow}
	if due {
		sub.NextResetTime = now - 60
	}
	require.NoError(t, db.Create(sub).Error)
	return sub
}

func TestAutoFundingSelectionMatchesRealFreeBilling(t *testing.T) {
	for _, tc := range []struct {
		name, model string
		preconsume  bool
		wantGroup   string
		wantFree    bool
	}{
		{"legacy zero ratio in paid group", "legacy-free", false, "paid", true},
		{"legacy zero fixed price in paid group", "free-price", false, "paid", true},
		{"tiered all zero is not free bypass", "tiered-zero", false, "default", true},
		{"tiered output only is not free bypass", "tiered-output", false, "default", true},
		{"free preconsume enabled needs funding", "legacy-free", true, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupAutoFunding(t)
			operation_setting.GetQuotaSetting().EnableFreeModelPreConsume = tc.preconsume
			autoFundingChannel(t, db, "paid", tc.model)
			if strings.HasPrefix(tc.model, "tiered-") {
				autoFundingChannel(t, db, "default", tc.model)
			}
			c := autoFundingContext(tc.model, "wallet_only", true)
			assert.Equal(t, []string{"paid", "default"}, service.GetRequestAutoGroups(c, "default"), "model lists retain permission-only groups")
			channel, group, selectionErr := selectAutoFunding(t, c, tc.model)
			if tc.wantGroup == "" {
				require.NotNil(t, selectionErr)
				assert.Equal(t, types.ErrorCodeInsufficientUserQuota, selectionErr.Code)
				assert.Nil(t, channel)
				return
			}
			require.Nil(t, selectionErr)
			require.NotNil(t, channel)
			assert.Equal(t, tc.wantGroup, group)
			info := autoFundingInfo(c, tc.model, group, "wallet_only")
			price, err := helper.ModelPriceHelper(c, info, 10, &types.TokenCountMeta{})
			require.NoError(t, err)
			assert.Equal(t, tc.wantFree, price.FreeModel)
			require.Nil(t, PrepareRequestBilling(c, info))
			assert.Nil(t, info.Billing)
			if strings.HasPrefix(tc.model, "tiered-") {
				common.SetContextKey(c, constant.ContextKeyAutoGroup, "paid")
				paidPrice, err := helper.ModelPriceHelper(c, info, 10, &types.TokenCountMeta{})
				require.NoError(t, err)
				assert.Zero(t, paidPrice.QuotaToPreConsume)
				assert.False(t, paidPrice.FreeModel)
			}
		})
	}
}

func TestAutoFundingSubscriptionPreferenceAndCapacity(t *testing.T) {
	for _, tc := range []struct {
		name, preference, reset, wantGroup, source string
		wallet                                     int
		total, used                                int64
		due, overflow                              bool
	}{
		{name: "wallet only ignores active subscription", preference: "wallet_only", total: 1000, wantGroup: "default"},
		{name: "exhausted subscription", preference: "subscription_first", total: 1000, used: 1000, wantGroup: "default"},
		{name: "valid subscription", preference: "subscription_only", total: 1000, wantGroup: "paid", source: service.BillingSourceSubscription},
		{name: "unlimited subscription", preference: "subscription_first", total: 0, used: 1000000, wantGroup: "paid", source: service.BillingSourceSubscription},
		{name: "due reset", preference: "subscription_only", reset: model.SubscriptionResetCustom, due: true, total: 1000, used: 1000, wantGroup: "paid", source: service.BillingSourceSubscription},
		{name: "future reset", preference: "subscription_only", reset: model.SubscriptionResetCustom, total: 1000, used: 1000, wantGroup: "default"},
		{name: "stale date with never reset", preference: "subscription_only", reset: model.SubscriptionResetNever, due: true, total: 1000, used: 1000, wantGroup: "default"},
		{name: "wallet first falls back to subscription", preference: "wallet_first", total: 1000, wantGroup: "paid", source: service.BillingSourceSubscription},
		{name: "subscription only ignores funded wallet", preference: "subscription_only", wallet: 1000, total: 1000, used: 1000, wantGroup: "default"},
		{name: "strict subscription blocks wallet overflow", preference: "subscription_first", wallet: 1000, total: 1000, used: 1000, wantGroup: "default"},
		{name: "allowed wallet overflow", preference: "subscription_first", wallet: 1000, total: 1000, used: 1000, overflow: true, wantGroup: "paid", source: service.BillingSourceWallet},
		{name: "wallet first ignores exhausted strict subscription", preference: "wallet_first", wallet: 1000, total: 1000, used: 1000, wantGroup: "paid", source: service.BillingSourceWallet},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupAutoFunding(t)
			autoFundingChannel(t, db, "paid", "funded")
			autoFundingChannel(t, db, "default", "funded")
			sub := addAutoFundingSubscription(t, db, tc.total, tc.used, tc.reset, tc.due, tc.overflow)
			require.NoError(t, db.Model(&model.User{}).Where("id = ?", 101).Update("quota", tc.wallet).Error)
			c := autoFundingContext("funded", tc.preference, true)
			channel, group, selectionErr := selectAutoFunding(t, c, "funded")
			require.Nil(t, selectionErr)
			require.NotNil(t, channel)
			assert.Equal(t, tc.wantGroup, group)
			var before model.UserSubscription
			require.NoError(t, db.First(&before, sub.Id).Error)
			assert.Equal(t, tc.used, before.AmountUsed, "selection cannot mutate subscription quota/reset")
			info := autoFundingInfo(c, "funded", group, tc.preference)
			require.Nil(t, PrepareRequestBilling(c, info))
			assert.Equal(t, tc.source, info.BillingSource)
			if tc.wantGroup == "paid" {
				require.NotNil(t, info.Billing)
				assert.Equal(t, 500, info.FinalPreConsumedQuota)
			} else {
				assert.Nil(t, info.Billing)
			}
		})
	}
}

func TestAutoFundingHTTPErrorMappingAndPermissions(t *testing.T) {
	for _, tc := range []struct {
		name, model              string
		groups                   []string
		known, revoke, denyModel bool
		status                   int
		code                     string
	}{
		{name: "paid only is insufficient", model: "funded", known: true, groups: []string{"paid"}, status: 403, code: "insufficient_user_quota"},
		{name: "unknown model is unavailable", model: "unknown", known: true, status: 404, code: "model_not_found"},
		{name: "empty snapshot never inherits", model: "funded", known: true, groups: []string{}, status: 503, code: "model_not_found"},
		{name: "revoked group never widens", model: "legacy-free", known: true, groups: []string{"paid"}, revoke: true, status: 503, code: "model_not_found"},
		{name: "unknown quota defers to billing", model: "funded", groups: []string{"paid"}, status: 204},
		{name: "token model permission remains enforced", model: "legacy-free", known: true, denyModel: true, status: 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupAutoFunding(t)
			autoFundingChannel(t, db, "paid", "funded")
			autoFundingChannel(t, db, "paid", "legacy-free")
			if tc.revoke {
				require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Free"}`))
			}
			router := gin.New()
			router.POST("/v1/chat/completions", func(c *gin.Context) {
				common.SetContextKey(c, constant.ContextKeyUserId, 101)
				common.SetContextKey(c, constant.ContextKeyUserGroup, "default")
				common.SetContextKey(c, constant.ContextKeyUsingGroup, "auto")
				common.SetContextKey(c, constant.ContextKeyUserSetting, dto.UserSetting{BillingPreference: "wallet_only"})
				if tc.known {
					common.SetContextKey(c, constant.ContextKeyUserQuota, 0)
				}
				if tc.groups != nil {
					common.SetContextKey(c, constant.ContextKeyTokenAutoGroups, tc.groups)
				}
				if tc.denyModel {
					common.SetContextKey(c, constant.ContextKeyTokenModelLimitEnabled, true)
					common.SetContextKey(c, constant.ContextKeyTokenModelLimit, map[string]bool{"other": true})
				}
			}, middleware.Distribute(), func(c *gin.Context) { c.Status(http.StatusNoContent) })
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":%q,"messages":[]}`, tc.model)))
			request.Header.Set("Content-Type", "application/json")
			router.ServeHTTP(recorder, request)
			assert.Equal(t, tc.status, recorder.Code, recorder.Body.String())
			if tc.code != "" {
				assert.Contains(t, recorder.Body.String(), `"code":"`+tc.code+`"`)
			}
		})
	}
}

func TestAutoFundingExactShortageFallsBackBeforeUpstream(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		freeChannel, strict, tokenEmpty bool
	}{
		{name: "remaining less than reservation", freeChannel: true},
		{name: "missing later channel retains insufficient"},
		{name: "strict binding cannot migrate", freeChannel: true, strict: true},
		{name: "token shortage cannot bypass token policy", freeChannel: true, tokenEmpty: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupAutoFunding(t)
			paid := autoFundingChannel(t, db, "paid", "funded")
			var free *model.Channel
			if tc.freeChannel {
				free = autoFundingChannel(t, db, "default", "funded")
			}
			sub := addAutoFundingSubscription(t, db, 1000, 999, model.SubscriptionResetNever, false, false)
			if tc.tokenEmpty {
				require.NoError(t, db.Model(&model.Token{}).Where("id = ?", 101).Update("remain_quota", 0).Error)
			}
			c := autoFundingContext("funded", "subscription_only", true)
			channel, group, selectionErr := selectAutoFunding(t, c, "funded")
			require.Nil(t, selectionErr)
			require.Equal(t, paid.Id, channel.Id, "positive remaining is only an eligibility hint")
			require.Nil(t, middleware.SetupContextForSelectedChannel(c, channel, "funded"))
			if tc.strict {
				service.RequestPolicy(c).SessionMode = "strict"
			}
			info := autoFundingInfo(c, "funded", group, "subscription_only")
			apiErr := PrepareRequestBillingWithAutoFallback(c, info)
			if tc.freeChannel && !tc.strict && !tc.tokenEmpty {
				require.Nil(t, apiErr)
				assert.Equal(t, "default", info.UsingGroup)
				assert.Equal(t, free.Id, common.GetContextKeyInt(c, constant.ContextKeyChannelId))
				assert.True(t, info.PriceData.FreeModel)
			} else {
				require.NotNil(t, apiErr)
				want := types.ErrorCodeInsufficientUserQuota
				if tc.tokenEmpty {
					want = types.ErrorCodePreConsumeTokenQuotaFailed
				}
				assert.Equal(t, want, apiErr.GetErrorCode())
			}
			assert.Nil(t, info.Billing)
			var token model.Token
			require.NoError(t, db.First(&token, 101).Error)
			wantQuota := 100000
			if tc.tokenEmpty {
				wantQuota = 0
			}
			assert.Equal(t, wantQuota, token.RemainQuota, "failed funding must refund token reservation")
			require.NoError(t, db.First(sub, sub.Id).Error)
			assert.EqualValues(t, 999, sub.AmountUsed)
			var records int64
			require.NoError(t, db.Model(&model.SubscriptionPreConsumeRecord{}).Count(&records).Error)
			assert.Zero(t, records)
		})
	}
}

func TestAutoFundingDoesNotCacheVerdictAcrossCalls(t *testing.T) {
	db := setupAutoFunding(t)
	autoFundingChannel(t, db, "paid", "funded")
	free := autoFundingChannel(t, db, "default", "funded")
	sub := addAutoFundingSubscription(t, db, 500, 0, model.SubscriptionResetNever, false, false)
	c := autoFundingContext("funded", "subscription_only", true)
	_, group, selectionErr := selectAutoFunding(t, c, "funded")
	require.Nil(t, selectionErr)
	require.Equal(t, "paid", group)
	info := autoFundingInfo(c, "funded", group, "subscription_only")
	require.Nil(t, PrepareRequestBilling(c, info))
	require.NotNil(t, info.Billing)
	// The request's own reservation can exhaust the source without invalidating
	// retries funded by that same reservation.
	channel, group, err := service.CacheGetRandomSatisfiedChannel(&service.RetryParam{Ctx: c, TokenGroup: "auto", ModelName: "funded", HasReservedFunding: true})
	require.NoError(t, err)
	require.NotNil(t, channel)
	assert.Equal(t, "paid", group)
	require.NoError(t, db.First(sub, sub.Id).Error)
	assert.EqualValues(t, 500, sub.AmountUsed)
	// A subsequent selection must read the newly exhausted subscription, even
	// if a transport reuses the context object.
	channel, group, selectionErr = selectAutoFunding(t, c, "funded")
	require.Nil(t, selectionErr)
	require.NotNil(t, channel)
	assert.Equal(t, free.Id, channel.Id)
	assert.Equal(t, "default", group)
}

func TestAutoFundingLookupErrorsAreNotInsufficient(t *testing.T) {
	db := setupAutoFunding(t)
	autoFundingChannel(t, db, "paid", "funded")
	autoFundingChannel(t, db, "default", "funded")
	require.NoError(t, db.Migrator().DropTable(&model.UserSubscription{}))
	c := autoFundingContext("funded", "subscription_only", true)
	channel, _, selectionErr := selectAutoFunding(t, c, "funded")
	assert.Nil(t, channel)
	require.NotNil(t, selectionErr)
	assert.Equal(t, types.ErrorCodeQueryDataError, selectionErr.Code)
	assert.Equal(t, http.StatusInternalServerError, selectionErr.StatusCode)
}

func TestAutoFundingAffinityAndWebSocket(t *testing.T) {
	for _, mode := range []string{"prefer", "strict"} {
		t.Run(mode, func(t *testing.T) {
			db := setupAutoFunding(t)
			paid := autoFundingChannel(t, db, "paid", "funded")
			free := autoFundingChannel(t, db, "default", "funded")
			snapshot, err := model.BuildRequestPolicy(map[string]string{
				"channel_affinity_setting.enabled":      "true",
				"channel_affinity_setting.session_mode": mode,
				"channel_affinity_setting.rules":        `[{"name":"funding-session","model_regex":[".*"],"key_sources":[{"type":"request_header","key":"X-Session"}],"session_mode":"inherit"}]`,
			})
			require.NoError(t, err)
			*operation_setting.GetChannelAffinitySetting() = snapshot.Affinity
			c := autoFundingContext("funded", "wallet_only", true)
			c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
			c.Request.Header.Set("X-Session", t.Name())
			_, found := service.GetPreferredChannelByAffinity(c, "funded", "auto")
			require.False(t, found)
			c.Set("channel_id", paid.Id)
			service.RecordChannelAffinity(c, paid.Id)
			t.Cleanup(func() { service.ClearCurrentChannelAffinityCache(c) })
			channel, apiErr := selectResponsesWSChannel(c, "funded", &service.RetryParam{Ctx: c, TokenGroup: "auto", ModelName: "funded"})
			if mode == "strict" {
				require.NotNil(t, apiErr)
				assert.Equal(t, types.ErrorCodeInsufficientUserQuota, apiErr.GetErrorCode())
				assert.Nil(t, channel)
			} else {
				require.Nil(t, apiErr)
				require.NotNil(t, channel)
				assert.Equal(t, free.Id, channel.Id)
			}
		})
	}
}

func TestAutoFundingLockedWebSocketUsesCurrentBillingAndPermissions(t *testing.T) {
	db := setupAutoFunding(t)
	paid := autoFundingChannel(t, db, "paid", "funded")
	autoFundingChannel(t, db, "default", "funded")
	addAutoFundingSubscription(t, db, 500, 0, model.SubscriptionResetNever, false, false)
	c := autoFundingContext("funded", "subscription_only", true)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
	channel, apiErr := selectResponsesWSChannel(c, "funded", &service.RetryParam{Ctx: c, TokenGroup: "auto", ModelName: "funded"})
	require.Nil(t, apiErr)
	require.Equal(t, paid.Id, channel.Id)
	info := autoFundingInfo(c, "funded", "paid", "subscription_only")
	require.Nil(t, PrepareRequestBillingWithAutoFallback(c, info))
	session := &responsesWSSession{lockedChannelID: paid.Id, lockedKey: paid.Key, lockedGroup: "paid", lockedModel: "funded",
		lockedContext: map[constant.ContextKey]any{constant.ContextKeyChannelBaseUrl: paid.GetBaseURL(), constant.ContextKeyChannelHeaderOverride: paid.GetHeaderOverride()}}
	// A bound conversation cannot silently move to another upstream. Its next
	// frame passes permission validation then receives the real billing error.
	next := autoFundingContext("funded", "subscription_only", true)
	next.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
	require.Nil(t, session.restoreConnectionContext(next, "funded"))
	nextInfo := autoFundingInfo(next, "funded", "paid", "subscription_only")
	apiErr = PrepareRequestBilling(next, nextInfo)
	require.NotNil(t, apiErr)
	assert.Equal(t, types.ErrorCodeInsufficientUserQuota, apiErr.GetErrorCode())
	assert.Nil(t, nextInfo.Billing)
	common.SetContextKey(next, constant.ContextKeyTokenAutoGroups, []string{"default"})
	apiErr = session.restoreConnectionContext(next, "funded")
	require.NotNil(t, apiErr)
	assert.Equal(t, types.ErrorCodeAccessDenied, apiErr.GetErrorCode())
}

func TestAutoFundingLegacyModifierUsesBillingResolution(t *testing.T) {
	db := setupAutoFunding(t)
	autoFundingChannel(t, db, "paid", "legacy-free")
	name := "legacy-free@thinking:on"
	c := autoFundingContext(name, "wallet_only", true)
	channel, group, selectionErr := selectAutoFunding(t, c, name)
	require.Nil(t, selectionErr)
	require.NotNil(t, channel)
	assert.Equal(t, "paid", group)
	info := autoFundingInfo(c, name, group, "wallet_only")
	price, err := helper.ModelPriceHelper(c, info, 10, &types.TokenCountMeta{})
	require.NoError(t, err)
	assert.True(t, price.FreeModel)
	assert.Equal(t, "legacy-free", info.GetBillingModelName())
}

func TestAutoFundingDatabaseFailureDoesNotBecomeQuotaError(t *testing.T) {
	db := setupAutoFunding(t)
	require.NoError(t, db.Migrator().DropTable(&model.UserSubscription{}))
	c := autoFundingContext("funded", "subscription_only", true)
	info := autoFundingInfo(c, "funded", "paid", "subscription_only")
	apiErr := service.PreConsumeBilling(c, 500, info)
	require.NotNil(t, apiErr)
	assert.Equal(t, types.ErrorCodeUpdateDataError, apiErr.GetErrorCode())
	assert.Nil(t, info.Billing)
	var token model.Token
	require.NoError(t, db.First(&token, 101).Error)
	assert.Equal(t, 100000, token.RemainQuota)
}

func TestAutoFundingWalletOnlySkipsSubscriptionLookup(t *testing.T) {
	db := setupAutoFunding(t)
	autoFundingChannel(t, db, "paid", "funded")
	free := autoFundingChannel(t, db, "default", "funded")
	require.NoError(t, db.Migrator().DropTable(&model.UserSubscription{}))
	c := autoFundingContext("funded", "wallet_only", true)
	channel, group, selectionErr := selectAutoFunding(t, c, "funded")
	require.Nil(t, selectionErr)
	require.NotNil(t, channel)
	assert.Equal(t, free.Id, channel.Id)
	assert.Equal(t, "default", group)
}

func TestAutoFundingSubscriptionResetWithoutNextTimestamp(t *testing.T) {
	db := setupAutoFunding(t)
	autoFundingChannel(t, db, "paid", "funded")
	autoFundingChannel(t, db, "default", "funded")
	sub := addAutoFundingSubscription(t, db, 1000, 1000, model.SubscriptionResetCustom, true, false)
	require.NoError(t, db.Model(sub).Update("next_reset_time", 0).Error)
	c := autoFundingContext("funded", "subscription_only", true)
	_, group, selectionErr := selectAutoFunding(t, c, "funded")
	require.Nil(t, selectionErr)
	assert.Equal(t, "paid", group)
	info := autoFundingInfo(c, "funded", group, "subscription_only")
	require.Nil(t, PrepareRequestBilling(c, info))
	require.NoError(t, db.First(sub, sub.Id).Error)
	assert.EqualValues(t, 500, sub.AmountUsed)
	assert.Greater(t, sub.NextResetTime, common.GetTimestamp())
}

func TestAutoFundingExpiredSubscriptionAndNegativeWallet(t *testing.T) {
	db := setupAutoFunding(t)
	autoFundingChannel(t, db, "paid", "funded")
	free := autoFundingChannel(t, db, "default", "funded")
	sub := addAutoFundingSubscription(t, db, 0, 0, model.SubscriptionResetNever, false, false)
	require.NoError(t, db.Model(sub).Update("end_time", common.GetTimestamp()-1).Error)
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", 101).Update("quota", -100).Error)
	c := autoFundingContext("funded", "subscription_first", true)
	common.SetContextKey(c, constant.ContextKeyUserQuota, -100)
	channel, _, selectionErr := selectAutoFunding(t, c, "funded")
	require.Nil(t, selectionErr)
	require.NotNil(t, channel)
	assert.Equal(t, free.Id, channel.Id)
}

func TestAutoFundingSnapshotOrderAndLimitCannotWiden(t *testing.T) {
	db := setupAutoFunding(t)
	autoFundingChannel(t, db, "paid", "funded")
	autoFundingChannel(t, db, "default", "funded")
	previousMax := setting.GetMaxTokenAutoGroups()
	require.NoError(t, setting.UpdateMaxTokenAutoGroups("1"))
	t.Cleanup(func() { require.NoError(t, setting.UpdateMaxTokenAutoGroups(fmt.Sprint(previousMax))) })
	c := autoFundingContext("funded", "wallet_only", true)
	common.SetContextKey(c, constant.ContextKeyTokenAutoGroups, []string{"revoked", "paid", "default"})
	channel, _, selectionErr := selectAutoFunding(t, c, "funded")
	assert.Nil(t, channel)
	require.NotNil(t, selectionErr)
	assert.Equal(t, types.ErrorCodeInsufficientUserQuota, selectionErr.Code, "a later free group outside the token limit must not be added")
}
