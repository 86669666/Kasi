package service

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
)

// A handler that outlives the drain deadline can still submit a refund.
// Each non-empty period has its own completion signal, so a late submission
// can never race a WaitGroup being reused by a previous waiter.
var billingRefunds struct {
	mu     sync.Mutex
	active int
	idle   chan struct{}
}

// WaitBillingRefunds joins accepted refunds after their producers stop.
func WaitBillingRefunds(ctx context.Context) error {
	for {
		billingRefunds.mu.Lock()
		idle := billingRefunds.idle
		billingRefunds.mu.Unlock()
		if idle == nil {
			return nil
		}
		if err := common.WaitForShutdown(ctx, idle); err != nil {
			return err
		}
	}
}

// ---------------------------------------------------------------------------
// BillingSession — 统一计费会话
// ---------------------------------------------------------------------------

// BillingSession 封装单次请求的预扣费/结算/退款生命周期。
// 实现 relaycommon.BillingSettler 接口。
type BillingSession struct {
	cacheAdmission   model.TokenCacheAdmissionObservation
	taskObligationID int64
	taskSendClaimed  bool
	relayInfo        *relaycommon.RelayInfo
	funding          FundingSource
	preConsumedQuota int    // 实际预扣额度（信任用户可能为 0）
	tokenConsumed    int    // 令牌额度实际扣减量
	extraReserved    int    // 发送前补充预扣的额度
	taskAccepted     bool   // successful task submit owns the reservation until settlement
	trusted          bool   // 是否命中信任额度旁路
	commitUnknown    bool   // 未确认提交禁止重扣或退款
	settled          bool   // Settle 全部完成（资金 + 令牌）
	refunded         bool   // Refund 已调用
	lang             string // 请求声明的语言，为空表示未声明
	mu               sync.Mutex
}

// Settle 根据实际消耗额度进行结算。
func (s *BillingSession) Settle(actualQuota int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.taskObligationID != 0 {
		if err := model.ReconcileWalletTask(context.Background(), s.taskObligationID); err != nil {
			return err
		}
		s.preConsumedQuota = actualQuota
		if s.relayInfo.UsesTokenQuota() {
			s.tokenConsumed = actualQuota
		}
		s.syncRelayInfo()
		s.settled = true
		return nil
	}
	if s.commitUnknown {
		return model.ErrSettlementCommitUnknown
	}
	if s.refunded {
		return errors.New("billing session already refunded")
	}
	if s.settled {
		return nil
	}
	if actualQuota < 0 || actualQuota > common.MaxWalletQuota {
		return model.ErrWalletQuotaLimitExceeded
	}
	delta := actualQuota - s.preConsumedQuota
	if delta == 0 && s.funding.Source() != BillingSourceSubscription {
		s.settled = true
		return nil
	}
	if err := s.funding.Settle(delta); err != nil {
		s.commitUnknown = errors.Is(err, model.ErrSettlementCommitUnknown)
		return err
	}
	if sub, ok := s.funding.(*SubscriptionFunding); ok {
		s.relayInfo.SubscriptionPostDelta += sub.settledDelta
	}
	s.settled = true
	return nil
}

// Refund 退还所有预扣费，幂等安全，异步执行。
func (s *BillingSession) Refund(c *gin.Context) {
	s.mu.Lock()
	if s.taskObligationID != 0 {
		id := s.taskObligationID
		s.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 10*time.Second)
		defer cancel()
		// A claimed or ambiguous send is never refundable by this path.
		_ = model.CancelUnclaimedWalletTask(ctx, id)
		return
	}
	if s.settled || s.refunded || !s.needsRefundLocked() {
		s.mu.Unlock()
		return
	}
	s.refunded = true
	s.mu.Unlock()

	logger.LogInfo(c, common.LogText("user %d request failed, refunding the pre-consumed quota (token_quota=%s, funding=%s)",
		s.relayInfo.UserId,
		logger.FormatQuota(s.tokenConsumed),
		s.funding.Source(),
	))

	funding := s.funding
	billingRefunds.mu.Lock()
	if billingRefunds.active == 0 {
		billingRefunds.idle = make(chan struct{})
	}
	billingRefunds.active++
	billingRefunds.mu.Unlock()
	gopool.Go(func() {
		defer func() {
			billingRefunds.mu.Lock()
			billingRefunds.active--
			if billingRefunds.active == 0 {
				close(billingRefunds.idle)
				billingRefunds.idle = nil
			}
			billingRefunds.mu.Unlock()
		}()

		if err := funding.Refund(); err != nil {
			common.SysLog(common.LogText("error refunding billing source: %s", err.Error()))
		}
	})
}

// NeedsRefund 返回是否存在需要退还的预扣状态。
func (s *BillingSession) NeedsRefund() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.needsRefundLocked()
}

func (s *BillingSession) needsRefundLocked() bool {
	if s.settled || s.refunded || s.commitUnknown || s.taskAccepted || s.taskSendClaimed {
		return false
	}
	if wallet, ok := s.funding.(*WalletFunding); ok && wallet.consumed > 0 {
		return true
	}
	if s.tokenConsumed > 0 {
		return true
	}
	// 订阅可能在 tokenConsumed=0 时仍预扣了额度
	if sub, ok := s.funding.(*SubscriptionFunding); ok && sub.preConsumed > 0 {
		return true
	}
	return false
}

// GetPreConsumedQuota 返回实际预扣的额度。
func (s *BillingSession) GetPreConsumedQuota() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.preConsumedQuota
}

func (s *BillingSession) Reserve(targetQuota int) error {
	return s.reserve(targetQuota, false)
}

// ReserveBeforeSubmit raises the same reservation before any upstream send.
// Durable wallet tasks retain their obligation and may only top up before claim.
func (s *BillingSession) ReserveBeforeSubmit(targetQuota int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.commitUnknown {
		return model.ErrSettlementCommitUnknown
	}
	if targetQuota < 0 || targetQuota > common.MaxWalletQuota {
		return model.ErrWalletQuotaLimitExceeded
	}

	if s.taskObligationID != 0 {
		if s.taskSendClaimed {
			return model.ErrTaskObligationConflict
		}
		if err := model.ReserveWalletTaskBeforeSubmit(context.Background(), s.taskObligationID, targetQuota, s.relayInfo.ChannelId); err != nil {
			return err
		}
		s.preConsumedQuota = max(s.preConsumedQuota, targetQuota)
		if s.relayInfo.UsesTokenQuota() {
			s.tokenConsumed = s.preConsumedQuota
		}
		s.syncRelayInfo()
		return nil
	}
	if s.settled || s.refunded || s.taskAccepted {
		return model.ErrTaskObligationConflict
	}
	if err := model.CheckUserBillingAdmission(context.Background(), s.relayInfo.UserId); err != nil {
		return err
	}
	delta := max(0, targetQuota-s.preConsumedQuota)
	return s.extendReservation(delta)
}

func (s *BillingSession) reserveRealtime(delta int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.commitUnknown {
		return model.ErrSettlementCommitUnknown
	}
	if s.taskObligationID != 0 || s.settled || s.refunded || s.taskAccepted {
		return model.ErrTaskObligationConflict
	}
	if delta < 0 || s.preConsumedQuota > common.MaxQuota-delta {
		return model.ErrWalletQuotaLimitExceeded
	}
	if delta == 0 {
		return nil
	}
	return s.extendReservation(delta)
}

func (s *BillingSession) extendReservation(delta int) error {
	if err := s.reserveFunding(delta, true, false); err != nil {
		s.commitUnknown = errors.Is(err, model.ErrSettlementCommitUnknown)
		return err
	}
	s.preConsumedQuota += delta
	if s.relayInfo.UsesTokenQuota() {
		s.tokenConsumed += delta
	}
	s.extraReserved += delta
	s.trusted = false
	s.syncRelayInfo()
	return nil
}

// ReserveAcceptedTask is only called after submit returned a successful result.
// This records an existing obligation, not permission to send another request.
func (s *BillingSession) ReserveAcceptedTask(targetQuota int) error {
	return s.reserve(targetQuota, true)
}

func (s *BillingSession) reserve(targetQuota int, acceptedTask bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.commitUnknown {
		return model.ErrSettlementCommitUnknown
	}
	if targetQuota < 0 || targetQuota > common.MaxWalletQuota {
		return model.ErrWalletQuotaLimitExceeded
	}

	if s.taskObligationID != 0 {
		// The accepted result must first be durably staged with its target.
		return model.ErrTaskObligationConflict
	}
	if acceptedTask {
		s.taskAccepted = true
	}

	imageRequest := false
	if s.relayInfo != nil {
		_, imageRequest = s.relayInfo.Request.(*dto.ImageRequest)
		imageRequest = imageRequest || s.relayInfo.ImageRequestCount > 0
	}
	if s.settled || s.refunded {
		return nil
	}
	if !acceptedTask {
		if err := model.CheckUserBillingAdmission(context.Background(), s.relayInfo.UserId); err != nil {
			return err
		}
	}
	if (!acceptedTask && s.trusted && !imageRequest) || targetQuota <= s.preConsumedQuota {
		// Ordinary retries retain the existing reservation even when a previous
		// top-up entered arrears. Admission was checked above; no new money is
		// requested here. Image/search still require available wallet quota.
		if funding, ok := s.funding.(*WalletFunding); ok && !acceptedTask && (imageRequest || s.relayInfo.RelayMode == relayconstant.RelayModeToolsSearch || s.relayInfo.RelayMode == relayconstant.RelayModeToolsFetch) {
			return funding.PreConsume(0)
		}
		return nil
	}

	delta := targetQuota - s.preConsumedQuota
	if delta <= 0 {
		return nil
	}

	if err := s.reserveFunding(delta, imageRequest, acceptedTask); err != nil {
		s.commitUnknown = errors.Is(err, model.ErrSettlementCommitUnknown)
		return err
	}
	s.preConsumedQuota += delta
	if s.relayInfo.UsesTokenQuota() {
		s.tokenConsumed += delta
	}
	s.extraReserved += delta
	if imageRequest {
		s.trusted = false
	}
	s.syncRelayInfo()
	return nil
}

// ---------------------------------------------------------------------------
// PreConsume — 统一预扣费入口（含信任额度旁路）
// ---------------------------------------------------------------------------

// preConsume 在同一事务内预扣资金和适用的令牌额度。
func (s *BillingSession) preConsume(c *gin.Context, quota int) *types.NewAPIError {
	effectiveQuota := quota
	if quota > 0 && s.relayInfo.UsesTokenQuota() && s.relayInfo.TokenId > 0 {
		observation, err := model.ReadTokenCacheAdmissionObservation(s.relayInfo.TokenId, s.relayInfo.TokenKey)
		if err == nil && observation.Rejects(quota) {
			err = model.ErrTokenExhausted
		}
		if errors.Is(err, model.ErrTokenCacheIdentity) {
			return types.NewErrorWithStatusCode(model.ErrTokenInvalid, types.ErrorCode("token_invalid"), http.StatusUnauthorized, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
		}
		if err != nil {
			return types.NewErrorWithStatusCode(err, types.ErrorCodePreConsumeTokenQuotaFailed, http.StatusForbidden, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
		}
		s.cacheAdmission = observation
	}

	// ---- 信任额度旁路 ----
	if s.shouldTrust(c) {
		s.trusted = true
		effectiveQuota = 0
		logger.LogInfo(c, common.LogText("user %d has enough quota, trusted without pre-consume (funding=%s)", s.relayInfo.UserId, s.funding.Source()))
	} else if effectiveQuota > 0 {
		logger.LogInfo(c, common.LogText("user %d needs pre-consume %s (funding=%s)", s.relayInfo.UserId, logger.FormatQuota(effectiveQuota), s.funding.Source()))
	}

	if s.funding.Source() == BillingSourceWallet && s.relayInfo.TaskRelayInfo != nil && s.relayInfo.PublicTaskID != "" {
		task := model.InitTask(constant.TaskPlatform(c.GetString("platform")), s.relayInfo)
		task.PrivateData.Execution = TaskExecutionSnapshotFromContext(c)
		tokenID := s.relayInfo.TokenId
		if !s.relayInfo.UsesTokenQuota() {
			tokenID = 0
		}
		if err := model.CreateWalletTaskObligation(c.Request.Context(), task, tokenID, effectiveQuota); err != nil {
			return types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
		}
		s.taskObligationID = task.ID
		s.preConsumedQuota = effectiveQuota
		if s.relayInfo.UsesTokenQuota() {
			s.tokenConsumed = effectiveQuota
		}
		s.syncRelayInfo()
		return nil
	}

	if err := s.funding.PreConsume(effectiveQuota); err != nil {
		if errors.Is(err, model.ErrSettlementCommitUnknown) {
			s.relayInfo.QuotaCommitUnknown = true
		}
		if errors.Is(err, model.ErrTokenReservation) {
			return s.tokenReservationError(err, effectiveQuota)
		}
		if errors.Is(err, ErrInsufficientWalletQuota) {
			userQuota, quotaErr := model.GetUserQuota(s.relayInfo.UserId, false)
			if quotaErr != nil {
				return newWalletQuotaError(s.relayInfo, i18n.StatedLang(c), nil, "")
			}
			return newWalletQuotaError(s.relayInfo, i18n.StatedLang(c), &userQuota,
				i18n.T(c, i18n.MsgQuotaUserInsufficient, map[string]any{"Remaining": logger.FormatQuota(userQuota)}))
		}
		errMsg := err.Error()
		if errors.Is(err, model.ErrNoActiveSubscription) || errors.Is(err, model.ErrSubscriptionQuotaInsufficient) {
			return types.NewErrorWithStatusCode(errors.New(i18n.T(c, i18n.MsgQuotaSubscriptionInsufficient, map[string]any{"Error": errMsg})), types.ErrorCodeInsufficientUserQuota, http.StatusForbidden, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
		}
		return types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
	}

	s.preConsumedQuota = effectiveQuota
	if s.relayInfo.UsesTokenQuota() {
		s.tokenConsumed = effectiveQuota
	}

	// ---- 同步 RelayInfo 兼容字段 ----
	s.syncRelayInfo()

	return nil
}

func (s *BillingSession) reserveFunding(delta int, imageRequest, acceptedTask bool) error {
	switch funding := s.funding.(type) {
	case *WalletFunding:
		if acceptedTask {
			if err := model.SettleWalletQuota(funding.userId, delta, funding.token); err != nil {
				return err
			}
			funding.consumed += delta
			return nil
		}
		if imageRequest || s.relayInfo.RelayMode == relayconstant.RelayModeToolsSearch || s.relayInfo.RelayMode == relayconstant.RelayModeToolsFetch {
			if err := funding.PreConsume(delta); err != nil {
				if errors.Is(err, model.ErrTokenReservation) {
					return s.tokenReservationError(err, delta)
				}
				if errors.Is(err, ErrInsufficientWalletQuota) {
					quota, readErr := model.GetUserQuota(s.relayInfo.UserId, false)
					if readErr != nil {
						return newWalletQuotaError(s.relayInfo, s.lang, nil, "")
					}
					return newWalletQuotaError(s.relayInfo, s.lang, &quota, err.Error())
				}
				return types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
			}
			return nil
		}
		reserved, err := model.ReserveWalletQuota(funding.userId, delta, true, funding.token)
		if errors.Is(err, model.ErrTokenReservation) {
			return s.tokenReservationError(err, delta)
		}
		if err != nil {
			return types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
		}
		if !reserved {
			return ErrInsufficientWalletQuota
		}
		funding.consumed += delta
		return nil
	case *SubscriptionFunding:
		if delta == 0 {
			return nil
		}
		if err := funding.reservation.ReserveDelta(int64(delta)); err != nil {
			if errors.Is(err, model.ErrSettlementCommitUnknown) {
				return err
			}
			if errors.Is(err, model.ErrTokenReservation) {
				return s.tokenReservationError(err, delta)
			}
			return types.NewErrorWithStatusCode(
				errors.New(i18n.Translate(s.lang, i18n.MsgQuotaSubscriptionInsufficient, map[string]any{"Error": err.Error()})),
				types.ErrorCodeInsufficientUserQuota,
				http.StatusForbidden,
				types.ErrOptionWithSkipRetry(),
				types.ErrOptionWithNoRecordErrorLog(),
			)
		}
		return nil
	default:
		return types.NewError(fmt.Errorf("unsupported funding source: %s", s.funding.Source()), types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
	}
}

func (s *BillingSession) tokenReservationError(err error, amount int) *types.NewAPIError {
	if errors.Is(err, model.ErrTokenExhausted) {
		err = insufficientTokenQuota(s.relayInfo, amount)
	}
	return types.NewErrorWithStatusCode(err, types.ErrorCodePreConsumeTokenQuotaFailed, http.StatusForbidden, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
}

func billingToken(info *relaycommon.RelayInfo) *model.BillingToken {
	if !info.UsesTokenQuota() {
		return nil
	}
	return &model.BillingToken{ID: info.TokenId, Key: info.TokenKey}
}

// shouldTrust 统一信任额度检查，适用于钱包和订阅。
func (s *BillingSession) shouldTrust(c *gin.Context) bool {
	// 异步任务（ForcePreConsume=true）必须预扣全额，不允许信任旁路
	if s.relayInfo.ForcePreConsume {
		return false
	}

	trustQuota := operation_setting.GetQuotaSetting().TrustQuotaUSD * common.QuotaPerUnit
	if trustQuota <= 0 || math.IsNaN(trustQuota) || math.IsInf(trustQuota, 0) || s.cacheAdmission.BlocksTrust(trustQuota) {
		return false
	}

	// 检查令牌是否充足
	tokenTrusted := s.relayInfo.TokenUnlimited
	if !tokenTrusted {
		tokenQuota := c.GetInt("token_quota")
		tokenTrusted = float64(tokenQuota) > trustQuota
	}
	if !tokenTrusted {
		return false
	}

	switch s.funding.Source() {
	case BillingSourceWallet:
		return float64(s.relayInfo.UserQuota) > trustQuota
	case BillingSourceSubscription:
		// 订阅不能启用信任旁路。原因：
		// 1. PreConsumeUserSubscription 要求 amount>0 来创建预扣记录并锁定订阅
		// 2. SubscriptionFunding.PreConsume 忽略参数，始终用 s.amount 预扣
		// 3. 若信任旁路将 effectiveQuota 设为 0，会导致 preConsumedQuota 与实际订阅预扣不一致
		return false
	default:
		return false
	}
}

// syncRelayInfo 将 BillingSession 的状态同步到 RelayInfo 的兼容字段上。
func (s *BillingSession) syncRelayInfo() {
	info := s.relayInfo
	info.FinalPreConsumedQuota = s.preConsumedQuota
	info.BillingSource = s.funding.Source()

	if sub, ok := s.funding.(*SubscriptionFunding); ok {
		info.SubscriptionId = sub.subscriptionId
		info.SubscriptionPreConsumed = sub.preConsumed + int64(s.extraReserved)
		info.SubscriptionPostDelta = 0
		info.SubscriptionAmountTotal = sub.AmountTotal
		info.SubscriptionAmountUsedAfterPreConsume = sub.AmountUsedAfter + int64(s.extraReserved)
		info.SubscriptionPlanId = sub.PlanId
		info.SubscriptionPlanTitle = sub.PlanTitle
	} else {
		info.SubscriptionId = 0
		info.SubscriptionPreConsumed = 0
	}
}

// ---------------------------------------------------------------------------
// NewBillingSession 工厂 — 根据计费偏好创建会话并处理回退
// ---------------------------------------------------------------------------

// NewBillingSession 根据用户计费偏好创建 BillingSession，处理 subscription_first / wallet_first 的回退。
func NewBillingSession(c *gin.Context, relayInfo *relaycommon.RelayInfo, preConsumedQuota int) (*BillingSession, *types.NewAPIError) {
	if relayInfo == nil {
		return nil, types.NewError(fmt.Errorf("relayInfo is nil"), types.ErrorCodeInvalidRequest, types.ErrOptionWithSkipRetry())
	}

	if relayInfo.QuotaCommitUnknown {
		return nil, types.NewError(model.ErrSettlementCommitUnknown, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
	}
	// Direct task/image callers and subscription shortcuts also enter here.
	// This admission check does not assign a funding source or move money.
	if err := model.CheckUserBillingAdmission(c.Request.Context(), relayInfo.UserId); err != nil {
		return nil, types.NewError(err, types.ErrorCodeUpdateDataError, types.ErrOptionWithSkipRetry())
	}

	pref := common.NormalizeBillingPreference(relayInfo.UserSetting.BillingPreference)
	if relayInfo.IsPersonalOAuth && (relayInfo.IsPlayground || relayInfo.TokenId != 0 || relayInfo.TokenKey != "") {
		return nil, types.NewErrorWithStatusCode(ErrOAuthInsufficientScope, types.ErrorCodeAccessDenied, http.StatusForbidden, types.ErrOptionWithSkipRetry())
	}

	// 钱包路径需要先检查用户额度
	tryWallet := func() (*BillingSession, *types.NewAPIError) {
		userQuota, err := model.GetUserQuota(relayInfo.UserId, false)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeQueryDataError, types.ErrOptionWithSkipRetry())
		}
		if userQuota <= 0 && !(relayInfo.TaskRelayInfo != nil && relayInfo.PublicTaskID != "" && preConsumedQuota == 0 && userQuota == 0) {
			return nil, newWalletQuotaError(relayInfo, i18n.StatedLang(c), &userQuota,
				i18n.T(c, i18n.MsgQuotaUserInsufficient, map[string]any{"Remaining": logger.FormatQuota(userQuota)}))
		}
		if userQuota-preConsumedQuota < 0 {
			return nil, newWalletQuotaError(relayInfo, i18n.StatedLang(c), &userQuota,
				i18n.T(c, i18n.MsgQuotaPreConsumeInsufficient, map[string]any{"Remaining": logger.FormatQuota(userQuota), "Required": logger.FormatQuota(preConsumedQuota)}))
		}
		relayInfo.UserQuota = userQuota

		session := &BillingSession{
			relayInfo: relayInfo,
			funding:   &WalletFunding{userId: relayInfo.UserId, token: billingToken(relayInfo)},
			lang:      i18n.StatedLang(c),
		}
		if apiErr := session.preConsume(c, preConsumedQuota); apiErr != nil {
			return nil, apiErr
		}
		return session, nil
	}

	trySubscription := func() (*BillingSession, *types.NewAPIError) {
		subConsume := int64(preConsumedQuota)
		if subConsume <= 0 {
			subConsume = 1
		}
		session := &BillingSession{
			relayInfo: relayInfo,
			lang:      i18n.StatedLang(c),
			funding: &SubscriptionFunding{
				requestId: relayInfo.RequestId,
				userId:    relayInfo.UserId,
				token:     billingToken(relayInfo),
				amount:    subConsume,
			},
		}
		// 必须传 subConsume 而非 preConsumedQuota，保证 SubscriptionFunding.amount、
		// preConsume 参数和 FinalPreConsumedQuota 三者一致，避免订阅多扣费。
		if apiErr := session.preConsume(c, int(subConsume)); apiErr != nil {
			return nil, apiErr
		}
		return session, nil
	}

	switch pref {
	case "subscription_only":
		return trySubscription()
	case "wallet_only":
		return tryWallet()
	case "wallet_first":
		session, err := tryWallet()
		if err != nil {
			if err.GetErrorCode() == types.ErrorCodeInsufficientUserQuota {
				return trySubscription()
			}
			return nil, err
		}
		return session, nil
	case "subscription_first":
		fallthrough
	default:
		hasSub, subCheckErr := model.HasActiveUserSubscription(relayInfo.UserId)
		if subCheckErr != nil {
			return nil, types.NewError(subCheckErr, types.ErrorCodeQueryDataError, types.ErrOptionWithSkipRetry())
		}
		if !hasSub {
			return tryWallet()
		}
		session, apiErr := trySubscription()
		if apiErr != nil {
			if apiErr.GetErrorCode() == types.ErrorCodeInsufficientUserQuota {
				// 仅当用户的活跃订阅允许钱包回退时才回退到钱包，否则返回订阅额度不足错误
				allowOverflow, overflowErr := model.UserActiveSubscriptionsAllowWalletOverflow(relayInfo.UserId)
				if overflowErr != nil {
					return nil, types.NewError(overflowErr, types.ErrorCodeQueryDataError, types.ErrOptionWithSkipRetry())
				}
				if allowOverflow {
					return tryWallet()
				}
				return nil, apiErr
			}
			return nil, apiErr
		}
		return session, nil
	}
}

// WalletTaskObligationID identifies durable ownership, not send permission.
func (s *BillingSession) WalletTaskObligationID() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.taskObligationID
}

func (s *BillingSession) WalletTaskSendClaimed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.taskSendClaimed
}

// SendWalletTask claims the durable intent once and uses a fresh HTTP/1 transport.
// There is no redirect, reused connection, GetBody or HTTP/2 retry opportunity.
func (s *BillingSession) SendWalletTask(req *http.Request) (*http.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.taskObligationID == 0 || s.taskSendClaimed {
		return nil, model.ErrTaskObligationConflict
	}
	policy := NormalizeHTTPTransportPolicy(s.relayInfo.ChannelSetting)
	policy.Protocol, policy.Shards = dto.HTTPProtocolHTTP1, 1
	proxyURL, _, err := common.ParseProxyURLRuntime(s.relayInfo.ChannelSetting.Proxy)
	if err != nil {
		return nil, err
	}
	client, err := newHTTPClientFromPolicy(policy, proxyURL, nil)
	if err != nil {
		return nil, err
	}
	transport := client.Transport.(*http.Transport)
	transport.DisableKeepAlives = true
	defer transport.CloseIdleConnections()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if client.Timeout == 0 {
		client.Timeout = 2 * time.Minute
	}
	req.GetBody = nil
	req.Close = true
	// Mark locally even when the commit acknowledgement is lost. Only the SQL
	// state can subsequently prove this intent remained unclaimed.
	s.taskSendClaimed = true
	selectedURL := ""
	if req.Method == http.MethodPost {
		selectedURL = req.URL.String()
	}
	if err := model.ClaimWalletTaskSend(req.Context(), s.taskObligationID, selectedURL); err != nil {
		return nil, err
	}
	return client.Do(req)
}

// FetchWalletTaskReadQuery executes the provider's documented task lookup with
// one fresh HTTP/1 connection. Neither a plugin nor the caller supplies a client,
// redirect policy, request body, arbitrary headers or alternate target.
func FetchWalletTaskReadQuery(ctx context.Context, task *model.Task, key, proxy string, settings dto.ChannelSettings) (*http.Response, error) {
	target, err := model.WalletTaskReadQueryURL(task)
	if err != nil {
		return nil, err
	}
	policy := NormalizeHTTPTransportPolicy(settings)
	policy.Protocol, policy.Shards = dto.HTTPProtocolHTTP1, 1
	proxyURL, _, err := common.ParseProxyURLRuntime(proxy)
	if err != nil {
		return nil, err
	}
	client, err := newHTTPClientFromPolicy(policy, proxyURL, nil)
	if err != nil {
		return nil, err
	}
	transport := client.Transport.(*http.Transport)
	transport.DisableKeepAlives = true
	defer transport.CloseIdleConnections()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client.Timeout = 30 * time.Second
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	req.Close = true
	return client.Do(req)
}
