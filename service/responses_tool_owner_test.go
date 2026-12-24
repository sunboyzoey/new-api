package service

import (
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"gorm.io/gorm"
)

func toolOwnerRequest(body, session string, user, token int) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
	c.Request.Header.Set("session_id", session)
	common.SetContextKey(c, constant.ContextKeyUserId, user)
	common.SetContextKey(c, constant.ContextKeyTokenId, token)
	PrepareResponsesToolOwnership(c, []byte(body))
	return c
}

func TestResponsesToolOwnerContinuation(t *testing.T) {
	db := setupChannelSelectAutoGroupsTest(t)
	require.NoError(t, db.AutoMigrate(&model.ResponsesToolOwner{}))
	input := func(kind, id string) string {
		return fmt.Sprintf(`{"input":[{"type":"%s_output","call_id":"%s","output":"ok"}]}`, kind, id)
	}
	contextFor := func(body string) *gin.Context { return toolOwnerRequest(body, "session", 11, 22) }
	result := func(id string) gjson.Result {
		return gjson.Parse(fmt.Sprintf(`{"status":"completed","output":[{"type":"function_call","name":"test","call_id":"%s","arguments":"{}","status":"completed"}]}`, id))
	}
	writer := contextFor(`{"input":"first"}`)
	SetResponsesToolStore(writer, true)
	RecordDeliveredResponseTools(writer, 2, result("one"))
	check := func(c *gin.Context, want int) {
		t.Helper()
		got, err := ReferencedToolOwner(c)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	check(contextFor(input("function_call", "one")), 2)
	check(contextFor(`{"store":false,"input":[{"type":"function_call_output","call_id":"one"}]}`), 2)
	check(toolOwnerRequest(input("function_call", "one"), "session", 12, 22), 0)
	check(toolOwnerRequest(input("function_call", "one"), "session", 11, 23), 0)
	check(toolOwnerRequest(input("function_call", "one"), "other", 11, 22), 0)
	check(toolOwnerRequest(input("function_call", "one"), "", 11, 22), 0)
	check(contextFor(input("custom_tool_call", "one")), 0)
	for _, body := range []string{
		`{"input":[{"type":"function_call","call_id":"one","name":"test","arguments":"{}"},{"type":"function_call_output","call_id":"one","output":"ok"}]}`,
		`{"previous_response_id":"resp","input":[{"type":"function_call_output","call_id":"one"}]}`,
		`{"conversation":"c","input":[{"type":"function_call_output","call_id":"one"}]}`,
		`{"input":[{"type":"function_call_output","call_id":"one"},{"type":"item_reference","id":"opaque"}]}`,

		`{"input":[{"type":"function_call_output","call_id":"one","call_id":"another"}]}`,
	} {
		check(contextFor(body), 0)
	}

	writerNoStore := contextFor(`{"store":false,"input":"hi"}`)
	SetResponsesToolStore(writerNoStore, true)
	RecordDeliveredResponseTools(writerNoStore, 2, result("private"))
	SetResponsesToolStore(writer, false)
	RecordDeliveredResponseTools(writer, 2, result("overridden"))
	SetResponsesToolStore(writer, true)
	RecordDeliveredResponseTools(writer, 2, gjson.Parse(`{"status":"completed","store":false,"output":[{"type":"function_call","call_id":"hidden","name":"test","arguments":"{}"}]}`))
	RecordDeliveredResponseTools(writer, 2, gjson.Parse(`{"status":"incomplete","output":[{"type":"function_call","call_id":"partial","name":"test","arguments":"{}"}]}`))
	for _, id := range []string{"private", "overridden", "hidden", "partial"} {
		check(contextFor(input("function_call", id)), 0)
	}
	RecordDeliveredResponseTools(writer, 4, result("other"))
	_, err := ReferencedToolOwner(contextFor(`{"input":[{"type":"function_call_output","call_id":"one"},{"type":"function_call_output","call_id":"other"}]}`))
	require.ErrorIs(t, err, model.ErrAmbiguousToolOwner)
	// Reusing an identical opaque ID across channels must never reassign its owner.
	RecordDeliveredResponseTools(writer, 4, result("one"))
	_, err = ReferencedToolOwner(contextFor(input("function_call", "one")))
	require.ErrorIs(t, err, model.ErrAmbiguousToolOwner)

	createChannelSelectAutoGroupsChannel(t, db, 4, "vip", "gpt-test")
	model.InitChannelCache()
	follow := contextFor(input("function_call", "other"))
	check(follow, 4)
	common.SetContextKey(follow, constant.ContextKeyResponsesOwnerChannel, 4)
	common.SetContextKey(follow, constant.ContextKeyUsingGroup, "default")
	GetChannelConstraints(follow).AddPin(dto.ChannelPin{ChannelId: 4, Source: dto.PinSourceToken})
	channel, _, selectionErr := SelectChannelForRequest(follow, "gpt-test", &RetryParam{Ctx: follow, ModelName: "gpt-test", TokenGroup: "default", Retry: common.GetPointer(0)})
	require.Nil(t, channel)
	require.NotNil(t, selectionErr)
}

func TestResponsesToolOwnerPersistentBounds(t *testing.T) {
	priorDB := model.DB
	t.Cleanup(func() { model.DB = priorDB })
	file := filepath.Join(t.TempDir(), "owners.sqlite")
	open := func() {
		db, err := gorm.Open(sqlite.Open(file), &gorm.Config{})
		require.NoError(t, err)
		model.DB = db
	}
	closeDB := func() { db, err := model.DB.DB(); require.NoError(t, err); require.NoError(t, db.Close()) }
	open()
	require.NoError(t, model.DB.AutoMigrate(&model.ResponsesToolOwner{}))
	key := model.NewResponsesToolOwner("scope", "custom_tool_call", "test")
	collision := model.NewResponsesToolOwner("other", "custom_tool_call", "other")
	collision.Slot = key.Slot
	require.NoError(t, model.SaveResponsesToolOwners([]model.ResponsesToolOwner{key}, 2))
	require.NoError(t, model.SaveResponsesToolOwners([]model.ResponsesToolOwner{collision}, 3))
	closeDB()
	open()
	defer closeDB()
	check := func(key model.ResponsesToolOwner, want int) {
		got, err := model.ResponsesToolOwnerChannel([]model.ResponsesToolOwner{key})
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	check(key, 2)
	check(collision, 0)
	require.NoError(t, model.DB.Model(&model.ResponsesToolOwner{}).Where("slot = ?", key.Slot).Update("expires_at", time.Now().Unix()-1).Error)
	check(key, 0)
	require.NoError(t, model.SaveResponsesToolOwners([]model.ResponsesToolOwner{collision}, 3))
	check(collision, 3)
	check(key, 0)

	// Concurrent publishers may reuse caller-owned batches. Never choose
	// the last writer when a call has been emitted on multiple channels.
	sqlDB, err := model.DB.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	keys := []model.ResponsesToolOwner{model.NewResponsesToolOwner("test", "function_call", "same")}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			assertErr := model.SaveResponsesToolOwners(keys, 10+i%2)
			if assertErr != nil {
				t.Error(assertErr)
			}
		})
	}
	wg.Wait()
	_, err = model.ResponsesToolOwnerChannel(keys)
	require.ErrorIs(t, err, model.ErrAmbiguousToolOwner)
	require.Zero(t, keys[0].ChannelID)
}

func TestResponsesToolOwnerCodexTurnMetadata(t *testing.T) {
	db := setupChannelSelectAutoGroupsTest(t)
	require.NoError(t, db.AutoMigrate(&model.ResponsesToolOwner{}))
	const callOutput = `{"input":[{"type":"function_call_output","call_id":"call","output":"ok"}]}`
	request := func(session, thread string, metadata []string, body string) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
		if session != "" {
			c.Request.Header.Set("Session-Id", session)
		}
		if thread != "" {
			c.Request.Header.Set("Thread-Id", thread)
		}
		for _, value := range metadata {
			c.Request.Header.Add("X-Codex-Turn-Metadata", value)
		}
		common.SetContextKey(c, constant.ContextKeyUserId, 80)
		common.SetContextKey(c, constant.ContextKeyTokenId, 5)
		PrepareResponsesToolOwnership(c, []byte(body))
		return c
	}
	const metadata = `{"session_id":"s","thread_id":"t","turn_id":"ignored","parent_thread_id":"ignored"}`
	first := request("", "", []string{metadata}, `{"input":"start"}`)
	SetResponsesToolStore(first, true)
	RecordDeliveredResponseTools(first, 143, gjson.Parse(`{"status":"completed","output":[{"type":"function_call","name":"test","call_id":"call","arguments":"{}"}]}`))
	for _, c := range []*gin.Context{
		request("s", "t", nil, callOutput), request("", "", []string{metadata}, callOutput),
		request("s", "t", []string{metadata}, callOutput), request("s", "", []string{`{"thread_id":"t"}`}, callOutput),
	} {
		got, err := ReferencedToolOwner(c)
		require.NoError(t, err)
		require.Equal(t, 143, got)
	}
	for _, tc := range []struct {
		name, session, thread string
		values                []string
	}{
		{"session conflict", "other", "t", []string{metadata}},
		{"thread conflict", "s", "other", []string{metadata}},
		{"duplicate field", "s", "t", []string{`{"session_id":"s","session_id":"s","thread_id":"t"}`}},
		{"escaped duplicate", "s", "t", []string{`{"session_id":"s","session\u005fid":"s"}`}},
		{"duplicate header", "s", "t", []string{metadata, metadata}},
		{"nested field", "s", "t", []string{`{"session_id":"s","extra":{"thread_id":"t"}}`}},
		{"nested array", "s", "t", []string{`{"extra":[{"session_id":"s"}]}`}},
		{"not a JSON object", "s", "t", []string{`["s","t"]`}},
		{"malformed JSON", "s", "t", []string{`{"session_id":"s"} junk`}},
		{"invalid identity", "s", "t", []string{`{"session_id":null}`}},
		{"too large", "s", "t", []string{strings.Repeat(" ", 8193) + metadata}},
		{"invalid unicode", "s", "t", []string{`{"session_id":"\ud800"}`}},
		{"parent only", "", "", []string{`{"parent_thread_id":"t","turn_id":"s"}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := request(tc.session, tc.thread, tc.values, callOutput)
			got, err := ReferencedToolOwner(c)
			require.NoError(t, err)
			require.Zero(t, got)
			require.Empty(t, c.GetString(toolScopeKey))
		})
	}
}
