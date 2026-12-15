package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/gin-gonic/gin"
)

type personalChatKey struct{}

// Only this OAuth admission path can install a principal. Neither a Gin key
// nor a synthetic API token can turn a login into a spending authorization.
func (a *OAuthUserInfoAccess) BindPersonalChat(c *gin.Context) error {
	if a == nil || !slices.Contains(a.identity.scopes, OAuthInferenceWrite) || a.identity.userID != c.GetInt("id") {
		return ErrOAuthInsufficientScope
	}
	c.Request = c.Request.WithContext(context.WithValue(c.Request.Context(), personalChatKey{}, a))
	return nil
}

// Check the original field set before token estimation can load media. Only
// the typed text request is forwarded, never the original wire body.
func ValidPersonalChat(c *gin.Context, info *relaycommon.RelayInfo) bool {
	request, ok := info.Request.(*dto.GeneralOpenAIRequest)
	if !ok || len(request.Messages) == 0 || (request.N != nil && *request.N != 1) {
		return false
	}
	var fields map[string]json.RawMessage
	if common.UnmarshalBodyReusable(c, &fields) != nil {
		return false
	}
	for field := range fields {
		switch field {
		case "model", "messages", "stream", "stream_options", "max_tokens", "max_completion_tokens",
			"temperature", "top_p", "top_k", "stop", "n", "frequency_penalty", "presence_penalty", "seed", "user":
		default:
			return false
		}
	}
	// Ignore caller-provided attribution. The client is acting as the verified subject.
	request.User = nil
	for _, msg := range request.Messages {
		if _, ok := msg.Content.(string); !ok || len(msg.Tools) > 0 || len(msg.ToolCalls) > 0 || msg.ToolCallId != "" ||
			!slices.Contains([]string{"user", "assistant", "system", "developer"}, msg.Role) {
			return false
		}
	}
	setting, ok := common.GetContextKeyType[dto.ChannelSettings](c, constant.ContextKeyChannelSetting)
	mapping := strings.TrimSpace(common.GetContextKeyString(c, constant.ContextKeyChannelModelMapping))
	return ok && !model_setting.GetGlobalSettings().PassThroughRequestEnabled && !setting.PassThroughBodyEnabled &&
		(mapping == "" || mapping == "{}") && len(common.GetContextKeyStringMap(c, constant.ContextKeyChannelParamOverride)) == 0 &&
		len(common.GetContextKeyStringMap(c, constant.ContextKeyChannelHeaderOverride)) == 0 &&
		!ShouldChatCompletionsUseResponsesGlobal(common.GetContextKeyInt(c, constant.ContextKeyChannelId), constant.ChannelTypeOpenAI, request.Model)
}

func PreparePersonalBilling(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	denied := func(err error) *types.NewAPIError {
		status := http.StatusForbidden
		if errors.Is(err, ErrOAuthInvalidToken) {
			status = http.StatusUnauthorized
		}
		if errors.Is(err, ErrOAuthResourceUnavailable) {
			status = http.StatusServiceUnavailable
		}
		return types.NewErrorWithStatusCode(err, types.ErrorCodeAccessDenied, status, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
	}
	a, ok := c.Request.Context().Value(personalChatKey{}).(*OAuthUserInfoAccess)
	if !ok || info.TokenId != 0 || info.IsPlayground || info.Billing != nil || info.UserId != a.identity.userID || common.GetContextKeyInt(c, constant.ContextKeyChannelType) != constant.ChannelTypeOpenAI {
		return denied(ErrOAuthInvalidToken)
	}
	p := CurrentOAuthProviderBridge().Public()
	names, err := p.PersonalModels(c.Request.Context(), info.UserGroup)
	if err != nil {
		return denied(err)
	}
	price := info.PriceData
	amount := price.QuotaToPreConsume
	if !p.Available() || info.TieredBillingSnapshot != nil || !price.UsePrice || price.FreeModel || amount <= 0 || amount > p.personalMaxQuota || info.QuotaClamp != nil || len(price.OtherRatios()) > 0 ||
		info.UserGroup != info.UsingGroup || !slices.Contains(names, info.OriginModelName) {
		return denied(ErrOAuthInsufficientScope)
	}
	user, err := a.PersonalUser(c.Request.Context(), OAuthInferenceWrite)
	if err != nil {
		return denied(err)
	}
	if user.Group != info.UsingGroup {
		return denied(ErrOAuthInvalidToken)
	}
	policy := p.clientPolicy(a.identity.clientID)
	claims := oauthGrantClaims(a.identity, false)
	receipt := model.PersonalInferenceCharge{
		Ref: model.PersonalInferenceRef(info.RequestId), UserID: info.UserId, Amount: amount,
		GrantRef: model.OAuthGrantRef(claims.Issuer, claims.GrantID), GrantRevision: a.identity.grantRevision,
		UserGroup: user.Group, ModelName: info.OriginModelName, ChannelID: common.GetContextKeyInt(c, constant.ContextKeyChannelId),
	}
	reserved, err := model.ReservePersonalInference(c.Request.Context(), claims, policy, receipt, p.personalMaxQuota)
	if err != nil {
		if errors.Is(oauthGrantError(err), ErrOAuthResourceUnavailable) {
			common.SysError(common.LogText("OAuth wallet reservation unconfirmed for receipt %s", receipt.Ref))
		}
		return denied(oauthGrantError(err))
	}
	if !reserved {
		return types.NewErrorWithStatusCode(ErrInsufficientWalletQuota, types.ErrorCodeInsufficientUserQuota, http.StatusForbidden, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
	}
	info.Billing = &personalCharge{receipt: receipt}
	info.UserQuota = user.Quota
	info.FinalPreConsumedQuota = amount
	info.BillingSource = BillingSourceWallet
	info.RequestURLPath = "/v1/chat/completions"
	return nil
}

// The pre-authorized flat fee is the complete liability. No token balance,
// subscription, organization, retry or extra fee can be attached afterwards.
type personalCharge struct {
	native      *personalRelay
	bufferReply bool
	receipt     model.PersonalInferenceCharge
	mu          sync.Mutex
	// Never reinterpret an uncertain paid settlement as a failed request.
	settlementStarted bool
	refunded          bool
}

func IsPersonalInference(info *relaycommon.RelayInfo) bool {
	_, ok := info.Billing.(*personalCharge)
	return ok
}
func (b *personalCharge) GetPreConsumedQuota() int { return b.receipt.Amount }
func (b *personalCharge) NeedsRefund() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.settlementStarted && !b.refunded
}
func (b *personalCharge) Reserve(n int) error {
	if n > b.receipt.Amount {
		return ErrOAuthInsufficientScope
	}
	return nil
}
func (b *personalCharge) ReserveBeforeSubmit(n int) error { return b.Reserve(n) }
func (b *personalCharge) Settle(actual int) error {
	_, err := b.finish(actual)
	return err
}

// The browser may have disconnected. Finish accounting with its own bounded
// lifetime. Only the first confirmed payment may publish consumption.
func (b *personalCharge) finish(actual int) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if actual != 0 {
		if actual != b.receipt.Amount {
			return false, ErrOAuthInsufficientScope
		}
		b.settlementStarted = true
		return b.receipt.Settle(ctx)
	}
	if b.settlementStarted {
		return false, model.ErrPersonalChargeConflict
	}
	if b.refunded {
		return false, nil
	}
	if err := b.receipt.RequestRefund(ctx); err != nil {
		common.SysError(common.LogText("OAuth refund intent unconfirmed for receipt %s", b.receipt.Ref))
		return false, err
	}
	changed, err := b.receipt.Refund(ctx)
	if err == nil {
		b.refunded = true
	}
	return changed, err
}
func (b *personalCharge) Refund(_ *gin.Context) {
	if !b.NeedsRefund() {
		return
	}
	if err := b.Settle(0); err != nil {
		common.SysError(common.LogText("OAuth wallet refund unconfirmed for receipt %s", b.receipt.Ref))
	}
}
