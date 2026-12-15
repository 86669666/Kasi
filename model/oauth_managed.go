package model

import (
	"context"
	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"slices"
	"time"
)

// The accounting channel is deliberately unroutable. It has neither
// abilities nor a credential. Only the private transport can reach the supplier.
func ManagedChannel(db *gorm.DB, id int, name string) error {
	var ch Channel
	if err := db.Select("id", "status", "name", "models", "key", "base_url").First(&ch, id).Error; err != nil {
		return err
	}
	if id <= 0 || ch.Status != common.ChannelStatusManuallyDisabled || ch.Name != "managed-wallet" || ch.Models != name || ch.Key != "" || ch.BaseURL == nil || *ch.BaseURL != "https://managed.invalid" {
		return ErrOAuthGrantInvalid
	}
	return nil
}

// Personal OAuth chat follows the native group even for operators. This
// grants no extra models, and legacy pilots remain ordinary-user only.
func ManagedChatRoleAllowed(role int, groupModels bool) bool {
	return role == common.RoleCommonUser || groupModels && (role == common.RoleAdminUser || role == common.RoleRootUser)
}

func (c PersonalInferenceCharge) ReserveManaged(ctx context.Context, claims OAuthGrantAuthorization, policy, username string, cap int, nativeKey string, shared, groupModels bool) (bool, error) {
	if c.Metering == "" || c.Result != "" {
		return false, ErrOAuthGrantInvalid
	}
	return reservePersonalInference(ctx, claims, policy, c, cap, func(tx *gorm.DB, u *User) error {
		if c.Amount <= 0 || c.Amount > cap || LOG_DB != DB || !ManagedChatRoleAllowed(u.Role, shared && groupModels) || u.Username != username || u.Status != common.UserStatusEnabled {
			return ErrOAuthGrantInvalid
		}
		if shared || WalletExclusive(c.ChannelID) || nativeKey != "" {
			k, err := walletChannelKey(tx, c.ChannelID, u.Group, c.ModelName, true, shared, nativeKey)
			if err != nil || k != nativeKey {
				return ErrOAuthGrantInvalid
			}
			return nil
		}
		return ManagedChannel(tx, c.ChannelID, c.ModelName)
	})
}

// Amount remains the immutable reservation. Result holds the actual debit
// and complete accounting facts, so even a zero-cost success is replayable.
type ManagedUsage struct {
	Username                                         string
	Input, Output, Cached, Written, LongWrite, Quota int
	Other                                            string
}

const FlexibleMeterVersion = "text-tokens-v3"
const ManagedMaxOutput = 8192

// ManagedOutputCeiling preserves the original outbound spend ceiling in
// nanodollars. This is a transport safety bound, not the user's tariff.
func ManagedOutputCeiling(input int) int {
	if input < 1 || input > 32768 {
		return 0
	}
	return min(ManagedMaxOutput, (4935680-135*input)/500)
}

// The row is compared byte-for-byte with c.Metering inside transitionWithLog.
// Old receipts retain their original ceiling, even after a policy upgrade.
func (c PersonalInferenceCharge) acceptsUsage(u ManagedUsage) bool {
	var q struct {
		GroupModels                      bool
		ProviderNano                     int64
		Version, Model                   string
		InputLimit, OutputLimit, Reserve int
	}
	if common.Unmarshal([]byte(c.Metering), &q) != nil {
		return false
	}
	if q.Version == "text-tokens-v2" {
		return u.Output <= 1024
	}
	ceiling := ManagedOutputCeiling(q.InputLimit)
	if q.GroupModels {
		if q.ProviderNano != 0 {
			return false
		}
		ceiling = ManagedMaxOutput
	} else if q.ProviderNano != 0 {
		// Historical supplier-bounded receipts only.
		if q.ProviderNano < 1 || q.ProviderNano > 50_000_000 || q.Reserve > 25_000 {
			return false
		}
		ceiling = ManagedMaxOutput
	}
	return q.Version == FlexibleMeterVersion && q.Model == c.ModelName && q.Reserve == c.Amount && q.InputLimit <= 32768 &&
		u.Input <= q.InputLimit && q.OutputLimit <= ceiling && u.Output <= q.OutputLimit
}

func (c PersonalInferenceCharge) SettleManaged(ctx context.Context, u ManagedUsage) error {
	if u.Input <= 0 || u.Input > 32768 || u.Output <= 0 || !c.acceptsUsage(u) || u.Cached < 0 || u.Cached > u.Input || u.Written < 0 || u.Written > u.Input || u.LongWrite < 0 || u.LongWrite > u.Written || u.Quota < 0 || u.Quota > c.Amount || u.Username == "" {
		return ErrPersonalChargeConflict
	}
	_, err := c.transitionWithLog(ctx, personalSettled, &u)
	return err
}

// Called with payer and receipt locked. Return only the unused reservation,
// never charge a second time or fall back to settlement at the full cap.
func (c PersonalInferenceCharge) settleMetered(tx *gorm.DB, u ManagedUsage, result string, token *Token, funding *ManualFunding) error {
	delta := c.Amount - u.Quota
	updated := tx.Model(&User{}).Where("id = ? AND quota <= ? AND used_quota <= ? AND request_count < ?", c.UserID, common.MaxWalletQuota-delta, common.MaxWalletQuota-u.Quota, common.MaxQuota).UpdateColumns(map[string]any{
		"quota": gorm.Expr("quota + ?", delta), "used_quota": gorm.Expr("used_quota + ?", u.Quota), "request_count": gorm.Expr("request_count + 1"),
	})
	if updated.Error != nil {
		return updated.Error
	}
	if updated.RowsAffected != 1 {
		return ErrPersonalChargeConflict
	}
	now := time.Now().Unix()
	entry := Log{CreatedAt: now, Type: LogTypeConsume, Username: u.Username, UserId: c.UserID, ChannelId: c.ChannelID, Group: c.UserGroup, ModelName: c.ModelName, Quota: u.Quota, RequestId: c.Ref, TokenName: "oauth", IsStream: true, PromptTokens: u.Input, CompletionTokens: u.Output, Other: u.Other}
	data := QuotaData{UserID: c.UserID, Username: u.Username, ModelName: c.ModelName, CreatedAt: now / 3600 * 3600, UseGroup: c.UserGroup, ChannelID: c.ChannelID, TokenUsed: u.Input + u.Output, Count: 1, Quota: u.Quota, CacheReadTokens: int64(u.Cached), CacheCreationTokens: int64(u.Written)}
	if token != nil {
		entry.TokenId, entry.TokenName, entry.IsStream = token.Id, token.Name, funding.Stream
		data.TokenID = token.Id
	}
	var routing struct{ Shared bool }
	if err := common.Unmarshal([]byte(c.Metering), &routing); err != nil {
		return err
	}
	if routing.Shared || token != nil {
		if u.Quota > 0 {
			if err := tx.Model(&Channel{}).Where("id = ?", c.ChannelID).UpdateColumn("used_quota", gorm.Expr("used_quota + ?", u.Quota)).Error; err != nil {
				return err
			}
		}
	}
	if err := tx.Create(&data).Error; err != nil {
		return err
	}
	if err := tx.Create(&entry).Error; err != nil {
		return err
	}
	changed := tx.Model(&PersonalInferenceCharge{}).Where("ref = ? AND state = ? AND version = ?", c.Ref, c.State, c.Version).Updates(map[string]any{"state": personalSettled, "result": result, "version": c.Version + 1, "retry_at": 0})
	if changed.Error != nil {
		return changed.Error
	}
	if changed.RowsAffected != 1 {
		return ErrPersonalChargeConflict
	}
	return nil
}

// Serialize capture against both admin pricing mutations and option reloads.
func WithManagedPricing(read func() error) error {
	modelPricingMutationMu.Lock()
	defer modelPricingMutationMu.Unlock()
	common.OptionMapRWMutex.RLock()
	defer common.OptionMapRWMutex.RUnlock()
	return read()
}

// BindWalletAttempt rechecks authority and the exact live channel immediately
// before dispatch. A switch consumes the previous version, never another debit.
// The caller may switch only after a definitive no-delivery receipt.
func (c PersonalInferenceCharge) BindWalletAttempt(ctx context.Context, claims OAuthGrantAuthorization, policy, username string, next int, key string, groupModels bool) error {
	if c.Version < 1 || c.Version > 3 || c.Amount <= 0 || c.Metering == "" || c.UserID != claims.UserID || c.GrantRef != OAuthGrantRef(claims.Issuer, claims.GrantID) || claims.Activate || !slices.Contains(claims.Scopes, "inference:write") || slices.Contains(claims.Scopes, "tokens:write") || DB != LOG_DB {
		return ErrOAuthGrantInvalid
	}
	return withCurrentOAuthGrant(ctx, c.GrantRef, c.UserID, func(tx *gorm.DB, u *User, _ *UserSession, g *OAuthGrant) error {
		if !oauthGrantMatchesClaims(g, claims, time.Now().Unix()) || g.State != "active" || g.Revision != c.GrantRevision || g.PolicyHash != policy || !ManagedChatRoleAllowed(u.Role, groupModels) || u.Username != username || u.Group != c.UserGroup || common.NormalizeBillingPreference(u.GetSetting().BillingPreference) == "subscription_only" {
			return ErrOAuthGrantInvalid
		}
		return c.bindLocked(tx, next, key, personalMetered)
	})
}
func (c PersonalInferenceCharge) bindLocked(tx *gorm.DB, next int, key, state string) error {
	var row PersonalInferenceCharge
	if err := lockForUpdate(tx).Where("ref = ?", c.Ref).Take(&row).Error; err != nil {
		return err
	}
	if !row.sameAttempt(c) || row.Version != c.Version || row.State != state || row.Result != "" {
		return ErrPersonalChargeConflict
	}
	live, err := walletChannelKey(tx, next, c.UserGroup, c.ModelName, true, true, key)
	if err != nil || live != key {
		return ErrOAuthGrantInvalid
	}
	if next == c.ChannelID {
		return nil
	}
	if c.Version >= 3 {
		return ErrPersonalChargeConflict
	}
	changed := tx.Model(&PersonalInferenceCharge{}).Where("ref = ? AND state = ? AND version = ? AND channel_id = ?", c.Ref, state, c.Version, c.ChannelID).Updates(map[string]any{"channel_id": next, "version": c.Version + 1})
	if changed.Error != nil {
		return changed.Error
	}
	if changed.RowsAffected != 1 {
		return ErrPersonalChargeConflict
	}
	return nil
}
