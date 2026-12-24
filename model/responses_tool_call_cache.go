package model

import (
	"bytes"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
)

const (
	responsesToolCallTTL        = 10 * time.Minute
	maxResponsesToolCallBytes   = 64 << 10
	maxResponsesToolCallEntries = 256
)

// ResponsesToolCallCacheKey identifies one call in an authenticated logical
// session. Session is the caller's unambiguous encoding of session and thread.
type ResponsesToolCallCacheKey struct {
	UserID    int
	TokenID   int
	Session   string
	ChannelID int
	CallID    string
}

func (k ResponsesToolCallCacheKey) valid() bool {
	return k.UserID > 0 && k.TokenID > 0 && k.ChannelID > 0 &&
		len(k.Session) > 0 && len(k.Session) <= 2048 &&
		len(k.CallID) > 0 && len(k.CallID) <= 512
}

type cachedResponsesToolCall struct {
	raw     []byte // nil after conflicting publications
	expires time.Time
}

var responsesToolCalls = struct {
	sync.Mutex
	entries map[ResponsesToolCallCacheKey]*cachedResponsesToolCall
}{entries: make(map[ResponsesToolCallCacheKey]*cachedResponsesToolCall)}

// RememberResponsesToolCall retains one delivered function_call, including its
// original arguments and provider fields. Identical retries do not extend its
// lifetime. A conflicting valid publication makes the key unusable until expiry.
func RememberResponsesToolCall(key ResponsesToolCallCacheKey, raw []byte) bool {
	if !key.valid() || !validResponsesToolCall(raw, key.CallID) {
		return false
	}

	responsesToolCalls.Lock()
	defer responsesToolCalls.Unlock()
	now := time.Now()
	if current := responsesToolCalls.entries[key]; current != nil && now.Before(current.expires) {
		if bytes.Equal(current.raw, raw) {
			return true
		}
		current.raw = nil
		return false
	}
	if responsesToolCalls.entries[key] == nil && len(responsesToolCalls.entries) >= maxResponsesToolCallEntries {
		return false
	}

	// A substring can retain an entire response body even when its length is bounded.
	key.Session = strings.Clone(key.Session)
	key.CallID = strings.Clone(key.CallID)
	entry := &cachedResponsesToolCall{raw: bytes.Clone(raw), expires: now.Add(responsesToolCallTTL)}
	responsesToolCalls.entries[key] = entry
	time.AfterFunc(responsesToolCallTTL, func() {
		responsesToolCalls.Lock()
		defer responsesToolCalls.Unlock()
		if responsesToolCalls.entries[key] == entry {
			delete(responsesToolCalls.entries, key)
		}
	})
	return true
}

// LookupResponsesToolCall returns an independent copy for a matching live key.
func LookupResponsesToolCall(key ResponsesToolCallCacheKey) ([]byte, bool) {
	if !key.valid() {
		return nil, false
	}
	responsesToolCalls.Lock()
	defer responsesToolCalls.Unlock()
	entry := responsesToolCalls.entries[key]
	if entry == nil || entry.raw == nil || !time.Now().Before(entry.expires) {
		return nil, false
	}
	return bytes.Clone(entry.raw), true
}

func validResponsesToolCall(raw []byte, callID string) bool {
	if len(raw) == 0 || len(raw) > maxResponsesToolCallBytes || !gjson.ValidBytes(raw) {
		return false
	}
	item := gjson.ParseBytes(raw)
	if !item.IsObject() {
		return false
	}
	fields := make(map[string]bool)
	valid := true
	item.ForEach(func(k, v gjson.Result) bool {
		if fields[k.Str] {
			valid = false
			return false
		}
		fields[k.Str] = true
		switch k.Str {
		case "type":
			valid = v.Type == gjson.String && v.Str == "function_call"
		case "call_id":
			valid = v.Type == gjson.String && v.Str == callID
		case "name":
			valid = v.Type == gjson.String && strings.TrimSpace(v.Str) != ""
		case "arguments":
			valid = v.Type == gjson.String
		}
		return valid
	})
	return valid && fields["type"] && fields["call_id"] && fields["name"] && fields["arguments"]
}
