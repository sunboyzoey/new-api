package service

import (
	"bytes"
	"strings"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/tidwall/gjson"
)

// FilterPublicCacheWriteUsage operates on a downstream JSON body or event.
// The caller retains the original bytes for settlement and diagnostics.
func FilterPublicCacheWriteUsage(info *relaycommon.RelayInfo, payload []byte) []byte {
	if !CacheWritesWaivedForGroup(info) {
		return payload
	}
	return OmitCacheWriteUsageFields(payload)
}

// OmitCacheWriteUsageFields also serves WebSocket frames delivered between
// requests, where only the visibility decision for the last route is retained.
func OmitCacheWriteUsageFields(payload []byte) []byte {
	if !bytes.Contains(payload, []byte("usage")) && !bytes.Contains(payload, []byte(`\u`)) {
		return payload
	}
	for _, path := range []string{"usage", "response.usage", "message.usage", "usageMetadata"} {
		usage := gjson.GetBytes(payload, path)
		if !usage.IsObject() {
			continue
		}
		clean, changed := publicUsageWithoutWrites(common.StringToByteSlice(usage.Raw))
		if changed {
			// Only replace this usage object. Output text, tool arguments and
			// other arbitrary JSON may legitimately contain the same key names.
			start, end := usage.Index, usage.Index+len(usage.Raw)
			out := make([]byte, 0, len(payload)-(end-start)+len(clean))
			out = append(out, payload[:start]...)
			out = append(out, clean...)
			payload = append(out, payload[end:]...)
		}
	}
	return payload
}

func publicUsageWithoutWrites(raw []byte) ([]byte, bool) {
	var fields map[string]common.RawMessage
	if common.Unmarshal(raw, &fields) != nil {
		return raw, false
	}
	changed := false
	for name, value := range fields {
		// Providers use both "creation" and "write", including their TTL
		// breakdowns. Cache reads (cached_tokens, cache_read_input_tokens)
		// and ordinary input/output totals remain present.
		if strings.HasPrefix(name, "cache_write") || strings.HasPrefix(name, "cache_creation") ||
			strings.HasPrefix(name, "cached_creation") || strings.HasPrefix(name, "claude_cache_creation") ||
			strings.HasPrefix(name, "cacheWrite") || strings.HasPrefix(name, "cacheCreation") ||
			strings.HasPrefix(name, "cachedCreation") || name == "free_cache_write_tokens" {
			delete(fields, name)
			changed = true
			continue
		}
		switch name {
		case "input_tokens_details", "prompt_tokens_details", "billing_usage", "openai_usage", "claude_usage", "gemini_usage_metadata":
			if filtered, ok := publicUsageWithoutWrites(value); ok {
				fields[name] = filtered
				changed = true
			}
		}
	}
	if !changed {
		return raw, false
	}
	// Every retained value is a raw JSON fragment from a successful decode.
	clean, err := common.Marshal(fields)
	if err != nil {
		common.SysError("failed to encode public usage after removing cache writes: " + err.Error())
		return []byte("{}"), true
	}
	return clean, true
}
