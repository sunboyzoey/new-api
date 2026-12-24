package channel

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestUpstreamCPARequestID(t *testing.T) {
	const id = "019ab123-4567-7abc-8def-000000001111"
	const trace = "20261125052937-123456789abcdef0-" + id
	for _, tc := range []struct {
		name   string
		values []string
		want   string
	}{
		{"valid", []string{trace}, id},
		{"missing", nil, ""},
		{"duplicate", []string{trace, trace}, ""},
		{"comma-joined", []string{trace + "," + trace}, ""},
		{"wrong timestamp", []string{strings.Replace(trace, "1125", "1131", 1)}, ""},
		{"wrong fingerprint", []string{strings.Replace(trace, "12345678", "not-a-ke", 1)}, ""},
		{"wrong UUID version", []string{strings.Replace(trace, "-7abc-", "-4abc-", 1)}, ""},
		{"wrong UUID variant", []string{strings.Replace(trace, "-8def-", "-7def-", 1)}, ""},
		{"extra suffix", []string{trace + " injected"}, ""},
		{"control", []string{strings.Replace(trace, "-8def-", "-8de\n-", 1)}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := make(http.Header)
			for _, value := range tc.values {
				headers.Add("X-CPA-Trace-Id", value)
			}
			require.Equal(t, tc.want, upstreamCPARequestID(headers))
		})
	}
}

func TestDoRequestLogsCPARequestIDPerAttempt(t *testing.T) {
	const prefix = "20261125052937-123456789abcdef0-"
	const first = "019ab123-4567-7abc-8def-000000001111"
	const second = "019ab123-4567-7abc-8def-000000002222"
	const routerID = "synthetic-router-request"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/stream":
			w.Header().Set("X-CPA-Trace-Id", prefix+first)
			w.Header().Set("Content-Type", "text/event-stream")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case "/error":
			w.Header().Set("X-CPA-Trace-Id", prefix+second)
			w.WriteHeader(http.StatusBadGateway)
		case "/untraced":
			w.Header().Set("X-CPA-Trace-Id", "untrusted header")
		}
	}))
	defer server.Close()

	var logs bytes.Buffer
	common.LogWriterMu.Lock()
	prev := gin.DefaultWriter
	gin.DefaultWriter = &logs
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultWriter = prev
		common.LogWriterMu.Unlock()
	})
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set(common.RequestIdKey, routerID)
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 27}}
	for idx, path := range []string{"/stream", "/error", "/untraced"} {
		reqCtx, cancel := context.WithCancel(t.Context())
		c.Request = httptest.NewRequestWithContext(reqCtx, http.MethodPost, "/v1/responses", nil)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, server.URL+path, http.NoBody)
		require.NoError(t, err)
		info.RetryIndex = idx
		if idx == 0 {
			info.EarlyResponses = &relaycommon.EarlyResponsesState{}
		} else {
			info.EarlyResponses = nil
		}
		resp, err := doRequest(c, req, info)
		cancel()
		require.NoError(t, err)
		if path == "/stream" {
			_, err = io.ReadAll(resp.Body)
			require.Error(t, err)
		} else if path == "/error" {
			require.Equal(t, http.StatusBadGateway, resp.StatusCode)
		}
		resp.Body.Close()
		require.Empty(t, c.GetString(common.UpstreamRequestIdKey))
	}
	require.Empty(t, recorder.Header().Get("X-CPA-Trace-Id"))
	lines := logs.String()
	require.Equal(t, 2, strings.Count(lines, "upstream_cpa_trace"))
	require.Contains(t, lines, routerID+" | upstream_cpa_trace channel_id=27 attempt=1 cpa_request_id="+first)
	require.Contains(t, lines, routerID+" | upstream_cpa_trace channel_id=27 attempt=2 cpa_request_id="+second)
	require.NotContains(t, lines, "123456789abcdef0")
	require.NotContains(t, lines, "untrusted header")
}
