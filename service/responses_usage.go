package service

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/tokenkit"
	"github.com/tidwall/gjson"
)

// ResponsesUsageAccumulator owns the accounting facts for one Responses stream.
// HTTP SSE and WebSocket transports feed the same events into it, then settle
// Finish's usage through the normal text billing path, including interrupted
// streams. Observe and Finish must be called by the same stream owner.
type ResponsesUsageAccumulator struct {
	info           *relaycommon.RelayInfo
	usage          *dto.Usage
	outputText     strings.Builder
	imageCounter   relaycommon.ImageGenerationCallCounter
	imageCommitted bool
	started        bool
	finished       bool
}

func NewResponsesUsageAccumulator(info *relaycommon.RelayInfo) *ResponsesUsageAccumulator {
	return &ResponsesUsageAccumulator{info: info, usage: &dto.Usage{}}
}

// Observe feeds one decoded stream event. raw is the same event's wire bytes;
// the vendor tool-usage reader runs on it once, at the terminal event.
func (a *ResponsesUsageAccumulator) Observe(event *dto.ResponsesStreamResponse, raw []byte) {
	if a == nil || event == nil || a.finished {
		return
	}
	var responseUsage gjson.Result
	if a.info != nil && a.info.ChannelMeta != nil && a.info.ChannelSetting.CacheWriteBillingGroups != nil && bytes.Contains(raw, []byte(`"usage"`)) {
		wire := gjson.ParseBytes(raw)
		responseUsage = wire.Get("response.usage")
		// Some CPA streams report usage at the event level as well. Merge
		// the two cumulative snapshots, with the nested Responses object last.
		if outer := wire.Get("usage"); outer.IsObject() {
			var usage dto.Usage
			if common.UnmarshalJsonStr(outer.Raw, &usage) == nil {
				ApplyResponsesWireUsage(a.info, a.usage, &usage, outer)
			}
		}
	}
	if event.Response != nil {
		a.info.ObserveResponseModel(event.Response.Model)
		// Providers may report cumulative usage before the terminal frame.
		// Merge snapshots so a later interruption retains observed work.
		ApplyResponsesWireUsage(a.info, a.usage, event.Response.Usage, responseUsage)
	}
	a.started = true
	ObserveResponsesOutcome(a.info, event)
	switch event.Type {
	case "response.completed", "response.done", "response.failed", "response.incomplete", "response.cancelled", "response.canceled":
		if event.Response != nil {
			if a.outputText.Len() == 0 {
				// Some upstreams carry the output only on the terminal event.
				a.outputText.WriteString(relayconvert.ExtractOutputTextFromResponses(event.Response))
			}
		}
		// Vendor counts are cumulative on the terminal event and replace the
		// web_search_call items counted from output_item.done.
		a.info.ApplyVendorToolUsage(raw)
		if a.imageCommitted {
			return
		}
		// Images that completed before any terminal, failed ones included,
		// were delivered and stay billable; Observe still skips unfinished
		// image items.
		if event.Response != nil {
			for i := range event.Response.Output {
				a.imageCounter.Observe(&event.Response.Output[i], &i)
			}
		}
		a.imageCounter.Commit(a.info)
		a.imageCommitted = true
	case "response.output_text.delta", "response.function_call_arguments.delta",
		"response.reasoning_summary_text.delta", "response.reasoning_text.delta", "response.refusal.delta":
		// Every delta kind here is generated output that upstream bills as
		// output tokens, so all of them feed the missing-usage estimate.
		a.outputText.WriteString(event.Delta)
	case dto.ResponsesOutputTypeItemDone:
		if event.Item == nil {
			return
		}
		switch event.Item.Type {
		case dto.BuildInCallWebSearchCall, dto.BuildInCallFileSearchCall, dto.BuildInCallFunctionCall:
			a.info.CountBillableToolCall(event.Item.Type, event.Item.Name)
		case dto.ResponsesOutputTypeImageGenerationCall:
			if !a.imageCommitted {
				a.imageCounter.Observe(event.Item, event.OutputIndex)
			}
		}
	}
}

func (a *ResponsesUsageAccumulator) Finish() *dto.Usage {
	if a.finished {
		return a.usage
	}
	a.finished = true
	// A final image item can already have reached the client before the stream
	// disconnects, so completed tool usage is retained even without a terminal.
	if !a.imageCommitted {
		a.imageCounter.Commit(a.info)
		a.imageCommitted = true
	}
	if a.usage.CompletionTokens == 0 {
		if output := a.outputText.String(); output != "" {
			a.usage.CompletionTokens = tokenkit.Count(a.info.GetUpstreamModelName(), output)
		}
	}
	// Upstream bills the prompt as soon as it starts generating, so a stream
	// that produced any event but no usage still owes its input tokens unless
	// upstream reported an explicit failure.
	billsPrompt := a.usage.CompletionTokens != 0 || (a.started && !a.info.StreamStatus.ResponseFailed())
	if a.usage.PromptTokens == 0 && billsPrompt {
		a.usage.PromptTokens = a.info.GetEstimatePromptTokens()
	}
	a.usage.TotalTokens = a.usage.PromptTokens + a.usage.CompletionTokens
	if a.usage.BillingUsage != nil {
		a.usage.BillingUsage = dto.CloneBillingUsageWithEstimatedCompletion(a.usage.BillingUsage, a.usage.CompletionTokens)
	}
	return a.usage
}

// ObserveResponsesOutcome records the protocol outcome of one Responses event
// on the stream status for health classification. Only codes and types are
// kept; messages never leave the event.
func ObserveResponsesOutcome(info *relaycommon.RelayInfo, event *dto.ResponsesStreamResponse) {
	if info == nil || info.StreamStatus == nil || event == nil {
		return
	}
	var responseStatus string
	if event.Response != nil {
		_ = common.Unmarshal(event.Response.Status, &responseStatus)
	}
	switch {
	case event.Type == "error" || event.Type == "response.failed" || event.Type == "response.error" || responseStatus == "failed":
		code, errorType := event.Code, ""
		if event.Response != nil {
			if oaiErr := event.Response.GetOpenAIError(); oaiErr != nil {
				if oaiErr.Code != nil {
					code = fmt.Sprint(oaiErr.Code)
				}
				errorType = oaiErr.Type
			}
		}
		info.StreamStatus.MarkFailed(code, errorType, 0)
	case event.Type == "response.incomplete" || responseStatus == "incomplete":
		reason := ""
		if event.Response != nil && event.Response.IncompleteDetails != nil {
			reason = event.Response.IncompleteDetails.Reason
		}
		info.StreamStatus.MarkIncomplete(reason)
	case event.Type == "response.cancelled" || event.Type == "response.canceled" || responseStatus == "cancelled":
		info.StreamStatus.MarkCancelled()
	case event.Type == "response.completed" || event.Type == "response.done" || responseStatus == "completed":
		info.StreamStatus.MarkCompleted()
	}
}

// ApplyResponsesWireUsage accepts CPA's reported write-count aliases only on
// channels configured for group cache-write billing. Read the upstream usage
// before any cache-write fields are omitted from the downstream response.
func ApplyResponsesWireUsage(info *relaycommon.RelayInfo, dst, src *dto.Usage, wire gjson.Result) {
	ApplyResponsesUsage(dst, src)
	if dst == nil || src == nil || info == nil || info.ChannelMeta == nil || info.ChannelSetting.CacheWriteBillingGroups == nil || !wire.IsObject() {
		return
	}
	writes, reported := reportedResponsesCacheWrites(wire)
	if reported {
		mergeReportedCacheWrites(dst, writes)
	}
	if native := wire.Get("billing_usage.openai_usage"); native.IsObject() && dst.BillingUsage != nil && dst.BillingUsage.OpenAIUsage != nil {
		// A native snapshot can supply its own authoritative count.
		measured := dst.BillingUsage.OpenAIUsage
		if count, ok := reportedResponsesCacheWrites(native); ok {
			mergeReportedCacheWrites(measured, count)
		} else if reported && measured.PromptTokensDetails.CacheCreationTokensTotal() == 0 &&
			(measured.InputTokensDetails == nil || measured.InputTokensDetails.CacheCreationTokensTotal() == 0) {
			mergeReportedCacheWrites(measured, writes)
		}
	}
}

func reportedResponsesCacheWrites(usage gjson.Result) (int, bool) {
	var writes int
	var reported bool
	for _, details := range []gjson.Result{usage.Get("input_tokens_details"), usage.Get("prompt_tokens_details"), usage} {
		details.ForEach(func(key, value gjson.Result) bool {
			switch key.Str {
			case "cache_write_tokens", "cached_creation_tokens", "cache_creation_tokens", "cache_creation_input_tokens", "cacheWriteTokens", "cacheCreationTokens":
				if value.Type == gjson.Number {
					if count, err := strconv.Atoi(value.Raw); err == nil && count >= 0 {
						writes, reported = max(writes, count), true
					}
				}
			}
			return true
		})
	}
	return writes, reported
}

func mergeReportedCacheWrites(usage *dto.Usage, writes int) {
	if usage.InputTokensDetails == nil {
		usage.InputTokensDetails = &dto.InputTokenDetails{}
	}
	// As with MergeUsageNonZero, a later empty cumulative counter does
	// not erase already observed work on an interrupted stream.
	if writes > 0 {
		usage.InputTokensDetails.CacheWriteTokens = writes
		usage.PromptTokensDetails.CacheWriteTokens = writes
	}
}

func ApplyResponsesUsage(dst *dto.Usage, src *dto.Usage) {
	if dst == nil || src == nil {
		return
	}
	incoming := relayconvert.NormalizeResponsesUsage(src)
	if src.InputTokensDetails != nil {
		inputDetails := *src.InputTokensDetails
		incoming.InputTokensDetails = &inputDetails
	}
	if src.OutputTokensDetails != nil {
		incoming.CompletionTokenDetails = *src.OutputTokensDetails
	}
	incoming.PromptCacheHitTokens = src.PromptCacheHitTokens
	dto.MergeUsageNonZero(dst, incoming)
	outputDetails := dst.CompletionTokenDetails
	if outputDetails != (dto.OutputTokenDetails{}) {
		dst.OutputTokensDetails = &outputDetails
	}
}
