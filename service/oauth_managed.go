package service

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/reasoning"
	"github.com/gin-gonic/gin"
)

const managedModel = "gpt-6-luna"

type managedPayer struct {
	Username string
	Group    string
}
type managedPolicy struct {
	GroupModels bool `json:"group_models,omitempty"`
	Shared      bool `json:"Shared,omitempty"`
	Native      bool `json:"Native,omitempty"`
	Version     string
	Channel     int
	Payers      map[string]managedPayer
	Limits      *ManagedLimits `json:"limits,omitempty"`
}

type ManagedLimits struct {
	Efforts []reasoning.Effort `json:"reasoning_efforts,omitempty"`
	Default int                `json:"default_output_tokens"`
	Max     int                `json:"max_output_tokens"`
	Input   int                `json:"input_budget"`
}

func PersonalChatLimits(name string) *ManagedLimits {
	p := CurrentOAuthProviderBridge().Public()
	if p == nil || p.managed == nil || !p.managed.GroupModels && (len(p.personalModels) != 1 || name != p.personalModels[0]) {
		return nil
	}
	return p.managed.Limits
}

// Only explicitly configured effort names are eligible. Unlike general adapters,
// this contract never normalizes an unrecognized spelling or model suffix.
func (l *ManagedLimits) validEfforts() bool {
	if l.Efforts == nil {
		return true
	}
	if len(l.Efforts) == 0 || l.Efforts[0] != reasoning.EffortNone {
		return false
	}
	supported := []reasoning.Effort{reasoning.EffortNone, reasoning.EffortLow, reasoning.EffortMedium, reasoning.EffortHigh, reasoning.EffortXHigh, reasoning.EffortMax}
	for _, value := range l.Efforts {
		index := slices.Index(supported, value)
		if index < 0 {
			return false
		}
		supported = supported[index+1:]
	}
	return true
}

func (m managedPolicy) validVersion() bool {
	if m.Limits == nil {
		return m.Version == meterVersion
	}
	l := m.Limits
	return m.Version == model.FlexibleMeterVersion && l.validEfforts() && l.Default > 0 && l.Default <= l.Max && l.Max <= model.ManagedMaxOutput && l.Input >= 2048 && l.Input <= 32768
}

func (b *OAuthProviderBridge) configureManaged(raw string) error {
	if raw == "" {
		return nil
	}
	var m managedPolicy
	p := b.Public()
	if common.UnmarshalStrictObject([]byte(raw), &m) != nil || !m.validVersion() || !m.validRoute(os.Getenv("OAUTH_EXCLUSIVE_CHANNEL_ID")) || os.Getenv("OAUTH_TEXT_PILOT") != "" || p == nil || !p.firstParty.Skip || !p.firstParty.Inference || p.personalMaxQuota <= 0 {
		return ErrOAuthProviderConfiguration
	}
	if m.GroupModels {
		if !m.Shared || m.Payers != nil || !slices.Equal(p.personalModels, []string{"@group"}) {
			return ErrOAuthProviderConfiguration
		}
	} else if len(m.Payers) == 0 || !slices.Equal(p.personalModels, []string{managedModel}) {
		return ErrOAuthProviderConfiguration
	}
	for key, u := range m.Payers {
		id, err := strconv.Atoi(key)
		if err != nil || id <= 0 || strconv.Itoa(id) != key || u.Username == "" || u.Group == "" {
			return ErrOAuthProviderConfiguration
		}
	}
	p.managed = &m
	return nil
}
func (m managedPolicy) validRoute(pin string) bool {
	if m.Shared {
		return m.Native && m.Channel == 0 && pin == "" && m.Version == model.FlexibleMeterVersion && m.Limits != nil && len(m.Limits.Efforts) > 0
	}
	return m.Channel > 0 && m.Native == (pin != "") && (!m.Native || strconv.Itoa(m.Channel) == pin && m.Version == model.FlexibleMeterVersion)
}

func SharedWalletEnabled() bool {
	p := CurrentOAuthProviderBridge().Public()
	return p != nil && p.managed != nil && p.managed.Shared
}
func ManagedChatEnabled() bool {
	p := CurrentOAuthProviderBridge().Public()
	return p != nil && p.managed != nil
}
func (m *managedPolicy) allowedUser(id int, username, group string) bool {
	if id <= 0 || username == "" || group == "" {
		return false
	}
	if m.GroupModels {
		return m.Shared && m.Native
	}
	payer, ok := m.Payers[strconv.Itoa(id)]
	return ok && username == payer.Username && group == payer.Group
}

func (a *OAuthUserInfoAccess) managedUser(ctx context.Context, p *OAuthPublic, scope string) (*model.UserBase, error) {
	f := p.firstParty
	if a.identity.issuer != f.Issuer || a.identity.clientID != f.ClientID || slices.Contains(a.identity.scopes, "tokens:write") {
		return nil, ErrOAuthInsufficientScope
	}
	u, err := a.PersonalUser(ctx, scope)
	if err != nil {
		return nil, err
	}
	if !model.ManagedChatRoleAllowed(u.Role, p.managed.GroupModels) || u.Status != common.UserStatusEnabled || !p.managed.allowedUser(u.Id, u.Username, u.Group) || model.DB != model.LOG_DB {
		return nil, ErrOAuthInsufficientScope
	}
	return u, nil
}

var chatModelID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,199}$`)
var otherTask = regexp.MustCompile(`(?i)(^|[-_.:])(embedding[s]?|embed|rerank|moderation|whisper|transcribe|tts|audio|realtime|image|sora|video)([-_.:]|$)`)

func chatModel(name string, meta model.ModelCapabilityMetadata) bool {
	return chatModelID.MatchString(name) && !strings.HasPrefix(name, "sk-") && !common.IsImageGenerationModel(name) && !common.IsOpenAIResponseOnlyModel(name) && !otherTask.MatchString(name) &&
		(meta.InputModalities == nil || slices.Contains(*meta.InputModalities, "text")) && (meta.OutputModalities == nil || slices.Contains(*meta.OutputModalities, "text"))
}

func (m *managedPolicy) route(ctx context.Context, group, name string) (int, string, error) {
	db := model.DB.WithContext(ctx)
	if m.Shared {
		if m.GroupModels {
			if !chatModel(name, model.ModelCapabilityMetadataSnapshot()[name]) {
				return 0, "", ErrOAuthInsufficientScope
			}
		} else if name != managedModel {
			return 0, "", ErrOAuthInsufficientScope
		}
		return model.PickWalletChannel(db, group, name, nil)
	}
	if name != managedModel {
		return 0, "", ErrOAuthInsufficientScope
	}
	if m.Native {
		key, err := model.WalletChannelKey(db, m.Channel, group, name, false)
		return m.Channel, key, err
	}
	return m.Channel, "", model.ManagedChannel(db, m.Channel, name)
}

func (m *managedPolicy) catalogue(ctx context.Context, group string) ([]string, error) {
	names := []string{managedModel}
	if m.GroupModels {
		var err error
		names, err = model.WalletGroupModels(model.DB.WithContext(ctx), group)
		if err != nil {
			return nil, ErrOAuthResourceUnavailable
		}
	} else if _, _, err := m.route(ctx, group, managedModel); err != nil {
		return nil, ErrOAuthInsufficientScope
	}
	metadata := model.ModelCapabilityMetadataSnapshot()
	err := model.WithManagedPricing(func() error {
		names = slices.DeleteFunc(names, func(name string) bool {
			return (m.GroupModels && !chatModel(name, metadata[name])) || !meteredTariff(group, name)
		})
		return nil
	})
	if err != nil {
		return nil, ErrOAuthResourceUnavailable
	}
	if !m.GroupModels && len(names) == 0 {
		return nil, ErrOAuthInvalidToken
	}
	return names, nil
}
func (a *OAuthUserInfoAccess) VisiblePersonalModels(ctx context.Context, group string) ([]string, error) {
	p := CurrentOAuthProviderBridge().Public()
	if !ManagedChatEnabled() {
		return p.PersonalModels(ctx, group)
	}
	u, err := a.managedUser(ctx, p, OAuthModelsRead)
	if err != nil {
		return nil, err
	}
	if u.Group != group {
		return nil, ErrOAuthInvalidToken
	}
	return p.managed.catalogue(ctx, group)
}

type managedMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}
type managedRequest struct {
	Effort   *reasoning.Effort `json:"reasoning_effort,omitempty"`
	Max      *uint             `json:"max_completion_tokens,omitempty"`
	Model    string            `json:"model"`
	Messages []managedMessage  `json:"messages"`
	Stream   bool              `json:"stream"`
	Options  struct {
		Usage bool `json:"include_usage"`
	} `json:"stream_options"`
}

var (
	errChatReasoning = errors.New("chat_reasoning_limit")
	errChatInput     = errors.New("chat_input_limit")
	errChatOutput    = errors.New("chat_output_limit")
	errChatBudget    = errors.New("chat_budget_limit")
)

func (m managedPolicy) bodyLimit() int64 {
	if m.Limits != nil {
		return 32768
	}
	return 24576
}

func (m managedPolicy) parse(raw []byte, name string, exceeds func(...*uint) bool) (managedRequest, error) {
	var r managedRequest
	if int64(len(raw)) > m.bodyLimit() {
		return r, errChatInput
	}
	if common.UnmarshalStrictObject(raw, &r) != nil || (!m.GroupModels && r.Model != name) || r.Model == "" || !r.Stream || !r.Options.Usage || len(r.Messages) == 0 || r.Messages[len(r.Messages)-1].Role != "user" {
		return r, ErrOAuthInsufficientScope
	}
	if r.Effort != nil && (m.Limits == nil || !slices.Contains(m.Limits.Efforts, *r.Effort)) {
		return r, errChatReasoning
	}
	if m.Limits == nil {
		if r.Max != nil || len(r.Messages) > 64 {
			return r, ErrOAuthInsufficientScope
		}
	} else {
		if common.ValidateJSONObjectFields(raw, []string{"model", "messages", "stream", "stream_options"}, []string{"max_completion_tokens", "reasoning_effort"}) != nil {
			return r, ErrOAuthInsufficientScope
		}
		if r.Max != nil && (*r.Max == 0 || exceeds(r.Max) || *r.Max > uint(m.Limits.Max)) {
			return r, errChatOutput
		}
		if len(r.Messages) > 512 {
			return r, errChatInput
		}
	}
	for _, msg := range r.Messages {
		if !slices.Contains([]string{"user", "assistant", "system", "developer"}, msg.Role) || strings.TrimSpace(msg.Content) == "" {
			return r, ErrOAuthInsufficientScope
		}
	}
	return r, nil
}

// There is no channel adaptor, proxy, redirect or transport retry on this path.
// Only an admitted principal can submit a short-lived receipt to the local socket.
func (a *OAuthUserInfoAccess) ManagedChat(c *gin.Context, resolve ManagedPriceResolver, exceeds func(...*uint) bool) {
	deny := func(code int) { c.AbortWithStatusJSON(code, gin.H{"error": "managed_chat_unavailable"}) }
	p := CurrentOAuthProviderBridge().Public()
	ctx, cancel := context.WithTimeout(c.Request.Context(), 90*time.Second)
	defer cancel()
	storage, err := common.GetBodyStorage(c)
	if err == nil && storage.Size() > p.managed.bodyLimit() && p.managed.Limits != nil {
		c.AbortWithStatusJSON(400, gin.H{"error": errChatInput.Error()})
		return
	}
	if err != nil || storage.Size() > p.managed.bodyLimit() {
		deny(400)
		return
	}
	raw, err := storage.Bytes()
	if err != nil {
		deny(400)
		return
	}
	req, err := p.managed.parse(raw, p.personalModels[0], exceeds)
	if err == errChatInput || err == errChatOutput || err == errChatReasoning {
		c.AbortWithStatusJSON(400, gin.H{"error": err.Error()})
		return
	}
	messages := req.Messages
	if err != nil {
		deny(400)
		return
	}
	u, err := a.managedUser(ctx, p, OAuthInferenceWrite)
	if err != nil {
		deny(403)
		return
	}
	channelID, key, err := p.managed.route(ctx, u.Group, req.Model)
	if err != nil {
		deny(403)
		return
	}
	q, err := freezeManaged(c, u, req, p.personalMaxQuota, p.managed, resolve)
	if p.managed.Limits != nil {
		if err == errChatInput {
			c.AbortWithStatusJSON(400, gin.H{"error": err.Error()})
			return
		}
		if err == errChatBudget {
			c.AbortWithStatusJSON(403, gin.H{"error": err.Error()})
			return
		}
	}
	if err != nil {
		deny(403)
		return
	}
	frozen, err := common.Marshal(q)
	if err != nil {
		deny(503)
		return
	}
	claims := oauthGrantClaims(a.identity, false)
	r := model.PersonalInferenceCharge{Ref: model.PersonalInferenceRef(c.GetString(common.RequestIdKey)), UserID: u.Id, UserGroup: u.Group, Metering: string(frozen), Amount: q.Reserve, ChannelID: channelID, Version: 1, ModelName: q.Model, GrantRef: model.OAuthGrantRef(claims.Issuer, claims.GrantID), GrantRevision: a.identity.grantRevision}
	ok, err := r.ReserveManaged(ctx, claims, p.clientPolicy(a.identity.clientID), u.Username, p.personalMaxQuota, key, p.managed.Shared, p.managed.GroupModels)
	if err != nil {
		deny(503)
		return
	}
	if !ok {
		deny(403)
		return
	}
	b := &personalCharge{receipt: r}
	defer b.Refund(c)
	if p.managed.Shared {
		bind := func(attempt model.PersonalInferenceCharge, next int, secret string) (int64, error) {
			return -1, attempt.BindWalletAttempt(ctx, claims, p.clientPolicy(a.identity.clientID), u.Username, next, secret, p.managed.GroupModels)
		}
		sendShared(walletTransport("shared"), c, ctx, b, u.Username, q, messages, key, min(a.identity.expiresAt, a.identity.grantExpiresAt), bind, func(id int, usage model.ManagedUsage) error {
			settle, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			return b.receipt.SettleManaged(settle, usage)
		})
		return
	}
	if currentUser, err := a.managedUser(ctx, p, OAuthInferenceWrite); err != nil || currentUser.Group != u.Group {
		deny(403)
		return
	}
	if _, current, err := p.managed.route(ctx, u.Group, req.Model); err != nil || current != key {
		deny(403)
		return
	}
	until := min(time.Now().Unix()+5, a.identity.expiresAt, a.identity.grantExpiresAt)
	envelope := gin.H{"version": q.Version, "model": q.Model, "input_limit": q.InputLimit, "output_limit": q.OutputLimit, "quote": digestOAuth(string(frozen)), "receipt": r.Ref, "payer": u.Id, "amount": r.Amount, "channel": r.ChannelID, "until": until, "messages": messages}
	if q.Effort != "" {
		envelope["reasoning_effort"] = q.Effort
	}
	body, err := common.Marshal(envelope)
	if err != nil || len(body) > 32768 || until <= time.Now().Unix() {
		deny(400)
		return
	}
	if ctx.Err() != nil {
		deny(403)
		return
	}
	// After submission, losing the downstream must not discard billable usage.
	upstream, stop := context.WithTimeout(context.WithoutCancel(ctx), 90*time.Second)
	defer stop()
	var submitted atomic.Bool
	upstream = httptrace.WithClientTrace(upstream, &httptrace.ClientTrace{WroteHeaders: func() { submitted.Store(true) }})
	outbound, err := http.NewRequestWithContext(upstream, "POST", "http://wallet/chat", bytes.NewReader(body))
	if err != nil {
		deny(500)
		return
	}
	endpoint := "chat"
	if key != "" {
		endpoint = "native"
		outbound.Header.Set("Authorization", "Bearer "+key)
		outbound.Header.Set("X-Wallet-Version", "native-1")
	}
	if ctx.Err() != nil || until <= time.Now().Unix() {
		deny(403)
		return
	}
	resp, err := walletTransport(endpoint).RoundTrip(outbound)
	b.settlementStarted = submitted.Load()
	if err != nil {
		deny(502)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict { // private peer confirms no delivery
		b.settlementStarted = false
	}
	if resp.StatusCode != 200 {
		deny(502)
		return
	}
	if !emitManaged(c, b, u.Username, q, resp.Body) && !c.Writer.Written() {
		deny(502)
	}
}

// A single authenticated terminal record follows all text. A broken or
// ambiguous response leaves the reservation for reconciliation.
type managedFrame struct {
	Effort         string `json:",omitempty"`
	Finish         string `json:",omitempty"`
	Text           string
	Done           bool
	Receipt, Quote string
	Usage          *managedTokens
	Total          int
}

func emitManaged(c *gin.Context, b *personalCharge, username string, q managedQuote, body io.Reader) bool {
	return emitCharged(c, b, username, q, body, func(_ int, u model.ManagedUsage) error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return b.receipt.SettleManaged(ctx, u)
	})
}

type settleUsage func(int, model.ManagedUsage) error

func emitCharged(c *gin.Context, b *personalCharge, username string, q managedQuote, body io.Reader, settle settleUsage) bool {
	r := b.receipt
	b.settlementStarted = true
	limited := &io.LimitedReader{R: body, N: 2 << 20}
	scan := bufio.NewScanner(limited)
	visible, disconnected := false, false
	var last *managedFrame
	var reply strings.Builder
	for scan.Scan() {
		var part managedFrame
		if last != nil || common.UnmarshalStrictObject(scan.Bytes(), &part) != nil {
			return false
		}
		if part.Done {
			if part.Effort != q.Effort || part.Text != "" || part.Usage == nil || part.Receipt != r.Ref || part.Quote != digestOAuth(r.Metering) {
				return false
			}
			last = &part
			continue
		}
		if part.Effort != "" || part.Finish != "" || part.Usage != nil || part.Text == "" || part.Total != 0 {
			return false
		}
		if !visible && strings.TrimSpace(part.Text) == "" {
			continue
		}
		visible = true
		if disconnected || c.Request.Context().Err() != nil {
			disconnected = true
			continue
		}
		if b.bufferReply {
			reply.WriteString(part.Text)
			continue
		}
		data, _ := common.Marshal(gin.H{"id": r.Ref, "object": "chat.completion.chunk", "model": r.ModelName, "choices": []gin.H{{"index": 0, "delta": gin.H{"content": part.Text}, "finish_reason": nil}}})
		if !c.Writer.Written() {
			c.Header("Content-Type", "text/event-stream")
		}
		if _, err := c.Writer.WriteString("data: " + string(data) + "\n\n"); err != nil {
			disconnected = true
			continue
		}
		c.Writer.Flush()
	}
	if last == nil || !visible || scan.Err() != nil || limited.N == 0 {
		return false
	}
	reason := "stop"
	if q.Version == model.FlexibleMeterVersion {
		if last.Finish != "stop" && last.Finish != "length" {
			return false
		}
		reason = last.Finish
	} else if last.Finish != "" {
		return false
	}
	t := *last.Usage
	log := model.NewLogOther()
	quota, err := q.cost(t, log)
	if err != nil || quota > r.Amount || last.Total != t.Input+t.Output {
		return false
	}
	err = settle(r.ChannelID, model.ManagedUsage{Username: username, Input: t.Input, Output: t.Output, Cached: t.Read, Written: t.Write, LongWrite: t.Long, Quota: quota, Other: log.JSONString()})
	if err != nil {
		common.SysError(common.LogText("OAuth wallet reservation unconfirmed for receipt %s", r.Ref))
		return false
	}
	if disconnected {
		return true
	}
	if b.bufferReply {
		c.JSON(200, gin.H{"id": r.Ref, "object": "chat.completion", "created": time.Now().Unix(), "model": r.ModelName, "choices": []gin.H{{"index": 0, "message": gin.H{"role": "assistant", "content": reply.String()}, "finish_reason": reason}}, "usage": gin.H{"prompt_tokens": t.Input, "completion_tokens": t.Output, "total_tokens": last.Total, "prompt_tokens_details": gin.H{"cached_tokens": t.Read, "cache_write_tokens": t.Write}}})
		return true
	}
	finish, _ := common.Marshal(gin.H{"id": r.Ref, "object": "chat.completion.chunk", "model": r.ModelName, "choices": []gin.H{{"index": 0, "delta": gin.H{}, "finish_reason": reason}}})
	usage, _ := common.Marshal(gin.H{"id": r.Ref, "object": "chat.completion.chunk", "model": r.ModelName, "choices": []gin.H{}, "usage": gin.H{"prompt_tokens": t.Input, "completion_tokens": t.Output, "total_tokens": last.Total, "prompt_tokens_details": gin.H{"cached_tokens": t.Read, "cache_write_tokens": t.Write}}})
	_, _ = c.Writer.WriteString("data: " + string(finish) + "\n\ndata: " + string(usage) + "\n\ndata: [DONE]\n\n")
	c.Writer.Flush()
	return true
}

func walletTransport(endpoint string) *http.Transport {
	return &http.Transport{DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 8192, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", "/run/wallet/"+endpoint+".sock")
	}}
}

var walletModelID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,199}$`)

// WalletModelIDs is exclusively for the saved-channel operator route.
// Never forward caller headers or follow an upstream redirect.
func WalletModelIDs(ctx context.Context, ch *model.Channel) ([]string, error) {
	if !ch.WalletConfiguration() && !(SharedWalletEnabled() && ch.WalletCompatible()) {
		return nil, errors.New("unsupported channel configuration")
	}
	return walletCatalogue(ctx, ch.Key)
}

// PreviewWalletModels never looks up a saved channel or uses a caller-supplied route.
func PreviewWalletModels(ctx context.Context, baseURL *string, key string) ([]string, error) {
	if !SharedWalletEnabled() || !model.WalletCatalogueCredential(baseURL, key) {
		return nil, errors.New("unsupported channel configuration")
	}
	return walletCatalogue(ctx, key)
}

func walletCatalogue(ctx context.Context, key string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://wallet/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("X-Wallet-Version", "native-1")
	resp, err := walletTransport("models").RoundTrip(req)
	if err != nil {
		return nil, errors.New("model catalogue unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, errors.New("model catalogue request rejected (" + strconv.Itoa(resp.StatusCode) + ")")
	}
	return readWalletModels(resp.Body)
}
func readWalletModels(body io.Reader) ([]string, error) {
	raw, err := io.ReadAll(io.LimitReader(body, 1<<20+1))
	var ids []string
	invalid := errors.New("invalid model catalogue")
	if err != nil || len(raw) > 1<<20 || common.Unmarshal(raw, &ids) != nil || ids == nil || len(ids) > 4096 {
		return nil, invalid
	}
	for _, id := range ids {
		if !walletModelID.MatchString(id) || strings.HasPrefix(id, "sk-") {
			return nil, invalid
		}
	}
	return ids, nil
}
