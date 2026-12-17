package model

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	ExternalIdentityProviderTelegram = "telegram"
	ExternalIdentityProviderGitHub   = "github"
	ExternalIdentityProviderWeChat   = "wechat"
)

var ErrExternalIdentityAlreadyClaimed = errors.New("external identity is already claimed")

// ExternalIdentityClaim is the durable ownership record for an identity issued
// by an external provider. The two unique indexes make both the provider
// subject and the user's provider slot single-owner without relying on a
// check-then-update sequence.
type ExternalIdentityClaim struct {
	Id        int64     `json:"id" gorm:"primaryKey"`
	Provider  string    `json:"provider" gorm:"type:varchar(32);not null;uniqueIndex:idx_external_identity_subject,priority:1;uniqueIndex:idx_external_identity_user,priority:1"`
	Subject   string    `json:"subject" gorm:"type:varchar(128);not null;uniqueIndex:idx_external_identity_subject,priority:2"`
	UserId    int       `json:"user_id" gorm:"not null;index;uniqueIndex:idx_external_identity_user,priority:2"`
	CreatedAt time.Time `json:"created_at"`
}

func (ExternalIdentityClaim) TableName() string {
	return "external_identity_claims"
}

// ClaimExternalIdentityWithTx atomically claims a provider subject for one
// user. Repeating the exact mapping is idempotent; every competing subject or
// user is rejected. Ownership is read back instead of trusting RowsAffected,
// whose duplicate-key semantics differ between supported databases.
func ClaimExternalIdentityWithTx(tx *gorm.DB, provider, subject string, userId int) error {
	provider = strings.TrimSpace(provider)
	subject = strings.TrimSpace(subject)
	if tx == nil || provider == "" || subject == "" || userId == 0 {
		return errors.New("external identity claim is invalid")
	}

	claim := ExternalIdentityClaim{Provider: provider, Subject: subject, UserId: userId}
	result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&claim)
	if result.Error != nil {
		return result.Error
	}
	var subjectOwner ExternalIdentityClaim
	if err := tx.Where("provider = ? AND subject = ?", provider, subject).First(&subjectOwner).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrExternalIdentityAlreadyClaimed
		}
		return err
	}
	if subjectOwner.UserId != userId {
		return ErrExternalIdentityAlreadyClaimed
	}

	var userClaim ExternalIdentityClaim
	if err := tx.Where("provider = ? AND user_id = ?", provider, userId).First(&userClaim).Error; err != nil {
		return err
	}
	if userClaim.Subject != subject {
		return ErrExternalIdentityAlreadyClaimed
	}
	return nil
}

func ReleaseExternalIdentityWithTx(tx *gorm.DB, provider string, userId int) error {
	provider = strings.TrimSpace(provider)
	if tx == nil || provider == "" || userId == 0 {
		return errors.New("external identity release is invalid")
	}
	return tx.Where("provider = ? AND user_id = ?", provider, userId).
		Delete(&ExternalIdentityClaim{}).Error
}

func GetUserByTelegramID(telegramID string) (*User, error) {
	var user User
	err := DB.Where("telegram_id = ?", telegramID).First(&user).Error
	return &user, err
}

// BindTelegramForSessionWithTx preserves single ownership and the session that
// started the binding. The caller consumes its OAuth flow in this transaction.
func BindTelegramForSessionWithTx(tx *gorm.DB, identity AuthSessionIdentity, telegramID string) (*SessionRevocationEvent, error) {
	if err := ValidateAuthSessionWithTx(tx, identity); err != nil {
		return nil, err
	}
	var user User
	if err := tx.Select("id", "telegram_id").First(&user, identity.UserID).Error; err != nil {
		return nil, err
	}
	if user.TelegramId != "" {
		return nil, ErrExternalIdentityAlreadyClaimed
	}
	if err := ClaimExternalIdentityWithTx(tx, ExternalIdentityProviderTelegram, telegramID, user.Id); err != nil {
		return nil, err
	}
	result := tx.Model(&User{}).Where("id = ? AND (telegram_id = ? OR telegram_id IS NULL)", user.Id, "").Update("telegram_id", telegramID)
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected != 1 {
		return nil, ErrExternalIdentityAlreadyClaimed
	}
	_, event, err := AdvanceUserSecurityWithTx(tx, identity.UserID, &identity)
	return event, err
}

func releaseAllExternalIdentitiesWithTx(tx *gorm.DB, userId int) error {
	if tx == nil || userId == 0 {
		return errors.New("external identity release is invalid")
	}
	return tx.Where("user_id = ?", userId).Delete(&ExternalIdentityClaim{}).Error
}

// InitializeExternalIdentityClaims imports legacy Telegram bindings after the
// claim table is migrated. Existing duplicate ownership fails migration rather
// than preserving an ambiguous login identity.
func InitializeExternalIdentityClaims() error {
	var users []User
	if err := DB.Unscoped().Select("id", "telegram_id").
		Where("telegram_id <> ?", "").Find(&users).Error; err != nil {
		return err
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		for _, user := range users {
			if err := ClaimExternalIdentityWithTx(tx, ExternalIdentityProviderTelegram, user.TelegramId, user.Id); err != nil {
				return fmt.Errorf("backfill Telegram identity for user %d: %w", user.Id, err)
			}
		}
		return nil
	})
}

// Existing users may predate claims. Check those rows (including soft deletes)
// as well as acquiring the unique claim. The owning transaction must roll back
// on any error, including a competing insert that wins after the lookup.
func claimLoginIdentity(tx *gorm.DB, column, subject string, userID int) error {
	var provider string
	switch column {
	case "github_id":
		provider = ExternalIdentityProviderGitHub
	case "wechat_id":
		provider = ExternalIdentityProviderWeChat
	default:
		return ErrAccountBindingChanged
	}
	if subject == "" || subject != strings.TrimSpace(subject) || len(subject) > 128 {
		return ErrAccountBindingChanged
	}
	var owners int64
	if err := tx.Unscoped().Model(&User{}).Where(column+" = ? AND id <> ?", subject, userID).Count(&owners).Error; err != nil {
		return err
	}
	if owners != 0 {
		return ErrExternalIdentityAlreadyClaimed
	}
	return ClaimExternalIdentityWithTx(tx, provider, subject, userID)
}

func (user *User) createWithLoginIdentities(tx *gorm.DB) error {
	if err := tx.Create(user).Error; err != nil {
		return err
	}
	if user.GitHubId != "" {
		if err := claimLoginIdentity(tx, "github_id", user.GitHubId, user.Id); err != nil {
			return err
		}
	}
	if user.WeChatId != "" {
		return claimLoginIdentity(tx, "wechat_id", user.WeChatId, user.Id)
	}
	return nil
}

// The caller holds the user's lock. A rejected replacement restores the old claim.
func replaceLoginIdentity(tx *gorm.DB, column, value string, userID int) error {
	provider := strings.TrimSuffix(column, "_id")
	if err := ReleaseExternalIdentityWithTx(tx, provider, userID); err != nil {
		return err
	}
	if value == "" {
		return nil
	}
	return claimLoginIdentity(tx, column, value, userID)
}
