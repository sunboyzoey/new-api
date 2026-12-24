package middleware

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

const (
	responsesIngressTimeKey = "responses_ingress_time"
	responsesResultKey      = "responses_application_result"
)

type responsesApplicationResult struct {
	outcome string
	status  int
}

// BeginResponsesDownstreamStream reuses the request ingress timestamp once the
// body has identified the request as streaming. Never read a body just to log.
func BeginResponsesDownstreamStream(c *gin.Context) {
	if start := c.GetTime(responsesIngressTimeKey); !start.IsZero() {
		helper.BeginResponsesDownstreamFlush(c, start)
	}
}

// SetResponsesDownstreamResult retains bounded application facts only. The
// outer middleware adds the final HTTP status and downstream flush evidence.
func SetResponsesDownstreamResult(c *gin.Context, stream *relaycommon.StreamStatus, apiErr *types.NewAPIError) {
	if helper.ResponsesDownstreamFlushFor(c) == nil {
		return
	}
	result := responsesApplicationResult{}
	if apiErr == nil {
		apiErr = service.FinalRelayStreamError(stream)
	}
	if apiErr != nil {
		result.outcome, result.status = "failed", apiErr.StatusCode
		if apiErr.StatusCode == 499 && apiErr.GetErrorCode() == "client_disconnected" {
			result.outcome = "client_disconnected"
		}
	} else {
		snapshot := stream.OutcomeSnapshot()
		switch {
		case snapshot.EndReason == relaycommon.StreamEndReasonClientGone || snapshot.EndReason == relaycommon.StreamEndReasonPingFail:
			result.outcome, result.status = "client_disconnected", 499
		case snapshot.Response != relaycommon.ResponseOutcomeUnknown:
			result.outcome, result.status = string(snapshot.Response), http.StatusOK
		}
	}
	c.Set(responsesResultKey, result)
}

func logResponsesDownstreamFlush(c *gin.Context, panicked bool) {
	// Diagnostics must never replace a relay result, even if a writer panics.
	defer func() { _ = recover() }()
	tracker := helper.ResponsesDownstreamFlushFor(c)
	if tracker == nil {
		return
	}
	times := tracker.Snapshot(time.Now())
	httpStatus := c.Writer.Status()
	value, _ := c.Get(responsesResultKey)
	result, _ := value.(responsesApplicationResult)
	switch {
	case panicked:
		result = responsesApplicationResult{"failed", http.StatusInternalServerError}
	case result.outcome == "failed": // Keep the application's error, even after an SSE 200.
	case httpStatus >= http.StatusBadRequest && result.outcome == "":
		result = responsesApplicationResult{"failed", httpStatus}
	case times.Completed:
		result = responsesApplicationResult{"completed", http.StatusOK}
	case result.outcome == "client_disconnected" || c.Request.Context().Err() == context.Canceled:
		result = responsesApplicationResult{"client_disconnected", 499}
	case result.outcome != "":
	case c.Request.Context().Err() == context.DeadlineExceeded:
		result = responsesApplicationResult{"failed", http.StatusGatewayTimeout}
	default:
		result = responsesApplicationResult{"unknown", httpStatus}
	}
	attempts := c.GetStringSlice("use_channel")
	channels := make([]int, 0, len(attempts))
	for _, entry := range attempts {
		if id, err := strconv.Atoi(entry); err == nil {
			channels = append(channels, id)
		}
	}
	record := struct {
		helper.ResponsesDownstreamFlushTimes
		RequestID         string `json:"request_id"`
		Attempts          int    `json:"attempts"`
		AttemptedChannels []int  `json:"attempted_channels"`
		AppOutcome        string `json:"app_outcome"`
		AppStatus         int    `json:"app_status"`
		HTTPStatus        int    `json:"http_status"`
		HTTPCommitted     bool   `json:"http_committed"`
	}{
		ResponsesDownstreamFlushTimes: times,
		RequestID:                     c.GetString(common.RequestIdKey),
		Attempts:                      len(attempts),
		AttemptedChannels:             channels,
		AppOutcome:                    result.outcome,
		AppStatus:                     result.status,
		HTTPStatus:                    httpStatus,
		HTTPCommitted:                 c.Writer.Written(),
	}
	if data, err := common.Marshal(record); err == nil {
		logger.LogInfoBestEffort(c, "responses_downstream_flush_summary "+string(data))
	}
}
