package openai

import (
	"context"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/tidwall/gjson"
)

// Only a known, empty prelude may leave the first-event deadline armed.
// Unknown extensions and terminal frames release both deadlines before forwarding.
func observeResponsesDeadline(watch *relaycommon.ResponsesFirstEventDeadline, event *dto.ResponsesStreamResponse, data string, readable, emptyQueued bool) (bool, error) {
	if err := context.Cause(watch.Context); err != nil {
		return false, err
	}
	kind := event.Type
	switch {
	case emptyQueued, responsesTransportKeepalive(kind, data):
		return true, nil
	case kind == "response.created" || kind == "response.in_progress":
		frame := gjson.Parse(data)
		response := frame.Get("response")
		if !readable && event.Response != nil && len(event.Response.Output) == 0 &&
			hasOnlyResponseFields(frame, "type", "sequence_number", "response") &&
			hasOnlyResponseFields(response, "id", "object", "created_at", "model", "status", "output", "usage", "error", "incomplete_details", "store", "background",
				"instructions", "tools", "tool_choice", "parallel_tool_calls", "temperature", "top_p", "max_output_tokens", "reasoning", "text", "metadata", "truncation", "service_tier", "previous_response_id", "user") &&
			response.Get("output").IsArray() && response.Get("error").Type == gjson.Null && response.Get("usage").Type == gjson.Null &&
			response.Get("incomplete_details").Type == gjson.Null && !response.Get("background").Bool() && response.Get("previous_response_id").Type == gjson.Null {
			status := response.Get("status").String()
			if status == "" || status == "in_progress" || status == "queued" {
				return true, nil
			}
		}
	case emptyDeadlinePrelude(kind, data):
		return true, nil
	case responsesEventReplaySafe(event) && (readable || service.ResponsesBusinessEvent(event)):
		// Completing the response or executing a hosted tool must never start
		// a new timeout or allow replacement of that work on a second channel.
		if kind != "response.completed" && kind != "response.done" && kind != "response.failed" && kind != "response.incomplete" &&
			(event.Item == nil || event.Item.Type == "message" || event.Item.Type == "reasoning" || event.Item.Type == "function_call" || event.Item.Type == "custom_tool_call") {
			return watch.ProgressIdleLimit > 0, watch.ObserveProgress()
		}
	}
	if !watch.Disarm() {
		return false, context.Cause(watch.Context)
	}
	return false, nil
}

func emptyDeadlinePrelude(kind, data string) bool {
	switch kind {
	case "response.output_item.added":
		frame := gjson.Parse(data)
		item := frame.Get("item")
		if item.Get("type").Str == "reasoning" {
			return item.Get("encrypted_content").String() == "" && emptyReasoningPrelude(data, kind)
		}
		return hasOnlyResponseFields(frame, "type", "sequence_number", "output_index", "item") &&
			hasOnlyResponseFields(item, "type", "id", "role", "status", "content") &&
			item.Get("type").Str == "message" && item.Get("content").IsArray() && item.Get("content.#").Int() == 0
	case "response.content_part.added":
		frame := gjson.Parse(data)
		part := frame.Get("part")
		annotations := part.Get("annotations")
		return hasOnlyResponseFields(frame, "type", "sequence_number", "output_index", "item_id", "content_index", "part") &&
			hasOnlyResponseFields(part, "type", "text", "annotations") && part.Get("type").Str == "output_text" &&
			part.Get("text").Type == gjson.String && part.Get("text").Str == "" &&
			(!annotations.Exists() || (annotations.IsArray() && annotations.Get("#").Int() == 0))
	case "response.reasoning_summary_part.added", "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		return emptyReasoningPrelude(data, kind)
	case "response.output_text.delta", "response.function_call_arguments.delta", "response.custom_tool_call_input.delta":
		frame := gjson.Parse(data)
		return hasOnlyResponseFields(frame, "type", "sequence_number", "output_index", "item_id", "content_index", "delta", "obfuscation") &&
			frame.Get("delta").Type == gjson.String && frame.Get("delta").Str == ""
	}
	return false
}
