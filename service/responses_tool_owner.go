package service

import (
	"fmt"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const (
	toolScopeKey      = "responses_tool_owner_scope"
	toolRefsKey       = "responses_tool_owner_references"
	toolStoreKey      = "responses_tool_owner_store"
	maxToolOwnerBatch = 128
)

func ResponsesStorePermitted(v gjson.Result) bool {
	return !v.Exists() || v.Type == gjson.True
}

func validToolOwnerID(s string) bool {
	return s != "" && len(s) <= 512 && strings.TrimSpace(s) == s && !strings.ContainsRune(s, '\x00')
}

func toolOwnerHeader(header http.Header, aliases ...string) (string, bool) {
	var value string
	for _, alias := range aliases {
		values := header.Values(alias)
		if len(values) == 0 {
			continue
		}
		if len(values) != 1 || !validToolOwnerID(values[0]) || (value != "" && value != values[0]) {
			return "", false
		}
		value = values[0]
	}
	return value, true
}

// Codex can send both identifiers as top-level fields of its turn metadata.
// Require equivalent sources to agree and never use a parent or turn ID.
func toolOwnerSession(header http.Header) (string, string, bool) {
	session, sessionOK := toolOwnerHeader(header, "Session_id", "Session-Id", "X-Session-Id")
	thread, threadOK := toolOwnerHeader(header, "Thread_id", "Thread-Id", "X-Thread-Id")
	if !sessionOK || !threadOK {
		return "", "", false
	}
	values := header.Values("X-Codex-Turn-Metadata")
	if len(values) > 0 {
		if len(values) != 1 || len(values[0]) > 8192 || !utf8.ValidString(values[0]) || !gjson.Valid(values[0]) {
			return "", "", false
		}
		metadata := gjson.Parse(values[0])
		if !metadata.IsObject() || !unambiguousInput(metadata, 0) {
			return "", "", false
		}
		valid := true
		metadata.ForEach(func(k, v gjson.Result) bool {
			if v.IsArray() || v.IsObject() {
				valid = false
				return false
			}
			var dest *string
			switch k.Str {
			case "session_id":
				dest = &session
			case "thread_id":
				dest = &thread
			default:
				return true
			}
			if v.Type != gjson.String || !validToolOwnerID(v.Str) || strings.ContainsRune(v.Str, utf8.RuneError) ||
				strings.IndexFunc(v.Str, unicode.IsControl) >= 0 || (*dest != "" && *dest != v.Str) {
				valid = false
				return false
			}
			*dest = v.Str
			return true
		})
		if !valid {
			return "", "", false
		}
	}
	return session, thread, session != "" || thread != ""
}

// PrepareResponsesToolOwnership binds opaque references to an authenticated actor
// and an explicit logical session. Prompt cache keys do not identify sessions.
func PrepareResponsesToolOwnership(c *gin.Context, body []byte) {
	if c.Request.Method != http.MethodPost || c.Request.URL.Path != "/v1/responses" {
		return
	}
	userID := common.GetContextKeyInt(c, constant.ContextKeyUserId)
	tokenID := common.GetContextKeyInt(c, constant.ContextKeyTokenId)
	if userID <= 0 || tokenID <= 0 {
		return
	}
	session, thread, ok := toolOwnerSession(c.Request.Header)
	if !ok {
		return
	}
	root := gjson.ParseBytes(body)
	store := root.Get("store")
	if store.Exists() {
		count := 0
		root.ForEach(func(k, _ gjson.Result) bool {
			if k.Str == "store" {
				count++
			}
			return count < 2
		})
		if count != 1 || (store.Type != gjson.True && store.Type != gjson.False) {
			return
		}
	}
	scope := fmt.Sprintf("%d:%d:%s\x00%s", userID, tokenID, session, thread)
	// store=false suppresses writes for this turn; authorized prior state
	// remains usable, like previous_response_id with a stateless next turn.
	if ResponsesStorePermitted(store) {
		c.Set(toolScopeKey, scope)
	}
	if root.Get("previous_response_id").String() != "" || root.Get("conversation").Exists() {
		return
	}
	input := root.Get("input")
	if !input.IsArray() {
		return
	}
	calls := map[string]bool{}
	var outputs []string
	input.ForEach(func(_, item gjson.Result) bool {
		kind := item.Get("type").String()
		switch kind {
		case "item_reference":
			outputs = nil
			return false
		case "function_call", "custom_tool_call", "function_call_output", "custom_tool_call_output":
			id := item.Get("call_id")
			if id.Type != gjson.String || !validToolOwnerID(id.Str) {
				outputs = nil
				return false
			}
			base, isOutput := strings.CutSuffix(kind, "_output")
			key := base + "\x00" + id.Str
			if isOutput {
				outputs = append(outputs, key)
			} else {
				calls[key] = true
			}
			if len(outputs) > maxToolOwnerBatch || len(calls) > maxToolOwnerBatch {
				outputs = nil
				return false
			}
		}
		return true
	})
	if len(outputs) == 0 {
		return
	}
	var refs []model.ResponsesToolOwner
	for _, key := range outputs {
		if calls[key] {
			continue
		}
		calls[key] = true
		kind, id, _ := strings.Cut(key, "\x00")
		refs = append(refs, model.NewResponsesToolOwner(scope, kind, id))
	}
	if len(refs) > 0 && unambiguousInput(root, 0) {
		c.Set(toolRefsKey, refs)
		if len(refs) == len(outputs) {
			rememberToolOutputInput(c, input)
		}
	}
}

func ReferencedToolOwner(c *gin.Context) (int, error) {
	value, ok := c.Get(toolRefsKey)
	if !ok {
		return 0, nil
	}
	keys, _ := value.([]model.ResponsesToolOwner)
	id, err := model.ResponsesToolOwnerChannel(keys)
	if err == nil && id > 0 {
		c.Set("responses_tool_owner_bound", true)
	}
	return id, err
}

// Reset on each channel attempt, including when an override changed store.
func SetResponsesToolStore(c *gin.Context, allowed bool) { c.Set(toolStoreKey, allowed) }

func RecordDeliveredResponseTools(c *gin.Context, channelID int, response gjson.Result) {
	scope := c.GetString(toolScopeKey)
	if scope == "" || !c.GetBool(toolStoreKey) || channelID <= 0 || response.Get("status").String() != "completed" || !ResponsesStorePermitted(response.Get("store")) {
		return
	}
	replayKey, replay := responsesReplayKey(c, channelID)
	var delivered []gjson.Result
	var keys []model.ResponsesToolOwner
	response.Get("output").ForEach(func(_, item gjson.Result) bool {
		kind := item.Get("type").String()
		if kind != "function_call" && kind != "custom_tool_call" {
			return true
		}
		if status := item.Get("status"); status.Exists() && status.String() != "completed" {
			return true
		}
		id := item.Get("call_id")
		if id.Type != gjson.String || !validToolOwnerID(id.Str) || item.Get("name").Type != gjson.String || item.Get("name").Str == "" {
			return true
		}
		if kind == "function_call" {
			args := item.Get("arguments")
			if args.Type != gjson.String || !gjson.Valid(args.Str) || !gjson.Parse(args.Str).IsObject() {
				return true
			}
			if replay && unambiguousInput(gjson.Parse(args.Str), 0) {
				delivered = append(delivered, item)
			}
		} else if item.Get("input").Type != gjson.String {
			return true
		}
		keys = append(keys, model.NewResponsesToolOwner(scope, kind, id.Str))
		return len(keys) <= maxToolOwnerBatch
	})
	if len(keys) == 0 || len(keys) > maxToolOwnerBatch {
		return
	}
	if err := model.SaveResponsesToolOwners(keys, channelID); err != nil {
		logger.LogWarn(c, "could not save delivered tool call ownership")
		return
	}
	if len(delivered) > 0 && unambiguousInput(response, 0) {
		for _, call := range delivered {
			replayKey.CallID = call.Get("call_id").Str
			model.RememberResponsesToolCall(replayKey, []byte(call.Raw))
		}
	}
}
