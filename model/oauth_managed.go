package model

import (
	"context"
	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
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
func (c PersonalInferenceCharge) ReserveManaged(ctx context.Context, claims OAuthGrantAuthorization, policy, username string) (bool, error) {
	return reservePersonalInference(ctx, claims, policy, c, c.Amount, func(tx *gorm.DB, u *User) error {
		if LOG_DB != DB || u.Role != common.RoleCommonUser || u.Username != username || u.Status != common.UserStatusEnabled {
			return ErrOAuthGrantInvalid
		}
		return ManagedChannel(tx, c.ChannelID, c.ModelName)
	})
}
func (c PersonalInferenceCharge) SettleManaged(ctx context.Context, username string, input, output int) error {
	entry := &Log{CreatedAt: time.Now().Unix(), Type: LogTypeConsume, Username: username, UserId: c.UserID, ChannelId: c.ChannelID, Group: c.UserGroup, ModelName: c.ModelName, Quota: c.Amount, RequestId: c.Ref, TokenName: "oauth", IsStream: true, PromptTokens: input, CompletionTokens: output, Other: "{}"}
	_, err := c.transitionWithLog(ctx, personalSettled, entry)
	return err
}
