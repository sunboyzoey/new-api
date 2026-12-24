package service

import (
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResponsesEstimateMediaLifetimeAndParity(t *testing.T) {
	oldCount, oldMedia, oldNonStream := constant.CountToken, constant.GetMediaToken, constant.GetMediaTokenNotStream
	constant.CountToken, constant.GetMediaToken, constant.GetMediaTokenNotStream = true, true, true
	t.Cleanup(func() {
		constant.CountToken, constant.GetMediaToken, constant.GetMediaTokenNotStream = oldCount, oldMedia, oldNonStream
	})
	const image = "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="
	for _, tc := range []struct {
		name, model, image    string
		stream, media, shared bool
	}{
		{"sized image", "gpt-4o", image, true, true, false},
		{"production model", "gpt-6.1-sol", image, true, true, false},
		{"nonstream", "gpt-4o", image, false, true, false},
		{"media disabled", "gpt-4o", image, true, false, false},
		{"invalid image", "gpt-4o", "data:image/png;base64,invalid", true, true, false},
		{"existing shared media", "gpt-4o", image, true, true, true},
		{"URL payload retained", "gpt-4o", "https://example.invalid/image.png", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			constant.GetMediaToken = tc.media
			var req dto.OpenAIResponsesRequest
			raw := fmt.Sprintf(`{"model":%q,"stream":%t,"max_output_tokens":42,"instructions":"Be brief","input":[{"role":"user","content":[{"type":"input_text","text":"Describe this"},{"type":"input_image","image_url":%q},{"type":"input_image","image_url":%q}]},{"type":"function_call","name":"read_file","arguments":"{}"},{"type":"function_call_output","output":"result"}]}`, tc.model, tc.stream, tc.image, tc.image)
			require.NoError(t, common.Unmarshal([]byte(raw), &req))
			var counts [2]int
			var errors [2]error
			for i := range 2 {
				c := &gin.Context{Request: httptest.NewRequest("POST", "/v1/responses", nil)}
				common.SetContextKey(c, constant.ContextKeyOriginalModel, tc.model)
				if tc.shared {
					_, err := LoadFileSource(c, types.NewFileSourceFromData(image, ""))
					require.NoError(t, err)
				}
				info := &relaycommon.RelayInfo{Request: &req, RelayFormat: types.RelayFormatOpenAIResponses, IsStream: tc.stream}
				meta := req.GetTokenCountMeta()
				if i == 0 {
					counts[i], errors[i] = CountRequestToken(c, meta, info)
				} else {
					counts[i], errors[i] = EstimateRequestToken(c, meta, info)
					if !tc.shared && tc.image != "https://example.invalid/image.png" {
						assert.Empty(t, meta.Files)
						assert.Empty(t, meta.CombineText)
						_, retained := c.Get(string(constant.ContextKeyFileSourcesToCleanup))
						assert.False(t, retained, "estimation-only media must not outlive estimation")
					} else {
						assert.Len(t, meta.Files, 2, "shared and URL media keep their original lifetime")
					}
					assert.Equal(t, 42, meta.MaxTokens)
				}
				if errors[i] == nil {
					assert.Equal(t, counts[i], common.GetContextKeyInt(c, constant.ContextKeyPromptTokens))
				}
				CleanupFileSources(c)
			}
			assert.Equal(t, counts[0], counts[1])
			if errors[0] == nil {
				require.NoError(t, errors[1])
				assert.Positive(t, counts[1])
			} else {
				require.EqualError(t, errors[1], errors[0].Error())
			}
			assert.Contains(t, string(req.Input), tc.image, "forwarded input is never cleared")
		})
	}
}
