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
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/shopspring/decimal"
)

type OrganizationChatInput struct {
	RouteVersion string `json:"-"`
	RequestID    string `json:"request_id"`
	PolicyID     string `json:"policy_id"`
	BudgetID     string `json:"budget_id"`
	Model        string `json:"model"`
	Messages     []struct {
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
	Usage *organizationUsage `json:"usage"`
}

type organizationUsage struct {
	Prompt       int64                    `json:"prompt_tokens"`
	Completion   *int64                   `json:"completion_tokens"`
	Total        int64                    `json:"total_tokens"`
	Hit          *int64                   `json:"prompt_cache_hit_tokens"`
	Details      organizationCacheDetails `json:"prompt_tokens_details"`
	InputDetails organizationCacheDetails `json:"input_tokens_details"`
}

type organizationCacheDetails struct {
	Read          *int64 `json:"cached_tokens"`
	Write         *int64 `json:"cache_write_tokens"`
	Creation      *int64 `json:"cached_creation_tokens"`
	CreationInput *int64 `json:"cache_creation_input_tokens"`
	Split         *struct {
		Short int64 `json:"ttl_30m_tokens"`
		Long  int64 `json:"ttl_12h_tokens"`
	} `json:"cache_write_tokens_details"`
}

// Preserve explicit zero and reject duplicate or null billing fields.
func (u *organizationUsage) UnmarshalJSON(data []byte) error {
	if err := common.ValidateStrictJSONObject(data); err != nil {
		return err
	}
	type wire organizationUsage
	return common.Unmarshal(data, (*wire)(u))
}

// OpenAI chat includes reads and writes in prompt_tokens. Alternate
// representations of a count must agree, and long writes are a subset.
func (u organizationUsage) cacheUsage() (model.OrganizationCacheUsage, error) {
	var cache model.OrganizationCacheUsage
	if u.Prompt <= 0 || u.Prompt > 1000000 {
		return cache, model.ErrOrganizationInvalidInput
	}
	var read, write, long *int64
	merge := func(dst **int64, v *int64) bool {
		if v == nil {
			return true
		}
		if *v < 0 || *v > u.Prompt || *dst != nil && **dst != *v {
			return false
		}
		*dst = v
		return true
	}
	if !merge(&read, u.Hit) {
		return cache, model.ErrOrganizationInvalidInput
	}
	for _, d := range []organizationCacheDetails{u.Details, u.InputDetails} {
		if !merge(&read, d.Read) || !merge(&write, d.Write) || !merge(&write, d.Creation) || !merge(&write, d.CreationInput) {
			return cache, model.ErrOrganizationInvalidInput
		}
		if split := d.Split; split != nil {
			if split.Short < 0 || split.Short > u.Prompt || !merge(&long, &split.Long) {
				return cache, model.ErrOrganizationInvalidInput
			}
			sum := split.Short + split.Long
			if !merge(&write, &sum) {
				return cache, model.ErrOrganizationInvalidInput
			}
		}
	}
	if read != nil {
		cache.Read = *read
	}
	if write != nil {
		cache.Write = *write
	}
	if long != nil {
		cache.Long = *long
	}
	if cache.Write > u.Prompt-cache.Read {
		return cache, model.ErrOrganizationInvalidInput
	}
	return cache, nil
}

// All rates are quota per million tokens. Round once, after adding categories.
func organizationChatCost(t model.OrganizationBillingTerms, ch model.OrganizationChannel, in, out int64, cache model.OrganizationCacheUsage) (int64, error) {
	if in <= 0 || in > 1000000 || out < 0 || out > 16384 || min(cache.Read, cache.Write, cache.Long) < 0 || cache.Read > in || cache.Write > in-cache.Read || cache.Long > cache.Write {
		return 0, model.ErrOrganizationInvalidInput
	}
	amount := func(tokens, rate int64) decimal.Decimal {
		return decimal.NewFromInt(tokens).Mul(decimal.NewFromInt(rate))
	}
	cost := amount(in-cache.Read-cache.Write, t.InputRate).
		Add(amount(cache.Read, ch.CacheReadRate)).
		Add(amount(cache.Write-cache.Long, ch.CacheWriteRate)).
		Add(amount(cache.Long, ch.CacheLongRate)).
		Add(amount(out, t.OutputRate)).Shift(-6).Ceil()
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

func organizationCacheKey(ch model.OrganizationChannel, actor model.OrganizationCharge, revision int64, oauth bool) (string, error) {
	scope, err := common.Marshal([]any{"organization-v1", ch.Scope, ch.BaseURL, actor.OrganizationID, actor.ActorUserID, revision, actor.OrganizationKeyID, oauth, ch.ChannelID, ch.Model, ch.Upstream})
	if err != nil {
		return "", err
	}
	return common.GenerateHMACWithKey([]byte(ch.Key), string(scope)), nil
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
	var ch model.OrganizationChannel
	var limit int64
	read := func() (model.OrganizationBillingView, error) {
		if oauth != nil {
			return oauth.Billing(ctx)
		}
		if key != nil {
			return key.Billing(ctx)
		}
		return model.ReadOrganizationBilling(ctx, i, id, false, true, model.OrganizationPage{})
	}
	var v model.OrganizationBillingView
	var err error
	if input.RouteVersion != "" {
		if oauth == nil {
			return reply, model.ErrOrganizationForbidden
		}
		v, ch, limit, err = oauth.TextQuote(ctx, input.Model, input.RouteVersion, input.RequestID)
	} else {
		v, err = read()
	}
	if err != nil {
		return reply, err
	}
	p, b := v.Policy, v.Budget
	if p.Monthly <= 0 || b.Monthly <= 0 || input.Model != p.Model || key == nil && (input.PolicyID != strconv.FormatInt(p.ID, 10) || input.BudgetID != strconv.FormatInt(b.ID, 10)) {
		return reply, model.ErrOrganizationForbidden
	}
	if input.RouteVersion == "" {
		ch, err = model.LoadOrganizationChannel(p)
	}
	if err != nil || p.OrganizationID <= 0 || b.OrganizationID != p.OrganizationID {
		return reply, model.ErrOrganizationForbidden
	}
	worst := p.OrganizationBillingTerms
	worst.InputRate = max(worst.InputRate, ch.CacheReadRate, ch.CacheWriteRate, ch.CacheLongRate)
	if input.RouteVersion != "" {
		// One rounding operation, as in settlement. Search for the largest affordable completion.
		worst.Single = min(worst.Single, limit)
		lo, hi := 0, input.MaxTokens
		for lo < hi {
			mid := (lo + hi + 1) / 2
			if _, e := organizationChatCost(worst, ch, bound, int64(mid), model.OrganizationCacheUsage{}); e != nil {
				hi = mid - 1
			} else {
				lo = mid
			}
		}
		if lo == 0 {
			return reply, model.ErrOrganizationChargeFunds
		}
		input.MaxTokens = lo
	}
	reserve, err := organizationChatCost(worst, ch, bound, int64(input.MaxTokens), model.OrganizationCacheUsage{})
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
	rec := model.OrganizationChatRecord{RouteVersion: input.RouteVersion, InputRate: p.InputRate, OutputRate: p.OutputRate, MaxTokens: input.MaxTokens, PolicyID: p.ID, BudgetID: b.ID, Model: p.Model, ChannelID: p.ChannelID, Stream: input.Stream}
	terms, err := common.Marshal([]any{"org-chat-v2", p.OrganizationID, p, b, input.RouteVersion, ch.Upstream, ch.Scope, ch.BaseURL, ch.CacheReadRate, ch.CacheWriteRate, ch.CacheLongRate})
	if err != nil {
		return reply, err
	}
	r := model.OrganizationChargeRequest{OrganizationID: id, RequestKey: input.RequestID, PolicyHash: fmt.Sprintf("%x", sha256.Sum256(terms)), RequestHash: fmt.Sprintf("%x", sha256.Sum256(wire)), QuotaPerUnit: 1, Reserve: reserve, Key: key, OAuth: oauth, Chat: &rec}
	var request *http.Request
	if GetHttpClient() == nil {
		return reply, model.ErrOrganizationForbidden
	}
	charge, err := model.DispatchOrganizationChat(ctx, i, r, ch, func(actor model.OrganizationCharge) error {
		// Derive from the locked actor, including for OAuth and organization keys.
		// Never forward user-supplied keys or share a personal cache namespace.
		cacheKey, e := organizationCacheKey(ch, actor, b.MemberRevision, oauth != nil)
		if e != nil {
			return e
		}
		body["prompt_cache_key"] = cacheKey
		mappedModel := ch.Upstream
		body["model"] = mappedModel
		if dto.GetOpenAIChatCapabilities(mappedModel, "").UseMaxCompletionTokens {
			delete(body, "max_tokens")
			body["max_completion_tokens"] = input.MaxTokens
		}
		raw, e := common.Marshal(body)
		if e != nil {
			return e
		}
		u, e := url.Parse(strings.TrimRight(ch.BaseURL, "/") + "/v1/chat/completions")
		if e != nil || u.Host == "" || u.Opaque != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Scheme != "https" && !(u.Scheme == "http" && u.Hostname() == "127.0.0.1") {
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
		if e == nil && input.RouteVersion != "" {
			e = oauth.CheckTextRoute(current.Policy, input.Model, input.RouteVersion)
		}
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
	cache, e := u.cacheUsage()
	if e != nil {
		return unconfirmed("invalid_cache_usage", response.StatusCode, upstreamDiagnostic{})
	}
	cost, e := organizationChatCost(p.OrganizationBillingTerms, ch, u.Prompt, *u.Completion, cache)
	if e != nil || cost > reserve || model.FinishOrganizationChatUsage(context.WithoutCancel(ctx), charge, u.Prompt, *u.Completion, cost, cache) != nil {
		return unconfirmed("settlement", response.StatusCode, upstreamDiagnostic{})
	}
	if !active() || input.Stream && emit == nil {
		// The charge has settled. Withhold the reply but let Loxi query its receipt.
		if input.RouteVersion != "" {
			return OrganizationChatReply{}, ErrOrganizationChargeUnconfirmed
		}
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
