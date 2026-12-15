package model

import (
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"testing"
)

func TestMeteredAccounting(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	checkMeteredSettlement(t, db)
}
func checkMeteredSettlement(t *testing.T, db *gorm.DB) {
	old, oldLog := DB, LOG_DB
	DB, LOG_DB = db, db
	t.Cleanup(func() { DB, LOG_DB = old, oldLog })
	for _, m := range []any{&OAuthDerivedTextCharge{}, &Task{}, &User{}, &QuotaData{}, &Channel{}} {
		require.NoError(t, db.Migrator().CreateTable(m))
	}
	// Simulate an installation with historical fixed-fee receipts.
	table := "personal_inference_charges"
	require.NoError(t, db.AutoMigrate(&PersonalInferenceCharge{}))
	for _, col := range []string{"metering", "result"} {
		require.NoError(t, db.Exec("ALTER TABLE "+table+" DROP COLUMN "+col).Error)
	}
	prior := PersonalInferenceCharge{Ref: PersonalInferenceRef("history"), UserID: 9, State: personalSettled, Amount: 500, Version: 2}
	require.NoError(t, db.Omit("Metering", "Result").Create(&prior).Error)
	for range 2 {
		require.NoError(t, db.AutoMigrate(&PersonalInferenceCharge{}))
	}
	var historical PersonalInferenceCharge
	require.NoError(t, db.Take(&historical, "ref = ?", prior.Ref).Error)
	require.Equal(t, 500, historical.Amount)
	require.Empty(t, historical.Metering)
	u := User{Username: "payer", Quota: 499, Group: "default"}
	require.NoError(t, db.Create(&u).Error)
	url := "https://managed.invalid"
	ch := Channel{Name: "managed-wallet", Models: "gpt-6-luna", Status: 2, BaseURL: &url}
	require.NoError(t, db.Create(&ch).Error)
	require.NoError(t, ManagedChannel(db, ch.Id, ch.Models))
	require.NoError(t, db.Model(&ch).Update("status", 1).Error)
	require.Error(t, ManagedChannel(db, ch.Id, ch.Models))
	r := PersonalInferenceCharge{Metering: `{"Version":"text-tokens-v2"}`, Ref: PersonalInferenceRef("paid"), GrantRef: PersonalInferenceRef("grant"), GrantRevision: 1, UserID: u.Id, UserGroup: u.Group, Amount: 500, ChannelID: ch.Id, ModelName: ch.Models}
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
	facts := ManagedUsage{Username: u.Username, Quota: 4, Input: 59, Output: 4, Other: "{}"}
	settle := func() error { return r.SettleManaged(t.Context(), facts) }
	_, err = r.Settle(t.Context())
	require.Error(t, err)
	oldLogDB := LOG_DB
	LOG_DB = nil
	require.Error(t, settle())
	LOG_DB = oldLogDB
	require.Error(t, settle())
	var got User
	require.NoError(t, db.First(&got, u.Id).Error)
	require.Zero(t, got.RequestCount)
	require.NoError(t, db.Migrator().CreateTable(&Log{}))
	require.NoError(t, settle())
	require.NoError(t, settle())
	require.Error(t, r.RequestRefund(t.Context()))
	require.NoError(t, db.First(&got, u.Id).Error)
	require.Equal(t, 4, got.UsedQuota)
	require.Equal(t, 496, got.Quota)
	require.Equal(t, 1, got.RequestCount)
	var logs []Log
	require.NoError(t, db.Find(&logs).Error)
	require.Len(t, logs, 1)
	require.Equal(t, r.Ref, logs[0].RequestId)
	var data []QuotaData
	require.NoError(t, db.Find(&data).Error)
	require.Len(t, data, 1)
	require.Equal(t, 63, data[0].TokenUsed)
	require.Equal(t, 4, data[0].Quota)
	require.Equal(t, 4, logs[0].Quota)
	facts.Quota = 5
	require.Error(t, settle())
	facts.Quota = 4
	facts.Output = 5
	require.Error(t, settle())
	facts.Output = 4
	facts.Quota = 501
	require.Error(t, settle())
	var row PersonalInferenceCharge
	require.NoError(t, db.Take(&row, "ref = ?", r.Ref).Error)
	require.Equal(t, personalSettled, row.State)
	require.NotEmpty(t, row.Result)
	require.Equal(t, 500, row.Amount)
	r.Ref = PersonalInferenceRef("zero")
	r.Amount = 496
	ok, err = reserve()
	require.NoError(t, err)
	require.True(t, ok)
	facts.Quota = 0
	require.NoError(t, settle())
	require.NoError(t, db.First(&got, u.Id).Error)
	require.Equal(t, 496, got.Quota)
	require.Equal(t, 4, got.UsedQuota)
	require.Equal(t, 2, got.RequestCount)

}

func TestFlexibleSettlement(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	checkFlexibleSettlement(t, db)
}
func checkFlexibleSettlement(t *testing.T, db *gorm.DB) {
	old, oldLog := DB, LOG_DB
	DB, LOG_DB = db, db
	t.Cleanup(func() { DB, LOG_DB = old, oldLog })
	for _, m := range []any{&User{}, &PersonalInferenceCharge{}, &QuotaData{}, &Log{}} {
		require.NoError(t, db.Migrator().CreateTable(m))
	}
	u := User{Username: "flex", Group: "default", Quota: 100}
	require.NoError(t, db.Create(&u).Error)
	r := PersonalInferenceCharge{Ref: PersonalInferenceRef("flex"), UserID: u.Id, Amount: 1290, State: personalMetered, Version: 1, GrantRevision: 1, GrantRef: PersonalInferenceRef("grant"), UserGroup: u.Group, ModelName: "gpt-6-luna", ChannelID: 5, Metering: `{"Version":"text-tokens-v3","Model":"gpt-6-luna","InputLimit":2048,"OutputLimit":4096,"Reserve":1290}`}
	require.NoError(t, db.Create(&r).Error)
	facts := ManagedUsage{Username: u.Username, Input: 1000, Output: 4097, Quota: 1074, Other: "{}"}
	require.Error(t, r.SettleManaged(t.Context(), facts))
	facts.Output = 4096
	forged := r
	forged.ChannelID = 6
	require.ErrorIs(t, forged.RequestRefund(t.Context()), ErrPersonalChargeConflict, "a previous channel cannot refund the current attempt")
	forged = r
	forged.Metering = "legacy"
	require.Error(t, forged.SettleManaged(t.Context(), facts))
	require.NoError(t, r.SettleManaged(t.Context(), facts))
	require.NoError(t, r.SettleManaged(t.Context(), facts))
	var logs []Log
	require.NoError(t, db.Find(&logs).Error)
	require.Len(t, logs, 1)
	require.Equal(t, 4096, logs[0].CompletionTokens)
	require.Equal(t, 1074, logs[0].Quota)
	var payer User
	require.NoError(t, db.First(&payer, u.Id).Error)
	require.Equal(t, 316, payer.Quota)
	require.Equal(t, 1074, payer.UsedQuota)
}

func TestNativeGroupReceipt(t *testing.T) {
	r := PersonalInferenceCharge{Amount: 160000, ModelName: "large", Metering: `{"Version":"text-tokens-v3","Model":"large","InputLimit":32768,"OutputLimit":8192,"Reserve":160000,"GroupModels":true}`}
	require.True(t, r.acceptsUsage(ManagedUsage{Input: 32768, Output: 8192}))
	require.False(t, r.acceptsUsage(ManagedUsage{Input: 32768, Output: 8193}))
	r.Metering = `{"Version":"text-tokens-v3","Model":"large","InputLimit":32768,"OutputLimit":8192,"Reserve":160000,"ProviderNano":50000001}`
	require.False(t, r.acceptsUsage(ManagedUsage{Input: 32768, Output: 8192}))
}
