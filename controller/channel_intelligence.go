package controller

import (
	"context"
	"errors"
	"net/http"
	"os"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
	"github.com/tidwall/gjson"
)

const channelIntelligenceTemplate = "pelican_channel_html_v5"

// SSE repeats metadata and output in addition to text deltas. Bound its wire
// representation separately from the final drawing (service.MaxPelicanSVGBytes).
const maxIntelligenceResponseBytes = 8 << 20

var errIntelligenceResponseTooLarge = errors.New("response_too_large")
var errIntelligenceResponseReadFailed = errors.New("response_read_failed")

const channelIntelligencePrompt = `不使用任何工具，也不要创建或修改文件，直接在回复中完成以下任务：

创建一个 HTML，内容是 SVG 绘制一个鹈鹕骑自行车的 2D 动画，你不需要任何测试，不要使用外部资产。

在一个 html 代码块中给出完整的 HTML 文件。

为便于完整展示，请使用一个内联 SVG，设置 xmlns、viewBox 和 preserveAspectRatio="xMidYMid meet"，并将鹈鹕、自行车和所有动画轨迹保持在 viewBox 内，四周留出空白。
使用 SVG 图形及 presentation attributes 绘图，不使用 JavaScript、CSS、外部资源或嵌入图片。动画使用 SVG 原生 animateTransform 旋转：将旋转部件放在独立的 g 中，使用 attributeName="transform"、type="rotate"、数字中心坐标、from="0 CX CY"、to="360 CX CY"、dur="2s"、repeatCount="indefinite"。车轮辐条和踏板连续转动，车架和背景保持静止。如需腿部轮廓动画，仅在 path 内使用 animate 修改 d，values 使用命令数量一致的绝对 M/L/Q/C 路径，不使用其他动画类型。
HTML 的 body 只包含这一幅 SVG。只输出完整 HTML 的代码块，不附加解释。`

type channelIntelligenceOptions struct {
	Model           string `json:"model"`
	ReasoningEffort string `json:"reasoning_effort"`
	Endpoint        string `json:"endpoint"`
	TimeoutSeconds  int    `json:"-"`
}

func (options *channelIntelligenceOptions) normalize(channel *model.Channel) error {
	options.Model = strings.TrimSpace(options.Model)
	if options.Model == "" || !slices.Contains(channel.GetModels(), options.Model) {
		return errors.New("Choose a model configured on this channel")
	}
	if !slices.Contains([]string{"", "none", "minimal", "low", "medium", "high", "xhigh", "max"}, options.ReasoningEffort) {
		return errors.New("Invalid reasoning effort")
	}
	if options.Endpoint == "" || options.Endpoint == "auto" {
		options.Endpoint = normalizeChannelTestEndpoint(channel, "")
		if options.Endpoint == "" {
			options.Endpoint = string(constant.EndpointTypeOpenAI)
		}
	}
	if options.Endpoint != string(constant.EndpointTypeOpenAI) && options.Endpoint != string(constant.EndpointTypeOpenAIResponse) {
		return errors.New("Choose Chat Completions or Responses")
	}
	return nil
}

func (options channelIntelligenceOptions) request(channel *model.Channel) dto.Request {
	// Streaming also supports providers that require stream=true. The fixed
	// output budget is server-owned and cannot be increased by the caller.
	request := buildTestRequest(options.Model, options.Endpoint, channel, true)
	switch request := request.(type) {
	case *dto.OpenAIResponsesRequest:
		request.Input = []byte(strconv.Quote(channelIntelligencePrompt))
		request.MaxOutputTokens = lo.ToPtr(uint(8192))
		if options.ReasoningEffort != "" {
			request.Reasoning = &dto.Reasoning{Effort: options.ReasoningEffort}
		}
	case *dto.GeneralOpenAIRequest:
		request.Messages = []dto.Message{{Role: "user", Content: channelIntelligencePrompt}}
		request.MaxTokens = nil
		request.MaxCompletionTokens = lo.ToPtr(uint(8192))
		request.ReasoningEffort = options.ReasoningEffort
	}
	return request
}

func StartChannelIntelligenceTest(c *gin.Context) {
	channelID, err := strconv.Atoi(c.Param("id"))
	if err != nil || channelID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid channel ID"})
		return
	}
	var options channelIntelligenceOptions
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4096)
	if err := common.DecodeJson(c.Request.Body, &options); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid intelligence test request"})
		return
	}
	channel, err := model.GetChannelById(channelID, true)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "Channel not found"})
		return
	}
	if err := options.normalize(channel); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": err.Error()})
		return
	}
	userID := c.GetInt("id")
	if userID <= 0 {
		c.JSON(http.StatusUnauthorized, gin.H{"success": false, "message": "Unauthorized"})
		return
	}
	group, err := model.GetUserGroup(userID, false)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Test account unavailable"})
		return
	}
	row := channelIntelligenceResult{
		ChannelID: channelID, ChannelName: channel.Name, Model: options.Model,
		Endpoint: options.Endpoint, ReasoningEffort: options.ReasoningEffort,
		TemplateVersion: channelIntelligenceTemplate,
	}
	if err := intelligenceHistory.start(&row); err != nil {
		if errors.Is(err, errIntelligenceBusy) {
			c.JSON(http.StatusConflict, gin.H{"success": false, "message": err.Error()})
		} else {
			common.SysError("intelligence test history could not be saved")
			c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Local test history unavailable"})
		}
		return
	}
	// This bounded job outlives the POST request and the dialog. Its initial
	// record is durable before any upstream request is made.
	go runChannelIntelligenceTest(intelligenceHistory, row, channel, options, userID, group)
	c.JSON(http.StatusAccepted, gin.H{"success": true, "data": row})
}

func runChannelIntelligenceTest(history *channelIntelligenceHistory, row channelIntelligenceResult, channel *model.Channel, options channelIntelligenceOptions, userID int, group string) (completedRow channelIntelligenceResult) {
	defer func() {
		if recover() != nil {
			common.SysError("intelligence test panic: " + string(debug.Stack()))
			row.Status, row.Error = "failed", "Internal test error"
			row.Output, row.SVG = "", ""
		}
		if err := history.finish(row); err != nil {
			common.SysError("intelligence test history could not be finalized: " + row.ID)
		}
		completedRow = row
	}()
	row.Status = "failed"
	timeout := options.TimeoutSeconds
	if timeout < 30 || timeout > 180 {
		timeout = 180
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout)*time.Second)
	defer cancel()
	request := options.request(channel)
	result := testChannelWithProbe(ctx, channel, userID, options.Model, options.Endpoint, true, &channelProbe{Group: group, Request: request})
	switch request := request.(type) {
	case *dto.OpenAIResponsesRequest:
		row.UpstreamModel = request.Model
	case *dto.GeneralOpenAIRequest:
		row.UpstreamModel = request.Model
	}
	if result.localErr != nil || result.newAPIError != nil {
		// Provider messages can echo credentials. Persist only a stable error
		// code; the existing channel-test diagnostics retain operational context.
		row.Error = "Upstream test failed"
		if result.newAPIError != nil {
			row.Error += ": " + string(result.newAPIError.GetErrorCode())
		}
		if errors.Is(result.localErr, errIntelligenceResponseTooLarge) {
			row.Error = errIntelligenceResponseTooLarge.Error()
		} else if errors.Is(result.localErr, errIntelligenceResponseReadFailed) {
			row.Error = errIntelligenceResponseReadFailed.Error()
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			row.Error = "Test timed out"
		}
		return
	}
	output, err := intelligenceResponseText(result.responseBody)
	if err != nil {
		row.Error = err.Error()
		return
	}
	key := channel.Key
	if result.context != nil {
		key = common.GetContextKeyString(result.context, constant.ContextKeyChannelKey)
	}
	if pelicanCredentialEcho(output, key) {
		row.Error = "The output contained sensitive credentials and was discarded"
		return
	}
	if len(output) > service.MaxPelicanSVGBytes {
		row.Error = "output_too_large"
		return
	}
	row.Output = output
	row.SVG, err = service.PelicanDrawingFromHTML(output)
	if err != nil {
		row.Error = err.Error()
		return
	}
	row.Status, row.Error = "pending_review", ""
	return
}

// Responses and Chat SSE both carry text deltas. A successful HTTP status is
// insufficient: truncated streams and token-limited output are not completed
// drawings. Tool/reasoning events never become visible drawing text.
func intelligenceResponseText(body []byte) (string, error) {
	if len(body) > maxIntelligenceResponseBytes {
		return "", errIntelligenceResponseTooLarge
	}
	if gjson.ValidBytes(body) {
		response := gjson.ParseBytes(body)
		if response.Get("status").String() == "incomplete" || response.Get("choices.0.finish_reason").String() == "length" {
			return "", errors.New("truncated_output")
		}
		text := pelicanResponseText(body)
		if len(text) > service.MaxPelicanSVGBytes {
			return "", errors.New("output_too_large")
		}
		return text, nil
	}
	var output strings.Builder
	completed := false
	for line := range strings.SplitSeq(string(body), "\n") {
		data, ok := strings.CutPrefix(strings.TrimSpace(line), "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			completed = true
			continue
		}
		if !gjson.Valid(data) {
			return "", errors.New("invalid_response")
		}
		event := gjson.Parse(data)
		switch event.Get("type").String() {
		case "response.output_text.delta":
			output.WriteString(event.Get("delta").String())
		case "response.completed":
			completed = true
			if output.Len() == 0 {
				output.WriteString(pelicanResponseText([]byte(event.Get("response").Raw)))
			}
		case "response.failed", "response.incomplete", "error":
			return "", errors.New("truncated_output")
		default:
			if event.Get("choices.0.finish_reason").String() == "length" {
				return "", errors.New("truncated_output")
			}
			output.WriteString(event.Get("choices.0.delta.content").String())
		}
		if output.Len() > service.MaxPelicanSVGBytes {
			return "", errors.New("output_too_large")
		}
	}
	if !completed {
		return "", errors.New("truncated_output")
	}
	return output.String(), nil
}

func GetChannelIntelligenceHistory(c *gin.Context) {
	channelID, err := strconv.Atoi(c.Param("id"))
	before := c.Query("before")
	if err != nil || channelID <= 0 || (before != "" && !intelligenceRecordID.MatchString(before)) {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid history request"})
		return
	}
	rows, next, err := intelligenceHistory.list(channelID, before)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Local test history unavailable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": gin.H{"items": rows, "next_before": next}})
}

func GetChannelIntelligenceResult(c *gin.Context) {
	channelID, err := strconv.Atoi(c.Param("id"))
	if err != nil || channelID <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid channel ID"})
		return
	}
	row, err := intelligenceHistory.read(channelID, c.Param("test_id"))
	if errors.Is(err, os.ErrNotExist) {
		c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "Test result not found"})
		return
	}
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"success": false, "message": "Local test history unavailable"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "data": row})
}
