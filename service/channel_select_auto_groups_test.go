package service

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupChannelSelectAutoGroupsTest(t *testing.T) *gorm.DB {
	t.Helper()

	originalDB := model.DB
	originalMemoryCacheEnabled := common.MemoryCacheEnabled
	originalRetryTimes := common.RetryTimes
	originalAutoGroups := setting.AutoGroups2JsonString()
	originalUsableGroups := setting.UserUsableGroups2JSONString()
	originalGroupRatios := ratio_setting.GroupRatio2JSONString()
	originalMaxTokenAutoGroups := setting.GetMaxTokenAutoGroups()

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.Ability{}))
	model.DB = db
	common.MemoryCacheEnabled = true
	common.RetryTimes = 0

	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`[]`))
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","vip":"VIP"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1,"vip":2}`))
	require.NoError(t, setting.UpdateMaxTokenAutoGroups("2"))

	t.Cleanup(func() {
		model.DB = originalDB
		common.MemoryCacheEnabled = originalMemoryCacheEnabled
		common.RetryTimes = originalRetryTimes
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(originalAutoGroups))
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(originalUsableGroups))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(originalGroupRatios))
		require.NoError(t, setting.UpdateMaxTokenAutoGroups(fmt.Sprintf("%d", originalMaxTokenAutoGroups)))

		if originalMemoryCacheEnabled && originalDB != nil &&
			originalDB.Migrator().HasTable(&model.Channel{}) && originalDB.Migrator().HasTable(&model.Ability{}) {
			model.InitChannelCache()
		}
		sqlDB, err := db.DB()
		if err == nil {
			require.NoError(t, sqlDB.Close())
		}
	})

	return db
}

func createChannelSelectAutoGroupsChannel(t *testing.T, db *gorm.DB, id int, group, modelName string) {
	t.Helper()
	priority := int64(0)
	weight := uint(100)
	require.NoError(t, db.Create(&model.Channel{
		Id:       id,
		Type:     constant.ChannelTypeOpenAI,
		Key:      fmt.Sprintf("key-%d", id),
		Status:   common.ChannelStatusEnabled,
		Name:     fmt.Sprintf("channel-%d", id),
		Weight:   &weight,
		Models:   modelName,
		Group:    group,
		Priority: &priority,
	}).Error)
	require.NoError(t, db.Create(&model.Ability{
		Group:     group,
		Model:     modelName,
		ChannelId: id,
		Enabled:   true,
		Priority:  &priority,
		Weight:    weight,
	}).Error)
}

func TestCacheGetRandomSatisfiedChannelUsesTokenAutoGroupsWhenGlobalAutoIsEmpty(t *testing.T) {
	db := setupChannelSelectAutoGroupsTest(t)
	const modelName = "auto-groups-runtime-model"
	createChannelSelectAutoGroupsChannel(t, db, 2101, "vip", modelName)
	createChannelSelectAutoGroupsChannel(t, db, 2102, "default", modelName)
	model.InitChannelCache()

	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(ctx, constant.ContextKeyTokenAutoGroups, []string{"vip", "default"})
	common.SetContextKey(ctx, constant.ContextKeyTokenCrossGroupRetry, true)

	retry := 0
	param := &RetryParam{
		Ctx:         ctx,
		TokenGroup:  "auto",
		ModelName:   modelName,
		RequestPath: "/v1/chat/completions",
		Retry:       &retry,
	}

	first, selectedGroup, err := CacheGetRandomSatisfiedChannel(param)
	require.NoError(t, err)
	require.NotNil(t, first)
	assert.Equal(t, 2101, first.Id)
	assert.Equal(t, "vip", selectedGroup)
	assert.Equal(t, "vip", common.GetContextKeyString(ctx, constant.ContextKeyAutoGroup))
	assert.Empty(t, setting.GetAutoGroups(), "the selection must not depend on the global Auto list")

	param.IncreaseRetry()
	second, selectedGroup, err := CacheGetRandomSatisfiedChannel(param)
	require.NoError(t, err)
	require.NotNil(t, second)
	assert.Equal(t, 2102, second.Id)
	assert.Equal(t, "default", selectedGroup)
	assert.Equal(t, "default", common.GetContextKeyString(ctx, constant.ContextKeyAutoGroup))
}

func TestResponsesFailoverRespectsAutoGroupAccessAndRetryBudget(t *testing.T) {
	db := setupChannelSelectAutoGroupsTest(t)
	const modelName = "responses-auto-failover"
	createChannelSelectAutoGroupsChannel(t, db, 2201, "vip", modelName)
	createChannelSelectAutoGroupsChannel(t, db, 2202, "default", modelName)
	createChannelSelectAutoGroupsChannel(t, db, 2203, "vip", modelName)
	createChannelSelectAutoGroupsChannel(t, db, 2204, "restricted", modelName)
	model.InitChannelCache()

	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(ctx, constant.ContextKeyTokenAutoGroups, []string{"default", "vip"})
	common.SetContextKey(ctx, constant.ContextKeyAutoGroup, "vip")
	common.SetContextKey(ctx, constant.ContextKeyTokenCrossGroupRetry, true)
	common.SetContextKey(ctx, constant.ContextKeyResponsesChannelFailover, true)
	AppendUsedChannel(ctx, 2201)
	param := &RetryParam{Ctx: ctx, TokenGroup: "auto", ModelName: modelName, RequestPath: "/v1/responses"}
	param.SetRetry(1)

	ch, group, err := CacheGetRandomSatisfiedChannel(param)
	require.NoError(t, err)
	require.NotNil(t, ch)
	assert.Equal(t, 2203, ch.Id)
	assert.Equal(t, "vip", group)
	AppendUsedChannel(ctx, ch.Id)

	common.SetContextKey(ctx, constant.ContextKeyTokenCrossGroupRetry, false)
	ch, _, err = CacheGetRandomSatisfiedChannel(param)
	require.NoError(t, err)
	assert.Nil(t, ch)
	common.SetContextKey(ctx, constant.ContextKeyTokenCrossGroupRetry, true)
	ch, group, err = CacheGetRandomSatisfiedChannel(param)
	require.NoError(t, err)
	require.NotNil(t, ch)
	assert.Equal(t, 2202, ch.Id)
	assert.Equal(t, "default", group)
	assert.Equal(t, 1, param.GetRetry())

	AppendUsedChannel(ctx, ch.Id)
	ch, _, err = CacheGetRandomSatisfiedChannel(param)
	require.NoError(t, err)
	assert.Nil(t, ch)
}

func TestResponsesFirstHopCanaryPriorityAndOwnership(t *testing.T) {
	db := setupChannelSelectAutoGroupsTest(t)
	// Initialize the dialect-specific column quoting used when the channel
	// cache is disabled, on the same in-memory database as the other fixtures.
	t.Setenv("LOG_SQL_DSN", "")
	logDB, master := model.LOG_DB, common.IsMasterNode
	mainDialect, logDialect := common.MainDatabaseType(), common.LogDatabaseType()
	t.Cleanup(func() {
		model.LOG_DB, common.IsMasterNode = logDB, master
		common.SetDatabaseTypes(mainDialect, logDialect)
	})
	common.IsMasterNode = false
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	require.NoError(t, model.InitLogDB())
	const group, name = "default", "gpt-test-first-hop"
	const primary, alternate, last = 3503, 3501, 3502
	for id, priority := range map[int]int64{primary: 90, alternate: 50, last: 10} {
		createChannelSelectAutoGroupsChannel(t, db, id, group, name)
		require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", id).Update("priority", priority).Error)
		require.NoError(t, db.Model(&model.Ability{}).Where("channel_id = ?", id).Update("priority", priority).Error)
	}
	model.InitChannelCache()
	setting := operation_setting.GetChannelAffinitySetting()
	saved, getter := *setting, firstHopCanary
	t.Cleanup(func() { *setting = saved; firstHopCanary = getter })
	setting.Enabled = true
	setting.SwitchOnSuccess = false
	setting.Rules = []operation_setting.ChannelAffinityRule{{
		Name: "first-hop-test", ModelRegex: []string{"^gpt-test-first-hop$"}, IncludeRuleName: true,
		KeySources:  []operation_setting.ChannelAffinityKeySource{{Type: "gjson", Path: "prompt_cache_key"}},
		SessionMode: "prefer",
	}}
	firstHopCanary = func() responsesFirstHopCanary {
		return responsesFirstHopCanary{TokenID: 71, Group: group, Models: []string{name}, Percent: 100}
	}
	request := func(token int, session, fields string) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		body := fmt.Sprintf(`{"model":%q,"prompt_cache_key":%q,%s}`, name, session, fields)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		common.SetContextKey(c, constant.ContextKeyUsingGroup, group)
		common.SetContextKey(c, constant.ContextKeyUserId, 91)
		common.SetContextKey(c, constant.ContextKeyTokenId, token)
		t.Cleanup(func() { common.CleanupBodyStorage(c) })
		return c
	}
	selectID := func(c *gin.Context) int {
		ch, _, err := SelectChannelForRequest(c, name, &RetryParam{Ctx: c, TokenGroup: group, ModelName: name, RequestPath: "/v1/responses"})
		require.Nil(t, err)
		return ch.Id
	}
	const fresh = `"stream":true,"input":"hello"`
	// Use the existing cache namespace cleanup to keep repeated tests independent.
	session := t.Name()
	clear := request(71, session, fresh)
	GetPreferredChannelByAffinity(clear, name, group)
	getChannelAffinityCache().DeleteMany([]string{"first-hop-test:" + session})
	if key := clear.GetString(responsesCanarySession); key != "" {
		firstHopAffinityCache().DeleteMany([]string{key})
	}
	c := request(71, session, fresh)
	require.Equal(t, alternate, selectID(c))
	RecordChannelAffinity(c, alternate)
	// An HTTP 200 prelude alone must not pin a failed trial.
	lookup := request(71, session, fresh)
	_, found := GetPreferredChannelByAffinity(lookup, name, group)
	require.False(t, found)

	common.SetContextKey(c, constant.ContextKeyChannelId, alternate)
	MarkRequestPolicySuccess(c, nil)
	RecordChannelAffinity(c, alternate)
	require.NoError(t, SaveFallbackResponseOwner(c, alternate, EarlyResponseIDPrefix+"firsthop_test", "resp_firsthop_test"))
	owner, err := PreviousResponseOwnerChannel(91, EarlyResponseIDPrefix+"firsthop_test")
	require.NoError(t, err)
	require.Equal(t, alternate, owner)
	known := request(71, session, `"stream":true,"input":[{"type":"function_call_output","call_id":"abc","output":"ok"}]`)
	id, found := GetPreferredChannelByAffinity(known, name, group)
	require.True(t, found)
	require.Equal(t, alternate, id)
	require.Equal(t, primary, selectID(request(72, session, fresh)), "token sharing the same client cache key")
	require.Equal(t, primary, selectID(request(71, session, `"stream":true,"input":"next","previous_response_id":"unbound"`)))

	for _, fields := range []string{
		`"stream":false,"input":"hello"`,
		`"stream":true,"input":[{"type":"item_reference","id":"item_1"}]`,
		`"stream":true,"input":"next","previous_response_id":"prior"`,
		`"stream":true,"input":"next","conversation":"conv_1"`,
		`"stream":true,"input":"next","tools":[{"type":"file_search","vector_store_ids":["vs"]}]`,
	} {
		require.Equal(t, primary, selectID(request(71, session+"-excluded", fields)))
	}
	pinned := request(71, session+"-pinned", fresh)
	GetChannelConstraints(pinned).AddPin(dto.ChannelPin{ChannelId: last})
	require.Equal(t, last, selectID(pinned))
	owned := request(71, session+"-owner", fresh)
	common.SetContextKey(owned, constant.ContextKeyResponsesOwnerChannel, last)
	require.Equal(t, last, selectID(owned))

	// After a retryable failure the original highest priority is still untried.
	AppendUsedChannel(c, alternate)
	common.SetContextKey(c, constant.ContextKeyResponsesChannelFailover, true)
	next, _, err := CacheGetRandomSatisfiedChannel(&RetryParam{Ctx: c, TokenGroup: group, ModelName: name, RequestPath: "/v1/responses", Retry: common.GetPointer(1)})
	require.NoError(t, err)
	require.Equal(t, primary, next.Id)

	common.SetContextKey(c, constant.ContextKeyChannelId, next.Id)
	AppendUsedChannel(c, next.Id)
	require.NoError(t, SaveFallbackResponseOwner(c, next.Id, EarlyResponseIDPrefix+"firsthop_retry", "resp_primary_win"))
	owner, err = PreviousResponseOwnerChannel(91, EarlyResponseIDPrefix+"firsthop_retry")
	require.NoError(t, err)
	require.Equal(t, primary, owner)
	MarkRequestPolicySuccess(c, nil)
	RecordChannelAffinity(c, alternate)
	nextID, found := GetPreferredChannelByAffinity(request(71, session, fresh), name, group)
	require.True(t, found)
	require.Equal(t, primary, nextID, "isolated session follows the successful channel even if ordinary switch_on_success is off")

	filtered := request(71, session+"-filtered", fresh)
	GetChannelConstraints(filtered).AddFilter(dto.ChannelFilter{Kind: dto.FilterRelayFailover, AttemptedChannelIDs: map[int]bool{alternate: true}})
	require.Equal(t, last, selectID(filtered), "next eligible priority after filters")
	sole := request(71, session+"-sole", fresh)
	GetChannelConstraints(sole).AddFilter(dto.ChannelFilter{Kind: dto.FilterRelayFailover, AttemptedChannelIDs: map[int]bool{alternate: true, last: true}})
	require.Equal(t, primary, selectID(sole))
	require.Zero(t, sole.GetInt(responsesCanaryChannel))
	// Moving a channel into the second priority tier changes the target without
	// changing the pilot configuration, for cached and database routing.
	require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", last).Update("priority", 75).Error)
	require.NoError(t, db.Model(&model.Ability{}).Where("channel_id = ?", last).Update("priority", 75).Error)
	model.InitChannelCache()
	for _, cached := range []bool{true, false} {
		common.MemoryCacheEnabled = cached
		require.Equal(t, last, selectID(request(71, session+"-reprioritized", fresh)))
	}
	common.MemoryCacheEnabled = true
	require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", last).Update("priority", 10).Error)
	require.NoError(t, db.Model(&model.Ability{}).Where("channel_id = ?", last).Update("priority", 10).Error)
	model.InitChannelCache()
	// Stable 5% sampling is independent of request ID and preserves ordinary
	// existing bindings even if a session's fingerprint falls in the trial.
	firstHopCanary = func() responsesFirstHopCanary {
		return responsesFirstHopCanary{TokenID: 71, Group: group, Models: []string{name}, Percent: 5}
	}
	require.Equal(t, primary, selectID(request(71, "fresh-alpha", fresh)))
	require.Equal(t, alternate, selectID(request(71, "fresh-session-2", fresh)))
	require.Equal(t, alternate, selectID(request(71, "fresh-session-2", fresh)))
	other := request(72, "fresh-session-2", fresh)
	GetPreferredChannelByAffinity(other, name, group)
	RecordChannelAffinity(other, primary)
	require.Equal(t, primary, selectID(request(71, "fresh-session-2", fresh)))
	_, err = ClearChannelAffinityCacheByRuleName("first-hop-test")
	require.NoError(t, err)

}
