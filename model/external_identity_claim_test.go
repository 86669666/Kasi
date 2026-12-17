package model

import (
	"os"
	"strconv"
	"testing"

	"github.com/QuantumNous/new-api/common"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestExternalIdentityClaimEnforcesSingleOwnerAtomically(t *testing.T) {
	truncateTables(t)

	first := User{Username: "telegram-owner-one", Password: "password", AffCode: "telegram-owner-one"}
	second := User{Username: "telegram-owner-two", Password: "password", AffCode: "telegram-owner-two"}
	require.NoError(t, DB.Create(&first).Error)
	require.NoError(t, DB.Create(&second).Error)

	require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
		return ClaimExternalIdentityWithTx(tx, ExternalIdentityProviderTelegram, "telegram-123", first.Id)
	}))
	err := DB.Transaction(func(tx *gorm.DB) error {
		return ClaimExternalIdentityWithTx(tx, ExternalIdentityProviderTelegram, "telegram-123", second.Id)
	})
	assert.ErrorIs(t, err, ErrExternalIdentityAlreadyClaimed)

	err = DB.Transaction(func(tx *gorm.DB) error {
		return ClaimExternalIdentityWithTx(tx, ExternalIdentityProviderTelegram, "telegram-456", first.Id)
	})
	assert.ErrorIs(t, err, ErrExternalIdentityAlreadyClaimed)

	var claims []ExternalIdentityClaim
	require.NoError(t, DB.Find(&claims).Error)
	require.Len(t, claims, 1)
	assert.Equal(t, first.Id, claims[0].UserId)
	assert.Equal(t, "telegram-123", claims[0].Subject)

	require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
		return ReleaseExternalIdentityWithTx(tx, ExternalIdentityProviderTelegram, first.Id)
	}))
	require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
		return ClaimExternalIdentityWithTx(tx, ExternalIdentityProviderTelegram, "telegram-123", second.Id)
	}))
}

func TestClearTelegramBindingReleasesIdentityClaim(t *testing.T) {
	truncateTables(t)

	user := User{Username: "telegram-unbind", Password: "password", TelegramId: "telegram-unbind-id"}
	require.NoError(t, DB.Create(&user).Error)
	require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
		return ClaimExternalIdentityWithTx(tx, ExternalIdentityProviderTelegram, user.TelegramId, user.Id)
	}))

	require.NoError(t, user.ClearBinding(ExternalIdentityProviderTelegram))
	assert.Empty(t, user.TelegramId)

	var count int64
	require.NoError(t, DB.Model(&ExternalIdentityClaim{}).Where("user_id = ?", user.Id).Count(&count).Error)
	assert.Zero(t, count)
}

func TestInitializeExternalIdentityClaimsIsIdempotent(t *testing.T) {
	truncateTables(t)

	user := User{Username: "telegram-legacy", Password: "password", TelegramId: "telegram-legacy-id"}
	require.NoError(t, DB.Create(&user).Error)
	require.NoError(t, InitializeExternalIdentityClaims())
	require.NoError(t, InitializeExternalIdentityClaims())

	var claim ExternalIdentityClaim
	require.NoError(t, DB.Where("provider = ? AND subject = ?", ExternalIdentityProviderTelegram, user.TelegramId).
		First(&claim).Error)
	assert.Equal(t, user.Id, claim.UserId)
}

func TestInitializeExternalIdentityClaimsRejectsAmbiguousLegacyBindings(t *testing.T) {
	truncateTables(t)

	first := User{Username: "telegram-legacy-one", Password: "password", TelegramId: "duplicate-telegram-id", AffCode: "telegram-legacy-one"}
	second := User{Username: "telegram-legacy-two", Password: "password", TelegramId: "duplicate-telegram-id", AffCode: "telegram-legacy-two"}
	require.NoError(t, DB.Create(&first).Error)
	require.NoError(t, DB.Create(&second).Error)

	err := InitializeExternalIdentityClaims()
	assert.ErrorIs(t, err, ErrExternalIdentityAlreadyClaimed)

	var count int64
	require.NoError(t, DB.Model(&ExternalIdentityClaim{}).Count(&count).Error)
	assert.Zero(t, count)
}

func TestLoginIdentityRegistration(t *testing.T) {
	dialects := []string{"sqlite"}
	if os.Getenv("NEWAPI_REQUIRE_DATABASES") == "1" {
		dialects = append(dialects, "mysql", "postgres")
	}
	old := common.QuotaForNewUser
	common.QuotaForNewUser = 500000
	t.Cleanup(func() { common.QuotaForNewUser = old })
	for _, dialect := range dialects {
		t.Run(dialect, func(t *testing.T) {
			f := organizationDatabase(t, dialect)
			for i, column := range []string{"wechat_id", "github_id"} {
				subject := "9073456"
				start := make(chan struct{})
				results := make(chan error, 2)
				for n := range 2 {
					go func() {
						user := User{Username: "signup" + strconv.Itoa(i) + strconv.Itoa(n)}
						if column == "wechat_id" {
							user.WeChatId = subject
						} else {
							user.GitHubId = subject
						}
						<-start
						results <- DB.Transaction(func(tx *gorm.DB) error { return user.InsertWithTx(tx, 0) })
					}()
				}
				close(start)
				first, second := <-results, <-results
				if first != nil {
					first, second = second, first
				}
				require.NoError(t, first)
				require.ErrorIs(t, second, ErrExternalIdentityAlreadyClaimed)
				var users []User
				require.NoError(t, DB.Where(column+" = ?", subject).Find(&users).Error)
				require.Len(t, users, 1)
				assert.Equal(t, 500000, users[0].Quota)
				var count int64
				require.NoError(t, DB.Model(&User{}).Where("username LIKE ?", "signup%").Count(&count).Error)
				assert.Equal(t, int64(i+1), count)
				id := f.identities[i]
				require.ErrorIs(t, DB.Transaction(func(tx *gorm.DB) error {
					_, err := UpdateUserBindColumnForSessionWithTx(tx, id, column, subject)
					return err
				}), ErrExternalIdentityAlreadyClaimed)
				var claims int64
				require.NoError(t, DB.Model(&ExternalIdentityClaim{}).Where("user_id = ?", users[0].Id).Count(&claims).Error)
				assert.Equal(t, int64(1), claims)
				require.NoError(t, users[0].ClearBinding([]string{"wechat", "github"}[i]))
				require.NoError(t, DB.Transaction(func(tx *gorm.DB) error {
					_, err := UpdateUserBindColumnForSessionWithTx(tx, f.identities[i+2], column, subject)
					return err
				}))
				require.NoError(t, DB.Unscoped().Model(&User{}).Where("id = ?", id.UserID).Update(column, "legacy").Error)
				require.NoError(t, DB.Delete(&User{}, id.UserID).Error)
				require.ErrorIs(t, UpdateUserBindColumn(id.UserID, column, "unclaimed"), gorm.ErrRecordNotFound)
				require.NoError(t, DB.Model(&ExternalIdentityClaim{}).Where("subject = ?", "unclaimed").Count(&claims).Error)
				assert.Zero(t, claims)
				legacy := User{Username: "conflict" + strconv.Itoa(i)}
				if i == 0 {
					legacy.WeChatId = "legacy"
				} else {
					legacy.GitHubId = "legacy"
				}
				require.ErrorIs(t, DB.Transaction(func(tx *gorm.DB) error { return legacy.InsertWithTx(tx, 0) }), ErrExternalIdentityAlreadyClaimed)
			}
		})
	}
}
