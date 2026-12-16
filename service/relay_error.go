package service

import (
	"errors"
	"fmt"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
)

// DecideRelayRetry is the single retry decision for relay attempts. The reason
// is recorded in the request policy decision events of the log details.
func DecideRelayRetry(c *gin.Context, err *types.NewAPIError, retryTimes int) PolicyDecision {
	if err == nil {
		return PolicyDecision{Action: "stop", Reason: "request_completed", Source: "system"}
	}
	if ShouldSkipRetryAfterChannelAffinityFailure(c) {
		source := RequestPolicy(c).SessionModeSource
		if source == "" {
			source = "session_rule"
		}
		return PolicyDecision{Action: "stop", Reason: "strict_session", Source: source}
	}
	if GetChannelConstraints(c).SuppressesRetry() {
		return PolicyDecision{Action: "stop", Reason: "pinned_channel", Source: "channel_constraint"}
	}
	if types.IsChannelError(err) {
		return PolicyDecision{Action: "retry", Reason: "channel_error", Source: "system"}
	}
	if types.IsSkipRetryError(err) {
		return PolicyDecision{Action: "stop", Reason: "non_retryable_error", Source: "system"}
	}
	if retryTimes <= 0 {
		return PolicyDecision{Action: "stop", Reason: "attempt_budget_exhausted", Source: "global"}
	}
	code := err.StatusCode
	if code >= 200 && code < 300 {
		return PolicyDecision{Action: "stop", Reason: "system_retry_exclusion", Source: "system"}
	}
	if code < 100 || code > 599 {
		return PolicyDecision{Action: "retry", Reason: "unrecognized_status", Source: "system"}
	}
	if operation_setting.IsAlwaysSkipRetryCode(err.GetErrorCode()) || operation_setting.IsAlwaysSkipRetryStatusCode(code) {
		return PolicyDecision{Action: "stop", Reason: "system_retry_exclusion", Source: "system"}
	}
	if operation_setting.ShouldRetryByStatusCode(code) {
		return PolicyDecision{Action: "retry", Reason: "retry_status_matched", Source: "global"}
	}
	return PolicyDecision{Action: "stop", Reason: "status_not_retryable", Source: "global"}
}

func ShouldRetryRelayError(c *gin.Context, openaiErr *types.NewAPIError, retryTimes int) bool {
	return DecideRelayRetry(c, openaiErr, retryTimes).Action == "retry"
}

// RelayErrorLogMessage is safe to use for server logs, stored errors and channel
// health notices. Provider messages remain available to the client and policy.
func RelayErrorLogMessage(err *types.NewAPIError, upstreamURLs ...string) string {
	if isUpstreamResponseError(err) {
		var d upstreamDiagnostic
		if errors.As(err, &d) {
			if d.param != "" || d.summary == "Model does not support image input" {
				if d.category == "" {
					d.category = "upstream_error"
				}
				if d.param == "" {
					return fmt.Sprintf("status_code=%d, upstream returned an error (%s): %s", d.status, d.category, d.summary)
				}
				return fmt.Sprintf("status_code=%d, upstream returned an error (%s), param=%s: %s", d.status, d.category, d.param, d.summary)
			}
			if d.category == "" {
				return fmt.Sprintf("status_code=%d, upstream returned an error", d.status)
			}
			return fmt.Sprintf("status_code=%d, upstream returned an error (%s)", d.status, d.category)
		}
		return fmt.Sprintf("status_code=%d, upstream returned an error", err.StatusCode)
	}
	return err.MaskSensitiveErrorWithStatusCode(upstreamURLs...)
}

func relayErrorLogCode(err *types.NewAPIError) types.ErrorCode {
	code := err.GetErrorCode()
	if isUpstreamResponseError(err) && code != types.ErrorCodeViolationFeeGrokCSAM {
		return types.ErrorCodeBadResponseStatusCode
	}
	return code
}

// Limit diagnostics to the current attempt. Never copy arbitrary provider
// values or put internal routing details in the client or disable reason.
func channelFailureContext(channelID int, info *relaycommon.RelayInfo) string {
	if channelID <= 0 || info == nil || info.ChannelMeta == nil || info.ChannelId != channelID {
		return ""
	}
	var protocol string
	switch info.GetFinalRequestRelayFormat() {
	case types.RelayFormatOpenAI:
		if info.RelayMode != relayconstant.RelayModeChatCompletions {
			return ""
		}
		protocol = "chat_completions"
	case types.RelayFormatOpenAIResponses:
		protocol = "responses"
	case types.RelayFormatClaude:
		protocol = "anthropic_messages"
	case types.RelayFormatGemini:
		protocol = "gemini"
	default:
		return ""
	}
	detail := "protocol=" + protocol
	switch info.ReasoningEffort {
	case "none", "minimal", "low", "medium", "high", "xhigh", "max":
		detail += " reasoning_effort=" + info.ReasoningEffort
	}
	return detail
}

func ProcessChannelError(c *gin.Context, channelError types.ChannelError, err *types.NewAPIError, relayInfo *relaycommon.RelayInfo) {
	if err == nil {
		return
	}
	reason := RelayErrorLogMessage(err, common.UpstreamAddresses(c)...)
	preview := common.LocalLogPreview(reason)
	if detail := channelFailureContext(channelError.ChannelId, relayInfo); detail != "" {
		preview = detail + " " + preview
	}
	logger.LogError(c, common.LogText("channel error (channel #%d, status code: %d): %s", channelError.ChannelId, err.StatusCode, preview))
	if ShouldDisableChannel(err) && channelError.AutoBan {
		gopool.Go(func() {
			DisableChannel(channelError, reason)
		})
	}

	RecordRelayErrorLog(c, channelError.ChannelId, err, relayInfo)
}

// RecordRelayErrorLog writes the error log of a failed relay request when
// error logs are on, and always for a stream the upstream ended without
// output. channelId is 0 for a request that reached no channel.
func RecordRelayErrorLog(c *gin.Context, channelId int, err *types.NewAPIError, relayInfo *relaycommon.RelayInfo) {
	// A stream the upstream ended without output leaves no consume log once
	// it is refunded, so it is logged even with error logs off.
	emptyFailure := relayInfo != nil && relayInfo.StreamStatus.EndedWithoutEvent()
	if (!constant.ErrorLogEnabled && !emptyFailure) || !types.IsRecordErrorLog(err) {
		return
	}
	userId := c.GetInt("id")
	tokenName := c.GetString("token_name")
	modelName := c.GetString("original_model")
	tokenId := c.GetInt("token_id")
	userGroup := c.GetString("group")
	other := model.NewLogOther()
	if c.Request != nil && c.Request.URL != nil {
		other.SetPublic("request_path", c.Request.URL.Path)
	}
	other.SetPublic("error_type", err.GetErrorType())
	other.SetPublic("error_code", relayErrorLogCode(err))
	other.SetPublic("status_code", err.StatusCode)
	if detail := channelFailureContext(channelId, relayInfo); detail != "" {
		other.SetAdmin("upstream_request_format", detail)
	}
	if emptyFailure {
		other.SetPublic("empty_failure", true)
	}
	AppendRelayLogAdminInfo(c, relayInfo, other)
	appendRequestPluginRecord(relayInfo, other)
	AppendResponseModelLogInfo(relayInfo, other)
	AppendTaskPluginContextAuditInfo(c, other)
	startTime := common.GetContextKeyTime(c, constant.ContextKeyRequestStartTime)
	if startTime.IsZero() {
		startTime = time.Now()
	}
	useTimeSeconds := int(time.Since(startTime).Seconds())
	model.RecordErrorLog(c, userId, channelId, modelName, tokenName, RelayErrorLogMessage(err, common.UpstreamAddresses(c)...), tokenId, useTimeSeconds, common.GetContextKeyBool(c, constant.ContextKeyIsStream), userGroup, other)
}
