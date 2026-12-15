package service

import (
	"context"
	"net"
	"net/http"
	"slices"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
)

// Only ordinary personal API keys from the authenticated relay can enter.
// Re-read the token rather than trusting cache state across a failover.
func sharedKeyOwner(c *gin.Context, info *relaycommon.RelayInfo, p *OAuthPublic) (*model.User, *model.Token, error) {
	if info.IsPlayground || info.UserGroup == "" || info.UsingGroup != info.UserGroup || info.TokenGroup != info.UserGroup || info.TokenId <= 0 || info.TokenKey == "" {
		return nil, nil, ErrOAuthInsufficientScope
	}
	u, err := model.GetUserById(info.UserId, false)
	if err != nil || u.Status != common.UserStatusEnabled || u.Role != common.RoleCommonUser || u.Group != info.UserGroup || !p.managed.allowedUser(u.Id, u.Username, u.Group) || common.NormalizeBillingPreference(u.GetSetting().BillingPreference) == "subscription_only" {
		return nil, nil, ErrOAuthInsufficientScope
	}
	token, err := model.GetTokenByIds(info.TokenId, u.Id)
	if err != nil || token.Key != info.TokenKey || token.Status != common.TokenStatusEnabled || token.UnlimitedQuota != info.TokenUnlimited || token.ExpiredTime != -1 && token.ExpiredTime <= time.Now().Unix() || token.Group != "" && token.Group != u.Group {
		return nil, nil, ErrOAuthInsufficientScope
	}
	if ips := token.GetIpLimits(); len(ips) > 0 && !common.IsIpInCIDRList(net.ParseIP(c.ClientIP()), ips) {
		return nil, nil, ErrOAuthInsufficientScope
	}
	kind, err := model.ClassifyOAuthDerivedToken(c.Request.Context(), token.Id)
	if err != nil || kind != model.OAuthDerivedTokenManualProven {
		return nil, nil, ErrOAuthInsufficientScope
	}
	return u, token, nil
}

// SharedKeyChat charges only the authenticated key and its owner.
func SharedKeyChat(c *gin.Context, info *relaycommon.RelayInfo, expires int64, resolve ManagedPriceResolver, exceeds func(...*uint) bool) {
	sharedKeyChat(c, info, expires, resolve, exceeds, walletTransport("shared"))
}
func sharedKeyChat(c *gin.Context, info *relaycommon.RelayInfo, expires int64, resolve ManagedPriceResolver, exceeds func(...*uint) bool, transport http.RoundTripper) {
	deny := func(code int) {
		c.AbortWithStatusJSON(code, gin.H{"error": gin.H{"message": "shared_chat_unavailable"}})
	}
	p := CurrentOAuthProviderBridge().Public()
	if p == nil || p.managed == nil || !p.managed.Shared || c.Request.Method != http.MethodPost || c.Request.URL.Path != "/v1/chat/completions" || c.Request.URL.RawQuery != "" || model.DB != model.LOG_DB {
		deny(403)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 90*time.Second)
	defer cancel()
	u, token, err := sharedKeyOwner(c, info, p)
	if err != nil {
		deny(403)
		return
	}
	stored, err := common.GetBodyStorage(c)
	if err != nil || stored.Size() > p.managed.bodyLimit() {
		deny(400)
		return
	}
	raw, err := stored.Bytes()
	if err != nil {
		deny(400)
		return
	}
	req, stream, err := p.managed.parseKeyChat(raw, exceeds)
	if err != nil {
		deny(400)
		return
	}
	if req.Model != info.OriginModelName || token.ModelLimitsEnabled && !token.GetModelLimitsMap()[req.Model] {
		deny(403)
		return
	}
	id, key, err := p.managed.route(ctx, u.Group, req.Model)
	if err != nil {
		deny(403)
		return
	}
	q, err := freezeManaged(c, u.ToBaseUser(), req, p.personalMaxQuota, p.managed, resolve)
	if err != nil || q.Reserve <= 0 || q.Reserve > p.personalMaxQuota {
		deny(403)
		return
	}
	q.Manual = &model.ManualFunding{Version: 1, TokenID: info.TokenId, KeyRef: model.OAuthDerivedTokenKeyRef(info.TokenKey), Unlimited: info.TokenUnlimited, Stream: stream}
	frozen, err := common.Marshal(q)
	if err != nil {
		deny(503)
		return
	}
	r := model.PersonalInferenceCharge{Ref: model.PersonalInferenceRef(info.RequestId), UserID: u.Id, UserGroup: u.Group, ModelName: q.Model, Amount: q.Reserve, ChannelID: id, Version: 1, Metering: string(frozen)}
	if r.Ref == "" || info.Billing != nil {
		deny(403)
		return
	}
	ip := c.ClientIP()
	cutoff, _ := ctx.Deadline()
	until := earliestExpiry(earliestExpiry(cutoff.Unix(), expires), token.ExpiredTime)
	if until <= time.Now().Unix() {
		deny(403)
		return
	}
	locked, err := r.AdmitManual(ctx, u.Username, info.TokenKey, ip, id, key, true)
	if err != nil {
		deny(403)
		return
	}
	b := &personalCharge{receipt: r, bufferReply: !stream}
	defer b.Refund(c)
	bind := func(current model.PersonalInferenceCharge, next int, k string) (int64, error) {
		return current.AdmitManual(ctx, u.Username, info.TokenKey, ip, next, k, false)
	}
	sendShared(transport, c, ctx, b, u.Username, q, req.Messages, key, earliestExpiry(until, locked), bind, func(_ int, usage model.ManagedUsage) error {
		settle, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		return b.receipt.SettleManaged(settle, usage)
	})
}

// Clients may omit stream and usage options. Always collect the supplier's
// final usage, independently of the response format requested by the caller.
func (m managedPolicy) parseKeyChat(raw []byte, exceeds func(...*uint) bool) (managedRequest, bool, error) {
	var wire struct {
		managedRequest
		LegacyMax *uint `json:"max_tokens,omitempty"`
	}
	if common.ValidateJSONObjectFields(raw, []string{"model", "messages"}, []string{"stream", "stream_options", "max_tokens", "max_completion_tokens", "reasoning_effort"}) != nil || common.UnmarshalStrictObject(raw, &wire) != nil || wire.LegacyMax != nil && wire.Max != nil {
		return managedRequest{}, false, ErrOAuthInsufficientScope
	}
	if wire.LegacyMax != nil {
		wire.Max = wire.LegacyMax
	}
	stream := wire.Stream
	wire.Stream = true
	wire.Options.Usage = true
	normalized, err := common.Marshal(wire.managedRequest)
	if err != nil {
		return managedRequest{}, false, err
	}
	req, err := m.parse(normalized, managedModel, exceeds)
	return req, stream, err
}

// SharedKeyModels is the intersection of the current key's permissions and
// the cost profile the shared egress can actually serve.
func SharedKeyModels(c *gin.Context, uid, tid int) []string {
	p := CurrentOAuthProviderBridge().Public()
	if p == nil || p.managed == nil || !p.managed.Shared || uid <= 0 || tid <= 0 {
		return nil
	}
	group := common.GetContextKeyString(c, constant.ContextKeyUserGroup)
	tg := common.GetContextKeyString(c, constant.ContextKeyTokenGroup)
	if tg == "" {
		tg = group
	}
	info := &relaycommon.RelayInfo{UserId: uid, TokenId: tid, TokenKey: c.GetString("token_key"), TokenUnlimited: c.GetBool("token_unlimited_quota"), UserGroup: group, UsingGroup: tg, TokenGroup: tg}
	_, token, err := sharedKeyOwner(c, info, p)
	if err != nil {
		return nil
	}
	names, err := p.managed.catalogue(c.Request.Context(), group)
	if err != nil {
		return nil
	}
	if token.ModelLimitsEnabled {
		allowed := token.GetModelLimitsMap()
		names = slices.DeleteFunc(names, func(name string) bool { return !allowed[name] })
	}
	return names
}
