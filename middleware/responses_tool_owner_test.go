package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestResponsesToolOwnerDistributor(t *testing.T) {
	require.NoError(t, i18n.Init())
	setupOriginTaskDB(t)
	require.NoError(t, model.DB.AutoMigrate(&model.ResponsesToolOwner{}, &model.Ability{}))
	previousCache := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = true
	t.Cleanup(func() { common.MemoryCacheEnabled = previousCache })
	for _, id := range []int{142, 143} {
		priority := int64(id)
		c := model.Channel{Id: id, Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled, Key: "unused", Name: "fixture", Group: "tool-group", Models: "tool-model", Priority: &priority}
		require.NoError(t, model.DB.Create(&c).Error)
		require.NoError(t, model.DB.Create(&model.Ability{ChannelId: id, Group: c.Group, Model: c.Models, Priority: &priority, Enabled: true}).Error)
	}
	model.InitChannelCache()
	request := func(input, group string) *gin.Context {
		body := `{"model":"tool-model","input":` + input + `}`
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Header.Set("Thread-Id", "thread")
		common.SetContextKey(c, constant.ContextKeyUserId, 11)
		common.SetContextKey(c, constant.ContextKeyTokenId, 22)
		common.SetContextKey(c, constant.ContextKeyUsingGroup, group)
		Distribute()(c)
		return c
	}
	first := request(`"start"`, "tool-group")
	require.False(t, first.IsAborted())
	require.Equal(t, 143, common.GetContextKeyInt(first, constant.ContextKeyChannelId))
	service.SetResponsesToolStore(first, true)
	service.RecordDeliveredResponseTools(first, 142, gjson.Parse(`{"status":"completed","output":[{"type":"function_call","name":"test","call_id":"call","arguments":"{}"}]}`))
	const output = `[{"type":"function_call_output","call_id":"call","output":"ok"}]`
	follow := request(output, "tool-group")
	require.False(t, follow.IsAborted())
	require.Equal(t, 142, common.GetContextKeyInt(follow, constant.ContextKeyChannelId))
	full := request(`[{"type":"function_call","name":"test","call_id":"call","arguments":"{}"},{"type":"function_call_output","call_id":"call","output":"ok"}]`, "tool-group")
	require.Equal(t, 143, common.GetContextKeyInt(full, constant.ContextKeyChannelId))
	require.True(t, request(output, "revoked").IsAborted())
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 142).Update("status", common.ChannelStatusManuallyDisabled).Error)
	model.InitChannelCache()
	require.True(t, request(output, "tool-group").IsAborted())
}
