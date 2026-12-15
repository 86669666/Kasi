package service

import (
	"context"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"time"
)

// The authenticated handler owns one reservation across native relay attempts.
// Never let a request parameter or a bearer header install a billing session.
type personalRelayKey struct{}
type personalRelay struct {
	quote    managedQuote
	username string
	grant    model.OAuthGrantAuthorization
	policy   string
	groups   bool
}

func AttachPersonalReservation(c *gin.Context, info *relaycommon.RelayInfo) (bool, error) {
	b, ok := c.Request.Context().Value(personalRelayKey{}).(*personalCharge)
	if !ok {
		return false, nil
	}
	r := b.receipt
	req, ok := info.Request.(*dto.GeneralOpenAIRequest)
	if !ok || b.native == nil || info.Billing != nil || info.UserId != r.UserID || info.TokenId != 0 || info.IsPlayground || info.UserGroup != r.UserGroup || info.UsingGroup != r.UserGroup || info.OriginModelName != r.ModelName || req.Model != r.ModelName || req.MaxCompletionTokens == nil || *req.MaxCompletionTokens != uint(b.native.quote.OutputLimit) {
		return true, ErrOAuthInsufficientScope
	}
	info.PriceData = b.native.quote.Price
	info.Billing = b
	info.BillingSource = BillingSourceWallet
	info.FinalPreConsumedQuota = r.Amount
	info.RequestURLPath = "/v1/chat/completions"
	info.SetEstimatePromptTokens(b.native.quote.InputLimit)
	return true, nil
}

func IsMeteredPersonal(info *relaycommon.RelayInfo) bool {
	if info == nil {
		return false
	}
	b, ok := info.Billing.(*personalCharge)
	return ok && b.native != nil
}

// A lost response after dispatch cannot prove non-delivery. Leave that
// reservation pending rather than refunding and spending again on retry.
func HoldPersonalAttempt(info *relaycommon.RelayInfo) {
	if IsMeteredPersonal(info) {
		b := info.Billing.(*personalCharge)
		b.mu.Lock()
		b.settlementStarted = true
		b.mu.Unlock()
	}
}

func BindPersonalAttempt(c *gin.Context, info *relaycommon.RelayInfo, id int) error {
	if info.IsPersonalOAuth {
		ctx := c.Request.Context()
		a, ok := ctx.Value(personalChatKey{}).(*OAuthUserInfoAccess)
		if !ok || !NativePersonalRelayEnabled() || info.TokenId != 0 || info.TokenKey != "" || info.IsPlayground {
			return ErrOAuthInsufficientScope
		}
		u, err := a.RelayUser(ctx, OAuthInferenceWrite)
		if err != nil || u.Id != info.UserId || u.Group != info.UserGroup || u.Group != info.UsingGroup {
			return ErrOAuthInsufficientScope
		}
		return nil
	}
	if !IsMeteredPersonal(info) {
		return nil
	}
	b := info.Billing.(*personalCharge)
	n := b.native
	if c.Request.Context().Err() != nil || b.settlementStarted || b.refunded || info.UsingGroup != b.receipt.UserGroup {
		return ErrOAuthInsufficientScope
	}
	key := common.GetContextKeyString(c, constant.ContextKeyChannelKey)
	if err := b.receipt.BindWalletAttempt(c.Request.Context(), n.grant, n.policy, n.username, id, key, n.groups); err != nil {
		return err
	}
	if b.receipt.ChannelID != id {
		b.receipt.ChannelID = id
		b.receipt.Version++
	}
	return nil
}

// Never turn an estimate or an interrupted accounting response into a charge.
// SettleManaged records actual use, the wallet delta and the log together.
func (b *personalCharge) settleNative(usage *dto.Usage) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.refunded || b.settlementStarted {
		return model.ErrPersonalChargeConflict
	}
	b.settlementStarted = true
	if usage == nil || usage.BillingUsage != nil && usage.BillingUsage.Estimated || usage.TotalTokens != usage.PromptTokens+usage.CompletionTokens {
		return model.ErrPersonalChargeConflict
	}
	d := usage.PromptTokensDetails
	t := managedTokens{Input: usage.PromptTokens, Output: usage.CompletionTokens, Read: d.CachedTokens, Write: d.CacheCreationTokensTotal(), Long: d.CacheWrite12hTokens()}
	log := model.NewLogOther()
	quota, err := b.native.quote.cost(t, log)
	if err != nil || quota > b.receipt.Amount {
		return model.ErrPersonalChargeConflict
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return b.receipt.SettleManaged(ctx, model.ManagedUsage{Username: b.native.username, Input: t.Input, Output: t.Output, Cached: t.Read, Written: t.Write, LongWrite: t.Long, Quota: quota, Other: log.JSONString()})
}

// Map only the distributor's path. OAuth middleware, plugins and billing must
// still see the authenticated resource, and legacy installations stay scoped.
func ChannelRequestPath(path string) string {
	if path == "/oauth/v1/chat/completions" && SharedWalletEnabled() {
		return "/v1/chat/completions"
	}
	return common.NormalizeRelayPath(path)
}
