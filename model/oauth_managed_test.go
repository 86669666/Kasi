package model

import (
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"testing"
)

func TestManagedAccounting(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	checkManagedAccounting(t, db)
}
func checkManagedAccounting(t *testing.T, db *gorm.DB) {
	old, oldLog := DB, LOG_DB
	DB, LOG_DB = db, db
	t.Cleanup(func() { DB, LOG_DB = old, oldLog })
	for _, m := range []any{&OAuthDerivedTextCharge{}, &Task{}, &User{}, &PersonalInferenceCharge{}, &QuotaData{}, &Channel{}} {
		require.NoError(t, db.Migrator().CreateTable(m))
	}
	u := User{Username: "payer", Quota: 499, Group: "default"}
	require.NoError(t, db.Create(&u).Error)
	url := "https://managed.invalid"
	ch := Channel{Name: "managed-wallet", Models: "gpt-6-luna", Status: 2, BaseURL: &url}
	require.NoError(t, db.Create(&ch).Error)
	require.NoError(t, ManagedChannel(db, ch.Id, ch.Models))
	require.NoError(t, db.Model(&ch).Update("status", 1).Error)
	require.Error(t, ManagedChannel(db, ch.Id, ch.Models))
	r := PersonalInferenceCharge{Ref: PersonalInferenceRef("paid"), GrantRef: PersonalInferenceRef("grant"), GrantRevision: 1, UserID: u.Id, UserGroup: u.Group, Amount: 500, ChannelID: ch.Id, ModelName: ch.Models}
	reserve := func() (bool, error) {
		var ok bool
		err := db.Transaction(func(tx *gorm.DB) error {
			var payer User
			if err := LockOAuthUser(tx, u.Id); err != nil {
				return err
			}
			if err := tx.First(&payer, u.Id).Error; err != nil {
				return err
			}
			var err error
			ok, err = reservePersonalCharge(tx, &payer, r)
			return err
		})
		return ok, err
	}
	ok, err := reserve()
	require.NoError(t, err)
	require.False(t, ok)
	require.NoError(t, db.Model(&u).UpdateColumn("quota", 500).Error)
	ok, err = reserve()
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = reserve()
	require.NoError(t, err)
	require.False(t, ok)
	settle := func() error { return r.SettleManaged(t.Context(), u.Username, 10, 4) }
	require.Error(t, settle())
	var got User
	require.NoError(t, db.First(&got, u.Id).Error)
	require.Zero(t, got.RequestCount)
	require.NoError(t, db.Migrator().CreateTable(&Log{}))
	require.NoError(t, settle())
	require.NoError(t, settle())
	require.Error(t, r.RequestRefund(t.Context()))
	require.NoError(t, db.First(&got, u.Id).Error)
	require.Equal(t, 500, got.UsedQuota)
	require.Zero(t, got.Quota)
	require.Equal(t, 1, got.RequestCount)
	var logs []Log
	require.NoError(t, db.Find(&logs).Error)
	require.Len(t, logs, 1)
	require.Equal(t, r.Ref, logs[0].RequestId)
	var data []QuotaData
	require.NoError(t, db.Find(&data).Error)
	require.Len(t, data, 1)
	require.Equal(t, 14, data[0].TokenUsed)
}
