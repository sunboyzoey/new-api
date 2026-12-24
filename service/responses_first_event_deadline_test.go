package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFirstEventCanaryDeadlineConfig(t *testing.T) {
	const cohort = `{"user_id":9,"channel_id":143,"percent":100`
	for _, tc := range []struct {
		name    string
		raw     string
		seconds int64
	}{
		{"disabled", "", 0},
		{"existing deployment", cohort + "}", 150},
		{"edge-selected canary", `{"all_users":true,"channel_id":143,"percent":100}`, 150},
		{"ambiguous cohort", cohort + `,"all_users":true}`, 0},
		{"three minutes", cohort + `,"deadline_seconds":180}`, 180},
		{"zero", cohort + `,"deadline_seconds":0}`, 0},
		{"negative", cohort + `,"deadline_seconds":-1}`, 0},
		{"duration overflow", cohort + `,"deadline_seconds":9223372037}`, 0},
		{"optional progress deadline", cohort + `,"progress_idle_seconds":120}`, 150},
		{"invalid progress deadline", cohort + `,"progress_idle_seconds":-1}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("RESPONSES_FIRST_EVENT_CANARY", tc.raw)
			config := loadFirstEventCanary()
			assert.Equal(t, tc.seconds, config.DeadlineSeconds)
			assert.Equal(t, tc.seconds > 0, config.Percent > 0)
		})
	}
}

func TestFirstEventCanaryRequiresPortableInputAndAlternate(t *testing.T) {
	db := setupChannelSelectAutoGroupsTest(t)
	first := environmentFirstEventCanary
	t.Setenv("RESPONSES_FIRST_EVENT_CANARY", `{"user_id":9,"channel_id":143,"percent":100,"deadline_seconds":180}`)
	environmentFirstEventCanary = loadFirstEventCanary
	t.Cleanup(func() { environmentFirstEventCanary = first })
	common.RetryTimes = 1
	const modelName = "test-deadline"
	createChannelSelectAutoGroupsChannel(t, db, 143, "vip", modelName)
	model.InitChannelCache()
	raw := `{"store":false,"stream":true,"input":"hello"}`
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(raw))
	c.Set(common.RequestIdKey, "private-request")
	c.Set("use_channel", []string{"143"})
	defer common.CleanupBodyStorage(c)
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 143}, UserId: 9, TokenGroup: "vip", OriginModelName: modelName, IsStream: true, ResponsesRetryManaged: true, EarlyResponses: &relaycommon.EarlyResponsesState{}}
	body, closer, err := relaycommon.NewOutboundJSONBody([]byte(raw))
	require.NoError(t, err)
	defer closer.Close()
	require.Nil(t, StartResponsesFirstEventDeadline(c, info, body))
	createChannelSelectAutoGroupsChannel(t, db, 144, "vip", modelName)
	model.InitChannelCache()
	synctest.Test(t, func(t *testing.T) {
		watch := StartResponsesFirstEventDeadline(c, info, body)
		require.NotNil(t, watch)
		defer watch.Close()
		time.Sleep(179 * time.Second)
		synctest.Wait()
		require.NoError(t, watch.Context.Err())
		time.Sleep(time.Second)
		synctest.Wait()
		require.ErrorIs(t, context.Cause(watch.Context), relaycommon.ErrFirstEventTimeout)
		require.NoError(t, c.Request.Context().Err())
	})
	for _, payload := range []string{
		`{"store":true,"stream":true,"input":"hello"}`,
		`{"store":false,"stream":true,"input":"hello","previous_response_id":"prior"}`,
		`{"store":false,"stream":true,"input":"hello","tools":[{"type":"function","type":"mcp"}]}`,
		`{"store":false,"stream":true,"input":[{"type":"function_call_output","call_id":"x"}]}`,
	} {
		b, closer, err := relaycommon.NewOutboundJSONBody([]byte(payload))
		require.NoError(t, err)
		require.Nil(t, StartResponsesFirstEventDeadline(c, info, b))
		require.NoError(t, closer.Close())
	}
	common.SetContextKey(c, constant.ContextKeyResponsesBoundHistory, true)
	require.Nil(t, StartResponsesFirstEventDeadline(c, info, body))
}
