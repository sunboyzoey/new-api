package service

import (
	"crypto/sha256"
	"fmt"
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
	"github.com/QuantumNous/new-api/pkg/cachex"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

type responsesFirstHopCanary struct {
	TokenID int      `json:"token_id"`
	Group   string   `json:"group"`
	Models  []string `json:"models"`
	Percent int      `json:"percent"`
}

const (
	firstHopCacheNamespace = "new-api:responses_first_hop_affinity:v1"
	responsesCanarySession = "responses_first_hop_canary_session"
	responsesAffinityMiss  = "responses_first_hop_affinity_miss"
	responsesCanaryChannel = "responses_first_hop_canary_channel"
)

var firstHopAffinityCache = sync.OnceValue(func() *cachex.HybridCache[int] {
	return newChannelAffinityCache(firstHopCacheNamespace)
})

var firstHopCanary = sync.OnceValue(func() responsesFirstHopCanary {
	var config responsesFirstHopCanary
	if raw := os.Getenv("RESPONSES_FIRST_HOP_CANARY"); raw != "" {
		if err := common.UnmarshalJsonStr(raw, &config); err != nil || config.TokenID <= 0 || config.Group == "" || config.Group == "auto" || len(config.Models) == 0 || config.Percent < 1 || config.Percent > 100 {
			common.SysError("invalid RESPONSES_FIRST_HOP_CANARY; using normal routing")
			return responsesFirstHopCanary{}
		}
	}
	return config
})

// Pilot bindings live outside the shared affinity namespace. Two tokens or
// models using the same client prompt-cache key must not share an enrollment.
func firstHopSession(c *gin.Context, meta channelAffinityMeta) (bool, string) {
	config := firstHopCanary()
	if config.Percent == 0 || c.Request == nil || c.Request.Method != http.MethodPost || meta.RequestPath != "/v1/responses" ||
		meta.KeySourceType != "gjson" || meta.KeySourcePath != "prompt_cache_key" || config.Group != meta.UsingGroup ||
		config.TokenID != common.GetContextKeyInt(c, constant.ContextKeyTokenId) || !slices.Contains(config.Models, meta.ModelName) {
		return false, ""
	}
	bucket, err := strconv.ParseUint(meta.KeyFingerprint, 16, 32)
	if err != nil || bucket%100 >= uint64(config.Percent) {
		return true, ""
	}
	digest := sha256.Sum256([]byte(meta.CacheKey))
	return true, fmt.Sprintf("%s:%d:%q:%q:%x", meta.RuleName, config.TokenID, meta.UsingGroup, meta.ModelName, digest)
}

// Read private bindings before shared affinity. A shared hit still takes
// precedence over enrolling a new session, including on a private lookup error.
func lookupFirstHopSession(c *gin.Context, meta channelAffinityMeta) (int, bool) {
	inScope, key := firstHopSession(c, meta)
	if !inScope {
		return 0, false
	}
	if key != "" {
		id, found, err := firstHopAffinityCache().Get(key)
		if err != nil {
			return 0, false
		}
		c.Set(responsesCanarySession, key)
		if found {
			storage, err := common.GetBodyStorage(c)
			if err != nil {
				return 0, false
			}
			body, err := storage.Bytes()
			if err != nil || id <= 0 {
				return 0, false
			}
			fields := gjson.GetManyBytes(body, "stream", "previous_response_id", "conversation", "background")
			if fields[0].Type != gjson.True || fields[1].String() != "" || fields[2].Exists() || fields[3].Bool() {
				return 0, false
			}
			c.Set(responsesCanaryChannel, id)
			return id, true
		}
	}
	return 0, true
}

func recordFirstHopSession(c *gin.Context, channelID, ttlSeconds int) bool {
	key := c.GetString(responsesCanarySession)
	if key == "" || c.GetInt(responsesCanaryChannel) <= 0 {
		return false
	}
	if !RequestPolicy(c).Successful {
		return true
	}
	if completedChannel := common.GetContextKeyInt(c, constant.ContextKeyChannelId); completedChannel > 0 {
		channelID = completedChannel
	}
	if err := firstHopAffinityCache().SetWithTTL(key, channelID, time.Duration(ttlSeconds)*time.Second); err != nil {
		logger.LogWarn(c, "could not save Responses first-hop session")
	}
	return true
}

// The normal selection is retained whenever a new Responses session has no
// eligible lower native priority tier. No retry budget is spent on selection.
func responsesFirstHop(c *gin.Context, retry *RetryParam, primary *model.Channel, filters []dto.ChannelFilter) *model.Channel {
	if !c.GetBool(responsesAffinityMiss) || retry.GetRetry() != 0 || len(c.GetStringSlice("use_channel")) != 0 {
		return primary
	}
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return primary
	}
	body, err := storage.Bytes()
	if err != nil || !freshResponsesStream(body) {
		return primary
	}
	nativeFilters := append(slices.Clip(filters), dto.ChannelFilter{Kind: dto.FilterRelayFailover, RequestPath: retry.RequestPath, NativeResponsesOnly: true})
	if ok, _ := model.ChannelSatisfiesFilters(primary, retry.ModelName, nativeFilters); !ok {
		return primary
	}
	if c.GetString(responsesCanarySession) == "" {
		logger.LogInfo(c, fmt.Sprintf("responses_first_hop cohort=control channel=%d rank=1", primary.Id))
		return primary
	}
	alternate, err := model.GetRandomSatisfiedChannel(retry.TokenGroup, retry.ModelName, 1, nativeFilters)
	if err != nil || alternate == nil || alternate.GetPriority() >= primary.GetPriority() {
		logger.LogInfo(c, fmt.Sprintf("responses_first_hop cohort=no_alternative channel=%d rank=1", primary.Id))
		return primary
	}
	c.Set(responsesCanaryChannel, alternate.Id)
	logger.LogInfo(c, fmt.Sprintf("responses_first_hop cohort=canary channel=%d rank=2", alternate.Id))
	return alternate
}

// Only start new, foreground streams with portable inputs. References to an
// existing response, conversation, hosted prompt, file or tool run can be
// scoped to the provider of the original response.
func freshResponsesStream(body []byte) bool {
	fields := gjson.GetManyBytes(body, "stream", "previous_response_id", "conversation", "background", "prompt", "tools", "input")
	if fields[0].Type != gjson.True || fields[1].String() != "" || fields[2].Exists() || fields[3].Bool() || fields[4].Exists() {
		return false
	}
	tools, input := fields[5], fields[6]
	if !OpenAIToolsReplaySafe(tools) || tools.Get(`#(type=="file_search")`).Exists() {
		return false
	}
	if input.Type == gjson.String {
		return true
	}
	if !input.IsArray() {
		return false
	}
	for _, item := range input.Array() {
		role, kind := item.Get("role").String(), item.Get("type").String()
		if (role != "system" && role != "developer" && role != "user") || (kind != "" && kind != "message") || item.Get("id").Exists() {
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
			switch part.Get("type").String() {
			case "input_text":
			case "input_image", "input_file":
				if part.Get("file_id").Exists() {
					return false
				}
			default:
				return false
			}
		}
	}
	return true
}
