package openai

import (
	"time"

	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/tidwall/gjson"
)

type responsesStreamFrame struct {
	raw                           string
	event                         *dto.ResponsesStreamResponse
	readable, answer, emptyQueued bool
	observed                      bool
}

func (f responsesStreamFrame) failure() (failed, cancelled bool) {
	kind := f.event.Type
	status := gjson.Get(f.raw, "response.status").String()
	failed = kind == "error" || kind == "response.error" || kind == "response.failed" || status == "failed"
	cancelled = kind == "response.cancelled" || kind == "response.canceled" || status == "cancelled" || status == "canceled"
	return failed, cancelled
}

// Only the stream scanner's serialized consumer owns these frames and its
// one-shot flush. The attempt ends with any still-private text discarded.
type responsesInitialBuffer struct {
	delay  time.Duration
	limit  int
	size   int
	frames []responsesStreamFrame
}

func (b *responsesInitialBuffer) handle(frame responsesStreamFrame, sr *helper.StreamResult, preludeBytes int, accumulator *service.ResponsesUsageAccumulator, deliver func(responsesStreamFrame, *helper.StreamResult)) {
	kind := frame.event.Type
	if responsesTransportKeepalive(kind, frame.raw) {
		deliver(frame, sr)
		return
	}
	if frame.event.Delta != "" && (kind == "response.output_text.delta" || kind == "response.reasoning_text.delta" || kind == "response.reasoning_summary_text.delta") &&
		len(frame.raw)+1 <= b.limit-b.size-preludeBytes &&
		hasOnlyResponseFields(gjson.Parse(frame.raw), "type", "delta", "sequence_number", "item_id", "response_id", "output_index", "content_index", "summary_index", "obfuscation", "logprobs") {
		if len(b.frames) == 0 {
			sr.ScheduleFlush(b.delay, func() { b.flush(sr, deliver) })
		}
		// Record upstream work even if this attempt never publishes the delta.
		accumulator.Observe(frame.event, []byte(frame.raw))
		frame.observed = true
		b.frames = append(b.frames, frame)
		b.size += len(frame.raw) + 1
		return
	}
	if len(b.frames) == 0 && !frame.readable && !service.ResponsesBusinessEvent(frame.event) && responsesEventReplaySafe(frame.event) {
		// The regular handler owns empty lifecycle frames and its prelude cap.
		// Unknown or actionable events permanently close the new hold window.
		switch kind {
		case "response.created", "response.in_progress", "response.queued", "response.content_part.added", "response.output_item.added",
			"response.reasoning_summary_part.added", "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			deliver(frame, sr)
			return
		}
	}
	// On a safe upstream failure, abandon the private prefix before the
	// regular retry and billing logic sees the failure envelope.
	failed, cancelled := frame.failure()
	if (failed || cancelled) && responsesEventReplaySafe(frame.event) && ResponsesHTTPFailureReplaySafe([]byte(frame.raw)) {
		b.frames = nil
	}
	b.flush(sr, deliver)
	if !sr.IsStopped() {
		deliver(frame, sr)
	}
}

func (b *responsesInitialBuffer) flush(sr *helper.StreamResult, deliver func(responsesStreamFrame, *helper.StreamResult)) {
	sr.CancelFlush()
	b.delay = 0
	for _, buffered := range b.frames {
		deliver(buffered, sr)
		if sr.IsStopped() {
			break
		}
	}
	b.frames = nil
}
