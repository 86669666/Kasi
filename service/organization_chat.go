package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/shopspring/decimal"
)

type OrganizationChatInput struct {
	RequestID string `json:"request_id"`
	PolicyID  string `json:"policy_id"`
	BudgetID  string `json:"budget_id"`
	Model     string `json:"model"`
	Messages  []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"messages"`
	Stream    bool `json:"stream"`
	MaxTokens int  `json:"max_tokens"`
}
type OrganizationChatReply struct {
	Finish             string `json:"-"`
	Prompt, Completion int64  `json:"-"`
	ChargeID           string `json:"charge_id"`
	Actual             string `json:"actual"`
	Text               string `json:"text,omitempty"`
}
type chatPacket struct {
	Error   common.RawMessage `json:"error"`
	Choices []struct {
		Index   int
		Finish  string `json:"finish_reason"`
		Delta   struct{ Content string }
		Message struct{ Content string }
	} `json:"choices"`
	Usage *struct {
		Prompt     int64  `json:"prompt_tokens"`
		Completion *int64 `json:"completion_tokens"`
		Total      int64  `json:"total_tokens"`
	}
}

// Exclusive organization tariff, denominated in quota per million text tokens.
func organizationChatCost(t model.OrganizationBillingTerms, in, out int64) (int64, error) {
	if in <= 0 || in > 1000000 || out < 0 || out > 16384 {
		return 0, model.ErrOrganizationInvalidInput
	}
	cost := decimal.NewFromInt(in).Mul(decimal.NewFromInt(t.InputRate)).Add(decimal.NewFromInt(out).Mul(decimal.NewFromInt(t.OutputRate))).Shift(-6).Ceil()
	n, e := common.QuotaFromDecimalStrict(cost)
	if e != nil || n <= 0 || int64(n) > t.Single {
		return 0, model.ErrOrganizationChargeFunds
	}
	return int64(n), nil
}

func RunOrganizationChat(ctx context.Context, i AuthIdentity, id int64, input OrganizationChatInput, emit func(string) error) (OrganizationChatReply, error) {
	return runOrganizationChat(ctx, i, id, input, emit, nil, nil)
}

func RunOrganizationKeyChat(ctx context.Context, raw string, input OrganizationChatInput, emit func(string) error) (OrganizationChatReply, error) {
	access, err := model.LookupOrganizationKey(ctx, raw, input.Model, input.Stream)
	if err != nil {
		return OrganizationChatReply{}, err
	}
	return runOrganizationChat(ctx, AuthIdentity{}, 0, input, emit, access, nil)
}

func runOrganizationChat(ctx context.Context, i AuthIdentity, id int64, input OrganizationChatInput, emit func(string) error, key *model.OrganizationKeyAccess, oauth *model.OrganizationOAuthAccess) (OrganizationChatReply, error) {
	var reply OrganizationChatReply
	n := len(input.Messages)
	if n == 0 || n > 64 || input.MaxTokens < 1 || input.MaxTokens > 16384 || input.Messages[n-1].Role != "user" {
		return reply, model.ErrOrganizationInvalidInput
	}
	bound := int64(32)
	for _, m := range input.Messages {
		if m.Role != "user" && m.Role != "assistant" || strings.TrimSpace(m.Content) == "" {
			return reply, model.ErrOrganizationInvalidInput
		}
		bound += int64(len(m.Content)) + 32
	}
	read := func() (model.OrganizationBillingView, error) {
		if oauth != nil {
			return oauth.Billing(ctx)
		}
		if key != nil {
			return key.Billing(ctx)
		}
		return model.ReadOrganizationBilling(ctx, i, id, false, true, model.OrganizationPage{})
	}
	v, err := read()
	if err != nil {
		return reply, err
	}
	p, b := v.Policy, v.Budget
	if p.Monthly <= 0 || b.Monthly <= 0 || input.Model != p.Model || key == nil && (input.PolicyID != strconv.FormatInt(p.ID, 10) || input.BudgetID != strconv.FormatInt(b.ID, 10)) {
		return reply, model.ErrOrganizationForbidden
	}
	reserve, err := organizationChatCost(p.OrganizationBillingTerms, bound, int64(input.MaxTokens))
	if err != nil {
		return reply, err
	}
	body := map[string]any{"model": p.Model, "messages": input.Messages, "max_tokens": input.MaxTokens, "stream": input.Stream}
	if input.Stream {
		body["stream_options"] = map[string]bool{"include_usage": true}
	}
	wire, err := common.Marshal(body)
	if err != nil {
		return reply, err
	}
	rec := model.OrganizationChatRecord{PolicyID: p.ID, BudgetID: b.ID, Model: p.Model, ChannelID: p.ChannelID, Stream: input.Stream}
	terms, err := common.Marshal([]any{"org-chat-v1", "default", p, b})
	if err != nil {
		return reply, err
	}
	r := model.OrganizationChargeRequest{OrganizationID: id, RequestKey: input.RequestID, PolicyHash: fmt.Sprintf("%x", sha256.Sum256(terms)), RequestHash: fmt.Sprintf("%x", sha256.Sum256(wire)), QuotaPerUnit: 1, Reserve: reserve, Key: key, OAuth: oauth, Chat: &rec}
	var request *http.Request
	if GetHttpClient() == nil {
		return reply, model.ErrOrganizationForbidden
	}
	charge, err := model.DispatchOrganizationChat(ctx, i, r, func(ch model.Channel) error {
		if ch.Type != constant.ChannelTypeOpenAI || ch.ChannelInfo.IsMultiKey || ch.Key == "" || strings.ContainsAny(ch.Key, "\r\n") {
			return model.ErrOrganizationForbidden
		}
		// Under the channel lock use read-only decoding. GetSetting can write
		// malformed settings back through a different database connection.
		for _, override := range []*string{ch.ParamOverride, ch.HeaderOverride} {
			if override == nil || *override == "" {
				continue
			}
			var values map[string]common.RawMessage
			if common.UnmarshalJsonStr(*override, &values) != nil || values == nil || len(values) != 0 {
				return model.ErrOrganizationForbidden
			}
		}
		if ch.Setting != nil && *ch.Setting != "" {
			var cfg dto.ChannelSettings
			if common.ValidateStrictJSONObject([]byte(*ch.Setting)) != nil || common.UnmarshalJsonStr(*ch.Setting, &cfg) != nil || cfg.Proxy != "" || cfg.SystemPrompt != "" || cfg.SystemPromptOverride {
				return model.ErrOrganizationForbidden
			}
		}
		mappedModel := p.Model
		if mapping := ch.GetModelMapping(); mapping != "" && mapping != "{}" {
			var names map[string]string
			if common.UnmarshalJsonStr(mapping, &names) != nil || names == nil {
				return model.ErrOrganizationForbidden
			}
			if name := names[p.Model]; name != "" {
				mappedModel = name
			}
		}
		// Keep the original request hash stable. Only adapt the mapped upstream wire format.
		body["model"] = mappedModel
		if dto.GetOpenAIChatCapabilities(mappedModel, "").UseMaxCompletionTokens {
			delete(body, "max_tokens")
			body["max_completion_tokens"] = input.MaxTokens
		}
		raw, e := common.Marshal(body)
		if e != nil {
			return e
		}
		u, e := url.Parse(strings.TrimRight(ch.GetBaseURL(), "/") + "/v1/chat/completions")
		if e != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Scheme != "https" && !(u.Scheme == "http" && u.Hostname() == "127.0.0.1") {
			return model.ErrOrganizationForbidden
		}
		request, e = http.NewRequestWithContext(ctx, "POST", u.String(), bytes.NewReader(raw))
		if e != nil {
			return model.ErrOrganizationInvalidInput
		}
		request.Header.Set("Authorization", "Bearer "+ch.Key)
		request.Header.Set("Content-Type", "application/json")
		return nil
	})
	if err != nil {
		return reply, err
	}
	call, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
	defer cancel()
	reply.ChargeID = strconv.FormatInt(charge.ID, 10)
	request.Header.Set("X-Organization-Charge", reply.ChargeID)
	client := *GetHttpClient()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	unconfirmed := func(stage string, status int, d upstreamDiagnostic) (OrganizationChatReply, error) {
		logger.LogWarn(call, "Organization chat unconfirmed charge=%d channel=%d stage=%s status=%d code=%s param=%s", charge.ID, p.ChannelID, stage, status, d.category, d.param)
		return OrganizationChatReply{ChargeID: reply.ChargeID}, ErrOrganizationChargeUnconfirmed
	}
	response, err := client.Do(request.WithContext(call))
	if err != nil {
		return unconfirmed("transport", 0, upstreamDiagnostic{})
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		var envelope struct {
			Error types.OpenAIError `json:"error"`
		}
		if raw, e := io.ReadAll(io.LimitReader(response.Body, 16<<10)); e == nil && common.Unmarshal(raw, &envelope) == nil {
			return unconfirmed("upstream", response.StatusCode, describeUpstreamError(envelope.Error, response.StatusCode))
		}
		return unconfirmed("upstream", response.StatusCode, upstreamDiagnostic{})
	}
	active := func() bool {
		current, e := read()
		return e == nil && current.Policy.ID == p.ID && current.Budget.ID == b.ID
	}
	var usage chatPacket
	finished, done := false, false
	consume := func(raw []byte) bool {
		var packet chatPacket
		if common.Unmarshal(raw, &packet) != nil || len(packet.Error) > 0 || usage.Usage != nil || len(packet.Choices) > 1 {
			return false
		}
		if len(packet.Choices) == 1 {
			choice := packet.Choices[0]
			if finished || choice.Index != 0 {
				return false
			}
			if choice.Finish != "" {
				if choice.Finish != "stop" && choice.Finish != "length" {
					return false
				}
				reply.Finish = choice.Finish
				finished = true
			}
			if input.Stream {
				if text := choice.Delta.Content; text != "" && emit != nil {
					if !active() || emit(text) != nil {
						emit = nil
					}
				}
			} else {
				reply.Text = choice.Message.Content
			}
		}
		if packet.Usage != nil {
			if !finished {
				return false
			}
			usage = packet
		}
		return true
	}
	reader := &io.LimitedReader{R: response.Body, N: 4 << 20}
	if input.Stream {
		scanner := bufio.NewScanner(reader)
		scanner.Buffer(nil, 1<<20)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, ":") {
				continue
			}
			data, ok := strings.CutPrefix(line, "data:")
			if !ok {
				break
			}
			data = strings.TrimSpace(data)
			if data == "[DONE]" {
				done = true
				break
			}
			if !consume([]byte(data)) {
				break
			}
		}
	} else {
		raw, e := io.ReadAll(reader)
		done = e == nil && consume(raw)
	}
	u := usage.Usage
	if !done || reader.N <= 0 || call.Err() != nil || u == nil || u.Completion == nil || *u.Completion > int64(input.MaxTokens) || u.Prompt > bound || u.Total != u.Prompt+*u.Completion {
		return unconfirmed("invalid_usage_or_response", response.StatusCode, upstreamDiagnostic{})
	}
	cost, e := organizationChatCost(p.OrganizationBillingTerms, u.Prompt, *u.Completion)
	if e != nil || cost > reserve || model.FinishOrganizationChat(context.WithoutCancel(ctx), charge, u.Prompt, *u.Completion, cost) != nil {
		return unconfirmed("settlement", response.StatusCode, upstreamDiagnostic{})
	}
	if !active() || input.Stream && emit == nil {
		return OrganizationChatReply{}, model.ErrOrganizationForbidden
	}
	reply.Prompt, reply.Completion = u.Prompt, *u.Completion
	reply.Actual = strconv.FormatInt(cost, 10)
	return reply, nil
}

func RunOrganizationOAuthChat(ctx context.Context, a *model.OrganizationOAuthAccess, input OrganizationChatInput, emit func(string) error) (OrganizationChatReply, error) {
	if a == nil || a.OrgID <= 0 {
		return OrganizationChatReply{}, model.ErrOrganizationForbidden
	}
	return runOrganizationChat(ctx, AuthIdentity{}, a.OrgID, input, emit, nil, a)
}
