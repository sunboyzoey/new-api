package controller

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

var responsesWSTestUserSequence atomic.Int64

func TestResponsesDownstreamFirstBusiness(t *testing.T) {
	start := time.Unix(100, 0)
	for _, tc := range []struct{ kind, payload string }{
		{"response.completed", `{"response":{"status":"completed"}}`},
		{"response.reasoning_summary_text.delta", `{"delta":"visible"}`},
		{"response.output_item.done", `{"item":{"type":"reasoning","summary":[{"type":"summary_text","text":"visible"}]}}`},
		{"response.content_part.added", `{"part":{"type":"output_text","text":"answer"}}`},
		{"response.output_item.added", `{"item":{"type":"function_call","name":"example"}}`},
		{"response.web_search_call.in_progress", `{}`},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			tracker := helper.BeginResponsesDownstreamFlush(c, start)
			tracker.ObserveEvent(start, "response.in_progress", `{}`)
			tracker.ObserveEvent(start, "response.output_text.delta", `{"delta":""}`)
			tracker.ObserveEvent(start, "response.output_item.added", `{"item":{"type":"reasoning","encrypted_content":"private"}}`)
			tracker.ObserveEvent(start, "private-extension", `{"item":{"type":"function_call"}}`)
			before, err := common.Marshal(tracker.Snapshot(start))
			require.NoError(t, err)
			assert.JSONEq(t, `{"elapsed_ms":0,"last_progress_flush_ms":0}`, string(before))

			tracker.ObserveEvent(start, tc.kind, tc.payload)
			tracker.ObserveEvent(start.Add(time.Second), "response.output_text.delta", `{"delta":"later"}`)
			got := tracker.Snapshot(start.Add(2 * time.Second))
			require.NotNil(t, got.FirstBusinessFlushMS)
			assert.Zero(t, *got.FirstBusinessFlushMS)
			assert.Equal(t, tc.kind, got.FirstBusinessEventType)
			require.NotNil(t, got.LastTextFlushMS)
			assert.EqualValues(t, 1000, *got.LastTextFlushMS)
		})
	}
}

func TestResponsesDownstreamTaskFrame(t *testing.T) {
	const kind = "response.output_text.delta"
	for _, action := range []string{"success", "flush error"} {
		t.Run(action, func(t *testing.T) {
			w := &responsesFlushTestWriter{ResponseRecorder: httptest.NewRecorder(), target: kind, action: action}
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			tracker := helper.BeginResponsesDownstreamFlush(c, time.Now())
			text := "visible"
			require.NoError(t, writeTaskPluginProtocolEvent(c, taskdto.PluginResponsesStreamEvent{Type: kind, Delta: &text}))
			assert.Equal(t, 1, w.writes)
			assert.Equal(t, 1, w.flushes)
			got := tracker.Snapshot(time.Now())
			if action == "success" {
				assert.Equal(t, kind, got.FirstBusinessEventType)
				assert.NotNil(t, got.LastTextFlushMS)
			} else {
				assert.Equal(t, "flush_error", got.LastEventIssue)
				assert.Nil(t, got.LastTextFlushMS)
			}
		})
	}
}

func setupResponsesWSRequestTest(t *testing.T) (*model.User, *model.Token) {
	t.Helper()
	previousDB := model.DB
	previousLogDB := model.LOG_DB
	previousType := common.MainDatabaseType()
	previousLogType := common.LogDatabaseType()
	previousRedis := common.RedisEnabled
	previousRDB := common.RDB
	previousMaster, previousMemory, previousSQLite := common.IsMasterNode, common.MemoryCacheEnabled, common.SQLitePath
	previousEnabled := setting.ModelRequestRateLimitEnabled
	previousDuration := setting.ModelRequestRateLimitDurationMinutes
	previousTotal := setting.ModelRequestRateLimitCount
	previousSuccess := setting.ModelRequestRateLimitSuccessCount
	setting.ModelRequestRateLimitMutex.Lock()
	previousGroups := setting.ModelRequestRateLimitGroup
	setting.ModelRequestRateLimitGroup = nil
	setting.ModelRequestRateLimitMutex.Unlock()
	t.Setenv("SQL_DSN", os.Getenv("TEST_RESPONSES_SQL_DSN"))
	t.Setenv("LOG_SQL_DSN", os.Getenv("TEST_RESPONSES_LOG_SQL_DSN"))
	common.IsMasterNode, common.MemoryCacheEnabled, common.RedisEnabled = false, false, false
	common.SQLitePath = filepath.Join(t.TempDir(), "responses.db")
	require.NoError(t, model.InitDB())
	db := model.DB
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, model.InitLogDB())
	if model.LOG_DB != db {
		logSQL, err := model.LOG_DB.DB()
		require.NoError(t, err)
		logSQL.SetMaxOpenConns(1)
		t.Cleanup(func() { require.NoError(t, logSQL.Close()) })
	}
	setting.ModelRequestRateLimitEnabled = false
	t.Cleanup(func() {
		model.DB = previousDB
		model.LOG_DB = previousLogDB
		common.SetDatabaseTypes(previousType, previousLogType)
		common.RedisEnabled = previousRedis
		common.RDB = previousRDB
		common.IsMasterNode, common.MemoryCacheEnabled, common.SQLitePath = previousMaster, previousMemory, previousSQLite
		setting.ModelRequestRateLimitEnabled = previousEnabled
		setting.ModelRequestRateLimitDurationMinutes = previousDuration
		setting.ModelRequestRateLimitCount = previousTotal
		setting.ModelRequestRateLimitSuccessCount = previousSuccess
		setting.ModelRequestRateLimitMutex.Lock()
		setting.ModelRequestRateLimitGroup = previousGroups
		setting.ModelRequestRateLimitMutex.Unlock()
		require.NoError(t, sqlDB.Close())
	})
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}))
	// The shared in-memory limiter outlives each database fixture. Give every
	// user a separate quota bucket, including when the tests run with -count.
	user := &model.User{Id: 5062000 + int(responsesWSTestUserSequence.Add(1)), Username: "responses-ws-user", Status: common.UserStatusEnabled, Group: "default", Quota: 1000, AuthVersion: 1}
	require.NoError(t, db.Create(user).Error)
	token := &model.Token{UserId: user.Id, Key: "responseswstoken", Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: 100}
	require.NoError(t, db.Create(token).Error)
	t.Cleanup(func() {
		require.NoError(t, db.Unscoped().Delete(token).Error)
		require.NoError(t, db.Unscoped().Delete(user).Error)
	})
	return user, token
}

func newResponsesWSTestRunner(t *testing.T, token *model.Token) (relay.ResponsesWSRequestRunner, *http.Request) {
	t.Helper()
	var runner relay.ResponsesWSRequestRunner
	engine := gin.New()
	require.NoError(t, engine.SetTrustedProxies([]string{"127.0.0.1"}))
	engine.GET("/v1/responses", middleware.TokenAuth(), func(c *gin.Context) {
		runner = newResponsesWSRequestRunner(c)
	})
	request := httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
	request.RemoteAddr = "127.0.0.1:12345"
	request.Header.Set("Authorization", "Bearer sk-"+token.Key)
	request.Header.Set("X-Forwarded-For", "203.0.113.8")
	request.Header.Set("Connection", "Upgrade")
	request.Header.Set("Upgrade", "websocket")
	request.Header.Set("Sec-WebSocket-Key", "handshake-key")
	request.Header.Set("Sec-WebSocket-Version", "13")
	request.Header.Set("Sec-WebSocket-Extensions", "permessage-deflate")
	request.Header.Set("Sec-WebSocket-Protocol", "responses")
	request.Header.Set("Content-Length", "99")
	request.Header.Set("Content-Encoding", "gzip")
	request.Header.Set("X-Application-Header", "preserved")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	require.NotNil(t, runner)
	return runner, request
}

func TestResponsesWSRequestRunnerRefreshesBillingContextAndCleansBody(t *testing.T) {
	user, token := setupResponsesWSRequestTest(t)
	allowedIP := "203.0.113.8"
	require.NoError(t, model.DB.Model(token).Update("allow_ips", allowedIP).Error)
	runner, handshake := newResponsesWSTestRunner(t, token)
	// A later upstream header mutation must not replace the client's credential.
	handshake.Header.Set("Authorization", "Bearer upstream-secret")
	handshake.Header.Set("X-Forwarded-For", "198.51.100.99")
	var storage common.BodyStorage
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"input":"first"}`))
	require.Nil(t, runner(request, "ws-first", func(c *gin.Context) *types.NewAPIError {
		assert.Equal(t, user.Id, c.GetInt("id"))
		assert.Equal(t, 100, c.GetInt("token_quota"))
		assert.Equal(t, "203.0.113.8", c.ClientIP())
		assert.Equal(t, "ws-first", c.GetString(common.RequestIdKey))
		assert.Equal(t, "ws-first", c.Request.Context().Value(common.RequestIdKey))
		for _, header := range []string{"Connection", "Upgrade", "Sec-WebSocket-Key", "Sec-WebSocket-Version", "Sec-WebSocket-Extensions", "Sec-WebSocket-Protocol", "Content-Length", "Content-Encoding"} {
			assert.Empty(t, c.GetHeader(header))
		}
		assert.Equal(t, "preserved", c.GetHeader("X-Application-Header"))
		c.Set("previous_turn", true)
		var err error
		storage, err = common.GetBodyStorage(c)
		require.NoError(t, err)
		data, err := storage.Bytes()
		require.NoError(t, err)
		assert.JSONEq(t, `{"input":"first"}`, string(data))
		return nil
	}))
	_, err := storage.Bytes()
	assert.ErrorIs(t, err, common.ErrStorageClosed)
	require.NoError(t, model.DB.Model(token).Updates(map[string]any{
		"remain_quota": 2, "model_limits_enabled": true, "model_limits": "gpt-5.1",
	}).Error)
	require.NoError(t, model.DB.Model(user).Updates(map[string]any{
		"group": "updated", "setting": `{"billing_preference":"wallet_only"}`,
	}).Error)
	request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"input":"second"}`))
	require.Nil(t, runner(request, "ws-second", func(c *gin.Context) *types.NewAPIError {
		assert.Equal(t, 2, c.GetInt("token_quota"))
		assert.True(t, c.GetBool("token_model_limit_enabled"))
		modelLimits, _ := c.Get("token_model_limit")
		assert.Equal(t, map[string]bool{"gpt-5.1": true}, modelLimits)
		assert.Equal(t, "updated", common.GetContextKeyString(c, constant.ContextKeyUsingGroup))
		userSetting, ok := common.GetContextKeyType[dto.UserSetting](c, constant.ContextKeyUserSetting)
		require.True(t, ok)
		assert.Equal(t, "wallet_only", userSetting.BillingPreference)
		assert.Equal(t, "ws-second", c.GetString(common.RequestIdKey))
		_, leaked := c.Get("previous_turn")
		assert.False(t, leaked)
		_, leaked = c.Get(common.KeyBodyStorage)
		assert.False(t, leaked)
		return nil
	}))
}

func TestResponsesWSRequestRunnerRejectsRevokedCredentials(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		update func(*testing.T, *model.User, *model.Token)
	}{
		{name: "disabled token", status: http.StatusUnauthorized, update: func(t *testing.T, _ *model.User, token *model.Token) {
			require.NoError(t, model.DB.Model(token).Update("status", common.TokenStatusDisabled).Error)
		}},
		{name: "expired token", status: http.StatusUnauthorized, update: func(t *testing.T, _ *model.User, token *model.Token) {
			require.NoError(t, model.DB.Model(token).Update("expired_time", time.Now().Add(-time.Minute).Unix()).Error)
		}},
		{name: "exhausted token", status: http.StatusUnauthorized, update: func(t *testing.T, _ *model.User, token *model.Token) {
			require.NoError(t, model.DB.Model(token).Update("remain_quota", 0).Error)
		}},
		{name: "disabled user", status: http.StatusForbidden, update: func(t *testing.T, user *model.User, _ *model.Token) {
			require.NoError(t, model.DB.Model(user).Update("status", common.UserStatusDisabled).Error)
		}},
		{name: "deleted token", status: http.StatusUnauthorized, update: func(t *testing.T, _ *model.User, token *model.Token) {
			require.NoError(t, model.DB.Delete(token).Error)
		}},
		{name: "changed IP restriction", status: http.StatusForbidden, update: func(t *testing.T, _ *model.User, token *model.Token) {
			require.NoError(t, model.DB.Model(token).Update("allow_ips", "198.51.100.0/24").Error)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user, token := setupResponsesWSRequestTest(t)
			runner, _ := newResponsesWSTestRunner(t, token)
			require.Nil(t, runner(httptest.NewRequest(http.MethodPost, "/v1/responses", nil), "before", func(*gin.Context) *types.NewAPIError { return nil }))
			tc.update(t, user, token)
			called := false
			apiError := runner(httptest.NewRequest(http.MethodPost, "/v1/responses", nil), "after", func(*gin.Context) *types.NewAPIError {
				called = true
				return nil
			})
			require.NotNil(t, apiError)
			assert.Equal(t, tc.status, apiError.StatusCode)
			assert.False(t, called)
			assert.NotContains(t, apiError.Error(), token.Key)
		})
	}
}

func TestResponsesWSRequestRunnerUsesExistingMemoryRateLimit(t *testing.T) {
	_, token := setupResponsesWSRequestTest(t)
	setting.ModelRequestRateLimitEnabled = true
	setting.ModelRequestRateLimitDurationMinutes = 1
	setting.ModelRequestRateLimitCount = 1
	setting.ModelRequestRateLimitSuccessCount = 100
	runner, _ := newResponsesWSTestRunner(t, token)
	called := 0
	handle := func(*gin.Context) *types.NewAPIError { called++; return nil }
	require.Nil(t, runner(httptest.NewRequest(http.MethodPost, "/v1/responses", nil), "first", handle))
	apiError := runner(httptest.NewRequest(http.MethodPost, "/v1/responses", nil), "limited", handle)
	require.NotNil(t, apiError)
	assert.Equal(t, http.StatusTooManyRequests, apiError.StatusCode)
	assert.Equal(t, http.StatusText(http.StatusTooManyRequests), apiError.Error())
	assert.Equal(t, 1, called)
}

func TestResponsesWSRequestRunnerSharesRedisSuccessLimitWithHTTP(t *testing.T) {
	_, token := setupResponsesWSRequestTest(t)
	redisServer := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: redisServer.Addr()})
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	common.RedisEnabled = true
	common.RDB = client
	setting.ModelRequestRateLimitEnabled = true
	setting.ModelRequestRateLimitDurationMinutes = 1
	setting.ModelRequestRateLimitCount = 0
	setting.ModelRequestRateLimitSuccessCount = 1
	runner, _ := newResponsesWSTestRunner(t, token)
	failed := types.NewErrorWithStatusCode(errors.New("invalid input"), types.ErrorCodeInvalidRequest, http.StatusBadRequest)
	assert.Same(t, failed, runner(httptest.NewRequest(http.MethodPost, "/v1/responses", nil), "failed", func(*gin.Context) *types.NewAPIError { return failed }))
	require.Nil(t, runner(httptest.NewRequest(http.MethodPost, "/v1/responses", nil), "successful", func(*gin.Context) *types.NewAPIError { return nil }))
	engine := gin.New()
	called := false
	engine.POST("/v1/responses", middleware.TokenAuth(), middleware.ModelRequestRateLimit(), func(c *gin.Context) { called = true })
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	request.Header.Set("Authorization", "Bearer sk-"+token.Key)
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)
	assert.Equal(t, http.StatusTooManyRequests, response.Code)
	assert.False(t, called)
}

type responsesWSBillingTest struct {
	httpUpstream http.HandlerFunc
	httpDone     chan struct{}
	user         *model.User
	token        *model.Token
	channel      *model.Channel
	client       *websocket.Conn
	done         chan struct{}
	upstreamDone chan struct{}
	connections  atomic.Int32
	gatewayURL   string
}

func (fixture *responsesWSBillingTest) closeAndWait(t *testing.T) {
	t.Helper()
	_ = fixture.client.Close()
	select {
	case <-fixture.done:
	case <-time.After(3 * time.Second):
		t.Error("gateway handler did not stop after closing its client")
	}
	if fixture.connections.Load() > 0 {
		select {
		case <-fixture.upstreamDone:
		case <-time.After(3 * time.Second):
			t.Error("upstream connection was not closed")
		}
	}
	// Health classification is synchronous at the request boundary; only the
	// Redis write is asynchronous, see waitPerfCounters.
}

// waitPerfCounters waits for the asynchronous health samples of the fixture
// model to reach wantRequests and returns the request and success counters.
func waitPerfCounters(t *testing.T, wantRequests int64) (requests, successes int64) {
	t.Helper()
	require.Eventually(t, func() bool {
		requests, successes = 0, 0
		keys, err := common.RDB.Keys(context.Background(), "perf:ws-billing:*").Result()
		if err != nil {
			return false
		}
		for _, key := range keys {
			n, _ := common.RDB.HGet(context.Background(), key, "req").Int64()
			requests += n
			n, _ = common.RDB.HGet(context.Background(), key, "ok").Int64()
			successes += n
		}
		return requests >= wantRequests
	}, 3*time.Second, 10*time.Millisecond)
	return requests, successes
}

func newResponsesWSBillingTest(t *testing.T, expression string, handle func(*websocket.Conn, *http.Request), httpEvents ...string) *responsesWSBillingTest {
	t.Helper()
	user, token := setupResponsesWSRequestTest(t)
	previousTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = previousTimeout })
	previousBatch, previousLogs, previousCount, previousQuota := common.BatchUpdateEnabled, common.LogConsumeEnabled, constant.CountToken, common.QuotaPerUnit
	common.BatchUpdateEnabled, common.LogConsumeEnabled, constant.CountToken, common.QuotaPerUnit = false, true, false, 500000
	saved := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(key, value string) error {
		switch key {
		case "billing_setting.billing_mode", "billing_setting.billing_expr", "group_ratio_setting.group_ratio", "perf_metrics_setting.enabled", "general_setting.responses_early_ack_enabled", "general_setting.responses_early_ack_delay_ms":
			saved[key] = value
		}
		return nil
	}))
	t.Cleanup(func() {
		common.BatchUpdateEnabled, common.LogConsumeEnabled, constant.CountToken, common.QuotaPerUnit = previousBatch, previousLogs, previousCount, previousQuota
		require.NoError(t, config.GlobalConfig.LoadFromDB(saved))
	})
	expressions, err := common.Marshal(map[string]string{"ws-billing": expression})
	require.NoError(t, err)
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"billing_setting.billing_mode":                `{"ws-billing":"tiered_expr"}`,
		"billing_setting.billing_expr":                string(expressions),
		"group_ratio_setting.group_ratio":             `{"default":1}`,
		"perf_metrics_setting.enabled":                "true",
		"general_setting.responses_early_ack_enabled": "false",
	}))
	require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.Ability{}))
	require.NoError(t, model.LOG_DB.AutoMigrate(&model.Log{}))
	require.NoError(t, model.DB.Model(user).Updates(map[string]any{"quota": 100000, "setting": `{"billing_preference":"wallet_only"}`}).Error)
	require.NoError(t, model.DB.Model(token).Update("remain_quota", 3000).Error)

	fixture := &responsesWSBillingTest{user: user, token: token, done: make(chan struct{}), upstreamDone: make(chan struct{}), httpDone: make(chan struct{}, 1)}
	redisServer := miniredis.RunT(t)
	redisClient := redis.NewClient(&redis.Options{Addr: redisServer.Addr()})
	common.RDB, common.RedisEnabled = redisClient, true
	t.Cleanup(func() { require.NoError(t, redisClient.Close()) })
	var upstreamClosed sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !websocket.IsWebSocketUpgrade(r) {
			if fixture.httpUpstream != nil {
				fixture.httpUpstream(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			for _, event := range httpEvents {
				_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
			}
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if !assert.NoError(t, err) {
			return
		}
		fixture.connections.Add(1)
		defer ws.Close()
		defer upstreamClosed.Do(func() { close(fixture.upstreamDone) })
		handle(ws, r)
	}))
	t.Cleanup(upstream.Close)
	channel := &model.Channel{Name: "responses-ws-upstream", Key: "upstream-first\nupstream-second", Status: common.ChannelStatusEnabled, Type: constant.ChannelTypeOpenAI, Group: "default", Models: "ws-billing", BaseURL: &upstream.URL,
		ChannelInfo: model.ChannelInfo{IsMultiKey: true, MultiKeySize: 2, MultiKeyMode: constant.MultiKeyModePolling}}
	modelMapping := `{"ws-billing":"gpt-4o"}`
	channel.ModelMapping = &modelMapping
	channel.SetSetting(dto.ChannelSettings{ResponsesWebSocketEnabled: true})
	channel.SetOtherSettings(dto.ChannelOtherSettings{AllowServiceTier: true})
	require.NoError(t, model.DB.Create(channel).Error)
	fixture.channel = channel
	require.NoError(t, model.DB.Create(&model.Ability{ChannelId: channel.Id, Model: "ws-billing", Group: "default", Enabled: true}).Error)
	t.Cleanup(func() {
		require.NoError(t, model.LOG_DB.Where("token_id = ?", token.Id).Delete(&model.Log{}).Error)
		require.NoError(t, model.DB.Where("channel_id = ?", channel.Id).Delete(&model.Ability{}).Error)
		require.NoError(t, model.DB.Delete(channel).Error)
	})
	engine := gin.New()
	engine.GET("/v1/responses", middleware.TokenAuth(), func(c *gin.Context) {
		defer close(fixture.done)
		c.Set(common.RequestIdKey, "responses-ws-billing")
		ResponsesWebSocket(c)
	})
	engine.POST("/v1/responses", middleware.TokenAuth(), middleware.ModelRequestRateLimit(), middleware.Distribute(), func(c *gin.Context) {
		defer func() { fixture.httpDone <- struct{}{} }()
		c.Set(common.RequestIdKey, "responses-http-billing")
		Relay(c, types.RelayFormatOpenAIResponses)
	})
	engine.POST("/v1/chat/completions", middleware.TokenAuth(), middleware.ModelRequestRateLimit(), middleware.Distribute(), func(c *gin.Context) {
		defer func() { fixture.httpDone <- struct{}{} }()
		c.Set(common.RequestIdKey, "chat-http-billing")
		Relay(c, types.RelayFormatOpenAI)
	})
	gateway := httptest.NewServer(engine)
	fixture.gatewayURL = gateway.URL
	t.Cleanup(gateway.Close)
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(gateway.URL, "http")+"/v1/responses", http.Header{"Authorization": []string{"Bearer sk-" + token.Key}})
	require.NoError(t, err)
	fixture.client = client
	t.Cleanup(func() { fixture.closeAndWait(t) })
	return fixture
}

func TestResponsesInterruptedStreamHealth(t *testing.T) {
	for _, scenario := range []string{"websocket timeout", "sse timeout", "sse client cancel"} {
		t.Run(scenario, func(t *testing.T) {
			events := []string{`{"type":"response.created","response":{"id":"partial","status":"in_progress"}}`, `{"type":"response.output_text.delta","delta":"hello"}`}
			fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(ws *websocket.Conn, _ *http.Request) {
				if _, _, err := ws.ReadMessage(); !assert.NoError(t, err) {
					return
				}
				for _, event := range events {
					if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(event))) {
						return
					}
				}
				_, _, _ = ws.ReadMessage()
			})
			constant.StreamingTimeout = 1
			fixture.httpUpstream = func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				for _, event := range events {
					_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
				}
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}
			if scenario == "websocket timeout" {
				require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"hello"}`)))
				assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
				assert.Equal(t, "response.output_text.delta", readResponsesWSTestEvent(t, fixture.client)["type"])
				_, _, err := fixture.client.ReadMessage()
				require.Error(t, err, "idle timeout closes the incomplete stream")
			} else {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				request, err := http.NewRequestWithContext(ctx, http.MethodPost, fixture.gatewayURL+"/v1/responses", strings.NewReader(`{"model":"ws-billing","input":"hello","stream":true}`))
				require.NoError(t, err)
				request.Header.Set("Authorization", "Bearer sk-"+fixture.token.Key)
				request.Header.Set("Content-Type", "application/json")
				response, err := (&http.Client{Timeout: 3 * time.Second}).Do(request)
				require.NoError(t, err)
				if scenario == "sse client cancel" {
					reader := bufio.NewReader(response.Body)
					for {
						line, err := reader.ReadString('\n')
						require.NoError(t, err)
						if strings.Contains(line, "response.output_text.delta") {
							break
						}
					}
					cancel()
				} else {
					_, err = io.Copy(io.Discard, response.Body)
					require.NoError(t, err)
				}
				require.NoError(t, response.Body.Close())
				select {
				case <-fixture.httpDone:
				case <-time.After(3 * time.Second):
					t.Fatal("interrupted SSE request did not finish")
				}
			}
			fixture.closeAndWait(t)
			assertResponsesWSAccounting(t, fixture, []int{1000})
			if scenario == "sse client cancel" {
				keys, err := common.RDB.Keys(context.Background(), "perf:ws-billing:*").Result()
				require.NoError(t, err)
				assert.Empty(t, keys, "client cancellation must not affect model health")
				return
			}
			requests, successes := waitPerfCounters(t, 1)
			assert.Equal(t, int64(1), requests)
			assert.Zero(t, successes)
		})
	}
}

func readResponsesWSTestEvent(t *testing.T, client *websocket.Conn) map[string]any {
	t.Helper()
	require.NoError(t, client.SetReadDeadline(time.Now().Add(3*time.Second)))
	_, data, err := client.ReadMessage()
	require.NoError(t, err)
	var event map[string]any
	require.NoError(t, common.Unmarshal(data, &event))
	return event
}

func assertResponsesWSAccounting(t *testing.T, fixture *responsesWSBillingTest, expectedQuotas []int) {
	t.Helper()
	var logs []model.Log
	require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Order("id").Find(&logs).Error)
	require.Len(t, logs, len(expectedQuotas))
	var charged int
	for index, quota := range expectedQuotas {
		assert.Equal(t, quota, logs[index].Quota)
		charged += quota
	}
	require.NoError(t, model.DB.First(fixture.token, fixture.token.Id).Error)
	require.NoError(t, model.DB.First(fixture.user, fixture.user.Id).Error)
	assert.Equal(t, 3000-charged, fixture.token.RemainQuota)
	assert.Equal(t, charged, fixture.token.UsedQuota)
	assert.Equal(t, 100000-charged, fixture.user.Quota)
	assert.Equal(t, charged, fixture.user.UsedQuota)
}

func TestResponsesWebSocketReusesConnectionAndSettlesEachRequest(t *testing.T) {
	type upstreamRequest struct {
		Authorization      string
		Type               string `json:"type"`
		Model              string `json:"model"`
		PreviousResponseID string `json:"previous_response_id"`
		ServiceTier        string `json:"service_tier"`
	}
	received := make(chan upstreamRequest, 3)
	fixture := newResponsesWSBillingTest(t, `param("service_tier") == "priority" ? tier("priority", p * 4) : tier("base", p * 2)`, func(ws *websocket.Conn, r *http.Request) {
		for index := 1; ; index++ {
			_, data, err := ws.ReadMessage()
			if err != nil {
				return
			}
			var event upstreamRequest
			if !assert.NoError(t, common.Unmarshal(data, &event)) {
				return
			}
			event.Authorization = r.Header.Get("Authorization")
			received <- event
			if index == 2 {
				duplicate := `{"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":{"input_tokens":1000,"output_tokens":10,"total_tokens":1010}}}`
				if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(duplicate))) {
					return
				}
			}
			terminal := fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_%d","status":"completed","model":"ws-billing","output":[],"usage":{"input_tokens":1000,"output_tokens":10,"total_tokens":1010}}}`, index)
			if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(terminal))) {
				return
			}
		}
	})
	client, user, token := fixture.client, fixture.user, fixture.token

	for index, payload := range []string{
		`{"type":"response.create","model":"ws-billing","input":"first","service_tier":"default"}`,
		`{"type":"response.create","model":"ws-billing","input":"second","previous_response_id":"resp_1","service_tier":"priority"}`,
	} {
		require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(payload)))
		require.NoError(t, client.SetReadDeadline(time.Now().Add(3*time.Second)))
		_, data, err := client.ReadMessage()
		require.NoError(t, err)
		var terminal struct {
			Type     string `json:"type"`
			Response struct {
				ID string `json:"id"`
			} `json:"response"`
		}
		require.NoError(t, common.Unmarshal(data, &terminal))
		require.Equal(t, "response.completed", terminal.Type, "unexpected response: %s", data)
		assert.Equal(t, fmt.Sprintf("resp_%d", index+1), terminal.Response.ID)
		observed := <-received
		assert.Equal(t, "Bearer upstream-first", observed.Authorization)
		assert.Equal(t, "gpt-4o", observed.Model)
		assert.Equal(t, "response.create", observed.Type)
		if index == 0 {
			assert.Empty(t, observed.PreviousResponseID)
			assert.Equal(t, "default", observed.ServiceTier)
		} else {
			assert.Equal(t, "resp_1", observed.PreviousResponseID)
			assert.Equal(t, "priority", observed.ServiceTier)
		}
	}

	require.NoError(t, client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"exhausted"}`)))
	require.NoError(t, client.SetReadDeadline(time.Now().Add(3*time.Second)))
	_, data, err := client.ReadMessage()
	require.NoError(t, err)
	var rejection struct {
		Type   string `json:"type"`
		Status int    `json:"status"`
	}
	require.NoError(t, common.Unmarshal(data, &rejection))
	assert.Equal(t, "error", rejection.Type)
	assert.Equal(t, http.StatusUnauthorized, rejection.Status)
	assert.Equal(t, int32(1), fixture.connections.Load())
	assert.Empty(t, received, "exhausted token must be rejected before contacting upstream")
	var logs []model.Log
	require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Order("id").Find(&logs).Error)
	require.Len(t, logs, 2)
	for index, expectedQuota := range []int{1000, 2000} {
		assert.Equal(t, expectedQuota, logs[index].Quota)
		assert.Equal(t, fmt.Sprintf("responses-ws-billing-ws-%d", index), logs[index].RequestId)
		assert.Equal(t, 1000, logs[index].PromptTokens)
		assert.Equal(t, 10, logs[index].CompletionTokens)
	}
	// Routing decisions are persisted per request: the first create selects a
	// channel, later creates on the same connection reuse it as a pin.
	for index, wantDecision := range []string{"attempt:channel_selected", "select:pinned_channel"} {
		var other struct {
			AdminInfo struct {
				RequestPolicy []struct {
					ChannelID int `json:"channel_id"`
					Decision  struct {
						Action string `json:"action"`
						Reason string `json:"reason"`
					} `json:"decision"`
				} `json:"request_policy"`
			} `json:"admin_info"`
		}
		require.NoError(t, common.UnmarshalJsonStr(logs[index].Other, &other))
		var decisions []string
		for _, event := range other.AdminInfo.RequestPolicy {
			assert.Equal(t, fixture.channel.Id, event.ChannelID)
			decisions = append(decisions, event.Decision.Action+":"+event.Decision.Reason)
		}
		assert.Contains(t, decisions, wantDecision, "request %d policy events: %v", index, decisions)
	}
	require.NoError(t, model.DB.First(token, token.Id).Error)
	require.NoError(t, model.DB.First(user, user.Id).Error)
	assert.Zero(t, token.RemainQuota)
	assert.Equal(t, 3000, token.UsedQuota)
	assert.Equal(t, 97000, user.Quota)
	assert.Equal(t, 3000, user.UsedQuota)
}

// Both transports must reach the same upstream target with the same
// credential placement and settle identically for every supported channel type.
func TestResponsesWebSocketDialsNativeResponsesChannelTypes(t *testing.T) {
	type upstreamTarget struct {
		Path, Authorization, QueryKey string
	}
	queryAuthRoute := dto.ChannelOtherSettings{AdvancedCustom: &dto.AdvancedCustomConfig{Routes: []dto.AdvancedCustomRoute{{
		IncomingPath: "/v1/responses", UpstreamPath: "/upstream/responses",
		Auth: &dto.AdvancedCustomRouteAuth{Type: dto.AdvancedCustomAuthTypeQuery, Name: "api_key", Value: "{api_key}"},
	}}}}
	bearer := func(key string) upstreamTarget {
		return upstreamTarget{Path: "/v1/responses", Authorization: "Bearer " + key}
	}
	for _, tc := range []struct {
		name          string
		channelType   int
		otherSettings dto.ChannelOtherSettings
		want          func(key string) upstreamTarget
	}{
		{name: "new api", channelType: constant.ChannelTypeNewAPI, want: bearer},
		{name: "sub2api", channelType: constant.ChannelTypeSub2API, want: bearer},
		{name: "advanced custom query auth", channelType: constant.ChannelTypeAdvancedCustom, otherSettings: queryAuthRoute, want: func(key string) upstreamTarget {
			return upstreamTarget{Path: "/upstream/responses", QueryKey: key}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const terminal = `{"type":"response.completed","response":{"id":"first","status":"completed","usage":{"input_tokens":1000,"output_tokens":10,"total_tokens":1010}}}`
			targets := make(chan upstreamTarget, 2)
			observe := func(r *http.Request) {
				targets <- upstreamTarget{Path: r.URL.Path, Authorization: r.Header.Get("Authorization"), QueryKey: r.URL.Query().Get("api_key")}
			}
			fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(ws *websocket.Conn, r *http.Request) {
				observe(r)
				if _, _, err := ws.ReadMessage(); !assert.NoError(t, err) {
					return
				}
				if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(terminal))) {
					return
				}
				_, _, _ = ws.ReadMessage()
			})
			fixture.httpUpstream = func(w http.ResponseWriter, r *http.Request) {
				observe(r)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", terminal)
			}
			fixture.channel.SetOtherSettings(tc.otherSettings)
			require.NoError(t, model.DB.Model(fixture.channel).Updates(map[string]any{"type": tc.channelType, "settings": fixture.channel.OtherSettings}).Error)

			require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"hi"}`)))
			assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
			assert.Equal(t, tc.want("upstream-first"), <-targets)

			request, err := http.NewRequest(http.MethodPost, fixture.gatewayURL+"/v1/responses", strings.NewReader(`{"model":"ws-billing","input":"hi","stream":true}`))
			require.NoError(t, err)
			request.Header.Set("Authorization", "Bearer sk-"+fixture.token.Key)
			request.Header.Set("Content-Type", "application/json")
			response, err := (&http.Client{Timeout: 3 * time.Second}).Do(request)
			require.NoError(t, err)
			body, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			assert.Equal(t, http.StatusOK, response.StatusCode)
			assert.Contains(t, string(body), terminal)
			select {
			case <-fixture.httpDone:
			case <-time.After(3 * time.Second):
				t.Fatal("HTTP request did not finish")
			}
			// The polling multi-key channel rotates to its second key for the HTTP request.
			assert.Equal(t, tc.want("upstream-second"), <-targets)
			fixture.closeAndWait(t)
			assertResponsesWSAccounting(t, fixture, []int{1000, 1000})
		})
	}
}

func TestResponsesWebSocketDisconnectSettlesDeliveredOutputOnce(t *testing.T) {
	fixture := newResponsesWSBillingTest(t, `tier("output", c * 2)`, func(ws *websocket.Conn, _ *http.Request) {
		if _, _, err := ws.ReadMessage(); !assert.NoError(t, err) {
			return
		}
		for _, event := range []string{
			`{"type":"response.created","response":{"id":"partial","status":"in_progress"}}`,
			`{"type":"response.output_text.delta","delta":"hello"}`,
		} {
			if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(event))) {
				return
			}
		}
		_, _, _ = ws.ReadMessage()
	})
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"hi","max_output_tokens":1}`)))
	assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
	delta := readResponsesWSTestEvent(t, fixture.client)
	require.Equal(t, "response.output_text.delta", delta["type"])
	assert.Equal(t, "hello", delta["delta"])
	fixture.closeAndWait(t)
	assertResponsesWSAccounting(t, fixture, []int{1})
	keys, err := common.RDB.Keys(context.Background(), "perf:ws-billing:*").Result()
	require.NoError(t, err)
	assert.Empty(t, keys, "client cancellation must not affect model health")
}

func TestResponsesWebSocketCancelErrorDoesNotFinishActiveRequest(t *testing.T) {
	complete := make(chan struct{})
	defer close(complete)
	allowCreated := make(chan struct{}, 1)
	defer close(allowCreated)
	receivedCreate := make(chan struct{}, 1)
	fixture := newResponsesWSBillingTest(t, `tier("base", p * 2)`, func(ws *websocket.Conn, _ *http.Request) {
		_, create, err := ws.ReadMessage()
		if !assert.NoError(t, err) || !assert.Contains(t, string(create), `"type":"response.create"`) {
			return
		}
		receivedCreate <- struct{}{}
		<-allowCreated
		if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"active","status":"in_progress"}}`))) {
			return
		}
		_, cancel, err := ws.ReadMessage()
		if !assert.NoError(t, err) || !assert.JSONEq(t, `{"type":"response.cancel","response_id":"wrong"}`, string(cancel)) {
			return
		}
		if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"response_not_found","message":"No such response"}}`))) {
			return
		}
		<-complete
		if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"active","status":"completed","usage":{"input_tokens":1000,"output_tokens":10,"total_tokens":1010}}}`))) {
			return
		}
		_, _, _ = ws.ReadMessage()
	})
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"hi"}`)))
	select {
	case <-receivedCreate:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream did not receive the initial request")
	}
	// Queue cancellation before the upstream accepts the response. The following
	// conflict is an acknowledgement that the client loop processed both frames.
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.cancel","response_id":"wrong"}`)))
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"before-acceptance"}`)))
	assert.Equal(t, float64(http.StatusConflict), readResponsesWSTestEvent(t, fixture.client)["status"])
	allowCreated <- struct{}{}
	assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
	cancelError := readResponsesWSTestEvent(t, fixture.client)
	assert.Equal(t, "error", cancelError["type"])
	assert.Equal(t, float64(http.StatusBadRequest), cancelError["status"])
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"overlapping","stream_id":"other","event_id":"busy"}`)))
	conflict := readResponsesWSTestEvent(t, fixture.client)
	assert.Equal(t, "error", conflict["type"])
	assert.Equal(t, float64(http.StatusConflict), conflict["status"])
	assert.Equal(t, "other", conflict["stream_id"])
	assert.Equal(t, "busy", conflict["event_id"])
	complete <- struct{}{}
	assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
	fixture.closeAndWait(t)
	assertResponsesWSAccounting(t, fixture, []int{1000})
}

func TestResponsesWebSocketInitialUpstreamRejectionRefundsReservation(t *testing.T) {
	for _, tc := range []struct {
		name, upstream, wantType, wantMessage string
		status                                int
	}{
		{name: "structured error", upstream: `{"type":"error","response_id":"rejected","status":400,"error":{"type":"invalid_request_error","code":"invalid_input","message":"Invalid input"}}`, status: http.StatusBadRequest, wantType: "invalid_request_error", wantMessage: "Invalid input"},
		// A frame without an error object is still reported as a request error.
		{name: "bare error", upstream: `{"type":"error","status":500,"message":"upstream rejected"}`, status: http.StatusInternalServerError, wantType: "invalid_request_error", wantMessage: "upstream rejected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			preConsumed := make(chan int, 1)
			tokenID := make(chan int, 1)
			// Pre-consume no longer estimates completion tokens, so an output-priced expression reserves nothing to refund.
			fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(ws *websocket.Conn, _ *http.Request) {
				if _, _, err := ws.ReadMessage(); !assert.NoError(t, err) {
					return
				}
				var token model.Token
				if !assert.NoError(t, model.DB.First(&token, <-tokenID).Error) {
					return
				}
				preConsumed <- token.RemainQuota
				if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(tc.upstream))) {
					return
				}
				_, _, _ = ws.ReadMessage()
			})
			tokenID <- fixture.token.Id
			// Refund is asynchronous. Observe committed token writes instead of waiting
			// a fixed delay or returning while its worker still uses the test database.
			updates := make(chan struct{}, 4)
			require.NoError(t, model.DB.Callback().Update().After("gorm:commit_or_rollback_transaction").Register("responses-ws-refund", func(tx *gorm.DB) {
				if tx.Error == nil && tx.Statement.Table == "tokens" {
					select {
					case updates <- struct{}{}:
					default:
					}
				}
			}))
			require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"hi","max_output_tokens":10}`)))
			rejection := readResponsesWSTestEvent(t, fixture.client)
			assert.Equal(t, "error", rejection["type"])
			assert.Equal(t, float64(tc.status), rejection["status"])
			rejectionError, _ := rejection["error"].(map[string]any)
			assert.Equal(t, tc.wantType, rejectionError["type"])
			assert.Equal(t, tc.wantMessage, rejectionError["message"])
			assert.Equal(t, 2000, <-preConsumed, "the rejected request reserved quota before contacting upstream")
			deadline := time.NewTimer(3 * time.Second)
			defer deadline.Stop()
			for {
				require.NoError(t, model.DB.First(fixture.token, fixture.token.Id).Error)
				if fixture.token.RemainQuota == 3000 {
					break
				}
				select {
				case <-updates:
				case <-deadline.C:
					t.Fatal("initial rejection did not refund the token reservation")
				}
			}
			fixture.closeAndWait(t)
			assertResponsesWSAccounting(t, fixture, nil)
		})
	}
}

// TEST_RESPONSES_SQL_DSN / TEST_RESPONSES_LOG_SQL_DSN optionally run these
// entry-point regressions against isolated real MySQL/PostgreSQL databases.
func persistedResponsesCommit(t *testing.T, entry model.Log) map[string]any {
	t.Helper()
	var detail struct {
		Admin struct {
			Commit map[string]any `json:"responses_stream_commit"`
		} `json:"admin_info"`
	}
	require.NoError(t, common.UnmarshalJsonStr(entry.Other, &detail))
	return detail.Admin.Commit
}

// The response alias cache retains its Redis client for the life of the process.
// Each HTTP subtest needs an independent client for its own temporary server.
func runResponsesAliasFixtureInChild(t *testing.T) bool {
	t.Helper()
	if os.Getenv("TEST_RESPONSES_REPLAY_CHILD") == t.Name() {
		return false
	}
	parts := strings.Split(t.Name(), "/")
	for i := range parts {
		parts[i] = "^" + regexp.QuoteMeta(parts[i]) + "$"
	}
	cmd := exec.Command(os.Args[0], "-test.run="+strings.Join(parts, "/"), "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), "TEST_RESPONSES_REPLAY_CHILD="+t.Name())
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	return true
}

func TestResponsesStreamOutcomesPreserveAccounting(t *testing.T) {
	beforeErrorLogs := constant.ErrorLogEnabled
	constant.ErrorLogEnabled = true
	t.Cleanup(func() { constant.ErrorLogEnabled = beforeErrorLogs })
	for _, transport := range []string{"websocket", "http-sse"} {
		for _, tc := range []struct {
			name, expression, terminal string
			// sseTerminal is the flat error envelope used by the Responses SSE
			// protocol; the WebSocket protocol nests the error instead.
			sseTerminal string
			delta       bool
			failed      bool
			ignored     bool
		}{
			{name: "failed-null-fixed", expression: `tier("request", fixed(0.002))`, terminal: `{"type":"response.failed","response":{"id":"first","status":"failed","usage":null,"error":{"code":"server_error","message":"sensitive upstream detail"}}}`, failed: true},
			{name: "failed-missing-fixed", expression: `tier("request", fixed(0.002))`, terminal: `{"type":"response.failed","response":{"id":"first","status":"failed"}}`, failed: true},
			{name: "failed-actual-usage", expression: `tier("input", p * 2)`, terminal: `{"type":"response.failed","response":{"id":"first","status":"failed","usage":{"input_tokens":1000,"output_tokens":10,"total_tokens":1010}}}`, failed: true},
			{name: "failed-estimated-output", expression: `tier("output", c * 2000)`, terminal: `{"type":"response.failed","response":{"id":"first","status":"failed","usage":null}}`, delta: true, failed: true},
			{name: "error-after-created", expression: `tier("request", fixed(0.002))`, terminal: `{"type":"error","status":500,"error":{"type":"server_error","code":"server_error","message":"Internal server error"}}`, sseTerminal: `{"type":"error","code":"server_error","message":"Internal server error","param":null,"sequence_number":2}`, failed: true},
			{name: "business-error-after-created", expression: `tier("request", fixed(0.002))`, terminal: `{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"Input too long"}}`, sseTerminal: `{"type":"error","code":"context_length_exceeded","message":"Input too long","param":null,"sequence_number":2}`, failed: true, ignored: true},
			{name: "completed-at-output-limit", expression: `tier("request", fixed(0.002))`, terminal: `{"type":"response.incomplete","response":{"id":"first","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":1000,"output_tokens":1,"total_tokens":1001}}}`},
			{name: "completed-zero-fixed", expression: `tier("request", fixed(0.002))`, terminal: `{"type":"response.completed","response":{"id":"first","status":"completed","usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0}}}`},
		} {
			t.Run(transport+"/"+tc.name, func(t *testing.T) {
				if transport == "http-sse" && runResponsesAliasFixtureInChild(t) {
					return
				}
				events := []string{`{"type":"response.created","response":{"id":"first","status":"in_progress"}}`}
				if tc.delta {
					events = append(events, `{"type":"response.output_text.delta","delta":"hello"}`)
				}
				terminal := tc.terminal
				if transport == "http-sse" && tc.sseTerminal != "" {
					terminal = tc.sseTerminal
				}
				events = append(events, terminal)
				fixture := newResponsesWSBillingTest(t, tc.expression, func(ws *websocket.Conn, _ *http.Request) {
					for turn := 0; ; turn++ {
						_, request, err := ws.ReadMessage()
						if err != nil {
							return
						}
						var body map[string]any
						if !assert.NoError(t, common.Unmarshal(request, &body)) {
							return
						}
						assert.Equal(t, "planner", body["stream_id"])
						assert.Equal(t, "gpt-4o", body["model"])
						output := events
						if transport == "http-sse" || turn > 0 {
							output = []string{`{"type":"response.completed","stream_id":"planner","response":{"id":"second","status":"completed","usage":{"input_tokens":1000,"output_tokens":1,"total_tokens":1001}}}`}
						}
						for _, event := range output {
							if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(event))) {
								return
							}
						}
					}
				}, events...)
				setting.ModelRequestRateLimitEnabled = true
				setting.ModelRequestRateLimitDurationMinutes = 1
				setting.ModelRequestRateLimitSuccessCount = 1
				setting.ModelRequestRateLimitCount = 0
				uncharged := transport == "http-sse" && tc.failed
				if transport == "http-sse" {
					request, err := http.NewRequest(http.MethodPost, fixture.gatewayURL+"/v1/responses", strings.NewReader(`{"model":"ws-billing","input":"hi","stream":true,"max_output_tokens":1}`))
					require.NoError(t, err)
					request.Header.Set("Authorization", "Bearer sk-"+fixture.token.Key)
					request.Header.Set("Content-Type", "application/json")
					response, err := (&http.Client{Timeout: 3 * time.Second}).Do(request)
					require.NoError(t, err)
					body, err := io.ReadAll(response.Body)
					require.NoError(t, err)
					require.NoError(t, response.Body.Close())
					if tc.failed && tc.delta {
						assert.Equal(t, http.StatusOK, response.StatusCode)
						assert.Equal(t, 1, strings.Count(string(body), `"delta":"hello"`))
						assert.Equal(t, 1, strings.Count(string(body), "event: response.failed"))
						assert.NotContains(t, string(body), "event: response.completed")
					} else if uncharged {
						status, code := http.StatusBadGateway, "server_error"
						if tc.ignored {
							status, code = http.StatusBadRequest, "context_length_exceeded"
						}
						assert.Equal(t, status, response.StatusCode)
						assert.Contains(t, response.Header.Get("Content-Type"), "application/json")
						var failure struct{ Error types.OpenAIError }
						require.NoError(t, common.Unmarshal(body, &failure))
						assert.Equal(t, code, failure.Error.Code)
						assert.NotContains(t, string(body), "response.created")
						assert.NotContains(t, string(body), "hello")
					} else {
						assert.Equal(t, http.StatusOK, response.StatusCode)
						assert.Contains(t, string(body), terminal)
					}
				} else {
					require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"planner","model":"ws-billing","input":"hi","max_output_tokens":1}`)))
					for _, expected := range events {
						actual, err := common.Marshal(readResponsesWSTestEvent(t, fixture.client))
						require.NoError(t, err)
						assert.JSONEq(t, expected, string(actual), "upstream frames must be delivered once and unchanged")
					}
				}
				var failures []model.Log
				require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeError).Find(&failures).Error)
				if tc.failed {
					require.Len(t, failures, 1)
					assert.Equal(t, fixture.channel.Id, failures[0].ChannelId)
					if transport == "http-sse" {
						commit := persistedResponsesCommit(t, failures[0])
						if tc.delta {
							require.NotNil(t, commit)
							assert.Equal(t, "response.output_text.delta", commit["event_type"])
							assert.Equal(t, true, commit["has_output_text"])
						} else {
							assert.Nil(t, commit, "a pre-text failure never published channel-specific output")
						}
					}
				} else {
					assert.Empty(t, failures)
				}
				quotas := []int{1000}
				if uncharged {
					quotas = nil
				}
				if tc.failed {
					// The first terminal must complete settlement and middleware before
					// admitting this immediately following request.
					require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","stream_id":"planner","model":"ws-billing","input":"next","max_output_tokens":1}`)))
					assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
					quotas = append(quotas, 1000)
				}
				require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","event_id":"limited","stream_id":"planner","model":"ws-billing","input":"limited"}`)))
				limited := readResponsesWSTestEvent(t, fixture.client)
				assert.Equal(t, float64(http.StatusTooManyRequests), limited["status"])
				assert.Equal(t, "planner", limited["stream_id"])
				assert.Equal(t, "limited", limited["event_id"])
				fixture.closeAndWait(t)
				assertResponsesWSAccounting(t, fixture, quotas)
				var logs []model.Log
				require.NoError(t, model.LOG_DB.Where("token_id = ? AND type = ?", fixture.token.Id, model.LogTypeConsume).Order("id").Find(&logs).Error)
				require.Len(t, logs, len(quotas))
				var other map[string]any
				require.NoError(t, common.UnmarshalJsonStr(logs[0].Other, &other))
				stream := other["stream_status"].(map[string]any)
				if tc.failed && !uncharged {
					assert.Equal(t, "error", stream["status"])
					assert.Equal(t, "failed", stream["response_status"])
				} else {
					assert.Equal(t, "ok", stream["status"])
					if tc.name == "completed-at-output-limit" {
						assert.Equal(t, "incomplete", stream["response_status"])
					} else {
						assert.Equal(t, "completed", stream["response_status"])
					}
				}
				assert.NotContains(t, logs[0].Other, "sensitive upstream detail")
				expectedRequests := int64(len(quotas))
				if uncharged {
					expectedRequests++
				}
				if tc.ignored {
					expectedRequests--
				}
				requests, successes := waitPerfCounters(t, expectedRequests)
				assert.Equal(t, expectedRequests, requests)
				assert.Equal(t, int64(1), successes)
			})
		}
	}
}

func TestResponsesHTTPHealthCountsFinalResult(t *testing.T) {
	const emptySummary = `data: {"type":"response.reasoning_summary_part.added","sequence_number":2,"item_id":"discarded_summary","output_index":0,"summary_index":0,"part":{"type":"summary_text","text":""}}` + "\n\n"
	const searchBeforeFailure = `data: {"type":"response.output_item.added","item":{"id":"discarded_search","type":"web_search_call","status":"in_progress"},"output_index":0}

data: {"type":"response.failed","response":{"id":"discarded","status":"failed","usage":{"input_tokens":90,"output_tokens":9,"total_tokens":99},"error":{"type":"server_error","code":"server_error","message":"discarded failure"}}}

`
	previousErrorLog := constant.ErrorLogEnabled
	constant.ErrorLogEnabled = true
	t.Cleanup(func() { constant.ErrorLogEnabled = previousErrorLog })
	readFailure := "data: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"upstream_stream_read_error\",\"type\":\"invalid_request_error\",\"message\":\"Upstream response stream was interrupted\"}}}\n\n"
	for _, tc := range []struct {
		name, code            string
		firstEvent            string
		truncate, failAll     bool
		firstStatus, attempts int
		success               bool
		ignored               bool
		stream, ack           bool
		advanced, cancel      bool
		search                bool
		backupPrefix          string
	}{
		{name: "CPA queue timeout after ack", advanced: true, code: "bps_queue_timeout", firstStatus: 503, attempts: 2, success: true, stream: true, ack: true},
		{name: "CPA SSE overload after ack", advanced: true, code: "overloaded_error", firstStatus: 502, attempts: 2, success: true, stream: true, ack: true},
		{name: "CPA numbered keepalive before stream failure", advanced: true, firstEvent: emptySummary + "data: {\"type\":\"keepalive\",\"sequence_number\":1}\n\n" + readFailure, firstStatus: 502, attempts: 2, success: true, stream: true, ack: true},
		{name: "CPA empty reasoning summary before failure", advanced: true, firstEvent: emptySummary + readFailure, firstStatus: 502, attempts: 2, success: true, stream: true, ack: true},
		{name: "CPA search and usage before first text", advanced: true, search: true, firstEvent: searchBeforeFailure, firstStatus: 502, attempts: 2, success: true, stream: true, ack: true},
		{name: "first text before terminal and matching fallback", advanced: true, backupPrefix: "visible prefix", firstEvent: readFailure, firstStatus: 502, attempts: 2, success: true, stream: true, ack: true},
		{name: "matching fallback preserves unacknowledged response ID", advanced: true, backupPrefix: "visible prefix", firstEvent: readFailure, firstStatus: 502, attempts: 2, success: true, stream: true},
		{name: "diverging fallback without early ack", advanced: true, backupPrefix: "conflicting answer", firstEvent: readFailure, firstStatus: 502, attempts: 2, stream: true},
		{name: "first text before terminal and diverging fallback", advanced: true, backupPrefix: "conflicting answer", firstEvent: readFailure, firstStatus: 502, attempts: 2, stream: true, ack: true},
		{name: "unique channel with interrupted stream", firstEvent: readFailure, firstStatus: 502, attempts: 1, stream: true, ack: true},
		{name: "CPA upstream unauthorized", advanced: true, code: "invalid_api_key", firstStatus: 401, attempts: 2, success: true},
		{name: "CPA client cancellation after ack", advanced: true, cancel: true, stream: true, ack: true, attempts: 1},
		{name: "business rejection", code: "context_length_exceeded", firstStatus: 400, attempts: 1, ignored: true},
		{name: "credentials rejected as 400", code: "invalid_api_key", firstStatus: 400, attempts: 1},
		{name: "retry succeeds", code: "server_error", firstStatus: 500, attempts: 2, success: true},
		{name: "SSE EOF fallback", firstStatus: 502, attempts: 2, success: true, stream: true},
		{name: "SSE upstream read error fallback", firstEvent: readFailure, firstStatus: 502, attempts: 2, success: true, stream: true},
		{name: "SSE upstream read error fallback after ack", firstEvent: readFailure, firstStatus: 502, attempts: 2, success: true, stream: true, ack: true},
		{name: "SSE truncated HTTP body fallback", truncate: true, firstStatus: 502, attempts: 2, success: true, stream: true},
		{name: "SSE truncated HTTP body fallback after ack", truncate: true, firstStatus: 502, attempts: 2, success: true, stream: true, ack: true},
		{name: "SSE read error retry exhausted", firstEvent: readFailure, failAll: true, firstStatus: 502, attempts: 2, stream: true},
		{name: "SSE read error retry exhausted after ack", firstEvent: readFailure, failAll: true, firstStatus: 502, attempts: 2, stream: true, ack: true},
		{name: "SSE tool protocol fallback after ack", code: "tool_protocol_error", firstStatus: 502, attempts: 2, success: true, stream: true, ack: true},
		{name: "SSE permanent signature", code: "thinking_signature_invalid", firstStatus: 400, attempts: 1, stream: true, ignored: true},
		{name: "SSE rate limit fallback", code: "rate_limit_exceeded", firstStatus: 429, attempts: 2, success: true, stream: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if runResponsesAliasFixtureInChild(t) {
				return
			}
			fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(*websocket.Conn, *http.Request) {})
			oldRetries := common.RetryTimes
			common.RetryTimes = 1
			t.Cleanup(func() { common.RetryTimes = oldRetries })
			if tc.ack {
				require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
					"general_setting.responses_early_ack_enabled":  "true",
					"general_setting.responses_early_ack_delay_ms": "1",
				}))
			}
			release := make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			defer unblock()
			allowTerminal := make(chan struct{})
			textItem := func(id string) string {
				return fmt.Sprintf("data: "+`{"type":"response.output_item.added","output_index":0,"item":{"id":"%s","type":"message","role":"assistant","content":[]}}`+"\n\n", id) +
					fmt.Sprintf("data: "+`{"type":"response.content_part.added","output_index":0,"item_id":"%s","content_index":0,"part":{"type":"output_text","text":"","annotations":[]}}`+"\n\n", id)
			}
			textDelta := func(itemID, delta string) string {
				return fmt.Sprintf("data: "+`{"type":"response.output_text.delta","item_id":"%s","output_index":0,"content_index":0,"delta":"%s"}`+"\n\n", itemID, delta)
			}
			var attempts atomic.Int64
			firstStarted := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempt := attempts.Add(1)
				if attempt == 1 {
					close(firstStarted)
				}
				if tc.advanced || tc.attempts == 2 {
					assert.Equal(t, attempt == 1, r.Header.Get("Authorization") == "Bearer test-primary", "each distinct channel must be attempted only once")
				}
				if tc.ack && attempt == 1 {
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
				}
				if tc.stream && !(attempt == 1 && tc.code == "bps_queue_timeout") {
					w.Header().Set("Content-Type", "text/event-stream")
					if attempt == 1 || tc.failAll {
						if tc.truncate {
							// Close a real HTTP response before its declared length.
							// The relay transport must observe an unexpected EOF.
							w.Header().Set("Content-Length", "65536")
						}
						_, _ = io.WriteString(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"discarded\",\"output\":[]}}\n\n")
						if tc.backupPrefix != "" {
							_, _ = io.WriteString(w, textItem("msg_A")+textDelta("msg_A", "visible prefix"))
							w.(http.Flusher).Flush()
							select {
							case <-allowTerminal:
							case <-r.Context().Done():
								return
							}
						}
						if tc.firstEvent != "" {
							_, _ = io.WriteString(w, tc.firstEvent)
						} else if tc.code != "" {
							_, _ = fmt.Fprintf(w, "data: {\"type\":\"error\",\"code\":\"%s\",\"message\":\"test rejection\"}\n\n", tc.code)
						}
						return
					}
					_, _ = io.WriteString(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"winner\",\"output\":[]}}\n\n")
					if tc.backupPrefix != "" {
						_, _ = io.WriteString(w, textItem("msg_B")+textDelta("msg_B", tc.backupPrefix))
						_, _ = io.WriteString(w, textDelta("msg_B", "unique suffix"))
					}
					_, _ = io.WriteString(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"winner\",\"status\":\"completed\",\"usage\":{\"input_tokens\":1000,\"output_tokens\":1,\"total_tokens\":1001}}}\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if attempt == 1 {
					w.WriteHeader(tc.firstStatus)
					_, _ = fmt.Fprintf(w, `{"error":{"type":"%s","code":"%s","message":"test rejection"}}`, tc.code, tc.code)
					return
				}
				_, _ = fmt.Fprint(w, `{"id":"completed","status":"completed","usage":{"input_tokens":1000,"output_tokens":1,"total_tokens":1001}}`)
			}))
			t.Cleanup(upstream.Close)
			require.NoError(t, model.DB.Model(&model.Channel{}).Where("name = ?", "responses-ws-upstream").Update("base_url", upstream.URL).Error)
			firstChannelID := fixture.channel.Id
			if tc.advanced || tc.attempts == 2 {
				primary := &model.Channel{Name: "responses-primary", Key: "test-primary", Status: common.ChannelStatusEnabled, Type: constant.ChannelTypeOpenAI, Group: "default", Models: "ws-billing", BaseURL: &upstream.URL, Priority: common.GetPointer(int64(5))}
				if tc.advanced {
					primary.Type = constant.ChannelTypeAdvancedCustom
					primary.SetOtherSettings(dto.ChannelOtherSettings{AdvancedCustom: &dto.AdvancedCustomConfig{Routes: []dto.AdvancedCustomRoute{{IncomingPath: "/v1/responses", UpstreamPath: "/v1/responses"}}}})
				}
				require.NoError(t, primary.Insert())
				firstChannelID = primary.Id
				t.Cleanup(func() {
					require.NoError(t, model.DB.Where("channel_id = ?", primary.Id).Delete(&model.Ability{}).Error)
					require.NoError(t, model.DB.Delete(primary).Error)
				})
			}
			requestJSON := fmt.Sprintf(`{"model":"ws-billing","input":"hello","stream":%t}`, tc.stream)
			if tc.search {
				requestJSON = `{"model":"ws-billing","input":"hello","stream":true,"tools":[{"type":"web_search"}]}`
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			request, err := http.NewRequestWithContext(ctx, http.MethodPost, fixture.gatewayURL+"/v1/responses", strings.NewReader(requestJSON))
			require.NoError(t, err)
			request.Header.Set("Authorization", "Bearer sk-"+fixture.token.Key)
			request.Header.Set("Content-Type", "application/json")
			requestStarted := time.Now()
			response, err := (&http.Client{Timeout: 5 * time.Second}).Do(request)
			require.NoError(t, err)
			reader := bufio.NewReader(response.Body)
			var firstFrame strings.Builder
			if tc.ack {
				require.Equal(t, "response.created", response.Header.Get("X-Newapi-Early-Ack"))
				// The first upstream attempt is still blocked on release. A full
				// acknowledgment here demonstrates real delivery before its answer.
				for {
					line, errRead := reader.ReadString('\n')
					require.NoError(t, errRead)
					firstFrame.WriteString(line)
					if strings.TrimSpace(line) == "" {
						break
					}
				}
				require.Contains(t, firstFrame.String(), "event: response.created")
				t.Logf("client received response.created in %s", time.Since(requestStarted))
			}
			if tc.cancel {
				select {
				case <-firstStarted:
				case <-time.After(3 * time.Second):
					t.Fatal("upstream did not receive the request")
				}
				cancel()
				require.NoError(t, response.Body.Close())
				select {
				case <-fixture.httpDone:
				case <-time.After(3 * time.Second):
					t.Fatal("cancelled relay did not stop")
				}
				assert.Equal(t, int64(1), attempts.Load())
				var failureLogs []model.Log
				require.NoError(t, model.LOG_DB.Where("token_id = ? AND type = ?", fixture.token.Id, model.LogTypeError).Find(&failureLogs).Error)
				require.Len(t, failureLogs, 1)
				assert.Contains(t, failureLogs[0].Other, "client_cancelled")
				return
			}
			unblock()
			if tc.backupPrefix != "" {
				// The upstream holds its terminal until a real answer delta has
				// reached this client. An early ack alone cannot pass this test.
				for {
					line, errRead := reader.ReadString('\n')
					require.NoError(t, errRead)
					firstFrame.WriteString(line)
					if strings.HasPrefix(line, "data: ") && strings.Contains(line, `"visible prefix"`) {
						break
					}
				}
				t.Logf("client received first answer text in %s", time.Since(requestStarted))
				close(allowTerminal)
			}
			remaining, err := io.ReadAll(reader)
			body := firstFrame.String() + string(remaining)
			require.NoError(t, err)
			require.NoError(t, response.Body.Close())
			select {
			case <-fixture.httpDone:
			case <-time.After(3 * time.Second):
				t.Fatal("HTTP request did not finish")
			}
			fixture.closeAndWait(t)
			var failureLogs []model.Log
			require.NoError(t, model.LOG_DB.Where("token_id = ? AND type = ?", fixture.token.Id, model.LogTypeError).Find(&failureLogs).Error)
			var outcome model.Log
			finalAction := "stop"
			if tc.success {
				assert.Empty(t, failureLogs, "a recovered attempt is visible only in the final request's attempt history")
				assertResponsesWSAccounting(t, fixture, []int{1000})
				require.NoError(t, model.LOG_DB.Where("token_id = ? AND type = ?", fixture.token.Id, model.LogTypeConsume).First(&outcome).Error)
				if tc.search {
					assert.Equal(t, 1000, outcome.PromptTokens)
					assert.Equal(t, 1, outcome.CompletionTokens)
					assert.NotContains(t, body, "response.web_search_call")
					assert.NotContains(t, body, "response.reasoning_summary_text.delta")
					assert.NotContains(t, body, "response.output_text.delta")
				}
				finalAction = "success"
			} else {
				require.Len(t, failureLogs, 1)
				outcome = failureLogs[0]
				// HTTP final failures refund asynchronously. Wait for both
				// durable balances before closing this isolated database.
				require.Eventually(t, func() bool {
					var token model.Token
					var user model.User
					if model.DB.First(&token, fixture.token.Id).Error != nil || model.DB.First(&user, fixture.user.Id).Error != nil {
						return false
					}
					return token.RemainQuota == 3000 && token.UsedQuota == 0 && user.Quota == 100000 && user.UsedQuota == 0
				}, 3*time.Second, 10*time.Millisecond, "failed request must refund token and wallet exactly once")
				assertResponsesWSAccounting(t, fixture, nil)
			}
			var detail struct {
				Admin struct {
					Channels          []string              `json:"use_channel"`
					Policy            []service.PolicyEvent `json:"request_policy"`
					FinalRequestError bool                  `json:"final_request_error"`
				} `json:"admin_info"`
			}
			require.NoError(t, common.UnmarshalJsonStr(outcome.Other, &detail))
			assert.Equal(t, !tc.success, detail.Admin.FinalRequestError)
			expectedChannels := []string{fmt.Sprint(firstChannelID)}
			if tc.attempts == 2 {
				expectedChannels = append(expectedChannels, fmt.Sprint(fixture.channel.Id))
			}
			require.Equal(t, expectedChannels, detail.Admin.Channels)
			assert.Equal(t, fmt.Sprint(outcome.ChannelId), detail.Admin.Channels[tc.attempts-1])
			require.NotEmpty(t, detail.Admin.Policy)
			assert.Equal(t, finalAction, detail.Admin.Policy[len(detail.Admin.Policy)-1].Decision.Action)
			if tc.stream && tc.success {
				commit := persistedResponsesCommit(t, outcome)
				require.NotNil(t, commit)
				if tc.backupPrefix == "" {
					assert.Equal(t, "response.completed", commit["event_type"])
					assert.Equal(t, false, commit["has_output_text"])
				}
				assert.Equal(t, "event_forwarded", commit["reason"])
				if tc.backupPrefix != "" && !tc.ack {
					assert.Contains(t, body, `"id":"discarded"`)
					resolved, errResolve := service.ResolveEarlyResponseAlias(fixture.user.Id, fixture.channel.Id, "discarded")
					require.NoError(t, errResolve)
					assert.Equal(t, "winner", resolved, "the original public ID must continue on the winning channel")
				} else {
					assert.NotContains(t, body, "discarded")
				}
				assert.NotContains(t, body, "response.failed")
				assert.Equal(t, 1, strings.Count(body, "event: response.completed"))
				assert.Equal(t, 1, strings.Count(body, "event: response.created"))
			}
			if tc.backupPrefix != "" {
				assert.Equal(t, 1, strings.Count(body, `"delta":"visible prefix"`))
				assert.NotContains(t, body, "msg_B")
				assert.NotContains(t, body, `"conflicting answer"`)
				if tc.success {
					assert.Contains(t, body, `"delta":"unique suffix"`)
				} else {
					assert.NotContains(t, body, "unique suffix")
					assert.NotContains(t, body, "event: response.completed")
				}
			}
			assert.Equal(t, int64(tc.attempts), attempts.Load())
			if !tc.success {
				if tc.ack || tc.backupPrefix != "" {
					assert.Equal(t, http.StatusOK, response.StatusCode)
					assert.Equal(t, 1, strings.Count(body, "event: response.failed"))
				} else {
					assert.Equal(t, tc.firstStatus, response.StatusCode)
				}
				if tc.failAll {
					assert.Contains(t, body, "upstream_stream_read_error")
					assert.Contains(t, body, "Upstream response stream was interrupted")
					assert.NotContains(t, body, "response.completed")
					assert.NotContains(t, body, "[DONE]")
				}
			} else {
				assert.Equal(t, http.StatusOK, response.StatusCode)
			}
			if tc.ignored {
				keys, err := common.RDB.Keys(context.Background(), "perf:ws-billing:*").Result()
				require.NoError(t, err)
				assert.Empty(t, keys)
				return
			}
			requests, successes := waitPerfCounters(t, 1)
			assert.Equal(t, int64(1), requests)
			if tc.success {
				assert.Equal(t, int64(1), successes)
			} else {
				assert.Zero(t, successes)
			}
		})
	}
}

func TestResponsesWebSocketLocalErrorsKeepStreamIdentity(t *testing.T) {
	fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(*websocket.Conn, *http.Request) {
		t.Error("local rejection reached upstream")
	})
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","event_id":"invalid","stream_id":"planner","model":"ws-billing","max_output_tokens":18446744073709551615}`)))
	invalid := readResponsesWSTestEvent(t, fixture.client)
	assert.Equal(t, float64(http.StatusBadRequest), invalid["status"])
	assert.Equal(t, "planner", invalid["stream_id"])
	assert.Equal(t, "invalid", invalid["event_id"])
	fixture.token.Status = common.TokenStatusDisabled
	require.NoError(t, fixture.token.SelectUpdate())
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","event_id":"revoked","stream_id":"planner","model":"ws-billing","input":"hi"}`)))
	revoked := readResponsesWSTestEvent(t, fixture.client)
	assert.Equal(t, float64(http.StatusUnauthorized), revoked["status"])
	assert.Equal(t, "planner", revoked["stream_id"])
	assert.Equal(t, "revoked", revoked["event_id"])
	fixture.closeAndWait(t)
	assertResponsesWSAccounting(t, fixture, nil)
}

func TestResponsesWebSocketAmbiguousControlErrorClosesAndSettlesOnce(t *testing.T) {
	const terminal = `{"type":"error","status":500,"error":{"type":"server_error","code":"server_error","message":"Internal server error"}}`
	fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(ws *websocket.Conn, _ *http.Request) {
		if _, _, err := ws.ReadMessage(); !assert.NoError(t, err) {
			return
		}
		if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"active","status":"in_progress"}}`))) {
			return
		}
		_, cancel, err := ws.ReadMessage()
		if !assert.NoError(t, err) {
			return
		}
		assert.Contains(t, string(cancel), `"type":"response.cancel"`)
		if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(terminal))) {
			return
		}
		_, _, _ = ws.ReadMessage()
	})
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"hi"}`)))
	assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.cancel","response_id":"active"}`)))
	body, err := common.Marshal(readResponsesWSTestEvent(t, fixture.client))
	require.NoError(t, err)
	assert.JSONEq(t, terminal, string(body))
	_, _, err = fixture.client.ReadMessage()
	require.Error(t, err, "an unattributed error must close the connection instead of remaining busy")
	var timeout net.Error
	assert.False(t, errors.As(err, &timeout) && timeout.Timeout(), "the server must close before the read deadline")
	fixture.closeAndWait(t)
	assertResponsesWSAccounting(t, fixture, []int{1000})
}

// A control event queued while another is still outstanding is rejected
// locally instead of reaching upstream twice.
func TestResponsesWebSocketRejectsSecondControlWhileOnePending(t *testing.T) {
	receivedCancel := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)
	fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(ws *websocket.Conn, _ *http.Request) {
		if _, _, err := ws.ReadMessage(); !assert.NoError(t, err) {
			return
		}
		if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"active","status":"in_progress"}}`))) {
			return
		}
		_, cancel, err := ws.ReadMessage()
		if !assert.NoError(t, err) || !assert.Contains(t, string(cancel), `"event_id":"first-cancel"`) {
			return
		}
		receivedCancel <- struct{}{}
		<-release
		if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"id":"active","status":"completed","usage":{"input_tokens":1000,"output_tokens":10,"total_tokens":1010}}}`))) {
			return
		}
		_, _, _ = ws.ReadMessage()
	})
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"hi"}`)))
	assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.cancel","event_id":"first-cancel","response_id":"active"}`)))
	select {
	case <-receivedCancel:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream did not receive the first cancel")
	}
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.cancel","event_id":"second-cancel","response_id":"active"}`)))
	rejected := readResponsesWSTestEvent(t, fixture.client)
	assert.Equal(t, "error", rejected["type"])
	assert.Equal(t, float64(http.StatusBadRequest), rejected["status"])
	assert.Equal(t, "second-cancel", rejected["event_id"])
	rejectedError, _ := rejected["error"].(map[string]any)
	assert.Contains(t, rejectedError["message"], "already pending")
	release <- struct{}{}
	assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
	fixture.closeAndWait(t)
	assertResponsesWSAccounting(t, fixture, []int{1000})
}

// A control error resolves the outstanding control, so a corrected cancel is
// forwarded instead of being rejected as still pending.
func TestResponsesWebSocketAcceptsCancelAfterControlError(t *testing.T) {
	fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(ws *websocket.Conn, _ *http.Request) {
		if _, _, err := ws.ReadMessage(); !assert.NoError(t, err) {
			return
		}
		if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.created","response":{"id":"active","status":"in_progress"}}`))) {
			return
		}
		_, cancel, err := ws.ReadMessage()
		if !assert.NoError(t, err) || !assert.JSONEq(t, `{"type":"response.cancel","response_id":"wrong"}`, string(cancel)) {
			return
		}
		if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","status":400,"error":{"type":"invalid_request_error","code":"response_not_found","message":"No such response"}}`))) {
			return
		}
		_, cancel, err = ws.ReadMessage()
		if !assert.NoError(t, err) || !assert.JSONEq(t, `{"type":"response.cancel","response_id":"active"}`, string(cancel)) {
			return
		}
		if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.cancelled","response":{"id":"active","status":"cancelled","usage":{"input_tokens":1000,"output_tokens":0,"total_tokens":1000}}}`))) {
			return
		}
		_, _, _ = ws.ReadMessage()
	})
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"hi"}`)))
	assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.cancel","response_id":"wrong"}`)))
	cancelError := readResponsesWSTestEvent(t, fixture.client)
	assert.Equal(t, "error", cancelError["type"])
	assert.Equal(t, float64(http.StatusBadRequest), cancelError["status"])
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.cancel","response_id":"active"}`)))
	assert.Equal(t, "response.cancelled", readResponsesWSTestEvent(t, fixture.client)["type"])
	fixture.closeAndWait(t)
	assertResponsesWSAccounting(t, fixture, []int{1000})
}

// A late error that names the previous response must not end the request
// that follows it on the same connection, whether that response completed or
// failed.
func TestResponsesWebSocketIgnoresLateErrorForPreviousResponse(t *testing.T) {
	for _, tc := range []struct {
		name, firstTerminal, firstTerminalType string
	}{
		{name: "after completed", firstTerminalType: "response.completed", firstTerminal: `{"type":"response.completed","response":{"id":"first","status":"completed","usage":{"input_tokens":1000,"output_tokens":10,"total_tokens":1010}}}`},
		{name: "after error", firstTerminalType: "error", firstTerminal: `{"type":"error","response_id":"first","status":500,"error":{"type":"server_error","code":"server_error","message":"Internal server error"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(ws *websocket.Conn, _ *http.Request) {
				for _, turn := range [][]string{
					{`{"type":"response.created","response":{"id":"first","status":"in_progress"}}`, tc.firstTerminal},
					{
						`{"type":"error","response_id":"first","status":500,"error":{"type":"server_error","code":"server_error","message":"late failure"}}`,
						`{"type":"response.created","response":{"id":"second","status":"in_progress"}}`,
						`{"type":"response.completed","response":{"id":"second","status":"completed","usage":{"input_tokens":1000,"output_tokens":10,"total_tokens":1010}}}`,
					},
				} {
					if _, _, err := ws.ReadMessage(); !assert.NoError(t, err) {
						return
					}
					for _, event := range turn {
						if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(event))) {
							return
						}
					}
				}
				_, _, _ = ws.ReadMessage()
			})
			require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"first"}`)))
			assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
			assert.Equal(t, tc.firstTerminalType, readResponsesWSTestEvent(t, fixture.client)["type"])
			require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"second"}`)))
			created := readResponsesWSTestEvent(t, fixture.client)
			require.Equal(t, "response.created", created["type"], "the late error must not reach the client or end the request: %v", created)
			assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
			fixture.closeAndWait(t)
			assertResponsesWSAccounting(t, fixture, []int{1000, 1000})
		})
	}
}

// An error that names a different response than the active one is relayed to
// the client and leaves the active generation running.
func TestResponsesWebSocketForwardsErrorForOtherResponseWithoutEndingRequest(t *testing.T) {
	const strayError = `{"type":"error","response_id":"other","status":500,"error":{"type":"server_error","code":"server_error","message":"unrelated failure"}}`
	fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(ws *websocket.Conn, _ *http.Request) {
		if _, _, err := ws.ReadMessage(); !assert.NoError(t, err) {
			return
		}
		for _, event := range []string{
			`{"type":"response.created","response":{"id":"active","status":"in_progress"}}`,
			strayError,
			`{"type":"response.completed","response":{"id":"active","status":"completed","usage":{"input_tokens":1000,"output_tokens":10,"total_tokens":1010}}}`,
		} {
			if !assert.NoError(t, ws.WriteMessage(websocket.TextMessage, []byte(event))) {
				return
			}
		}
		_, _, _ = ws.ReadMessage()
	})
	require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"hi"}`)))
	assert.Equal(t, "response.created", readResponsesWSTestEvent(t, fixture.client)["type"])
	stray, err := common.Marshal(readResponsesWSTestEvent(t, fixture.client))
	require.NoError(t, err)
	assert.JSONEq(t, strayError, string(stray))
	assert.Equal(t, "response.completed", readResponsesWSTestEvent(t, fixture.client)["type"])
	fixture.closeAndWait(t)
	assertResponsesWSAccounting(t, fixture, []int{1000})
	var logs []model.Log
	require.NoError(t, model.LOG_DB.Where("type = ?", model.LogTypeConsume).Find(&logs).Error)
	require.Len(t, logs, 1)
	var other map[string]any
	require.NoError(t, common.UnmarshalJsonStr(logs[0].Other, &other))
	stream, _ := other["stream_status"].(map[string]any)
	assert.Equal(t, "ok", stream["status"])
	assert.Equal(t, "completed", stream["response_status"])
}

// Requests rejected before a RelayInfo exists reach the model health sampler
// with the HTTP classification: routing failures count against the model,
// business rejections such as a token model limit do not.
func TestResponsesWebSocketPreRoutingRejectionsFollowHealthClassification(t *testing.T) {
	require.NoError(t, i18n.Init())
	for _, tc := range []struct {
		name    string
		reject  func(*testing.T, *responsesWSBillingTest)
		status  int
		sampled bool
	}{
		{name: "no eligible channel", status: http.StatusServiceUnavailable, sampled: true, reject: func(t *testing.T, fixture *responsesWSBillingTest) {
			require.NoError(t, model.DB.Model(&model.Ability{}).Where("channel_id = ?", fixture.channel.Id).Update("enabled", false).Error)
		}},
		{name: "token model limit", status: http.StatusForbidden, reject: func(t *testing.T, fixture *responsesWSBillingTest) {
			// Update through the model so the cached token is invalidated.
			fixture.token.ModelLimitsEnabled = true
			fixture.token.ModelLimits = "other-model"
			require.NoError(t, fixture.token.Update())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(*websocket.Conn, *http.Request) {
				t.Error("rejected request reached upstream")
			})
			tc.reject(t, fixture)
			require.NoError(t, fixture.client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"ws-billing","input":"hi"}`)))
			rejected := readResponsesWSTestEvent(t, fixture.client)
			assert.Equal(t, "error", rejected["type"])
			assert.Equal(t, float64(tc.status), rejected["status"])
			fixture.closeAndWait(t)
			assertResponsesWSAccounting(t, fixture, nil)
			if !tc.sampled {
				keys, err := common.RDB.Keys(context.Background(), "perf:ws-billing:*").Result()
				require.NoError(t, err)
				assert.Empty(t, keys, "a business rejection must not affect model health")
				return
			}
			requests, successes := waitPerfCounters(t, 1)
			assert.Equal(t, int64(1), requests)
			assert.Zero(t, successes)
		})
	}
}

type responsesFlushTestWriter struct {
	*httptest.ResponseRecorder
	target, action, current string
	writes, flushes         int
	cancel                  context.CancelFunc
	created                 chan struct{}
	createdOnce             sync.Once
}

func (w *responsesFlushTestWriter) Write(p []byte) (int, error) {
	line, _, _ := strings.Cut(string(p), "\n")
	w.current = strings.TrimPrefix(line, "event: ")
	if w.current == w.target {
		w.writes++
		switch w.action {
		case "short":
			return w.ResponseRecorder.Write(p[:len(p)-1])
		case "write error":
			return 0, io.ErrClosedPipe
		}
	}
	return w.ResponseRecorder.Write(p)
}

func (w *responsesFlushTestWriter) Flush() {
	if w.current == w.target {
		w.flushes++
	}
	w.ResponseRecorder.Flush()
}

func (w *responsesFlushTestWriter) FlushError() error {
	if w.current == w.target {
		w.flushes++
		if w.action == "flush error" {
			return io.ErrClosedPipe
		}
	}
	w.ResponseRecorder.Flush()
	if w.created != nil && w.current == "response.created" {
		w.createdOnce.Do(func() { close(w.created) })
	}
	if w.current == w.target && w.action == "cancel" {
		w.cancel()
	}
	return nil
}

// This wrapper exposes the legacy void Flush method even when its transport
// also implements FlushError.
type responsesVoidFlushTestWriter struct {
	http.ResponseWriter
	http.Flusher
}

func TestResponsesDownstreamUnconfirmedFlush(t *testing.T) {
	for _, tc := range []struct {
		name, action, issue string
		voidOnly, event     bool
		wantFlushes         int
	}{
		{name: "short ping", action: "short", issue: "short_write", wantFlushes: 1},
		{name: "ping flush fails", action: "flush error", issue: "flush_error", wantFlushes: 1},
		{name: "ping write fails", action: "write error", issue: "write_error"},
		{name: "void ping flush", voidOnly: true, issue: "unknown", wantFlushes: 1},
		{name: "void event flush", voidOnly: true, event: true, issue: "unknown", wantFlushes: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const eventType = "response.output_text.delta"
				sink := &responsesFlushTestWriter{ResponseRecorder: httptest.NewRecorder(), target: ": PING", action: tc.action}
				if tc.event {
					sink.target = eventType
				}
				var w http.ResponseWriter = sink
				if tc.voidOnly {
					w = responsesVoidFlushTestWriter{sink, sink}
				}
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				tracker := helper.BeginResponsesDownstreamFlush(c, time.Now())
				var lastPing *int64
				wantWrites, wantFlushes := 1, tc.wantFlushes
				if tc.action == "flush error" {
					sink.action = ""
					require.NoError(t, helper.PingData(c))
					lastPing = tracker.Snapshot(time.Now()).LastPingFlushMS
					require.NotNil(t, lastPing)
					// Advance virtual time so a failed flush cannot accidentally match
					// the previous timestamp after millisecond rounding.
					time.Sleep(5 * time.Millisecond)
					sink.action = tc.action
					wantWrites++
					wantFlushes++
				}
				var err error
				if tc.event {
					err = helper.ResponseChunkData(c, dto.ResponsesStreamResponse{Type: eventType}, `{"type":"response.output_text.delta","delta":"private-test-answer"}`)
				} else {
					err = helper.PingData(c)
				}
				if tc.action == "write error" {
					require.ErrorIs(t, err, io.ErrClosedPipe)
				} else {
					require.NoError(t, err)
				}
				snapshot := tracker.Snapshot(time.Now())
				if tc.event {
					assert.Equal(t, tc.issue, snapshot.LastEventIssue)
					assert.Nil(t, snapshot.LastTextFlushMS)
					assert.Nil(t, snapshot.FirstBusinessFlushMS)
				} else {
					assert.Equal(t, tc.issue, snapshot.LastPingIssue)
					assert.Equal(t, lastPing, snapshot.LastPingFlushMS)
				}
				assert.NoError(t, c.Request.Context().Err())
				assert.Equal(t, wantWrites, sink.writes)
				assert.Equal(t, wantFlushes, sink.flushes)
			})
		})
	}
}

type responsesSummaryPanicWriter struct{ io.Writer }

func (w responsesSummaryPanicWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if strings.Contains(string(p), " | responses_downstream_flush_summary ") {
		panic("test summary sink failure")
	}
	return n, err
}

func TestResponsesDownstreamFlushSummary(t *testing.T) {
	const textEvent = "response.output_text.delta"
	const completed = "response.completed"
	for _, tc := range []struct {
		name, target, action           string
		progressOnly, retry, sinkPanic bool
		wantText, wantOK               bool
		body                           string
		rejectedStatus                 int
		omitSummary                    bool
	}{
		{name: "completed", wantText: true, wantOK: true},
		{name: "cancel after ping and progress", target: "response.in_progress", action: "cancel", progressOnly: true},
		{name: "cancel after text", target: textEvent, action: "cancel", wantText: true},
		{name: "short text write", target: textEvent, action: "short"},
		{name: "text flush fails", target: textEvent, action: "flush error"},
		{name: "cancel after completed flush", target: completed, action: "cancel", wantText: true, wantOK: true},
		{name: "two channels one summary", retry: true, wantText: true, wantOK: true},
		{name: "summary sink panics", sinkPanic: true, wantText: true, wantOK: true},
		{name: "stream fails validation", body: `{"input":"private-test-question","stream":true}`, rejectedStatus: http.StatusBadRequest},
		{name: "stream has no eligible channel", body: `{"model":"missing-channel","stream":true}`, rejectedStatus: http.StatusServiceUnavailable},
		{name: "nonstream fails validation", body: `{"input":"private-test-question","stream":false}`, rejectedStatus: http.StatusBadRequest, omitSummary: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if runResponsesAliasFixtureInChild(t) {
				return
			}
			require.NoError(t, i18n.Init())
			fixture := newResponsesWSBillingTest(t, `tier("request", fixed(0.002))`, func(*websocket.Conn, *http.Request) {})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			writer := &responsesFlushTestWriter{ResponseRecorder: httptest.NewRecorder(), target: tc.target, action: tc.action, cancel: cancel}
			if tc.progressOnly {
				writer.created = make(chan struct{})
				require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
					"general_setting.responses_early_ack_enabled":  "true",
					"general_setting.responses_early_ack_delay_ms": "1",
					"general_setting.ping_interval_enabled":        "true",
				}))
			}
			wantChannels := []int{fixture.channel.Id}
			oldRetries := common.RetryTimes
			common.RetryTimes = 1
			t.Cleanup(func() { common.RetryTimes = oldRetries })
			if tc.retry {
				primary := &model.Channel{Name: "flush-primary", Key: "test-primary", Status: common.ChannelStatusEnabled, Type: constant.ChannelTypeOpenAI, Group: "default", Models: "ws-billing", BaseURL: fixture.channel.BaseURL, Priority: common.GetPointer(int64(5))}
				require.NoError(t, primary.Insert())
				wantChannels = []int{primary.Id, fixture.channel.Id}
				t.Cleanup(func() {
					require.NoError(t, model.DB.Where("channel_id = ?", primary.Id).Delete(&model.Ability{}).Error)
					require.NoError(t, model.DB.Delete(primary).Error)
				})
			}
			var attempts atomic.Int32
			fixture.httpUpstream = func(w http.ResponseWriter, r *http.Request) {
				if attempts.Add(1) == 1 && tc.retry {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadGateway)
					_, _ = io.WriteString(w, `{"error":{"type":"server_error","code":"server_error","message":"test failure"}}`)
					return
				}
				if tc.progressOnly {
					select {
					case <-writer.created:
					case <-time.After(3 * time.Second):
						t.Error("gateway did not flush its acknowledgment")
						return
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				events := []string{
					`{"type":"response.created","response":{"id":"resp_test","output":[]}}`,
				}
				if tc.name == "completed" {
					events = append(events, `{"type":"response.in_progress","response":{"id":"resp_test","status":"in_progress","output":[]}}`)
				}
				events = append(events, `{"type":"response.output_text.delta","item_id":"msg_test","output_index":0,"content_index":0,"delta":"private-test-answer"}`)
				if tc.wantOK {
					events = append(events, `{"type":"response.completed","response":{"id":"resp_test","status":"completed","usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`)
				}
				for _, event := range events {
					_, _ = fmt.Fprintf(w, "data: %s\n\n", event)
				}
			}
			engine := gin.New()
			engine.POST("/v1/responses", middleware.RequestId(), middleware.TokenAuth(), middleware.ModelRequestRateLimit(), middleware.Distribute(), func(c *gin.Context) {
				Relay(c, types.RelayFormatOpenAIResponses)
			})
			body := tc.body
			if body == "" {
				body = `{"model":"ws-billing","input":"private-test-question","stream":true}`
			}
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer sk-"+fixture.token.Key)
			req.Header.Set("Content-Type", "application/json")

			logFile, err := os.CreateTemp(t.TempDir(), "relay-log")
			require.NoError(t, err)
			common.LogWriterMu.Lock()
			oldWriter := gin.DefaultWriter
			gin.DefaultWriter = logFile
			if tc.sinkPanic {
				gin.DefaultWriter = responsesSummaryPanicWriter{logFile}
			}
			common.LogWriterMu.Unlock()
			t.Cleanup(func() {
				common.LogWriterMu.Lock()
				gin.DefaultWriter = oldWriter
				common.LogWriterMu.Unlock()
				require.NoError(t, logFile.Close())
			})

			engine.ServeHTTP(writer, req)
			data, err := os.ReadFile(logFile.Name())
			require.NoError(t, err)
			var records []string
			for line := range strings.SplitSeq(string(data), "\n") {
				if _, msg, ok := strings.Cut(line, " | responses_downstream_flush_summary "); ok {
					records = append(records, strings.TrimSpace(msg))
				}
			}
			if tc.rejectedStatus != 0 {
				require.Equal(t, tc.rejectedStatus, writer.Code)
				require.Zero(t, attempts.Load())
				wantChannels = []int{}
			}
			if tc.omitSummary {
				assert.Empty(t, records)
				return
			}
			require.Len(t, records, 1, "%s", data)
			type summary struct {
				RequestID     string `json:"request_id"`
				Attempts      int    `json:"attempts"`
				Channels      []int  `json:"attempted_channels"`
				Outcome       string `json:"app_outcome"`
				AppStatus     int    `json:"app_status"`
				HTTPStatus    int    `json:"http_status"`
				HTTPCommitted bool   `json:"http_committed"`
				Elapsed       *int   `json:"elapsed_ms"`
				Ping          *int   `json:"last_ping_flush_ms"`
				Progress      *int   `json:"last_progress_flush_ms"`
				Text          *int   `json:"last_text_flush_ms"`
				Business      *int   `json:"first_business_flush_ms"`
				FirstType     string `json:"first_business_event_type"`
				EventIssue    string `json:"last_event_issue"`
			}
			var got summary
			require.NoError(t, common.UnmarshalJsonStr(records[0], &got))
			assert.NotContains(t, records[0], "private-test-")
			assert.NotContains(t, writer.Body.String(), "responses_downstream_flush")
			assert.NotEmpty(t, got.RequestID)
			assert.Equal(t, writer.Header().Get(common.RequestIdKey), got.RequestID)
			assert.Equal(t, wantChannels, got.Channels)
			assert.Equal(t, len(wantChannels), got.Attempts)
			assert.Equal(t, int32(len(wantChannels)), attempts.Load())
			require.NotNil(t, got.Elapsed)
			assert.Equal(t, writer.Code, got.HTTPStatus)
			assert.True(t, got.HTTPCommitted)
			if tc.rejectedStatus != 0 {
				assert.Equal(t, "failed", got.Outcome)
				assert.Equal(t, tc.rejectedStatus, got.AppStatus)
				assert.Nil(t, got.Ping)
				assert.Nil(t, got.Progress)
				assert.Nil(t, got.Text)
				assert.Nil(t, got.Business)
				return
			}
			assert.Equal(t, http.StatusOK, got.HTTPStatus)
			if tc.wantOK {
				assert.Equal(t, "completed", got.Outcome)
				assert.Equal(t, http.StatusOK, got.AppStatus)
				assert.Contains(t, writer.Body.String(), "event: "+completed)
			} else {
				assert.Equal(t, "client_disconnected", got.Outcome)
				assert.Equal(t, 499, got.AppStatus)
			}
			if tc.progressOnly {
				assert.Contains(t, writer.Body.String(), ": PING\n")
				assert.NotContains(t, writer.Body.String(), "private-test-answer")
				require.NotNil(t, got.Ping)
				require.NotNil(t, got.Progress)
				assert.LessOrEqual(t, *got.Ping, *got.Progress)
			}
			if tc.name == "completed" {
				assert.Equal(t, 1, strings.Count(writer.Body.String(), "event: response.in_progress\n"))
				require.NotNil(t, got.Progress)
			}
			if tc.wantText {
				require.NotNil(t, got.Text)
				require.NotNil(t, got.Business)
				assert.Equal(t, textEvent, got.FirstType)
				assert.Equal(t, *got.Business, *got.Text)
				assert.LessOrEqual(t, *got.Text, *got.Elapsed)
			} else {
				assert.Nil(t, got.Text)
				assert.Nil(t, got.Business)
				assert.Empty(t, got.FirstType)
			}
			if tc.target != "" {
				assert.Equal(t, 1, writer.writes)
				expectedFlushes := 1
				switch tc.action {
				case "short":
					expectedFlushes = 0
					assert.Equal(t, "short_write", got.EventIssue)
				case "flush error":
					assert.Equal(t, "flush_error", got.EventIssue)
				}
				assert.Equal(t, expectedFlushes, writer.flushes)
			}
			if tc.progressOnly || tc.name == "cancel after text" {
				t.Log(records[0])
			}
		})
	}
}
