package relay

import (
	"errors"
	"fmt"
	"github.com/QuantumNous/new-api/common"
	"io"
	"math"
	"net/http"
	"time"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
)

// DeepSeekToolsHelper relays the DeepSeek Search and Fetch APIs like
// /v1/alpha/search: the raw body is forwarded, the response is returned
// unchanged, and the call is billed at the routing name's request price with
// no tokens.
func DeepSeekToolsHelper(c *gin.Context, info *relaycommon.RelayInfo) (newAPIError *types.NewAPIError) {
	info.InitChannelMeta(c)

	switch info.ChannelType {
	case constant.ChannelTypeDeepSeek,
		constant.ChannelTypeNewAPI,
		constant.ChannelTypeSub2API,
		constant.ChannelTypeAdvancedCustom:
	default:
		// Provider plugin channels serve the paths of their relay routes.
		if info.ApiType != constant.APITypeProviderPlugin {
			// Allow retry onto another channel that may support this endpoint.
			return types.NewError(
				fmt.Errorf("channel does not support %s", c.Request.URL.Path),
				types.ErrorCodeInvalidRequest,
			)
		}
	}

	request, ok := info.Request.(*dto.DeepSeekToolsRequest)
	if !ok {
		return types.NewErrorWithStatusCode(
			fmt.Errorf("invalid request type, expected *dto.DeepSeekToolsRequest, got %T", info.Request),
			types.ErrorCodeInvalidRequest,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}

	err := helper.ModelMappedHelper(c, info, request)
	if err != nil {
		return types.NewError(err, types.ErrorCodeChannelModelMappedError, types.ErrOptionWithSkipRetry())
	}

	jsonData, err := buildAlphaSearchRequestBody(request.RawBody, info.OriginModelName, info.UpstreamModelName)
	if err != nil {
		return types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}

	if jsonData, newAPIError = requestplugin.Outbound(c, info, jsonData); newAPIError != nil {
		return newAPIError
	}
	if len(info.ParamOverride) > 0 {
		jsonData, err = relaycommon.ApplyParamOverrideWithRelayInfo(jsonData, info)
		if err != nil {
			return newAPIErrorFromParamOverride(err)
		}
	}
	if newAPIError = requestplugin.Egress(c, info, jsonData); newAPIError != nil {
		return newAPIError
	}

	logger.LogDebug(c, "requestBody bytes: %d", len(jsonData))
	body, closer, err := relaycommon.NewOutboundJSONBody(jsonData)
	if err != nil {
		return types.NewError(err, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	}
	defer closer.Close()

	adaptor := GetAdaptor(info.ApiType)
	if adaptor == nil {
		return types.NewError(fmt.Errorf("invalid api type: %d", info.ApiType), types.ErrorCodeInvalidApiType, types.ErrOptionWithSkipRetry())
	}
	adaptor.Init(info)

	resp, err := adaptor.DoRequest(c, info, body)
	if err != nil {
		return types.NewOpenAIError(err, types.ErrorCodeDoRequestFailed, http.StatusInternalServerError)
	}

	statusCodeMappingStr := c.GetString("status_code_mapping")
	httpResp, ok := resp.(*http.Response)
	if !ok || httpResp == nil {
		return types.NewOpenAIError(errors.New("invalid http response"), types.ErrorCodeDoRequestFailed, http.StatusInternalServerError)
	}
	defer httpResp.Body.Close()

	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		newAPIError = service.RelayErrorHandler(c.Request.Context(), httpResp, false)
		service.ResetStatusCode(newAPIError, statusCodeMappingStr)
		return newAPIError
	}

	responseBody, err := io.ReadAll(httpResp.Body)
	if err != nil {
		return types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError, types.ErrOptionWithSkipRetry())
	}
	service.IOCopyBytesGracefully(c, httpResp, responseBody)

	// DeepSeek bills a successful request only when it returns something: a
	// non-empty results array for Search, page content for Fetch. A billable
	// call settles at the routing name's request price; any other response
	// releases the reservation.
	var billable bool
	switch info.RelayMode {
	case relayconstant.RelayModeToolsFetch:
		billable = ojson.GetBytes(responseBody, "content").String() != ""
	default:
		billable, err = validToolsSearchResponse(responseBody)
		if err != nil {
			billable = false
		}
	}
	if !billable {
		if info.Billing != nil {
			info.Billing.Refund(c)
		}
		return nil
	}

	service.PostTextConsumeQuota(c, info, &dto.Usage{}, nil)
	return nil
}
func validToolsSearchResponse(raw []byte) (bool, error) {
	root, err := common.DecodeRawJSONObject(raw)
	if err != nil {
		return false, err
	}
	if common.GetJsonType(root["results"]) != "array" {
		return false, errors.New("results array required")
	}
	var results []common.RawMessage
	if err = common.Unmarshal(root["results"], &results); err != nil {
		return false, err
	}
	for _, raw := range results {
		result, err := common.DecodeRawJSONObject(raw)
		if err != nil {
			return false, err
		}
		for _, key := range []string{"title", "url", "snippet", "summary", "content"} {
			var value string
			if common.GetJsonType(result[key]) != "string" || common.Unmarshal(result[key], &value) != nil {
				return false, errors.New("invalid search string field")
			}
		}
		for _, key := range []string{"site_name", "site_icon", "date"} {
			value, present := result[key]
			if !present {
				return false, errors.New("missing nullable search field")
			}
			if common.GetJsonType(value) == "null" {
				continue
			}
			var text string
			if common.GetJsonType(value) != "string" || common.Unmarshal(value, &text) != nil {
				return false, errors.New("invalid nullable search field")
			}
			if key == "date" {
				if _, err := time.Parse(time.RFC3339Nano, text); err != nil {
					return false, err
				}
			}
		}
		var score float64
		if common.GetJsonType(result["rerank_score"]) != "number" || common.Unmarshal(result["rerank_score"], &score) != nil || math.IsNaN(score) || math.IsInf(score, 0) || score < 0 || score > 3 {
			return false, errors.New("invalid search relevance")
		}
		var authority int
		if common.GetJsonType(result["authority"]) != "number" || common.Unmarshal(result["authority"], &authority) != nil || authority < -1 || authority > 4 {
			return false, errors.New("invalid search authority")
		}
	}
	return len(results) > 0, nil
}
