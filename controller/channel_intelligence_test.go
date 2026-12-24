package controller

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestChannelIntelligenceDurableHistory(t *testing.T) {
	history := &channelIntelligenceHistory{dir: t.TempDir()}
	row := channelIntelligenceResult{ChannelID: 7, Model: "drawing-model", ReasoningEffort: "high"}
	require.NoError(t, history.start(&row))
	assert.ErrorIs(t, history.start(&channelIntelligenceResult{ChannelID: 7}), errIntelligenceBusy)
	second := channelIntelligenceResult{ChannelID: 8}
	require.NoError(t, history.start(&second))
	assert.ErrorIs(t, history.start(&channelIntelligenceResult{ChannelID: 9}), errIntelligenceBusy)
	current, err := history.read(7, row.ID)
	require.NoError(t, err)
	assert.Equal(t, "running", current.Status)

	// A fresh gateway process sees the durable in-flight record as interrupted.
	restarted := &channelIntelligenceHistory{dir: history.dir}
	interrupted, err := restarted.read(7, row.ID)
	require.NoError(t, err)
	assert.Equal(t, "interrupted", interrupted.Status)

	row.Status, row.Output, row.SVG = "pending_review", "private original output", "validated drawing"
	require.NoError(t, history.finish(row))
	saved, err := restarted.read(7, row.ID)
	require.NoError(t, err)
	assert.Equal(t, row.Output, saved.Output)
	assert.Equal(t, row.SVG, saved.SVG)
	assert.Equal(t, "high", saved.ReasoningEffort)
	assert.Equal(t, "pending_review", saved.Status)
	assert.GreaterOrEqual(t, saved.FinishedAt, saved.StartedAt)
	rows, next, err := restarted.list(7, "")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Empty(t, rows[0].Output)
	assert.Empty(t, rows[0].SVG)
	assert.Empty(t, next)
	_, err = restarted.read(8, row.ID)
	assert.ErrorIs(t, err, os.ErrNotExist)
	_, err = restarted.read(7, "../../outside")
	assert.ErrorIs(t, err, os.ErrNotExist)
	info, err := os.Stat(history.directory(7))
	require.NoError(t, err)
	assert.Zero(t, info.Mode().Perm()&0077)
}

func TestChannelIntelligenceHistoryPagination(t *testing.T) {
	history := &channelIntelligenceHistory{dir: t.TempDir()}
	for i := range 23 {
		row := channelIntelligenceResult{
			ChannelID: 12, ID: fmt.Sprintf("%013d-%032x", 1700000000000+i, i),
			Status: "failed", Model: fmt.Sprintf("model-%d", i),
		}
		require.NoError(t, history.saveLocked(row))
	}
	rows, next, err := history.list(12, "")
	require.NoError(t, err)
	require.Len(t, rows, 20)
	assert.Equal(t, "model-22", rows[0].Model)
	require.NotEmpty(t, next)
	older, next, err := history.list(12, next)
	require.NoError(t, err)
	require.Len(t, older, 3)
	assert.Equal(t, "model-2", older[0].Model)
	assert.Equal(t, "model-0", older[2].Model)
	assert.Empty(t, next)
	empty, _, err := history.list(13, "")
	require.NoError(t, err)
	assert.Empty(t, empty)
}

func TestChannelIntelligenceRequestOptions(t *testing.T) {
	for _, endpoint := range []string{string(constant.EndpointTypeOpenAI), string(constant.EndpointTypeOpenAIResponse)} {
		t.Run(endpoint, func(t *testing.T) {
			channel := &model.Channel{Type: constant.ChannelTypeOpenAI, Models: "model-a,model-b"}
			options := channelIntelligenceOptions{Model: "model-b", Endpoint: endpoint, ReasoningEffort: "high"}
			require.NoError(t, options.normalize(channel))
			encoded, err := common.Marshal(options.request(channel))
			require.NoError(t, err)
			assert.Equal(t, "model-b", gjson.GetBytes(encoded, "model").String())
			assert.True(t, gjson.GetBytes(encoded, "stream").Bool())
			if endpoint == string(constant.EndpointTypeOpenAIResponse) {
				assert.Equal(t, "high", gjson.GetBytes(encoded, "reasoning.effort").String())
				assert.Equal(t, int64(8192), gjson.GetBytes(encoded, "max_output_tokens").Int())
				assert.Contains(t, gjson.GetBytes(encoded, "input").String(), "鹈鹕骑自行车")
			} else {
				assert.Equal(t, "high", gjson.GetBytes(encoded, "reasoning_effort").String())
				assert.Equal(t, int64(8192), gjson.GetBytes(encoded, "max_completion_tokens").Int())
				assert.Contains(t, gjson.GetBytes(encoded, "messages.0.content").String(), "鹈鹕骑自行车")
			}
		})
	}
	for _, options := range []channelIntelligenceOptions{
		{Model: "not-configured"}, {Model: "model", ReasoningEffort: "unbounded"}, {Model: "model", Endpoint: "embedding"},
	} {
		assert.Error(t, options.normalize(&model.Channel{Models: "model"}))
	}
	options := channelIntelligenceOptions{Model: "model", Endpoint: "auto"}
	require.NoError(t, options.normalize(&model.Channel{Type: constant.ChannelTypeCodex, Models: "model"}))
	assert.Equal(t, string(constant.EndpointTypeOpenAIResponse), options.Endpoint)
}

func TestChannelIntelligenceStreamCompletion(t *testing.T) {
	longText := strings.Repeat("drawing", 1500)
	delta, err := common.Marshal(map[string]any{"type": "response.output_text.delta", "delta": longText})
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		body string
		want string
		err  string
	}{
		{"complete response beyond stream log limit", "data: " + string(delta) + "\n\ndata: {\"type\":\"response.completed\"}\n\n", longText, ""},
		{"chat text", "data: {\"choices\":[{\"delta\":{\"content\":\"drawing\"}}]}\n\ndata: [DONE]\n\n", "drawing", ""},
		{"incomplete response", "data: " + string(delta) + "\n\n", "", "truncated_output"},
		{"token limit", "data: {\"choices\":[{\"finish_reason\":\"length\"}]}\n\ndata: [DONE]\n", "", "truncated_output"},
		{"malformed stream", "data: {broken}\n\n", "", "invalid_response"},
		{"failed response", "data: {\"type\":\"response.failed\"}\n\n", "", "truncated_output"},
		{"nonstream fallback", `{"status":"completed","output":[{"content":[{"type":"output_text","text":"drawing"}]}]}`, "drawing", ""},
		{"large SSE envelope with small drawing", ": " + strings.Repeat(" ", 1<<20) + "\n\ndata: " + string(delta) + "\n\ndata: {\"type\":\"response.completed\"}\n\n", longText, ""},
		{"oversized body", strings.Repeat("x", (8<<20)+1), "", "response_too_large"},
		{"oversized drawing", "data: {\"type\":\"response.output_text.delta\",\"delta\":\"" + strings.Repeat("x", 60*1024+1) + "\"}\n\ndata: {\"type\":\"response.completed\"}\n\n", "", "output_too_large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text, err := intelligenceResponseText([]byte(tc.body))
			if tc.err != "" {
				require.EqualError(t, err, tc.err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, text)
		})
	}
}

func TestChannelIntelligenceHistoryHTTP(t *testing.T) {
	original := intelligenceHistory
	intelligenceHistory = &channelIntelligenceHistory{dir: t.TempDir()}
	t.Cleanup(func() { intelligenceHistory = original })
	router := gin.New()
	router.GET("/channel/:id/tests", GetChannelIntelligenceHistory)
	router.GET("/channel/:id/tests/:test_id", GetChannelIntelligenceResult)
	for _, tc := range []struct {
		path string
		code int
	}{
		{"/channel/1/tests", http.StatusOK},
		{"/channel/0/tests", http.StatusBadRequest},
		{"/channel/1/tests?before=invalid", http.StatusBadRequest},
		{"/channel/1/tests/not-a-record", http.StatusNotFound},
	} {
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, tc.path, nil))
		assert.Equal(t, tc.code, recorder.Code, tc.path)
	}
}

func TestChannelIntelligenceGeneratesAndPersistsDrawing(t *testing.T) {
	for _, tc := range []struct {
		name          string
		envelopeBytes int
		interrupted   bool
		wantError     string
	}{
		{name: "small drawing"},
		{name: "SSE envelope beyond one MiB", envelopeBytes: 1 << 20},
		{name: "SSE envelope beyond eight MiB", envelopeBytes: 8 << 20, wantError: "response_too_large"},
		{name: "interrupted response", interrupted: true, wantError: "response_read_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			originalTimeout := constant.StreamingTimeout
			constant.StreamingTimeout = 10
			t.Cleanup(func() { constant.StreamingTimeout = originalTimeout })
			db := setupModelListControllerTestDB(t)
			require.NoError(t, db.AutoMigrate(&model.Log{}))
			user := model.User{Username: "drawing-admin", Group: "default", Role: common.RoleRootUser, Status: common.UserStatusEnabled, Quota: 1000000}
			require.NoError(t, db.Create(&user).Error)
			ratio_setting.InitRatioSettings()
			service.InitHttpClient()
			requests := make(chan []byte, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := common.DecodeJson(r.Body, &body); err != nil {
					http.Error(w, "invalid body", http.StatusBadRequest)
					return
				}
				encoded, err := common.Marshal(body)
				if err != nil {
					http.Error(w, "invalid body", http.StatusBadRequest)
					return
				}
				requests <- encoded
				w.Header().Set("Content-Type", "text/event-stream")
				if tc.interrupted {
					w.Header().Set("Content-Length", "100")
					_, _ = w.Write([]byte("data: "))
					return
				}
				if tc.envelopeBytes > 0 {
					_, _ = fmt.Fprint(w, strings.Repeat(": heartbeat\n\n", tc.envelopeBytes/13+1))
				}
				chunk, err := common.Marshal(map[string]any{
					"id": "chatcmpl-drawing", "model": "fixture-upstream", "object": "chat.completion.chunk",
					"choices": []any{map[string]any{"index": 0, "delta": map[string]string{"content": pelicanHTMLFixture}, "finish_reason": "stop"}},
					"usage":   map[string]int{"prompt_tokens": 20, "completion_tokens": 40, "total_tokens": 60},
				})
				if err != nil {
					return
				}
				fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
			}))
			defer server.Close()
			mapping := `{"gpt-4o-mini":"fixture-upstream"}`
			channel := model.Channel{Id: 78, Type: constant.ChannelTypeOpenAI, Name: "Drawing fixture", Key: "fixture-key", BaseURL: &server.URL, Models: "gpt-4o-mini", ModelMapping: &mapping}
			history := &channelIntelligenceHistory{dir: t.TempDir()}
			row := channelIntelligenceResult{ChannelID: channel.Id, Model: "gpt-4o-mini", ReasoningEffort: "high"}
			require.NoError(t, history.start(&row))
			options := channelIntelligenceOptions{Model: "gpt-4o-mini", Endpoint: string(constant.EndpointTypeOpenAI), ReasoningEffort: "high"}
			runChannelIntelligenceTest(history, row, &channel, options, user.Id, "default")
			saved, err := history.read(channel.Id, row.ID)
			require.NoError(t, err)
			if tc.wantError != "" {
				assert.Equal(t, "failed", saved.Status)
				assert.Equal(t, tc.wantError, saved.Error)
				assert.Empty(t, saved.Output)
				assert.Empty(t, saved.SVG)
				return
			}
			require.Equal(t, "pending_review", saved.Status, saved.Error)
			assert.Equal(t, pelicanHTMLFixture, saved.Output)
			assert.Contains(t, saved.SVG, "animateTransform")
			assert.Equal(t, "fixture-upstream", saved.UpstreamModel)
			select {
			case body := <-requests:
				assert.Equal(t, "fixture-upstream", gjson.GetBytes(body, "model").String())
				assert.Equal(t, "high", gjson.GetBytes(body, "reasoning_effort").String())
				assert.Contains(t, gjson.GetBytes(body, "messages.0.content").String(), "鹈鹕骑自行车")
			default:
				t.Fatal("expected a drawing request to the selected channel")
			}
		})
	}
}

func TestChannelIntelligenceScheduleLifecycle(t *testing.T) {
	history := &channelIntelligenceHistory{dir: t.TempDir()}
	schedules := &channelIntelligenceSchedules{history: history}
	rule := channelIntelligenceRule{ID: "rule-a", Revision: "v1", ChannelID: 7, Model: "model-a", Endpoint: "auto", Enabled: true, IntervalMinutes: 360, TimeoutSeconds: 180, FailureThreshold: 2, HistoryLimit: 10, NextRunAt: 100}
	channel := &model.Channel{Models: "model-a"}
	for _, minutes := range []int{1, 29, 10081} {
		shortOrLong := rule
		shortOrLong.IntervalMinutes = minutes
		require.NoError(t, shortOrLong.validate(channel))
		assert.GreaterOrEqual(t, shortOrLong.nextRun(100), int64(100+minutes*60))
	}
	hugeInterval := rule
	hugeInterval.IntervalMinutes = math.MaxInt
	require.NoError(t, hugeInterval.validate(channel))
	assert.Equal(t, int64(math.MaxInt64), hugeInterval.nextRun(100))

	require.NoError(t, rule.validate(channel))
	for _, mutate := range []func(*channelIntelligenceRule){
		func(r *channelIntelligenceRule) { r.Model = "missing" },
		func(r *channelIntelligenceRule) { r.IntervalMinutes = 0 },
		func(r *channelIntelligenceRule) { r.TimeoutSeconds = 181 },
		func(r *channelIntelligenceRule) { r.FailureThreshold = -1 },
		func(r *channelIntelligenceRule) { r.HistoryLimit = 9 },
		func(r *channelIntelligenceRule) { r.Endpoint = "invalid" },
	} {
		invalid := rule
		mutate(&invalid)
		assert.Error(t, invalid.validate(channel))
	}
	disabled := rule
	disabled.ID, disabled.Enabled = "disabled", false
	require.NoError(t, schedules.saveLocked([]channelIntelligenceRule{rule, disabled}))
	due, err := schedules.takeDue(100, true)
	require.NoError(t, err)
	assert.Empty(t, due, "startup skips missed runs")
	rules, err := schedules.loadLocked()
	require.NoError(t, err)
	require.Len(t, rules, 2)
	next := rules[0].NextRunAt
	assert.GreaterOrEqual(t, next, int64(100+360*60))
	assert.Less(t, next, int64(100+360*60+60))
	due, err = schedules.takeDue(next-1, false)
	require.NoError(t, err)
	assert.Empty(t, due)
	due, err = schedules.takeDue(next, false)
	require.NoError(t, err)
	require.Len(t, due, 1)
	assert.Equal(t, rule.ID, due[0].ID)
	due, err = schedules.takeDue(next, false)
	require.NoError(t, err)
	assert.Empty(t, due, "cursor is advanced before dispatch")
	for i, status := range []string{"failed", "failed", "failed", "pending_review", "failed", "failed"} {
		alert, err := schedules.recordCompletion(rule, channelIntelligenceResult{ID: "result", StartedAt: 123, Status: status})
		require.NoError(t, err)
		assert.Equal(t, i == 1 || i == 5, alert)
	}
	stale := rule
	stale.Revision = "old"
	alert, err := schedules.recordCompletion(stale, channelIntelligenceResult{Status: "failed"})
	require.NoError(t, err)
	assert.False(t, alert)
	schedules.pause(stale, "stale")
	rules, err = schedules.loadLocked()
	require.NoError(t, err)
	assert.True(t, rules[0].Enabled)
	schedules.pause(rule, "Channel unavailable or disabled")
	rules, err = schedules.loadLocked()
	require.NoError(t, err)
	assert.False(t, rules[0].Enabled)
	assert.Zero(t, rules[0].NextRunAt)
	assert.Equal(t, "result", rules[0].LastResultID)
	assert.Equal(t, 2, rules[0].ConsecutiveFailures)
	info, err := os.Stat(history.dir + "/schedules.json")
	require.NoError(t, err)
	assert.Zero(t, info.Mode().Perm()&0077)
}

func TestChannelIntelligenceScheduleRetention(t *testing.T) {
	history := &channelIntelligenceHistory{dir: t.TempDir()}
	for i := range 14 {
		row := channelIntelligenceResult{ID: fmt.Sprintf("%013d-%032x", 1700000000000+i, i), ChannelID: 7, Source: "scheduled", RuleID: "rule-a", Status: "failed"}
		if i == 0 {
			row.Source = "manual"
		}
		if i == 1 {
			row.RuleID = "other"
		}
		require.NoError(t, history.saveLocked(row))
	}
	require.NoError(t, os.WriteFile(history.directory(7)+"/unrelated.tmp", []byte("keep"), 0600))
	require.NoError(t, history.pruneScheduled(7, "rule-a", 10))
	rows, _, err := history.list(7, "")
	require.NoError(t, err)
	require.Len(t, rows, 12)
	assert.Equal(t, "manual", rows[11].Source)
	assert.Equal(t, "other", rows[10].RuleID)
	assert.Equal(t, fmt.Sprintf("%013d-%032x", 1700000000004, 4), rows[9].ID)
	_, err = os.Stat(history.directory(7) + "/unrelated.tmp")
	require.NoError(t, err)
}

func TestChannelIntelligenceScheduleHTTP(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.Create(&model.Channel{Id: 42, Type: constant.ChannelTypeOpenAI, Name: "fixture", Models: "model-a"}).Error)
	original := intelligenceSchedules
	intelligenceSchedules = &channelIntelligenceSchedules{history: &channelIntelligenceHistory{dir: t.TempDir()}}
	t.Cleanup(func() { intelligenceSchedules = original })
	engine := gin.New()
	engine.Use(func(c *gin.Context) { c.Set("id", 7); c.Next() })
	engine.PUT("/channel/:id/schedules", SaveChannelIntelligenceSchedule)
	engine.GET("/channel/:id/schedules", GetChannelIntelligenceSchedules)
	engine.DELETE("/channel/:id/schedules/:rule_id", DeleteChannelIntelligenceSchedule)
	request := httptest.NewRecorder()
	engine.ServeHTTP(request, httptest.NewRequest(http.MethodPut, "/channel/42/schedules", strings.NewReader(`{"model":"model-a","endpoint":"auto","enabled":true,"interval_minutes":360,"timeout_seconds":180,"failure_threshold":2,"history_limit":100,"owner_id":999,"next_run_at":1,"last_result_id":"forged","consecutive_failures":20}`)))
	require.Equal(t, http.StatusOK, request.Code, request.Body.String())
	data := gjson.Get(request.Body.String(), "data")
	id := data.Get("id").String()
	require.NotEmpty(t, id)
	assert.Equal(t, int64(7), data.Get("owner_id").Int())
	assert.Empty(t, data.Get("last_result_id").String())
	assert.Zero(t, data.Get("consecutive_failures").Int())
	assert.Greater(t, data.Get("next_run_at").Int(), int64(1))
	request = httptest.NewRecorder()
	engine.ServeHTTP(request, httptest.NewRequest(http.MethodGet, "/channel/42/schedules", nil))
	require.Equal(t, http.StatusOK, request.Code)
	assert.Len(t, gjson.Get(request.Body.String(), "data.items").Array(), 1)
	request = httptest.NewRecorder()
	engine.ServeHTTP(request, httptest.NewRequest(http.MethodDelete, "/channel/43/schedules/"+id, nil))
	assert.Equal(t, http.StatusNotFound, request.Code)
	request = httptest.NewRecorder()
	engine.ServeHTTP(request, httptest.NewRequest(http.MethodDelete, "/channel/42/schedules/"+id, nil))
	require.Equal(t, http.StatusOK, request.Code)
	rules, err := intelligenceSchedules.loadLocked()
	require.NoError(t, err)
	assert.Empty(t, rules)
}
