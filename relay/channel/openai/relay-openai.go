package openai

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relay/channel/openrouter"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/tokenkit"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
)

// ReadOAuthDerivedTextResponse reads one complete, nonstream chat completion
// without publishing any bytes or changing billing state. It owns and closes
// resp.Body without draining it. Callers must validate the untouched usage with
// CalculateOAuthDerivedTextQuota and confirm durable settlement before output.
// Only one assistant text choice is supported; unknown response fields fail
// closed. Content-Length never controls allocation or the read limit.
func ReadOAuthDerivedTextResponse(resp *http.Response, selectedModel string) (body, rawUsage []byte, err error) {
	invalid := errors.New("invalid OAuth derived text response")
	if resp == nil || resp.Body == nil {
		return nil, nil, invalid
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			body, rawUsage, err = nil, nil, invalid
		}
	}()
	if resp.StatusCode != http.StatusOK || resp.Uncompressed {
		return nil, nil, invalid
	}
	contentTypes := resp.Header.Values("Content-Type")
	if len(contentTypes) != 1 {
		return nil, nil, invalid
	}
	mediaType, params, parseErr := mime.ParseMediaType(contentTypes[0])
	if parseErr != nil || mediaType != "application/json" {
		return nil, nil, invalid
	}
	for key, value := range params {
		if key != "charset" || !strings.EqualFold(value, "utf-8") {
			return nil, nil, invalid
		}
	}
	encodings := resp.Header.Values("Content-Encoding")
	if len(encodings) > 1 || len(encodings) == 1 && !strings.EqualFold(strings.TrimSpace(encodings[0]), "identity") {
		return nil, nil, invalid
	}
	const limit = 8 << 20
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if readErr != nil || len(body) > limit || !utf8.Valid(body) || resp.ContentLength >= 0 && resp.ContentLength != int64(len(body)) {
		return nil, nil, invalid
	}
	fields, decodeErr := common.DecodeRawJSONObject(body)
	if decodeErr != nil {
		return nil, nil, invalid
	}
	for key := range fields {
		switch key {
		case "id", "object", "created", "model", "choices", "usage", "system_fingerprint", "service_tier":
		default:
			return nil, nil, invalid
		}
	}
	for _, key := range []string{"id", "object", "model"} {
		var value string
		if common.Unmarshal(fields[key], &value) != nil || value == "" || key == "object" && value != "chat.completion" {
			return nil, nil, invalid
		}
		if key == "model" && selectedModel != "" && value != selectedModel {
			return nil, nil, invalid
		}
	}
	var created *int64
	if common.Unmarshal(fields["created"], &created) != nil || created == nil || *created < 0 {
		return nil, nil, invalid
	}
	for _, key := range []string{"system_fingerprint", "service_tier"} {
		if value, exists := fields[key]; exists {
			var text *string
			if common.Unmarshal(value, &text) != nil {
				return nil, nil, invalid
			}
		}
	}
	rawUsage = fields["usage"]
	// The enclosing raw decoder already checked JSON syntax. Inspect only the
	// value kind here: missing fields, duplicate usage members and billable
	// details must reach the strict quota consumer without DTO normalization.
	usage := bytes.TrimSpace(rawUsage)
	if len(usage) == 0 || usage[0] != '{' {
		return nil, nil, invalid
	}
	var choices []common.RawMessage
	if common.Unmarshal(fields["choices"], &choices) != nil || len(choices) != 1 {
		return nil, nil, invalid
	}
	choice, decodeErr := common.DecodeRawJSONObject(choices[0])
	if decodeErr != nil {
		return nil, nil, invalid
	}
	for key, value := range choice {
		switch key {
		case "index", "message", "finish_reason":
		case "logprobs":
			if !bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				return nil, nil, invalid
			}
		default:
			return nil, nil, invalid
		}
	}
	var index *int
	var finish string
	if common.Unmarshal(choice["index"], &index) != nil || index == nil || *index != 0 ||
		common.Unmarshal(choice["finish_reason"], &finish) != nil || finish != "stop" && finish != "length" {
		return nil, nil, invalid
	}
	message, decodeErr := common.DecodeRawJSONObject(choice["message"])
	if decodeErr != nil {
		return nil, nil, invalid
	}
	for key, value := range message {
		switch key {
		case "role", "content":
		case "refusal":
			if !bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
				return nil, nil, invalid
			}
		case "annotations":
			var annotations []common.RawMessage
			if common.Unmarshal(value, &annotations) != nil || annotations == nil || len(annotations) != 0 {
				return nil, nil, invalid
			}
		default:
			return nil, nil, invalid
		}
	}
	var role string
	var content *string
	if common.Unmarshal(message["role"], &role) != nil || role != "assistant" ||
		common.Unmarshal(message["content"], &content) != nil || content == nil {
		return nil, nil, invalid
	}
	return body, rawUsage, nil
}

func sendStreamData(c *gin.Context, info *relaycommon.RelayInfo, data string, forceFormat bool, thinkToContent bool) error {
	if data == "" {
		return nil
	}

	if !forceFormat && !thinkToContent {
		return helper.StringData(c, data)
	}

	var lastStreamResponse dto.ChatCompletionsStreamResponse
	if err := common.UnmarshalJsonStr(data, &lastStreamResponse); err != nil {
		return err
	}

	if !thinkToContent {
		return helper.ObjectData(c, lastStreamResponse)
	}

	hasThinkingContent := false
	hasContent := false
	var thinkingContent strings.Builder
	for _, choice := range lastStreamResponse.Choices {
		if len(choice.Delta.GetReasoningContent()) > 0 {
			hasThinkingContent = true
			thinkingContent.WriteString(choice.Delta.GetReasoningContent())
		}
		if len(choice.Delta.GetContentString()) > 0 {
			hasContent = true
		}
	}

	// Handle think to content conversion
	if info.ThinkingContentInfo.IsFirstThinkingContent {
		if hasThinkingContent {
			response := lastStreamResponse.Copy()
			for i := range response.Choices {
				// send `think` tag with thinking content
				response.Choices[i].Delta.SetContentString("<think>\n" + thinkingContent.String())
				response.Choices[i].Delta.ReasoningContent = nil
				response.Choices[i].Delta.Reasoning = nil
			}
			info.ThinkingContentInfo.IsFirstThinkingContent = false
			info.ThinkingContentInfo.HasSentThinkingContent = true
			return helper.ObjectData(c, response)
		}
	}

	if lastStreamResponse.Choices == nil || len(lastStreamResponse.Choices) == 0 {
		return helper.ObjectData(c, lastStreamResponse)
	}

	// Process each choice
	for i, choice := range lastStreamResponse.Choices {
		// Handle transition from thinking to content
		// only send `</think>` tag when previous thinking content has been sent
		if hasContent && !info.ThinkingContentInfo.SendLastThinkingContent && info.ThinkingContentInfo.HasSentThinkingContent {
			response := lastStreamResponse.Copy()
			for j := range response.Choices {
				response.Choices[j].Delta.SetContentString("\n</think>\n")
				response.Choices[j].Delta.ReasoningContent = nil
				response.Choices[j].Delta.Reasoning = nil
			}
			info.ThinkingContentInfo.SendLastThinkingContent = true
			helper.ObjectData(c, response)
		}

		// Convert reasoning content to regular content if any
		if len(choice.Delta.GetReasoningContent()) > 0 {
			lastStreamResponse.Choices[i].Delta.SetContentString(choice.Delta.GetReasoningContent())
			lastStreamResponse.Choices[i].Delta.ReasoningContent = nil
			lastStreamResponse.Choices[i].Delta.Reasoning = nil
		} else if !hasThinkingContent && !hasContent {
			// flush thinking content
			lastStreamResponse.Choices[i].Delta.ReasoningContent = nil
			lastStreamResponse.Choices[i].Delta.Reasoning = nil
		}
	}

	return helper.ObjectData(c, lastStreamResponse)
}

func OaiStreamHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	if resp == nil || resp.Body == nil {
		logger.LogError(c, common.LogText("invalid response or response body"))
		return nil, types.NewOpenAIError(fmt.Errorf("invalid response"), types.ErrorCodeBadResponse, http.StatusInternalServerError)
	}

	defer service.CloseResponseBodyGracefully(resp)

	model := info.UpstreamModelName
	var responseId string
	var createAt int64 = 0
	var systemFingerprint string
	var containStreamUsage bool
	var responseTextBuilder strings.Builder
	var toolCount int
	var usage = &dto.Usage{}
	var lastStreamData string
	var secondLastStreamData string // 保留倒数第二个stream data；部分兼容网关把完整usage放在倒数第二个事件
	hasText := scanChatStream(c, resp, info, func(data string, sr *helper.StreamResult) {
		if lastStreamData != "" {
			if err := HandleStreamFormat(c, info, lastStreamData, info.ChannelSetting.ForceFormat, info.ChannelSetting.ThinkingToContent); err != nil {
				common.SysLog(common.LogText("error handling stream format (%T)", err))
				sr.Error(err)
			}
		}
		if len(data) > 0 {
			if lastStreamData != "" {
				secondLastStreamData = lastStreamData
			}

			lastStreamData = data
			// A Chat error envelope is not a usage trailer or a clean finish.
			// Flush prior output first, then stop before any trailing [DONE].
			if info.RelayFormat == types.RelayFormatClaude && ojson.Get(data, "error").IsObject() {
				sr.Stop(service.MarkUpstreamResponseError(types.NewError(fmt.Errorf("upstream chat stream failed"), types.ErrorCodeBadResponse)))
				return
			}
			if err := processTokenData(info, data, &responseTextBuilder, &toolCount); err != nil {
				logger.LogError(c, common.LogText("error processing stream token data (%T)", err))
				sr.Error(err)
			}
		}
	})

	if info.RelayFormat == types.RelayFormatClaude && info.StreamStatus.ResponseFailed() && !info.EnsureClaudeConvertInfo().MessageStarted {
		return nil, service.MarkUpstreamResponseError(types.NewOpenAIError(fmt.Errorf("upstream chat stream failed"), types.ErrorCodeBadResponse, http.StatusBadGateway))
	}
	// A prompt estimate or a usage-only frame is not an answer. On a broken
	// stream preserve the flat fee only if the provider actually produced text.
	if service.IsPersonalInference(info) && !hasText {
		return nil, missingPersonalAnswer()
	}

	// 处理最后的响应
	shouldSendLastResp := true
	if err := handleLastResponse(lastStreamData, &responseId, &createAt, &systemFingerprint, &model, &usage,
		&containStreamUsage, info, &shouldSendLastResp); err != nil {
		logger.LogError(c, common.LogText("error handling last response (%T, frame bytes=%d)", err, len(lastStreamData)))
	}

	// 部分兼容网关把完整的累计usage附在倒数第二个事件上，随后发送一个空的最后事件。
	// 仅当最后一个事件没有有效usage时，回退到倒数第二个事件的完整快照。
	usageFrame := lastStreamData
	if !containStreamUsage && secondLastStreamData != "" {
		var streamResp struct {
			Usage *dto.Usage `json:"usage"`
		}
		err := common.Unmarshal([]byte(secondLastStreamData), &streamResp)
		if err == nil && streamResp.Usage != nil &&
			streamResp.Usage.PromptTokens > 0 &&
			(streamResp.Usage.CompletionTokens > 0 || streamResp.Usage.TotalTokens > 0) {
			usage = dto.MergeUsageNonZero(usage, streamResp.Usage)
			containStreamUsage = true
			usageFrame = secondLastStreamData

			if common.DebugEnabled {
				logger.LogDebug(c, "usage extracted from second last SSE: PromptTokens=%d, CompletionTokens=%d, TotalTokens=%d, InputTokens=%d, OutputTokens=%d",
					usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens,
					usage.InputTokens, usage.OutputTokens)
			}
		}
	}

	if info.RelayFormat == types.RelayFormatOpenAI {
		if shouldSendLastResp {
			_ = sendStreamData(c, info, lastStreamData, info.ChannelSetting.ForceFormat, info.ChannelSetting.ThinkingToContent)
		}
	}

	if !containStreamUsage {
		usage = service.ResponseText2Usage(c, responseTextBuilder.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
		usage.CompletionTokens += toolCount * 7
	} else {
		service.EstimateForwardedOutput(info, info.Generation.Usage, responseTextBuilder.String)
	}

	applyUsagePostProcessing(info, usage, common.StringToByteSlice(usageFrame))

	HandleFinalResponse(c, info, lastStreamData, responseId, createAt, model, systemFingerprint, usage, containStreamUsage)

	return usage, nil
}

// scanChatStream 在任何转换、缓冲或补尾帧之前采集 Chat 上游的原始用量、
// 工具调用和终态。首字时间属于整个请求，不能用于判断本次尝试是否有输出。
func scanChatStream(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo, handle func(string, *helper.StreamResult)) bool {
	hasText := false
	seen := make(map[string]struct{})
	var names []string
	var convertedText strings.Builder
	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		frame := observeStreamChoices(info, data, seen, &names)
		if frame != nil && service.IsPersonalInference(info) {
			for _, choice := range frame.Choices {
				if ojson.ParseBytes(choice.Delta.Content).Str != "" {
					hasText = true
					break
				}
			}
		}
		// 转 Claude 和 Gemini 时，客户端的 RelayMode 不会走 Chat 的文本估算。
		// 复用已解码的上游帧，避免改变给客户端补发的 usage。
		if frame != nil && (info.RelayFormat == types.RelayFormatClaude || info.RelayFormat == types.RelayFormatGemini) {
			for _, choice := range frame.Choices {
				convertedText.WriteString(ojson.ParseBytes(choice.Delta.Content).Str)
				convertedText.WriteString(cmp.Or(ojson.ParseBytes(choice.Delta.ReasoningContent).Str, ojson.ParseBytes(choice.Delta.Reasoning).Str))
			}
		}
		for _, name := range names {
			info.CountBillableToolCall(dto.BuildInCallFunctionCall, name)
		}
		names = names[:0]
		handle(data, sr)
	}, helper.WithFirstResponsePredicate(hasOpenAIStreamOutput))
	if convertedText.Len() > 0 {
		service.EstimateForwardedOutput(info, info.Generation.Usage, convertedText.String)
	}
	info.StreamStatus.RequireTerminal()
	return hasText
}

func observeChatFinishReason(info *relaycommon.RelayInfo, reason *string) {
	if reason == nil || *reason == "" {
		return
	}
	if *reason == "error" {
		info.StreamStatus.MarkFailed("", "", 0)
		return
	}
	if *reason == constant.FinishReasonContentFilter {
		info.PerformanceBusinessRejection = true
	}
	info.StreamStatus.MarkCompleted()
}

// ObserveChatStreamOutcome reads the original Chat frame before a provider
// rewrites it. Adaptors with their own token accounting can ignore the frame.
func ObserveChatStreamOutcome(info *relaycommon.RelayInfo, data string) *chatStreamFrame {
	var frame chatStreamFrame
	if err := common.UnmarshalJsonStr(data, &frame); err != nil {
		return nil
	}
	for _, choice := range frame.Choices {
		info.Generation.HasOutput = info.Generation.HasOutput || hasNonEmptyJSONValue(choice.Text) || choice.Delta.hasOutput()
		observeChatFinishReason(info, choice.FinishReason)
	}
	if upstream := dto.GetOpenAIError(frame.Error); upstream != nil && upstream.Message != "" {
		info.StreamStatus.MarkFailed("", upstream.Type, 0)
	}
	info.Generation.HasOutput = info.Generation.HasOutput || service.UsageHasOutputTokens(frame.Usage)
	return &frame
}

// observeStreamChoices keeps even partial usage frames. The final chunk may
// contain only a finish reason, or omit counts reported earlier.
func observeStreamChoices(info *relaycommon.RelayInfo, data string, seen map[string]struct{}, names *[]string) *chatStreamFrame {
	streamResponse := ObserveChatStreamOutcome(info, data)
	if streamResponse == nil {
		return nil
	}
	if u := streamResponse.Usage; u != nil {
		service.ObserveChatUsage(info, u, ojson.Get(data, "usage"))
	}
	for _, choice := range streamResponse.Choices {
		var calls []dto.ToolCallResponse
		if len(choice.Delta.ToolCalls) == 0 || common.Unmarshal(choice.Delta.ToolCalls, &calls) != nil {
			continue
		}
		for i, tc := range calls {
			name := strings.TrimSpace(tc.Function.Name)
			if name == "" {
				continue
			}
			toolIdx := i
			if tc.Index != nil {
				toolIdx = *tc.Index
			}
			fallbackKey := fmt.Sprintf("index\x00%d\x00%d\x00%s", choice.Index, toolIdx, name)
			activeKey := fmt.Sprintf("active\x00%d\x00%d\x00%s", choice.Index, toolIdx, name)
			callID := strings.TrimSpace(tc.ID)
			if callID != "" {
				idKey := fmt.Sprintf("id\x00%d\x00%s", choice.Index, callID)
				if _, ok := seen[idKey]; ok {
					continue
				}
				seen[idKey] = struct{}{}
				seen[activeKey] = struct{}{}
				if _, delayedID := seen[fallbackKey]; delayedID {
					delete(seen, fallbackKey)
					continue
				}
			} else {
				if _, ok := seen[fallbackKey]; ok {
					continue
				}
				if _, ok := seen[activeKey]; ok {
					continue
				}
				seen[fallbackKey] = struct{}{}
				seen[activeKey] = struct{}{}
			}
			*names = append(*names, name)
		}
	}
	return streamResponse
}

func decodeChatResponse(c *gin.Context, info *relaycommon.RelayInfo, status int, responseBody []byte, response *dto.OpenAITextResponse) *types.NewAPIError {
	err := common.Unmarshal(responseBody, response)
	if err != nil {
		return types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
	}

	if oaiError := response.GetOpenAIError(); oaiError != nil && oaiError.Type != "" {
		return types.WithOpenAIError(*oaiError, status)
	}

	info.ObserveResponseModel(response.Model)
	// Preserve usage before prompt estimation or protocol conversion can replace it.
	service.ObserveChatUsage(info, &response.Usage, ojson.GetBytes(responseBody, "usage"))
	service.EstimateForwardedOutput(info, info.Generation.Usage, func() string {
		var text strings.Builder
		for i := range response.Choices {
			message := &response.Choices[i].Message
			text.WriteString(message.StringContent())
			text.WriteString(message.GetReasoningContent())
		}
		return text.String()
	})
	ObserveChatOutcome(c, info, responseBody, response.Choices, &response.Usage)
	for _, choice := range response.Choices {
		for _, tc := range choice.Message.ParseToolCalls() {
			info.CountBillableToolCallOnce(dto.BuildInCallFunctionCall, tc.Function.Name, tc.ID)
		}
	}
	info.ApplyVendorToolUsage(responseBody)
	return nil
}

// ObserveChatOutcome records output and completion before provider-specific
// usage normalization. It never writes a response or decides whether to retry.
func ObserveChatOutcome(c *gin.Context, info *relaycommon.RelayInfo, responseBody []byte, choices []dto.OpenAITextResponseChoice, usage *dto.Usage) {
	info.Generation.JSONUnfinished = true
	info.Generation.HasOutput = service.UsageHasOutputTokens(usage)
	for _, choice := range choices {
		if text, _ := choice.Message.Content.(string); text != "" || choice.Message.GetReasoningContent() != "" {
			info.Generation.HasOutput = true
		}
		if choice.FinishReason != "" && choice.FinishReason != "error" {
			info.Generation.JSONUnfinished = false
		}
		if choice.FinishReason == constant.FinishReasonContentFilter {
			info.PerformanceBusinessRejection = true
			common.SetContextKey(c, constant.ContextKeyAdminRejectReason, "openai_finish_reason=content_filter")
		}
	}
	if !info.Generation.HasOutput && len(choices) > 0 {
		info.Generation.HasOutput = chatHasOutput(responseBody)
	}
}

func missingPersonalAnswer() *types.NewAPIError {
	return types.NewErrorWithStatusCode(errors.New("missing chat completion"), types.ErrorCodeBadResponseBody, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
}

func OpenaiHandler(c *gin.Context, info *relaycommon.RelayInfo, resp *http.Response) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	var simpleResponse dto.OpenAITextResponse
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewOpenAIError(err, types.ErrorCodeReadResponseBodyFailed, http.StatusInternalServerError)
	}
	logger.LogDebug(c, "upstream response body bytes: %d", len(responseBody))
	// Unmarshal to simpleResponse
	if info.ChannelType == constant.ChannelTypeOpenRouter && info.ChannelOtherSettings.IsOpenRouterEnterprise() {
		// 尝试解析为 openrouter enterprise
		var enterpriseResponse openrouter.OpenRouterEnterpriseResponse
		err = common.Unmarshal(responseBody, &enterpriseResponse)
		if err != nil {
			return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
		}
		if enterpriseResponse.Success {
			responseBody = enterpriseResponse.Data
		} else {
			logger.LogError(c, common.LogText("openrouter enterprise response success=false (data bytes=%d)", len(enterpriseResponse.Data)))
			return nil, types.NewOpenAIError(fmt.Errorf("openrouter response success=false"), types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
		}
	}

	if apiErr := decodeChatResponse(c, info, resp.StatusCode, responseBody, &simpleResponse); apiErr != nil {
		return nil, apiErr
	}

	if service.IsPersonalInference(info) && (len(simpleResponse.Choices) != 1 || simpleResponse.Choices[0].Message.StringContent() == "") {
		return nil, missingPersonalAnswer()
	}
	forceFormat := false
	if info.ChannelSetting.ForceFormat {
		forceFormat = true
	}

	usageModified := false
	if simpleResponse.Usage.PromptTokens == 0 {
		completionTokens := simpleResponse.Usage.CompletionTokens
		if completionTokens == 0 {
			for _, choice := range simpleResponse.Choices {
				ctkm := tokenkit.Count(info.UpstreamModelName, choice.Message.StringContent()+choice.Message.GetReasoningContent())
				completionTokens += ctkm
			}
		}
		fallbackUsage := &dto.Usage{
			PromptTokens:     info.GetEstimatePromptTokens(),
			CompletionTokens: completionTokens,
			TotalTokens:      info.GetEstimatePromptTokens() + completionTokens,
		}
		simpleResponse.Usage = *fallbackUsage
		usageModified = true
	}

	applyUsagePostProcessing(info, &simpleResponse.Usage, responseBody)

	switch info.RelayFormat {
	case types.RelayFormatOpenAI:
		if usageModified {
			usageJSON, err := common.Marshal(simpleResponse.Usage)
			if err != nil {
				return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
			}
			responseBody, err = ojson.SetRawBytes(responseBody, "usage", usageJSON)
			if err != nil {
				return nil, types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusInternalServerError)
			}
		}
		if forceFormat {
			responseBody, err = common.Marshal(simpleResponse)
			if err != nil {
				return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
			}
		} else {
			break
		}
	case types.RelayFormatClaude:
		convertResult, err := service.ConvertResponse(c, info, types.RelayFormatClaude, &simpleResponse)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		claudeRespStr, err := common.Marshal(convertResult.Value)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		responseBody = claudeRespStr
	case types.RelayFormatGemini:
		convertResult, err := service.ConvertResponse(c, info, types.RelayFormatGemini, &simpleResponse)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		geminiRespStr, err := common.Marshal(convertResult.Value)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		responseBody = geminiRespStr
	}

	service.IOCopyBytesGracefully(c, resp, responseBody)

	return &simpleResponse.Usage, nil
}
