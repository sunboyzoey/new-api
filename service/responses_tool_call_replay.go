package service

import (
	"bytes"
	"crypto/sha256"
	"os"
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	kitdto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	responsesToolReplayChannel = 131
	toolOutputDigestKey        = "responses_tool_replay_output_digest"
)

// Replay is opt-in for one authenticated operator token explicitly pinned to this channel.
// toolScopeKey exists only for native HTTP Responses with storage permitted and a
// validated user, token and logical session. It includes both session and thread.
func responsesReplayKey(c *gin.Context, channelID int) (model.ResponsesToolCallCacheKey, bool) {
	var key model.ResponsesToolCallCacheKey
	if channelID != responsesToolReplayChannel || c.GetString(toolScopeKey) == "" {
		return key, false
	}
	token := common.GetContextKeyInt(c, constant.ContextKeyTokenId)
	if token <= 0 || os.Getenv("RESPONSES_TOOL_CALL_REPLAY_TOKEN_ID") != strconv.Itoa(token) {
		return key, false
	}
	// An explicit channel-level storage restriction also applies when the
	// normal outbound converter removes the store field entirely.
	settings, _ := common.GetContextKeyType[kitdto.ChannelOtherSettings](c, constant.ContextKeyChannelOtherSetting)
	if settings.DisableStore {
		return key, false
	}
	pin, found, _ := GetChannelConstraints(c).ResolvedPin()
	if !found || pin.ChannelId != channelID || pin.Source != dto.PinSourceToken || pin.RetryMode != dto.PinRetrySingleAttempt {
		return key, false
	}
	return model.ResponsesToolCallCacheKey{
		Session: c.GetString(toolScopeKey), UserID: common.GetContextKeyInt(c, constant.ContextKeyUserId),
		TokenID: token, ChannelID: channelID,
	}, true
}

// Keep the original input fingerprint so a channel override cannot turn another
// request into a lookup. RawMessage marshaling normalizes insignificant whitespace.
func rememberToolOutputInput(c *gin.Context, input gjson.Result) {
	if _, ok := responsesReplayKey(c, responsesToolReplayChannel); !ok {
		return
	}
	items := input.Array()
	if len(items) == 0 || len(items) > maxToolOwnerBatch {
		return
	}
	for _, item := range items {
		if item.Get("type").String() != "function_call_output" || !item.Get("output").Exists() {
			return
		}
	}
	compact, err := common.Marshal(common.RawMessage(input.Raw))
	if err == nil {
		c.Set(toolOutputDigestKey, sha256.Sum256(compact))
	}
}

func HasResponsesToolReplayInput(c *gin.Context, channelID int) bool {
	_, candidate := c.Get(toolOutputDigestKey)
	return channelID == responsesToolReplayChannel && candidate
}

// Restore the entire group or forward it unchanged. Prior calls precede
// the original client outputs, in the same order as their results.
func RestoreResponsesToolCalls(c *gin.Context, channelID int, raw []byte) ([]byte, bool) {
	if !HasResponsesToolReplayInput(c, channelID) || !c.GetBool(toolStoreKey) {
		return raw, false
	}
	key, ok := responsesReplayKey(c, channelID)
	if !ok {
		return raw, false
	}
	root := gjson.ParseBytes(raw)
	if !ResponsesStorePermitted(root.Get("store")) || root.Get("previous_response_id").String() != "" || root.Get("conversation").Exists() || !unambiguousInput(root, 0) {
		return raw, false
	}
	input := root.Get("input")
	compact, err := common.Marshal(common.RawMessage(input.Raw))
	want, _ := c.Get(toolOutputDigestKey)
	if err != nil || want != sha256.Sum256(compact) {
		return raw, false
	}
	var history bytes.Buffer
	history.WriteByte('[')
	for _, result := range input.Array() {
		key.CallID = result.Get("call_id").String()
		call, found := model.LookupResponsesToolCall(key)
		if !found {
			return raw, false
		}
		history.Write(call)
		history.WriteByte(',')
	}
	history.WriteString(input.Raw[1:]) // keep original outputs and the closing bracket
	patched, err := sjson.SetRawBytes(raw, "input", history.Bytes())
	if err != nil {
		return raw, false
	}
	return patched, true
}
