package service

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

var environmentFirstEventCanary = sync.OnceValue(loadFirstEventCanary)

func loadFirstEventCanary() model.ResponsesFirstEventCanaryConfig {
	raw := os.Getenv("RESPONSES_FIRST_EVENT_CANARY")
	if raw == "" {
		return model.ResponsesFirstEventCanaryConfig{}
	}
	config := model.ResponsesFirstEventCanaryConfig{Enabled: true, DeadlineSeconds: 150}
	if err := common.UnmarshalJsonStr(raw, &config); err != nil ||
		config.UserID < 0 || (config.UserID > 0) == config.AllUsers || config.ChannelID <= 0 || config.Percent < 1 || config.Percent > 100 ||
		config.DeadlineSeconds <= 0 || config.DeadlineSeconds > math.MaxInt64/int64(time.Second) ||
		config.ProgressIdleSeconds < 0 || config.ProgressIdleSeconds > math.MaxInt64/int64(time.Second) || !config.ValidInitialBuffer() {
		common.SysError("invalid RESPONSES_FIRST_EVENT_CANARY; first-event deadline disabled")
		return model.ResponsesFirstEventCanaryConfig{}
	}
	return config
}

func StartResponsesFirstEventDeadline(c *gin.Context, info *relaycommon.RelayInfo, body common.ReplayableBody) *relaycommon.ResponsesFirstEventDeadline {
	config := model.CurrentRequestPolicy().ResponsesFirstEventCanary
	if config == nil {
		fallback := environmentFirstEventCanary()
		config = &fallback
	}
	if !config.Enabled || config.Percent == 0 || info.UserId <= 0 || (!config.AllUsers && info.UserId != config.UserID) || info.GetChannelID() != config.ChannelID ||
		!info.IsStream || info.EarlyResponses == nil || !info.ResponsesRetryManaged || info.RetryIndex != 0 || common.RetryTimes < 1 ||
		c.Request.Method != http.MethodPost || c.Request.URL.Path != "/v1/responses" ||
		c.Writer.Written() || c.GetBool("responses_content_delivered") || info.TokenGroup == "" || info.TokenGroup == "auto" ||
		common.GetContextKeyBool(c, constant.ContextKeyResponsesBoundHistory) || common.GetContextKeyInt(c, constant.ContextKeyResponsesOwnerChannel) > 0 {
		return nil
	}
	used := c.GetStringSlice("use_channel")
	if len(used) != 1 || used[0] != strconv.Itoa(config.ChannelID) {
		return nil
	}
	id := c.GetString(common.RequestIdKey)
	hash := sha256.Sum256([]byte(id))
	if id == "" || int(binary.BigEndian.Uint32(hash[:])%100) >= config.Percent {
		return nil
	}
	constraints := GetChannelConstraints(c)
	if _, pinned, _ := constraints.ResolvedPin(); pinned {
		return nil
	}
	if ShouldSkipRetryAfterChannelAffinityFailure(c) {
		meta, ok := getChannelAffinityMeta(c)
		if !ok || meta.KeySourceType != "gjson" || meta.KeySourcePath != "prompt_cache_key" {
			return nil
		}
	}
	// Verify both sides of parameter overrides, and keep the canary from
	// reading large disk-backed requests merely to decide enrollment.
	const maxInspectedBody = 1 << 20
	original, err := common.GetBodyStorage(c)
	if err != nil || original.Size() > maxInspectedBody || body.Size() > maxInspectedBody {
		return nil
	}
	raw, err := original.Bytes()
	if err != nil || !statelessFirstEventInput(raw) {
		return nil
	}
	reader, err := body.NewReader()
	if err != nil {
		return nil
	}
	defer reader.Close()
	effective, err := io.ReadAll(io.LimitReader(reader, maxInspectedBody+1))
	if err != nil || len(effective) > maxInspectedBody || !statelessFirstEventInput(effective) {
		return nil
	}
	filters := append(slices.Clip(constraints.Filters), dto.ChannelFilter{Kind: dto.FilterRelayFailover, RequestPath: "/v1/responses", AttemptedChannelIDs: map[int]bool{config.ChannelID: true}, NativeResponsesOnly: true})
	group, modelName := info.TokenGroup, info.OriginModelName
	// Recheck the currently enabled same-group/model routing candidates when
	// the deadline fires. This closure never accesses the live Gin request.
	available := func() bool {
		alternate, err := model.GetRandomSatisfiedChannel(group, modelName, 0, filters)
		return err == nil && alternate != nil
	}
	if !available() {
		return nil
	}
	watch := relaycommon.NewResponsesFirstEventDeadline(c.Request.Context(), time.Duration(config.DeadlineSeconds)*time.Second, available)
	watch.ProgressIdleLimit = time.Duration(config.ProgressIdleSeconds) * time.Second
	watch.InitialBufferDelay = time.Duration(config.InitialBufferMS) * time.Millisecond
	watch.InitialBufferBytes = config.InitialBufferBytes
	logger.LogInfo(c, fmt.Sprintf("responses_first_event cohort=canary deadline_seconds=%d progress_idle_seconds=%d", config.DeadlineSeconds, config.ProgressIdleSeconds))
	return watch
}

func statelessFirstEventInput(body []byte) bool {
	root := gjson.ParseBytes(body)
	if !root.IsObject() || !unambiguousInput(root, 0) {
		return false
	}
	fields := gjson.GetManyBytes(body, "store", "stream", "previous_response_id", "conversation", "background", "prompt", "tools", "input")
	if fields[0].Type != gjson.False || fields[1].Type != gjson.True || fields[2].String() != "" ||
		fields[3].Exists() || fields[4].Bool() || fields[5].Exists() || !OpenAIToolsReplaySafe(fields[6]) {
		return false
	}
	// Hosted tool invocations may already run before their first event.
	for _, tool := range fields[6].Array() {
		switch tool.Get("type").String() {
		case "function", "custom", "namespace":
		default:
			return false
		}
	}
	input := fields[7]
	if input.Type == gjson.String {
		return true
	}
	if !input.IsArray() || len(input.Array()) == 0 {
		return false
	}
	for _, item := range input.Array() {
		switch item.Get("role").String() {
		case "developer", "system", "user":
		default:
			return false
		}
		if item.Get("id").Exists() || (item.Get("type").Exists() && item.Get("type").String() != "message") {
			return false
		}
		content := item.Get("content")
		if content.Type == gjson.String {
			continue
		}
		if !content.IsArray() {
			return false
		}
		for _, part := range content.Array() {
			if part.Get("type").String() != "input_text" || part.Get("text").Type != gjson.String {
				return false
			}
		}
	}
	return true
}

// Duplicate keys can select different tools or state between JSON parsers on
// a passthrough route. Leave those requests and deeply nested inputs out.
func unambiguousInput(v gjson.Result, depth int) bool {
	if depth > 64 {
		return false
	}
	if !v.IsArray() && !v.IsObject() {
		return true
	}
	var seen map[string]bool
	if v.IsObject() {
		seen = make(map[string]bool)
	}
	valid := true
	v.ForEach(func(key, value gjson.Result) bool {
		if seen != nil {
			if seen[key.Str] {
				valid = false
				return false
			}
			seen[key.Str] = true
		}
		valid = unambiguousInput(value, depth+1)
		return valid
	})
	return valid
}
