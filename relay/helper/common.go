package helper

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

func FlushWriter(c *gin.Context) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("flush panic recovered: %v", r)
		}
	}()

	if c == nil || c.Writer == nil {
		return nil
	}

	if requestContextDone(c) {
		return fmt.Errorf("request context done: %w", c.Request.Context().Err())
	}

	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		return errors.New("streaming error: flusher not found")
	}

	flusher.Flush()
	return nil
}

func requestContextDone(c *gin.Context) bool {
	return c != nil && c.Request != nil && c.Request.Context().Err() != nil
}

func SetEventStreamHeaders(c *gin.Context) {
	// 检查是否已经设置过头部
	if _, exists := c.Get("event_stream_headers_set"); exists {
		return
	}

	// 设置标志，表示头部已经设置过
	c.Set("event_stream_headers_set", true)

	c.Writer.Header().Set("Content-Type", "text/event-stream")
	c.Writer.Header().Set("Cache-Control", "no-cache")
	c.Writer.Header().Set("Connection", "keep-alive")
	c.Writer.Header().Set("Transfer-Encoding", "chunked")
	c.Writer.Header().Set("X-Accel-Buffering", "no")
}

func ClaudeData(c *gin.Context, resp dto.ClaudeResponse) error {
	return PublicClaudeData(c, nil, resp)
}

func PublicClaudeData(c *gin.Context, info *relaycommon.RelayInfo, resp dto.ClaudeResponse) error {
	if requestContextDone(c) {
		return nil
	}

	jsonData, err := common.Marshal(resp)
	if err != nil {
		common.SysError("error marshalling stream response: " + err.Error())
	} else {
		c.Render(-1, common.CustomEvent{Data: fmt.Sprintf("event: %s\n", resp.Type)})
		c.Render(-1, common.CustomEvent{Data: "data: " + string(service.FilterPublicCacheWriteUsage(info, jsonData))})
	}
	_ = FlushWriter(c)
	return nil
}

func ClaudeChunkData(c *gin.Context, resp dto.ClaudeResponse, data string) {
	if requestContextDone(c) {
		return
	}

	c.Render(-1, common.CustomEvent{Data: fmt.Sprintf("event: %s\n", resp.Type)})
	c.Render(-1, common.CustomEvent{Data: fmt.Sprintf("data: %s\n", data)})
	_ = FlushWriter(c)
}

// PublicResponseChunkData applies the routing group's usage policy at the
// SSE write boundary, after accounting and replay have observed the frame.
func PublicResponseChunkData(c *gin.Context, info *relaycommon.RelayInfo, resp dto.ResponsesStreamResponse, data string) error {
	if service.CacheWritesWaivedForGroup(info) {
		raw := common.StringToByteSlice(data)
		if public := service.OmitCacheWriteUsageFields(raw); !bytes.Equal(public, raw) {
			data = string(public)
		}
	}
	return ResponseChunkData(c, resp, data)
}

func ResponseChunkData(c *gin.Context, resp dto.ResponsesStreamResponse, data string) error {
	if requestContextDone(c) {
		return fmt.Errorf("request context done: %w", c.Request.Context().Err())
	}

	// CustomEvent rendering discards write errors. Check the complete SSE
	// frame here so a failed terminal delivery cannot be marked successful.
	frame := "data: " + data + "\n\n"
	if resp.Type != "" {
		frame = "event: " + resp.Type + "\n" + frame
	}
	return writeResponsesFrame(c, nativeResponsesEvent, resp.Type, data, frame)
}

// WriteTaskResponsesFrame writes the whole plugin event or heartbeat in one
// operation while preserving the plugin's FlushWriter error contract.
func WriteTaskResponsesFrame(c *gin.Context, eventType, data string) error {
	if eventType == "" && data == "" {
		return writeResponsesFrame(c, taskResponsesFrame, "", "", ": PING\n")
	}
	return writeResponsesFrame(c, taskResponsesFrame, eventType, data, "event: "+eventType+"\ndata: "+data+"\n\n")
}

type responsesFrameSource uint8

const (
	nativeResponsesEvent responsesFrameSource = iota
	nativeResponsesPing
	taskResponsesFrame
)

// Gin's own Flush delegates to the underlying http.Flusher after committing
// headers. A successful Write has already committed them. Custom Gin writers
// can buffer output in Flush, even when they also expose Unwrap.
var nativeGinWriterType = reflect.TypeOf(new(gin.Context).Copy().Writer)

func writeResponsesFrame(c *gin.Context, source responsesFrameSource, eventType, data, frame string) (err error) {
	tracker := ResponsesDownstreamFlushFor(c)
	ping := source == nativeResponsesPing || source == taskResponsesFrame && eventType == "" && data == ""
	voidFlush := source != nativeResponsesEvent
	issue := "write_error"
	flushing := false
	if tracker != nil {
		defer func() {
			if issue != "" {
				tracker.ObserveIssue(ping, issue)
			}
			if r := recover(); r != nil {
				if voidFlush && flushing {
					// FlushWriter recovers flush panics.
					err = fmt.Errorf("flush panic recovered: %v", r)
					return
				}
				panic(r)
			}
		}()
	}
	n, err := c.Writer.Write([]byte(frame))
	if err != nil {
		if source == nativeResponsesPing {
			return fmt.Errorf("write ping data failed: %w", err)
		}
		return err
	}
	short := n != len(frame)
	issue = "flush_error"
	if short {
		issue = "short_write"
		if !voidFlush {
			return io.ErrShortWrite
		}
	}
	flushing = true
	if voidFlush {
		if tracker == nil {
			return FlushWriter(c)
		}
		if requestContextDone(c) {
			return fmt.Errorf("request context done: %w", c.Request.Context().Err())
		}
	}

	checked, err := flushResponsesTransport(c.Writer, voidFlush)
	if source == nativeResponsesEvent && (eventType == "response.completed" || eventType == "response.done") {
		c.Set("responses_tool_terminal_delivered", checked && err == nil)
	}
	if tracker != nil && !short {
		switch {
		case errors.Is(err, http.ErrNotSupported), err == nil && !checked:
			issue = "unknown"
		case err == nil:
			issue = ""
			if ping {
				tracker.ObservePing(time.Now())
			} else {
				tracker.ObserveEvent(time.Now(), eventType, data)
			}
		}
	}
	if voidFlush {
		return nil // The original http.Flusher did not expose this error.
	}
	return err
}

// FlushResponseBody flushes using the writer's existing semantics. A buffered
// transport with no error result cannot attest that a completed item was sent.
func FlushResponseBody(c *gin.Context) bool {
	if c == nil || c.Writer == nil {
		return false
	}
	checked, err := flushResponsesTransport(c.Writer, true)
	return err == nil && checked && !requestContextDone(c)
}

// flushResponsesTransport reports whether the single flush operation had an
// error result. A void Flush still runs, but cannot confirm delivery.
func flushResponsesTransport(writer http.ResponseWriter, voidFlush bool) (bool, error) {
	// Native events previously unwrapped the outer Gin writer once. For
	// FlushWriter callers keep the actual wrapper's Flush, except native Gin.
	provesFrame := true
	if unwrapper, ok := writer.(interface{ Unwrap() http.ResponseWriter }); ok {
		nativeGin := reflect.TypeOf(writer) == nativeGinWriterType
		if !voidFlush {
			// The original event target bypassed this wrapper's own Flush.
			// Its complete Write may still be buffered there.
			provesFrame = nativeGin
			writer = unwrapper.Unwrap()
		} else if nativeGin {
			inner := unwrapper.Unwrap()
			if _, flushable := inner.(http.Flusher); flushable {
				writer = inner
			}
		}
	}
	for {
		switch w := writer.(type) {
		case interface{ FlushError() error }:
			return provesFrame, w.FlushError()
		case http.Flusher:
			w.Flush()
			return false, nil
		case interface{ Unwrap() http.ResponseWriter }:
			writer = w.Unwrap()
		default:
			return false, http.NewResponseController(writer).Flush()
		}
	}
}

func StringData(c *gin.Context, str string) error {
	if c == nil || c.Writer == nil {
		return errors.New("context or writer is nil")
	}

	if requestContextDone(c) {
		return fmt.Errorf("request context done: %w", c.Request.Context().Err())
	}

	c.Render(-1, common.CustomEvent{Data: "data: " + str})
	return FlushWriter(c)
}

func PingData(c *gin.Context) error {
	if c == nil || c.Writer == nil {
		return errors.New("context or writer is nil")
	}

	if requestContextDone(c) {
		return fmt.Errorf("request context done: %w", c.Request.Context().Err())
	}

	// A comment only needs a line terminator. A blank line after a standalone
	// comment is misread as an empty JSON event by older OpenAI SDK decoders.
	return writeResponsesFrame(c, nativeResponsesPing, "", "", ": PING\n")
}

func ObjectData(c *gin.Context, object any) error {
	return PublicObjectData(c, nil, object)
}

// PublicObjectData applies the selected channel's usage policy to the encoded
// SSE data, keeping the original object available for stream state and billing.
func PublicObjectData(c *gin.Context, info *relaycommon.RelayInfo, object any) error {
	if object == nil {
		return errors.New("object is nil")
	}
	jsonData, err := common.Marshal(object)
	if err != nil {
		return fmt.Errorf("error marshalling object: %w", err)
	}
	return StringData(c, string(service.FilterPublicCacheWriteUsage(info, jsonData)))
}

func Done(c *gin.Context) {
	_ = StringData(c, "[DONE]")
}

func WssString(c *gin.Context, ws *websocket.Conn, str string) error {
	if ws == nil {
		logger.LogError(c, "websocket connection is nil")
		return errors.New("websocket connection is nil")
	}
	//common.LogInfo(c, fmt.Sprintf("sending message: %s", str))
	return ws.WriteMessage(1, []byte(str))
}

func WssObject(c *gin.Context, ws *websocket.Conn, object any) error {
	jsonData, err := common.Marshal(object)
	if err != nil {
		return fmt.Errorf("error marshalling object: %w", err)
	}
	if ws == nil {
		logger.LogError(c, "websocket connection is nil")
		return errors.New("websocket connection is nil")
	}
	//common.LogInfo(c, fmt.Sprintf("sending message: %s", jsonData))
	return ws.WriteMessage(1, jsonData)
}

func WssError(c *gin.Context, ws *websocket.Conn, openaiError types.OpenAIError) {
	if ws == nil {
		return
	}
	errorObj := &dto.RealtimeEvent{
		Type:    "error",
		EventId: GetLocalRealtimeID(c),
		Error:   &openaiError,
	}
	_ = WssObject(c, ws, errorObj)
}

func GetResponseID(c *gin.Context) string {
	logID := c.GetString(common.RequestIdKey)
	return fmt.Sprintf("chatcmpl-%s", logID)
}

func GetLocalRealtimeID(c *gin.Context) string {
	logID := c.GetString(common.RequestIdKey)
	return fmt.Sprintf("evt_%s", logID)
}

func GenerateStartEmptyResponse(id string, createAt int64, model string, systemFingerprint *string) *dto.ChatCompletionsStreamResponse {
	return &dto.ChatCompletionsStreamResponse{
		Id:                id,
		Object:            "chat.completion.chunk",
		Created:           createAt,
		Model:             model,
		SystemFingerprint: systemFingerprint,
		Choices: []dto.ChatCompletionsStreamResponseChoice{
			{
				Delta: dto.ChatCompletionsStreamResponseChoiceDelta{
					Role:    "assistant",
					Content: common.GetPointer(""),
				},
			},
		},
	}
}

func GenerateStopResponse(id string, createAt int64, model string, finishReason string) *dto.ChatCompletionsStreamResponse {
	return &dto.ChatCompletionsStreamResponse{
		Id:                id,
		Object:            "chat.completion.chunk",
		Created:           createAt,
		Model:             model,
		SystemFingerprint: nil,
		Choices: []dto.ChatCompletionsStreamResponseChoice{
			{
				FinishReason: &finishReason,
			},
		},
	}
}

func GenerateFinalUsageResponse(id string, createAt int64, model string, usage dto.Usage) *dto.ChatCompletionsStreamResponse {
	return &dto.ChatCompletionsStreamResponse{
		Id:                id,
		Object:            "chat.completion.chunk",
		Created:           createAt,
		Model:             model,
		SystemFingerprint: nil,
		Choices:           make([]dto.ChatCompletionsStreamResponseChoice, 0),
		Usage:             &usage,
	}
}
