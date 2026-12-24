package relay

import (
	"fmt"
	"io"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaychannel "github.com/QuantumNous/new-api/relay/channel"
	openaichannel "github.com/QuantumNous/new-api/relay/channel/openai"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// PrepareResponsesRequest applies the same model, conversion and channel rules
// for HTTP and WebSocket requests. The caller closes closer after the attempt;
// passthrough bodies remain owned by the incoming request's BodyStorage.
// The returned adaptor retains route/conversion state for DoRequest/DoResponse.
func PrepareResponsesRequest(c *gin.Context, info *relaycommon.RelayInfo, req *dto.OpenAIResponsesRequest) (relaychannel.Adaptor, common.ReplayableBody, io.Closer, *types.NewAPIError) {
	if c.GetBool("responses_input_released") {
		// Restore only the released input for a subsequent attempt. Keep model,
		// reasoning and all pricing metadata exactly as the previous path left
		// them; billing preparation must not be repeated on channel retries.
		storage, err := common.GetBodyStorage(c)
		if err != nil {
			return nil, nil, nil, types.NewError(err, types.ErrorCodeReadRequestBodyFailed, types.ErrOptionWithSkipRetry())
		}
		reader, err := storage.NewReader()
		if err != nil {
			return nil, nil, nil, types.NewError(err, types.ErrorCodeReadRequestBodyFailed, types.ErrOptionWithSkipRetry())
		}
		var restored struct {
			Input common.RawMessage `json:"input"`
		}
		err = common.DecodeJson(reader, &restored)
		_ = reader.Close()
		if err == nil && restored.Input == nil {
			err = fmt.Errorf("cached Responses request is missing input")
		}
		if err != nil {
			return nil, nil, nil, types.NewError(err, types.ErrorCodeReadRequestBodyFailed, types.ErrOptionWithSkipRetry())
		}
		req.Input = restored.Input
		c.Set("responses_input_released", false)
	}
	info.InitChannelMeta(c)
	info.ResponsesExternalTool = false
	service.SetResponsesToolStore(c, service.ResponsesStorePermitted(gjson.ParseBytes(req.Store)))
	if info.RelayMode == relayconstant.RelayModeResponsesCompact &&
		!common.SupportsResponsesCompact(info.ChannelType, info.ApiType) {
		return nil, nil, nil, types.NewErrorWithStatusCode(
			fmt.Errorf("unsupported endpoint %q for api type %d", "/v1/responses/compact", info.ApiType),
			types.ErrorCodeInvalidRequest,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}

	passthrough := model_setting.GetGlobalSettings().PassThroughRequestEnabled || info.ChannelSetting.PassThroughBodyEnabled
	var request *dto.OpenAIResponsesRequest
	if passthrough {
		// This path only changes top-level model/previous-ID strings. The
		// payload is replayed from BodyStorage; no converter mutates its JSON.
		copy := *req
		request = &copy
	} else {
		var err error
		request, err = common.DeepCopy(req)
		if err != nil {
			return nil, nil, nil, types.NewError(fmt.Errorf("failed to copy responses request: %w", err), types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
		}
	}
	if request.PreviousResponseID != "" || gjson.ParseBytes(request.Conversation).Type != gjson.Null {
		common.SetContextKey(c, constant.ContextKeyResponsesBoundHistory, true)
	}
	info.ResponsePreviousAlias = ""
	resolvedPrevious, aliasErr := service.ResolveEarlyResponseAlias(info.UserId, info.ChannelId, request.PreviousResponseID)
	if aliasErr != nil {
		return nil, nil, nil, types.NewErrorWithStatusCode(aliasErr, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	if resolvedPrevious != request.PreviousResponseID {
		info.ResponsePreviousAlias = request.PreviousResponseID
		request.PreviousResponseID = resolvedPrevious
	}
	if err := helper.ModelMappedHelper(c, info, request); err != nil {
		return nil, nil, nil, types.NewError(err, types.ErrorCodeChannelModelMappedError, types.ErrOptionWithSkipRetry())
	}
	if err := helper.ApplyReasoningModelSuffix(c, info, request); err != nil {
		return nil, nil, nil, newConvertRequestFailedError(c, info, err)
	}

	adaptor := GetAdaptor(info.ApiType)
	if adaptor == nil {
		return nil, nil, nil, types.NewError(fmt.Errorf("invalid api type: %d", info.ApiType), types.ErrorCodeInvalidApiType, types.ErrOptionWithSkipRetry())
	}
	adaptor.Init(info)
	if passthrough {
		storage, err := common.GetBodyStorage(c)
		if err != nil {
			return nil, nil, nil, types.NewError(err, types.ErrorCodeReadRequestBodyFailed, types.ErrOptionWithSkipRetry())
		}
		if info.ResponsePreviousAlias != "" || service.HasResponsesToolReplayInput(c, info.ChannelId) {
			raw, err := storage.Bytes()
			if err != nil {
				return nil, nil, nil, types.NewError(err, types.ErrorCodeReadRequestBodyFailed, types.ErrOptionWithSkipRetry())
			}
			if info.ResponsePreviousAlias != "" {
				raw, err = sjson.SetBytes(raw, "previous_response_id", resolvedPrevious)
				if err != nil {
					return nil, nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
				}
			} else if restored, ok := service.RestoreResponsesToolCalls(c, info.ChannelId, raw); ok {
				raw = restored
			} else {
				body := common.NewReplayableBodyReader(storage)
				return adaptor, body, io.NopCloser(body), nil
			}
			body, closer, err := relaycommon.NewOutboundJSONBody(raw)
			if err != nil {
				return nil, nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
			}
			return adaptor, body, closer, nil
		}
		body := common.NewReplayableBodyReader(storage)
		return adaptor, body, io.NopCloser(body), nil
	}

	convertedRequest, err := adaptor.ConvertOpenAIResponsesRequest(c, info, *request)
	if err != nil {
		return nil, nil, nil, newConvertRequestFailedError(c, info, err)
	}
	relaycommon.AppendRequestConversionFromRequest(info, convertedRequest)
	jsonData, err := common.Marshal(convertedRequest)
	if err != nil {
		return nil, nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	jsonData, err = relaycommon.RemoveDisabledFields(jsonData, info.ChannelOtherSettings, info.ChannelSetting.PassThroughBodyEnabled)
	if err != nil {
		return nil, nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	if len(info.ParamOverride) > 0 {
		jsonData, err = relaycommon.ApplyParamOverrideWithRelayInfo(jsonData, info)
		if err != nil {
			return nil, nil, nil, newAPIErrorFromParamOverride(err)
		}
	}

	service.SetResponsesToolStore(c, service.ResponsesStorePermitted(gjson.GetBytes(jsonData, "store")))
	info.ResponsesExternalTool = !openaichannel.ResponsesToolsReplaySafe(gjson.GetBytes(jsonData, "tools"))

	// Param overrides must not forward a gateway alias to an upstream.
	finalPrevious := gjson.GetBytes(jsonData, "previous_response_id").String()
	if finalPrevious != "" || gjson.GetBytes(jsonData, "conversation").Type != gjson.Null {
		common.SetContextKey(c, constant.ContextKeyResponsesBoundHistory, true)
	}
	// Another gateway can use the same public ID prefix. A value we already
	// resolved belongs to the upstream and must reach it unchanged.
	if finalPrevious != resolvedPrevious {
		info.ResponsePreviousAlias = ""
		resolvedFinal, err := service.ResolveEarlyResponseAlias(info.UserId, info.ChannelId, finalPrevious)
		if err != nil {
			return nil, nil, nil, types.NewErrorWithStatusCode(err, types.ErrorCodeInvalidRequest, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
		}
		if resolvedFinal != finalPrevious {
			info.ResponsePreviousAlias = finalPrevious
			jsonData, err = sjson.SetBytes(jsonData, "previous_response_id", resolvedFinal)
			if err != nil {
				return nil, nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
			}
		}
	}
	logger.LogDebug(c, "requestBody: %s", jsonData)
	jsonData, _ = service.RestoreResponsesToolCalls(c, info.ChannelId, jsonData)
	body, closer, err := relaycommon.NewOutboundJSONBody(jsonData)
	if err != nil {
		return nil, nil, nil, types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	return adaptor, body, closer, nil
}

// releaseResponsesInput drops the parsed history only after an independent
// outbound body has been prepared. Original bytes remain replayable in the
// incoming storage; a later attempt restores input before conversion. Tools,
// token estimates, pricing snapshots and other metadata remain available.
func releaseResponsesInput(c *gin.Context, req *dto.OpenAIResponsesRequest) {
	if len(req.Input) < 1<<20 {
		return
	}
	value, exists := c.Get(common.KeyBodyStorage)
	storage, ok := value.(common.BodyStorage)
	if !exists || !ok || storage == nil {
		return
	}
	req.Input = nil
	c.Set("responses_input_released", true)
}
