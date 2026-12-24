package openai

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestResponsesToolOwnerRecordsOnlyDeliveredTerminals(t *testing.T) {
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })
	prior := model.DB
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "owners.sqlite")), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.ResponsesToolOwner{}))
	model.DB = db
	t.Cleanup(func() { model.DB = prior; sqlDB, _ := db.DB(); _ = sqlDB.Close() })
	sessionContext := func(w http.ResponseWriter, body string) *gin.Context {
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		c.Request.Header.Set("session_id", "session")
		common.SetContextKey(c, constant.ContextKeyUserId, 4)
		common.SetContextKey(c, constant.ContextKeyTokenId, 5)
		service.PrepareResponsesToolOwnership(c, []byte(body))
		return c
	}
	for _, stream := range []bool{false, true} {
		for _, failure := range []string{"", "write", "flush", "incomplete", "void"} {
			t.Run(fmt.Sprintf("stream=%t/failure=%s", stream, failure), func(t *testing.T) {
				id := fmt.Sprintf("call-%t-%s", stream, failure)
				writer := &responsesDeliveryWriter{ResponseRecorder: httptest.NewRecorder()}
				if failure == "write" {
					writer.writeErr = errors.New("disconnected")
				}
				if failure == "flush" {
					writer.flushErr = errors.New("disconnected")
				}
				var downstream http.ResponseWriter = writer
				if failure == "void" {
					downstream = httptest.NewRecorder()
				}
				c := sessionContext(downstream, `{"input":"start"}`)
				service.SetResponsesToolStore(c, true)
				info := &relaycommon.RelayInfo{RelayMode: relayconstant.RelayModeResponses, RelayFormat: types.RelayFormatOpenAIResponses, IsStream: stream, DisablePing: true, ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 151, UpstreamModelName: "test-model"}}
				status := "completed"
				if failure == "incomplete" {
					status = "incomplete"
				}
				body := fmt.Sprintf(`{"object":"response","id":"response-fixture","status":"%s","output":[{"type":"custom_tool_call","call_id":"%s","name":"do_work","input":"sample","status":"completed"}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`, status, id)
				ct := "application/json"
				if stream {
					body = "data: " + fmt.Sprintf(`{"type":"response.%s","response":%s}`, status, body) + "\n\ndata: [DONE]\n\n"
					ct = "text/event-stream"
				}
				resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {ct}}, Body: io.NopCloser(strings.NewReader(body))}
				_, _ = (&Adaptor{}).DoResponse(c, resp, info)
				follow := sessionContext(httptest.NewRecorder(), fmt.Sprintf(`{"input":[{"type":"custom_tool_call_output","call_id":"%s","output":"ok"}]}`, id))
				owner, err := service.ReferencedToolOwner(follow)
				require.NoError(t, err)
				if failure == "" {
					require.Equal(t, 151, owner)
				} else {
					require.Zero(t, owner)
				}
			})
		}
	}
}
