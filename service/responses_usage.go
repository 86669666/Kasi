package service

import (
	"fmt"
	"strings"

	"github.com/MoeForge/moego/ojson"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/tokenkit"
)

// ResponsesUsageAccumulator owns the accounting facts for one Responses stream.
// HTTP SSE and WebSocket transports feed the same events into it, then settle
// Finish's usage through the normal text billing path, including interrupted
// streams. Observe and Finish must be called by the same stream owner.
type ResponsesUsageAccumulator struct {
	info           *relaycommon.RelayInfo
	usage          *dto.Usage
	outputText     strings.Builder
	imageCounter   relaycommon.ImageGenerationCallCounter
	imageCommitted bool
	started        bool
	finished       bool
}

func NewResponsesUsageAccumulator(info *relaycommon.RelayInfo) *ResponsesUsageAccumulator {
	return &ResponsesUsageAccumulator{info: info, usage: &dto.Usage{}}
}

// Observe feeds one decoded stream event. raw is the same event's wire bytes;
// the vendor tool-usage reader runs on it once, at the terminal event.
func (a *ResponsesUsageAccumulator) Observe(event *dto.ResponsesStreamResponse, raw []byte) {
	if a == nil || event == nil || a.finished {
		return
	}
	if event.Response != nil {
		a.info.ObserveResponseModel(event.Response.Model)
	}
	a.started = true
	ObserveResponsesOutcome(a.info, event)
	switch event.Type {
	case "response.completed", "response.done", "response.failed", "response.incomplete", "response.cancelled", "response.canceled":
		if event.Response != nil {
			ApplyResponsesUsage(a.usage, event.Response.Usage)
			if a.outputText.Len() == 0 {
				// Some upstreams carry the output only on the terminal event.
				a.outputText.WriteString(relayconvert.ExtractOutputTextFromResponses(event.Response))
			}
		}
		// Vendor counts are cumulative on the terminal event and replace the
		// web_search_call items counted from output_item.done.
		a.info.ApplyVendorToolUsage(raw)
		if a.imageCommitted {
			return
		}
		// Images that completed before any terminal, failed ones included,
		// were delivered and stay billable; Observe still skips unfinished
		// image items.
		if event.Response != nil {
			for i := range event.Response.Output {
				a.imageCounter.Observe(&event.Response.Output[i], &i)
			}
		}
		a.imageCounter.Commit(a.info)
		a.imageCommitted = true
	case "response.output_text.delta", "response.function_call_arguments.delta",
		"response.reasoning_summary_text.delta", "response.reasoning_text.delta", "response.refusal.delta":
		// Every delta kind here is generated output that upstream bills as
		// output tokens, so all of them feed the missing-usage estimate.
		a.outputText.WriteString(event.Delta)
	case dto.ResponsesOutputTypeItemDone:
		if event.Item == nil {
			return
		}
		switch event.Item.Type {
		case dto.BuildInCallWebSearchCall:
			if a.info.IsBillableWebSearchCall(event.Item) {
				a.info.CountBillableToolCall(event.Item.Type, "")
			}
		case dto.BuildInCallFileSearchCall, dto.BuildInCallFunctionCall:
			a.info.CountBillableToolCall(event.Item.Type, event.Item.Name)
		case dto.ResponsesOutputTypeImageGenerationCall:
			if !a.imageCommitted {
				a.imageCounter.Observe(event.Item, event.OutputIndex)
			}
		}
	}
}

func (a *ResponsesUsageAccumulator) Finish() *dto.Usage {
	if a.finished {
		return a.usage
	}
	a.finished = true
	// A final image item can already have reached the client before the stream
	// disconnects, so completed tool usage is retained even without a terminal.
	if !a.imageCommitted {
		a.imageCounter.Commit(a.info)
		a.imageCommitted = true
	}
	if a.usage.CompletionTokens == 0 {
		if output := a.outputText.String(); output != "" {
			a.usage.CompletionTokens = tokenkit.Count(a.info.GetUpstreamModelName(), output)
		}
	}
	// Upstream bills the prompt as soon as it starts generating, so a stream
	// that produced any event but no usage still owes its input tokens unless
	// upstream reported an explicit failure.
	billsPrompt := a.usage.CompletionTokens != 0 || (a.started && !a.info.StreamStatus.ResponseFailed())
	if a.usage.PromptTokens == 0 && billsPrompt {
		a.usage.PromptTokens = a.info.GetEstimatePromptTokens()
	}
	a.usage.TotalTokens = a.usage.PromptTokens + a.usage.CompletionTokens
	if a.usage.BillingUsage != nil {
		a.usage.BillingUsage = dto.CloneBillingUsageWithEstimatedCompletion(a.usage.BillingUsage, a.usage.CompletionTokens)
	}
	return a.usage
}

// ObserveResponsesOutcome records the protocol outcome of one Responses event
// on the stream status for health classification. Only codes and types are
// kept; messages never leave the event.
func ObserveResponsesOutcome(info *relaycommon.RelayInfo, event *dto.ResponsesStreamResponse) {
	if info == nil || info.StreamStatus == nil || event == nil {
		return
	}
	if kind := event.FailureType(); kind != "" {
		if kind == dto.ResponsesEventCancelled {
			info.StreamStatus.MarkCancelled()
			return
		}
		code, errorType := event.Code, ""
		if event.Response != nil {
			if oaiErr := event.Response.GetOpenAIError(); oaiErr != nil {
				if oaiErr.Code != nil {
					code = fmt.Sprint(oaiErr.Code)
				}
				errorType = oaiErr.Type
			}
		}
		info.StreamStatus.MarkFailed(code, errorType, 0)
		return
	}
	responseStatus := event.Response.StatusString()
	switch {
	case event.Type == "response.incomplete" || responseStatus == "incomplete":
		reason := ""
		if event.Response != nil && event.Response.IncompleteDetails != nil {
			reason = event.Response.IncompleteDetails.Reason
		}
		info.StreamStatus.MarkIncomplete(reason)
	case event.Type == "response.completed" || event.Type == "response.done" || responseStatus == "completed":
		info.StreamStatus.MarkCompleted()
	}
}

func ApplyResponsesUsage(dst *dto.Usage, src *dto.Usage) {
	if dst == nil || src == nil {
		return
	}
	incoming := relayconvert.NormalizeResponsesUsage(src)
	if src.InputTokensDetails != nil {
		inputDetails := src.InputTokensDetails.Clone()
		incoming.InputTokensDetails = &inputDetails
	}
	if src.OutputTokensDetails != nil {
		incoming.CompletionTokenDetails = *src.OutputTokensDetails
	}
	incoming.PromptCacheHitTokens = src.PromptCacheHitTokens
	dto.MergeUsageNonZero(dst, incoming)
	outputDetails := dst.CompletionTokenDetails
	if outputDetails != (dto.OutputTokenDetails{}) {
		dst.OutputTokensDetails = &outputDetails
	}
}

// BufferedResponsesUsage collects cumulative counters before the converter
// fills missing output. It never counts or commits tools a second time.
type BufferedResponsesUsage struct {
	usage                    dto.Usage
	answer, reasoning, other strings.Builder
}

func (b *BufferedResponsesUsage) Observe(event *dto.ResponsesStreamResponse, raw []byte) {
	if event.Response != nil && event.Response.Usage != nil {
		ApplyResponsesUsage(&b.usage, event.Response.Usage)
		// A missing field retains the previous snapshot. An explicit zero
		// cancels a prior cache hit even though MergeUsageNonZero skips it.
		if read := ojson.GetBytes(raw, "response.usage.input_tokens_details.cached_tokens"); read.Type == ojson.Number && read.Num == 0 {
			b.usage.PromptTokensDetails.CachedTokens = 0
			b.usage.PromptCacheHitTokens = 0
			if b.usage.InputTokensDetails != nil {
				b.usage.InputTokensDetails.CachedTokens = 0
			}
		}
	}
	switch event.Type {
	case "response.output_text.delta":
		b.answer.WriteString(event.Delta)
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		b.reasoning.WriteString(event.Delta)
	case "response.function_call_arguments.delta", "response.refusal.delta":
		b.other.WriteString(event.Delta)
	}
}

// Complete returns whether missing usage was estimated locally.
// Recovered answer items replace (rather than repeat) streamed text.
func (b *BufferedResponsesUsage) Complete(response *dto.OpenAIResponsesResponse, model string, prompt int) bool {
	estimated := false
	if b.usage.CompletionTokens == 0 {
		answer := relayconvert.ExtractAssistantTextFromResponses(response)
		if answer == "" {
			answer = b.answer.String()
		}
		if answer == "" && b.reasoning.Len() == 0 {
			answer = relayconvert.ExtractReasoningTextFromResponses(response)
		}
		if output := b.reasoning.String() + answer + b.other.String(); output != "" {
			b.usage.CompletionTokens = tokenkit.Count(model, output)
			estimated = true
		}
	}
	if b.usage.CompletionTokens == 0 {
		return false
	}
	if b.usage.PromptTokens == 0 {
		b.usage.PromptTokens = prompt
		estimated = true
	}
	b.usage.TotalTokens = b.usage.PromptTokens + b.usage.CompletionTokens
	usage := dto.MergeUsageNonZero(response.Usage, &b.usage)
	usage.InputTokens = b.usage.PromptTokens
	usage.OutputTokens = b.usage.CompletionTokens
	response.Usage = usage
	return estimated
}
