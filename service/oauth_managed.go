package service

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
)

const managedModel = "gpt-6-luna"
const managedFee = 500

type managedPayer struct {
	Username string
	Group    string
}
type managedPolicy struct {
	Version string
	Channel int
	Payers  map[string]managedPayer
}

func (b *OAuthProviderBridge) configureManaged(raw string) error {
	if raw == "" {
		return nil
	}
	var m managedPolicy
	p := b.Public()
	if common.UnmarshalStrictObject([]byte(raw), &m) != nil || m.Version != "luna-500-v1" || m.Channel <= 0 || len(m.Payers) == 0 || os.Getenv("OAUTH_TEXT_PILOT") != "" || p == nil || !p.firstParty.Skip || !p.firstParty.Inference || !slices.Equal(p.personalModels, []string{managedModel}) || p.personalMaxQuota != managedFee {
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
func ManagedChatEnabled() bool {
	p := CurrentOAuthProviderBridge().Public()
	return p != nil && p.managed != nil
}
func managedTariff(group string) bool {
	ratio, ok := ratio_setting.GetGroupGroupRatio(group, group)
	if !ok {
		ratio = ratio_setting.GetGroupRatioCopy()[group]
	}
	price, ok := ratio_setting.GetModelPrice(managedModel, false)
	if !ok || price != 0.001 || ratio != 1 || common.QuotaPerUnit != 500000 || billing_setting.GetBillingMode(managedModel) == billing_setting.BillingModeTieredExpr {
		return false
	}
	q, err := common.QuotaFromFloatStrict(price * common.QuotaPerUnit * ratio)
	return err == nil && q == managedFee
}
func (a *OAuthUserInfoAccess) managedUser(ctx context.Context, p *OAuthPublic, scope string) (*model.UserBase, error) {
	f := p.firstParty
	payer, ok := p.managed.Payers[strconv.Itoa(a.identity.userID)]
	if !ok || a.identity.issuer != f.Issuer || a.identity.clientID != f.ClientID || slices.Contains(a.identity.scopes, "tokens:write") {
		return nil, ErrOAuthInsufficientScope
	}
	u, err := a.PersonalUser(ctx, scope)
	if err != nil {
		return nil, err
	}
	if u.Role != common.RoleCommonUser || u.Username != payer.Username || u.Group != payer.Group || u.Status != common.UserStatusEnabled || !managedTariff(u.Group) || model.DB != model.LOG_DB || model.ManagedChannel(model.DB.WithContext(ctx), p.managed.Channel, managedModel) != nil {
		return nil, ErrOAuthInsufficientScope
	}
	return u, nil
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
	return []string{managedModel}, nil
}

type managedMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}
type managedRequest struct {
	Model    string           `json:"model"`
	Messages []managedMessage `json:"messages"`
	Stream   bool             `json:"stream"`
	Options  struct {
		Usage bool `json:"include_usage"`
	} `json:"stream_options"`
}

func managedMessages(raw []byte) ([]managedMessage, error) {
	var r managedRequest
	if len(raw) > 24576 || common.UnmarshalStrictObject(raw, &r) != nil || r.Model != managedModel || !r.Stream || !r.Options.Usage || len(r.Messages) == 0 || len(r.Messages) > 64 || r.Messages[len(r.Messages)-1].Role != "user" {
		return nil, ErrOAuthInsufficientScope
	}
	for _, m := range r.Messages {
		if !slices.Contains([]string{"user", "assistant", "system", "developer"}, m.Role) || strings.TrimSpace(m.Content) == "" {
			return nil, ErrOAuthInsufficientScope
		}
	}
	return r.Messages, nil
}

// There is no channel adaptor, proxy, redirect or transport retry on this path.
// Only an admitted principal can submit a short-lived receipt to the local socket.
func (a *OAuthUserInfoAccess) ManagedChat(c *gin.Context) {
	deny := func(code int) { c.AbortWithStatusJSON(code, gin.H{"error": "managed_chat_unavailable"}) }
	p := CurrentOAuthProviderBridge().Public()
	ctx, cancel := context.WithTimeout(c.Request.Context(), 90*time.Second)
	defer cancel()
	storage, err := common.GetBodyStorage(c)
	if err != nil || storage.Size() > 24576 {
		deny(400)
		return
	}
	raw, err := storage.Bytes()
	if err != nil {
		deny(400)
		return
	}
	messages, err := managedMessages(raw)
	if err != nil {
		deny(400)
		return
	}
	u, err := a.managedUser(ctx, p, OAuthInferenceWrite)
	if err != nil {
		deny(403)
		return
	}
	claims := oauthGrantClaims(a.identity, false)
	r := model.PersonalInferenceCharge{Ref: model.PersonalInferenceRef(c.GetString(common.RequestIdKey)), UserID: u.Id, UserGroup: u.Group, Amount: managedFee, ChannelID: p.managed.Channel, ModelName: managedModel, GrantRef: model.OAuthGrantRef(claims.Issuer, claims.GrantID), GrantRevision: a.identity.grantRevision}
	ok, err := r.ReserveManaged(ctx, claims, p.clientPolicy(a.identity.clientID), u.Username)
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
	if _, err = a.managedUser(ctx, p, OAuthInferenceWrite); err != nil {
		deny(403)
		return
	}
	until := min(time.Now().Unix()+5, a.identity.expiresAt, a.identity.grantExpiresAt)
	body, err := common.Marshal(gin.H{"receipt": r.Ref, "payer": u.Id, "amount": r.Amount, "channel": r.ChannelID, "until": until, "messages": messages})
	if err != nil || len(body) > 25000 || until <= time.Now().Unix() {
		deny(400)
		return
	}
	req, err := http.NewRequestWithContext(ctx, "POST", "http://wallet/chat", bytes.NewReader(body))
	if err != nil {
		deny(500)
		return
	}
	transport := http.Transport{DisableKeepAlives: true, DisableCompression: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", "/run/wallet/chat.sock")
	}}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		deny(502)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		deny(502)
		return
	}
	if !emitManaged(c, b, u.Username, resp.Body) && !c.Writer.Written() {
		deny(502)
	}
}

// Stop automatic refunds as soon as usable text has been delivered. A failed
// settlement stays reserved for reconciliation, never a second upstream call.
func emitManaged(c *gin.Context, b *personalCharge, username string, body io.Reader) bool {
	r := b.receipt
	scan := bufio.NewScanner(io.LimitReader(body, 2<<20))
	var input, output int
	var end bool
	for scan.Scan() {
		var part struct {
			Text          string
			Done          bool
			Input, Output int
		}
		if common.UnmarshalStrictObject(scan.Bytes(), &part) != nil {
			break
		}
		if part.Done {
			if part.Input > 0 && part.Output > 0 && part.Input < 65536 && part.Output <= 1024 {
				input, output, end = part.Input, part.Output, true
			}
			break
		}
		if part.Text == "" || (!b.settlementStarted && strings.TrimSpace(part.Text) == "") {
			continue
		}
		data, _ := common.Marshal(gin.H{"id": r.Ref, "object": "chat.completion.chunk", "model": r.ModelName, "choices": []gin.H{{"index": 0, "delta": gin.H{"content": part.Text}, "finish_reason": nil}}})
		c.Header("Content-Type", "text/event-stream")
		n, err := c.Writer.Write(append(append([]byte("data: "), data...), '\n', '\n'))
		if n > 0 {
			b.settlementStarted = true
		}
		if err != nil {
			break
		}
		c.Writer.Flush()
	}
	if !b.settlementStarted {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.SettleManaged(ctx, username, input, output); err != nil {
		common.SysError(common.LogText("OAuth wallet reservation unconfirmed for receipt %s", r.Ref))
		return false
	}
	if !end {
		return false
	}
	final, _ := common.Marshal(gin.H{"id": r.Ref, "object": "chat.completion.chunk", "model": r.ModelName, "choices": []gin.H{{"index": 0, "delta": gin.H{}, "finish_reason": "stop"}}, "usage": gin.H{"prompt_tokens": input, "completion_tokens": output, "total_tokens": input + output}})
	_, _ = c.Writer.WriteString("data: " + string(final) + "\n\ndata: [DONE]\n\n")
	c.Writer.Flush()
	return true
}
