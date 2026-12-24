package openai

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const heldDelta = `{"type":"response.output_text.delta","delta":"private beginning"}`
const heldFailure = `{"type":"response.failed","response":{"status":"failed","error":{"code":"server_error","message":"upstream failed"}}}`

func initialBufferRequest(t *testing.T, writer http.ResponseWriter, delay time.Duration, limit int) (*gin.Context, *relaycommon.RelayInfo) {
	t.Helper()
	c, _ := gin.CreateTestContext(writer)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	common.SetContextKey(c, constant.ContextKeyResponsesChannelFailover, true)
	d := relaycommon.NewResponsesFirstEventDeadline(c.Request.Context(), time.Hour, func() bool { return true })
	d.InitialBufferDelay, d.InitialBufferBytes = delay, limit
	t.Cleanup(func() { d.Close() })
	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-6.1-sol", DisablePing: true, ResponsesRetryManaged: true,
		ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "gpt-6.1-sol"}, ResponsesFirstEventDeadline: d,
	}
	return c, info
}

func initialBufferUpstream(frames ...string) *http.Response {
	wire := "data: " + strings.Join(frames, "\n\ndata: ") + "\n\n"
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(wire))}
}

func TestInitialOutputBufferFailover(t *testing.T) {
	old := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = old })
	for _, tc := range []struct {
		name       string
		limit      int
		enabled    bool
		next       string
		wantPublic bool
	}{
		{"safe failure before flush", 2048, true, heldFailure, false},
		{"no terminal before flush", 2048, true, "", false},
		{"cap reached", 8, true, heldFailure, true},
		{"disabled", 0, false, heldFailure, true},
		{"tool boundary", 2048, true, `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"part","name":"do_work","call_id":"call","arguments":""}}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer := httptest.NewRecorder()
			delay := time.Duration(0)
			if tc.enabled {
				delay = time.Second
			}
			c, info := initialBufferRequest(t, writer, delay, tc.limit)
			frames := []string{heldDelta}
			if tc.next != "" {
				frames = append(frames, tc.next)
			}
			usage, err := OaiResponsesStreamHandler(c, info, initialBufferUpstream(frames...))
			require.NotNil(t, err)
			require.NotNil(t, usage)
			require.Positive(t, usage.CompletionTokens, "count upstream work, including privately held deltas")
			require.Equal(t, tc.wantPublic, strings.Contains(writer.Body.String(), "private beginning"))
			if tc.name == "tool boundary" {
				require.Equal(t, 1, strings.Count(writer.Body.String(), "do_work"))
			}
			second := initialBufferUpstream(`{"type":"response.output_text.delta","delta":"different answer"}`, `{"type":"response.completed","response":{"status":"completed"}}`)
			info.ResponsesFirstEventDeadline = nil
			if tc.wantPublic {
				_, secondErr := OaiResponsesStreamHandler(c, info, second)
				require.NotNil(t, secondErr)
				require.NotContains(t, writer.Body.String(), "different answer")
				return
			}
			require.True(t, common.GetContextKeyBool(c, constant.ContextKeyResponsesUpstreamRetryable))
			require.False(t, c.GetBool("responses_content_delivered"))
			_, err = OaiResponsesStreamHandler(c, info, second)
			require.Nil(t, err)
			require.Contains(t, writer.Body.String(), "different answer")
			require.NotContains(t, writer.Body.String(), "private beginning")
		})
	}
}

func TestInitialOutputBufferCompleted(t *testing.T) {
	old := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = old })
	writer := httptest.NewRecorder()
	c, info := initialBufferRequest(t, writer, time.Second, 2048)
	upstream := initialBufferUpstream(heldDelta,
		`{"type":"response.output_text.delta","delta":" then next"}`,
		`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":4,"output_tokens":3,"total_tokens":7}}}`)
	usage, err := OaiResponsesStreamHandler(c, info, upstream)
	require.Nil(t, err)
	require.Equal(t, 7, usage.TotalTokens)
	wire := writer.Body.String()
	require.Equal(t, 1, strings.Count(wire, "private beginning"))
	require.Equal(t, 1, strings.Count(wire, " then next"))
	require.Less(t, strings.Index(wire, "private beginning"), strings.Index(wire, " then next"))
	require.Less(t, strings.Index(wire, " then next"), strings.Index(wire, "event: response.completed"))
}

func TestInitialOutputBufferDownstreamCancellation(t *testing.T) {
	old := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = old })
	writer := httptest.NewRecorder()
	c, info := initialBufferRequest(t, writer, time.Second, 2048)
	ctx, cancel := context.WithCancel(c.Request.Context())
	defer cancel()
	c.Request = c.Request.WithContext(ctx)
	reader, upstream := io.Pipe()
	defer upstream.Close()
	finished := make(chan int, 1)
	go func() {
		_, err := OaiResponsesStreamHandler(c, info, &http.Response{StatusCode: 200, Body: reader})
		if err != nil {
			finished <- err.StatusCode
		} else {
			finished <- 0
		}
	}()
	_, err := io.WriteString(upstream, "data: "+heldDelta+"\n\n")
	require.NoError(t, err)
	cancel()
	select {
	case status := <-finished:
		require.Equal(t, 499, status)
	case <-time.After(2 * time.Second):
		t.Fatal("downstream cancellation waited for another upstream frame")
	}
	require.Empty(t, writer.Body.String())
	require.False(t, common.GetContextKeyBool(c, constant.ContextKeyResponsesUpstreamRetryable))
}

func TestInitialOutputBufferFlushesSilentUpstream(t *testing.T) {
	old := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = old })
	flushed := make(chan struct{})
	var once sync.Once
	writer := &responsesDeliveryWriter{ResponseRecorder: httptest.NewRecorder(), afterFlush: func() { once.Do(func() { close(flushed) }) }}
	c, info := initialBufferRequest(t, writer, 35*time.Millisecond, 2048)
	ctx, cancel := context.WithCancel(c.Request.Context())
	defer cancel()
	c.Request = c.Request.WithContext(ctx)
	reader, upstream := io.Pipe()
	defer upstream.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = OaiResponsesStreamHandler(c, info, &http.Response{StatusCode: 200, Body: reader})
	}()
	_, err := io.WriteString(upstream, "data: "+heldDelta+"\n\n")
	require.NoError(t, err)
	select {
	case <-flushed:
	case <-time.After(2 * time.Second):
		cancel()
		<-done
		t.Fatal("first output waited for another upstream frame")
	}
	cancel()
	<-done
	require.Equal(t, 1, strings.Count(writer.Body.String(), "private beginning"))
}
