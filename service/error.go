package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
)

func MidjourneyErrorWrapper(code int, desc string) *taskdto.MidjourneyResponse {
	return &taskdto.MidjourneyResponse{
		Code:        code,
		Description: common.PublicErrorText(desc),
	}
}

func MidjourneyErrorWithStatusCodeWrapper(code int, desc string, statusCode int) *taskdto.MidjourneyResponseWithStatusCode {
	return &taskdto.MidjourneyResponseWithStatusCode{
		StatusCode: statusCode,
		Response:   *MidjourneyErrorWrapper(code, desc),
	}
}

//// OpenAIErrorWrapper wraps an error into an OpenAIErrorWithStatusCode
//func OpenAIErrorWrapper(err error, code string, statusCode int) *dto.OpenAIErrorWithStatusCode {
//	text := err.Error()
//	lowerText := strings.ToLower(text)
//	if !strings.HasPrefix(lowerText, "get file base64 from url") && !strings.HasPrefix(lowerText, "mime type is not supported") {
//		if strings.Contains(lowerText, "post") || strings.Contains(lowerText, "dial") || strings.Contains(lowerText, "http") {
//			common.SysLog(fmt.Sprintf("error: %s", text))
//			text = "请求上游地址失败"
//		}
//	}
//	openAIError := dto.OpenAIError{
//		Message: text,
//		Type:    "new_api_error",
//		Code:    code,
//	}
//	return &dto.OpenAIErrorWithStatusCode{
//		Error:      openAIError,
//		StatusCode: statusCode,
//	}
//}
//
//func OpenAIErrorWrapperLocal(err error, code string, statusCode int) *dto.OpenAIErrorWithStatusCode {
//	openaiErr := OpenAIErrorWrapper(err, code, statusCode)
//	openaiErr.LocalError = true
//	return openaiErr
//}

func ClaudeErrorWrapper(err error, code string, statusCode int) *dto.ClaudeErrorWithStatusCode {
	text := common.PublicError(err).Error()
	lowerText := strings.ToLower(text)
	if !strings.HasPrefix(lowerText, "get file base64 from url") {
		if strings.Contains(lowerText, "post") || strings.Contains(lowerText, "dial") || strings.Contains(lowerText, "http") {
			common.SysLog(common.LogText("error: %s", text))
			text = "request to the upstream address failed"
		}
	}
	claudeError := types.ClaudeError{
		Message: text,
		Type:    "new_api_error",
	}
	return &dto.ClaudeErrorWithStatusCode{
		Error:      claudeError,
		StatusCode: statusCode,
	}
}

func ClaudeErrorWrapperLocal(err error, code string, statusCode int) *dto.ClaudeErrorWithStatusCode {
	claudeErr := ClaudeErrorWrapper(err, code, statusCode)
	claudeErr.LocalError = true
	return claudeErr
}

// upstreamResponseError retains the client error while identifying provider text
// that must stay out of server diagnostics and stored error records.
type upstreamResponseError struct{ error }
type upstreamDiagnostic struct {
	error
	status   int
	category string
	param    string
	summary  string
}

func (d upstreamDiagnostic) Unwrap() error { return d.error }

// Accept only known protocol paths. Arbitrary parameter names may contain user data.
var imageParameter = regexp.MustCompile(`^(messages(\[[0-9]{1,5}\]|\.[0-9]{1,5})\.content(\[[0-9]{1,5}\]|\.[0-9]{1,5})\.)?image_url(\.detail|\.url)?$`)

func describeUpstreamError(e types.OpenAIError, status int) upstreamDiagnostic {
	d := upstreamDiagnostic{status: status, category: upstreamCategory(e.Code, e.Type)}
	switch e.Param {
	case "temperature", "top_p", "reasoning_effort", "reasoning.effort", "max_tokens", "max_output_tokens", "max_completion_tokens", "model", "messages", "input", "stream", "stream_options", "tools", "response_format", "image", "size", "quality", "n":
		d.param = e.Param
	default:
		if imageParameter.MatchString(e.Param) {
			d.param = e.Param
		}
	}
	switch d.category {
	case "unsupported_value":
		d.summary = "Unsupported parameter value"
	case "unsupported_parameter":
		d.summary = "Unsupported parameter"
	case "invalid_value", "invalid_parameter", "invalid_request_error":
		d.summary = "Invalid request parameter"
	case "context_length_exceeded":
		d.summary = "Context length exceeded"
	case "permission_error":
		d.summary = "Upstream permission denied"
	case "insufficient_quota":
		d.summary = "Upstream quota exhausted"
	case "model_not_found":
		d.summary = "Model unavailable"
	case "invalid_api_key", "authentication_error":
		d.summary = "Upstream authentication failed"
	default:
		d.summary = "Upstream rejected the request"
	}
	if status == 400 && (strings.Contains(e.Message, "does not support image input") || strings.Contains(e.Message, "image_url is only supported by certain models")) {
		d.summary = "Model does not support image input"
	}
	return d
}

// PersonalRelayRejection must run before SetMessage replaces the upstream cause.
// Keep provider prose, metadata and unrecognized codes out of personal chat history.
func PersonalRelayRejection(e *types.NewAPIError) *types.OpenAIError {
	if (e.StatusCode != http.StatusBadRequest && e.StatusCode != http.StatusForbidden) || !isUpstreamResponseError(e) {
		return nil
	}
	var d upstreamDiagnostic
	if !errors.As(e, &d) || d.category == "" {
		d.category = "upstream_error"
	}
	if d.summary == "" {
		d.summary = "Upstream rejected the request"
	}
	return &types.OpenAIError{Code: d.category, Type: "upstream_error", Param: d.param, Message: d.summary}
}

// Never use free-form provider text, parameters or arbitrary codes in logs.
func upstreamCategory(code any, kind string) string {
	c, _ := code.(string)
	for _, v := range []string{c, kind} {
		switch v {
		case "model_not_found", "invalid_api_key", "insufficient_quota", "rate_limit_exceeded", "unsupported_value", "unsupported_parameter", "context_length_exceeded", "invalid_request_error", "authentication_error", "permission_error", "rate_limit_error", "server_error", "invalid_value", "invalid_parameter", "invalid_model", "overloaded_error", "budget_exceeded", "upstream_timeout", "upstream_connection_error":
			return v
		}
	}
	return ""
}

func (e upstreamResponseError) Unwrap() error { return e.error }

func isUpstreamResponseError(err error) bool {
	var upstreamErr upstreamResponseError
	return errors.As(err, &upstreamErr)
}

// MarkUpstreamResponseError keeps client diagnostics out of shared error logs.
func MarkUpstreamResponseError(err *types.NewAPIError) *types.NewAPIError {
	err.Err = upstreamResponseError{err.Err}
	return err
}

func RelayErrorHandler(ctx context.Context, resp *http.Response, showBodyWhenFail bool) (newApiErr *types.NewAPIError) {
	newApiErr = types.InitOpenAIError(types.ErrorCodeBadResponseStatusCode, resp.StatusCode)
	defer func() {
		MarkUpstreamResponseError(newApiErr)
	}()

	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return
	}
	CloseResponseBodyGracefully(resp)
	var errResponse dto.GeneralErrorResponse
	responseBodyText := string(responseBody)
	// Provider bodies may contain arbitrary sensitive text, even in debug mode.
	bodySummary := fmt.Sprintf("[omitted, %d bytes]", len(responseBody))
	buildErrWithBody := func(message string) error {
		if message == "" {
			return fmt.Errorf("bad response status code %d, body: %s", resp.StatusCode, responseBodyText)
		}
		return fmt.Errorf("bad response status code %d, message: %s, body: %s", resp.StatusCode, message, responseBodyText)
	}

	err = common.Unmarshal(responseBody, &errResponse)
	if err != nil {
		if showBodyWhenFail {
			newApiErr.Err = buildErrWithBody("")
		} else {
			logger.LogError(ctx, common.LogText("bad response status code %d, body: %s", resp.StatusCode, bodySummary))
			newApiErr.Err = fmt.Errorf("bad response status code %d", resp.StatusCode)
		}
		return
	}

	if common.GetJsonType(errResponse.Error) == "object" {
		// General format error (OpenAI, Anthropic, Gemini, etc.)
		var oaiError types.OpenAIError
		if common.Unmarshal(errResponse.Error, &oaiError) == nil && (oaiError.Message != "" || upstreamCategory(oaiError.Code, oaiError.Type) != "") {
			diagnostic := describeUpstreamError(oaiError, resp.StatusCode)
			category := diagnostic.category
			if oaiError.Message == "" || oaiError.Message == "empty" {
				oaiError.Message = fmt.Sprintf("upstream HTTP %d", resp.StatusCode)
				if category != "" {
					oaiError.Message += " (" + category + ")"
				}
			}
			newApiErr = types.WithOpenAIError(oaiError, resp.StatusCode)
			if showBodyWhenFail {
				newApiErr.Err = buildErrWithBody(newApiErr.Error())
			}
			diagnostic.error = newApiErr.Err
			newApiErr.Err = diagnostic
			return
		}
	}
	message := errResponse.ToMessage()
	if message == "" || message == "empty" {
		message = fmt.Sprintf("upstream HTTP %d", resp.StatusCode)
		logger.LogError(ctx, common.LogText("bad response status code %d with empty error message, body: %s", resp.StatusCode, bodySummary))
	}
	newApiErr = types.NewOpenAIError(errors.New(message), types.ErrorCodeBadResponseStatusCode, resp.StatusCode)
	if showBodyWhenFail {
		newApiErr.Err = buildErrWithBody(newApiErr.Error())
	}
	return
}

func ResetStatusCode(newApiErr *types.NewAPIError, statusCodeMappingStr string) {
	if newApiErr == nil {
		return
	}
	if statusCodeMappingStr == "" || statusCodeMappingStr == "{}" {
		return
	}
	statusCodeMapping := make(map[string]any)
	err := common.Unmarshal([]byte(statusCodeMappingStr), &statusCodeMapping)
	if err != nil {
		return
	}
	if newApiErr.StatusCode == http.StatusOK {
		return
	}
	codeStr := strconv.Itoa(newApiErr.StatusCode)
	if value, ok := statusCodeMapping[codeStr]; ok {
		intCode, ok := parseStatusCodeMappingValue(value)
		if !ok {
			return
		}
		newApiErr.StatusCode = intCode
	}
}

func parseStatusCodeMappingValue(value any) (int, bool) {
	switch v := value.(type) {
	case string:
		if v == "" {
			return 0, false
		}
		statusCode, err := strconv.Atoi(v)
		if err != nil {
			return 0, false
		}
		return statusCode, true
	case float64:
		if v != math.Trunc(v) {
			return 0, false
		}
		return int(v), true
	case int:
		return v, true
	case json.Number:
		statusCode, err := strconv.Atoi(v.String())
		if err != nil {
			return 0, false
		}
		return statusCode, true
	default:
		return 0, false
	}
}

func TaskErrorWrapperLocal(err error, code string, statusCode int) *taskdto.TaskError {
	openaiErr := TaskErrorWrapper(err, code, statusCode)
	openaiErr.LocalError = true
	return openaiErr
}

// TaskErrorWrapper masks the upstream addresses of the task channel in network
// errors; see common.MaskSensitiveInfo.
func TaskErrorWrapper(err error, code string, statusCode int, upstreamURLs ...string) *taskdto.TaskError {
	text := common.PublicError(err).Error()
	lowerText := strings.ToLower(err.Error())
	if strings.Contains(lowerText, "post") || strings.Contains(lowerText, "dial") || strings.Contains(lowerText, "http") {
		common.SysLog(common.LogText("error: %s", common.MaskSensitiveInfo(err.Error(), upstreamURLs...)))
		//text = "请求上游地址失败"
		text = common.MaskSensitiveInfo(text, upstreamURLs...)
	}
	//避免暴露内部错误
	taskError := &taskdto.TaskError{
		Code:       code,
		Message:    text,
		StatusCode: statusCode,
		Error:      err,
	}

	return taskError
}

// TaskErrorFromAPIError 将 PreConsumeBilling 返回的 NewAPIError 转换为 TaskError。
func TaskErrorFromAPIError(apiErr *types.NewAPIError) *taskdto.TaskError {
	if apiErr == nil {
		return nil
	}
	return &taskdto.TaskError{
		Code:       string(apiErr.GetErrorCode()),
		Message:    common.PublicError(apiErr.Err).Error(),
		StatusCode: apiErr.StatusCode,
		Error:      apiErr.Err,
	}
}
