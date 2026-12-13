package model

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"gorm.io/gorm"
)

// Exclude channels configured for a different wire contract from both
// selection and discovery. Dedicated chat channels do not convert to Responses.
func personalChatChannel(ch *Channel) bool {
	// Channel.GetSetting repairs malformed rows. Discovery must be read-only,
	// especially when we have selected only the routing columns.
	var setting dto.ChannelSettings
	if ch.Setting != nil && *ch.Setting != "" && common.UnmarshalJsonStr(*ch.Setting, &setting) != nil {
		return false
	}
	for _, raw := range []*string{ch.ParamOverride, ch.HeaderOverride} {
		if raw == nil || *raw == "" {
			continue
		}
		var fields map[string]any
		if common.UnmarshalJsonStr(*raw, &fields) != nil || len(fields) > 0 {
			return false
		}
	}
	global := model_setting.GetGlobalSettings()
	mapping := strings.TrimSpace(ch.GetModelMapping())
	return ch.Type == constant.ChannelTypeOpenAI && ch.Status == common.ChannelStatusEnabled &&
		!global.PassThroughRequestEnabled && !setting.PassThroughBodyEnabled &&
		!global.ChatCompletionsToResponsesPolicy.IsChannelEnabled(ch.Id, ch.Type) &&
		(mapping == "" || mapping == "{}")
}

// PersonalChatModels returns only channels supported by the personal chat
// transport. A failed lookup must not masquerade as a valid empty catalogue.
func PersonalChatModels(ctx context.Context, group string, allow []string) ([]string, error) {
	var names []string
	db := DB.WithContext(ctx)
	abilities := db.Model(&Ability{}).Where(&Ability{Group: group, Enabled: true}).Where("model IN ?", allow)
	var channels []Channel
	if err := db.Select("id", "type", "status", "setting", "param_override", "header_override", "model_mapping").Where("id IN (?)", abilities.Session(&gorm.Session{}).Select("channel_id")).Find(&channels).Error; err != nil {
		return nil, err
	}
	var ids []int
	for i := range channels {
		if personalChatChannel(&channels[i]) {
			ids = append(ids, channels[i].Id)
		}
	}
	err := abilities.Where("channel_id IN ?", ids).Distinct("model").Pluck("model", &names).Error
	return names, err
}

// ReservePersonalInference is the admission point shared with local revoke.
// A request admitted first owns exactly one fixed-price reservation. A revoke
// committed first blocks admission, without preventing historical refunds.
func ReservePersonalInference(ctx context.Context, claims OAuthGrantAuthorization, policyHash string, charge PersonalInferenceCharge, limit int) (bool, error) {
	return reservePersonalInference(ctx, claims, policyHash, charge, limit, nil)
}
func reservePersonalInference(ctx context.Context, claims OAuthGrantAuthorization, policyHash string, charge PersonalInferenceCharge, limit int, guard func(*gorm.DB, *User) error) (bool, error) {
	quota := charge.Amount
	if charge.UserID != claims.UserID || charge.GrantRef != OAuthGrantRef(claims.Issuer, claims.GrantID) {
		return false, ErrOAuthGrantInvalid
	}
	if quota <= 0 || quota > limit || limit > common.MaxQuota || claims.Activate || !slices.Contains(claims.Scopes, "inference:write") || slices.Contains(claims.Scopes, "tokens:write") {
		return false, ErrOAuthGrantInvalid
	}
	reserved := false
	err := withCurrentOAuthGrant(ctx, OAuthGrantRef(claims.Issuer, claims.GrantID), claims.UserID, func(tx *gorm.DB, u *User, _ *UserSession, g *OAuthGrant) error {
		if !oauthGrantMatchesClaims(g, claims, time.Now().Unix()) || g.State != "active" || g.Revision != charge.GrantRevision || g.PolicyHash != policyHash || u.Group != charge.UserGroup || common.NormalizeBillingPreference(u.GetSetting().BillingPreference) == "subscription_only" {
			return ErrOAuthGrantInvalid
		}
		if guard != nil {
			if err := guard(tx, u); err != nil {
				return err
			}
		}
		var err error
		reserved, err = reservePersonalCharge(tx, u, charge)
		return err
	})
	if err != nil {
		return false, err
	}
	if reserved {
		if err := cacheDecrUserQuota(claims.UserID, int64(quota)); err != nil {
			common.SysLog(common.LogText("failed to invalidate user quota projection: %s", err.Error()))
		}
	}
	return reserved, nil
}
