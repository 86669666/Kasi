package model

import (
	"context"
	"net"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

const (
	keyMetered       = "key_metered"
	keyRefundPending = "key_refund"
)

// Frozen with the private quote. A digest identifies a historical token,
// but never authorizes a new request.
type ManualFunding struct {
	Version, TokenID  int
	KeyRef            string
	Unlimited, Stream bool
}

// PostgreSQL returns an empty CHAR(64) as exactly 64 spaces.
// Only the explicit no-grant revision admits that encoding.
func (c PersonalInferenceCharge) noGrant() bool {
	return c.GrantRevision == 0 && (c.GrantRef == "" || c.GrantRef == strings.Repeat(" ", 64))
}
func (c PersonalInferenceCharge) funding() (*ManualFunding, error) {
	if c.GrantRef != "" && c.GrantRevision > 0 {
		return nil, nil
	}
	var q struct {
		Manual                *ManualFunding
		Version, Model, Group string
		Reserve               int
	}
	if !c.noGrant() || common.Unmarshal([]byte(c.Metering), &q) != nil || q.Manual == nil || q.Manual.Version != 1 || q.Manual.TokenID <= 0 || !oauthDerivedDigest(q.Manual.KeyRef) || q.Version != FlexibleMeterVersion || q.Reserve != c.Amount || q.Model != c.ModelName || q.Group != c.UserGroup {
		return nil, ErrPersonalChargeConflict
	}
	return q.Manual, nil
}

func (f ManualFunding) original(tx *gorm.DB, uid int) (*Token, error) {
	var token Token
	if err := lockForUpdate(tx.Unscoped()).Where("user_id = ?", uid).First(&token, f.TokenID).Error; err != nil || token.Key == "" || OAuthDerivedTokenKeyRef(token.Key) != f.KeyRef || token.UnlimitedQuota != f.Unlimited {
		return nil, ErrPersonalChargeConflict
	}
	return &token, nil
}

func returnKeyQuota(tx *gorm.DB, token *Token, delta int) error {
	if delta == 0 {
		return nil
	}
	if delta < 0 || token.RemainQuota > common.MaxWalletQuota-delta || token.UsedQuota < -common.MaxWalletQuota+delta {
		return ErrWalletQuotaLimitExceeded
	}
	result := tx.Unscoped().Model(token).UpdateColumns(map[string]any{"remain_quota": token.RemainQuota + delta, "used_quota": token.UsedQuota - delta})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrPersonalChargeConflict
	}
	return nil
}

// Reserve once, then recheck the live principal and route for every attempt.
// All credential material is transient. The DB transaction never spans a POST.
func (c PersonalInferenceCharge) AdmitManual(ctx context.Context, username, credential, ip string, next int, channelKey string, reserve bool) (int64, error) {
	var expires int64
	f, err := c.funding()
	if err != nil || f == nil || DB != LOG_DB || !oauthDerivedDigest(c.Ref) || c.UserID <= 0 || c.Amount <= 0 || c.Amount > common.MaxQuota || c.Version < 1 || c.Version > 3 || c.Result != "" || credential == "" || f.KeyRef != OAuthDerivedTokenKeyRef(credential) {
		return 0, ErrPersonalChargeConflict
	}
	err = DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := LockOAuthUser(tx, c.UserID); err != nil {
			return err
		}
		var u User
		if err := tx.First(&u, c.UserID).Error; err != nil || u.Status != common.UserStatusEnabled || u.Role != common.RoleCommonUser || u.Group != c.UserGroup || u.Username != username || common.NormalizeBillingPreference(u.GetSetting().BillingPreference) == "subscription_only" {
			return ErrOAuthGrantInvalid
		}
		now := time.Now().Unix()
		if err := validateOAuthDerivedTokenStore(tx, now); err != nil {
			return err
		}
		token, source, err := oauthOwnerToken(tx, u.Id, f.TokenID)
		if err != nil || source != nil || token.DeletedAt.Valid || token.Key != credential || token.Status != common.TokenStatusEnabled || token.UnlimitedQuota != f.Unlimited || token.ExpiredTime != -1 && token.ExpiredTime <= time.Now().Unix() || token.Group != "" && token.Group != u.Group || token.ModelLimitsEnabled && !token.GetModelLimitsMap()[c.ModelName] {
			return ErrOAuthGrantInvalid
		}
		expires = token.ExpiredTime
		if ips := token.GetIpLimits(); len(ips) > 0 && !common.IsIpInCIDRList(net.ParseIP(ip), ips) {
			return ErrOAuthGrantInvalid
		}
		if !reserve {
			return c.bindLocked(tx, next, channelKey, keyMetered)
		}
		if next != c.ChannelID || c.Version != 1 {
			return ErrPersonalChargeConflict
		}
		live, err := walletChannelKey(tx, next, u.Group, c.ModelName, true, true)
		if err != nil || live != channelKey {
			return ErrOAuthGrantInvalid
		}
		return c.reserveKeyLocked(tx, &u, token)
	})
	if reserve && err == nil {
		_ = invalidateTokenCacheForMutation(credential)
		_ = invalidateUserCache(c.UserID)
	}
	return expires, err
}

func (c PersonalInferenceCharge) reserveKeyLocked(tx *gorm.DB, u *User, token *Token) error {
	ok, err := reserveLockedWallet(tx, u, c.Amount, false)
	if err != nil {
		return err
	}
	if !ok {
		return ErrWalletQuotaLimitExceeded
	}
	ok, err = reserveTokenQuotaSQL(tx, token.Id, token.Key, c.Amount)
	if err != nil {
		return err
	}
	if !ok {
		return ErrWalletQuotaLimitExceeded
	}
	c.State, c.RetryAt = keyMetered, time.Now().Unix()+3600
	return tx.Create(&c).Error
}

// Caller holds the payer and token locks. Block absolute edits to a reserved
// balance, but always allow a disable. No schema change for existing installs.
func guardKeyBalance(tx *gorm.DB, token *Token) error {
	var pending []PersonalInferenceCharge
	if err := tx.Where("user_id = ? AND state IN ?", token.UserId, []string{keyMetered, keyRefundPending}).Select("metering", "amount", "model_name", "user_group").Find(&pending).Error; err != nil {
		return err
	}
	for _, row := range pending {
		f, err := row.funding()
		if err != nil || f == nil || f.TokenID == token.Id {
			return ErrPersonalChargeConflict
		}
	}
	return nil
}
