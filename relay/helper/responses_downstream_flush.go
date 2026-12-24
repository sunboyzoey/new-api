package helper

import (
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const responsesDownstreamFlushKey = "responses_downstream_flush_state"

// ResponsesDownstreamFlush belongs to the incoming HTTP request. Ping writers
// and stream handlers use the same state for all its upstream attempts.
type ResponsesDownstreamFlush struct {
	mu                          sync.Mutex
	start, ping, progress, text time.Time
	business                    time.Time
	businessType                string
	completed                   bool
	pingIssue, eventIssue       string
}

type ResponsesDownstreamFlushTimes struct {
	ElapsedMS              int64  `json:"elapsed_ms"`
	LastPingFlushMS        *int64 `json:"last_ping_flush_ms,omitempty"`
	LastProgressFlushMS    *int64 `json:"last_progress_flush_ms,omitempty"`
	LastTextFlushMS        *int64 `json:"last_text_flush_ms,omitempty"`
	FirstBusinessFlushMS   *int64 `json:"first_business_flush_ms,omitempty"`
	FirstBusinessEventType string `json:"first_business_event_type,omitempty"`
	LastPingIssue          string `json:"last_ping_issue,omitempty"`
	LastEventIssue         string `json:"last_event_issue,omitempty"`
	Completed              bool   `json:"-"`
}

func BeginResponsesDownstreamFlush(c *gin.Context, start time.Time) *ResponsesDownstreamFlush {
	if state := ResponsesDownstreamFlushFor(c); state != nil {
		return state
	}
	state := &ResponsesDownstreamFlush{start: start}
	c.Set(responsesDownstreamFlushKey, state)
	return state
}

func ResponsesDownstreamFlushFor(c *gin.Context) *ResponsesDownstreamFlush {
	value, _ := c.Get(responsesDownstreamFlushKey)
	tracker, _ := value.(*ResponsesDownstreamFlush)
	return tracker
}

func (s *ResponsesDownstreamFlush) ObservePing(at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if at.After(s.ping) {
		s.ping = at
	}
}

// ObserveIssue keeps a bounded diagnostic even if there was an earlier,
// confirmed flush. Never store writer errors, which may contain private data.
func (s *ResponsesDownstreamFlush) ObserveIssue(ping bool, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch reason {
	case "short_write", "write_error", "flush_error", "unknown":
	default:
		reason = "unknown"
	}
	if ping {
		s.pingIssue = reason
	} else {
		s.eventIssue = reason
	}
}

func (s *ResponsesDownstreamFlush) ObserveEvent(at time.Time, kind, data string) {
	if kind == "" {
		kind = gjson.Get(data, "type").Str
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch kind {
	case "response.in_progress":
		if at.After(s.progress) {
			s.progress = at
		}
		return
	case "response.created", "response.queued", "response.failed", "response.incomplete", "response.cancelled", "response.canceled", "error":
		return
	case "response.output_text.delta":
		if gjson.Get(data, "delta").Str == "" {
			return
		}
		if at.After(s.text) {
			s.text = at
		}
	case "response.completed", "response.done":
		status := gjson.Get(data, "response.status").Str
		if status != "" && status != "completed" {
			return
		}
		s.completed = true
	case "response.refusal.done":
		if gjson.Get(data, "refusal").Str == "" && gjson.Get(data, "text").Str == "" {
			return
		}
	case "response.audio_transcript.done":
		if gjson.Get(data, "transcript").Str == "" && gjson.Get(data, "text").Str == "" {
			return
		}
	default:
		if !s.business.IsZero() && !at.Before(s.business) {
			return
		}
		// Replayed, converted and synthesized events can have a different
		// public payload from the one first observed on the upstream channel.
		var event dto.ResponsesStreamResponse
		if common.UnmarshalJsonStr(data, &event) != nil {
			return
		}
		event.Type = kind
		if !service.ResponsesBusinessEvent(&event) {
			return
		}
	}
	if s.business.IsZero() || at.Before(s.business) {
		s.business = at
		// A parsed protocol label can share storage with the entire frame.
		s.businessType = strings.Clone(kind)
	}
}

func (s *ResponsesDownstreamFlush) Snapshot(end time.Time) ResponsesDownstreamFlushTimes {
	s.mu.Lock()
	defer s.mu.Unlock()
	offset := func(at time.Time) *int64 {
		if at.IsZero() {
			return nil
		}
		ms := at.Sub(s.start).Milliseconds()
		return &ms
	}
	return ResponsesDownstreamFlushTimes{
		ElapsedMS:              end.Sub(s.start).Milliseconds(),
		LastPingFlushMS:        offset(s.ping),
		LastProgressFlushMS:    offset(s.progress),
		LastTextFlushMS:        offset(s.text),
		FirstBusinessFlushMS:   offset(s.business),
		FirstBusinessEventType: s.businessType,
		LastPingIssue:          s.pingIssue,
		LastEventIssue:         s.eventIssue,
		Completed:              s.completed,
	}
}
