package model

import (
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestPilotAccounting(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	checkPilotAccounting(t, db)
}

func checkPilotAccounting(t *testing.T, db *gorm.DB) {
	old, oldLog := DB, LOG_DB
	DB, LOG_DB = db, db
	t.Cleanup(func() { DB, LOG_DB = old, oldLog })
	require.NoError(t, db.Migrator().CreateTable(&User{}))
	u := User{Username: "pilot", UsedQuota: 9, RequestCount: 2}
	require.NoError(t, db.Create(&u).Error)
	tok := Token{Id: 4, Name: "pilot"}
	facts, err := common.Marshal(OAuthTextFacts{ChannelID: 1, Model: "gpt-6-luna"})
	require.NoError(t, err)
	c := OAuthDerivedTextCharge{Ref: strings.Repeat("b", 64), Reserve: 4, Facts: string(facts)}
	apply := func(n int) error {
		return db.Transaction(func(tx *gorm.DB) error {
			return recordTextConsumption(tx, &u, &tok, &c, n, OAuthTextUsage{Prompt: 10, Completion: 5, Total: 15})
		})
	}
	require.Error(t, apply(2)) // missing log table rolls back counters
	var got User
	require.NoError(t, db.First(&got, u.Id).Error)
	require.Equal(t, 9, got.UsedQuota)
	require.Equal(t, 2, got.RequestCount)
	require.NoError(t, db.Migrator().CreateTable(&Log{}))
	require.Error(t, apply(5))
	require.NoError(t, apply(2))
	require.NoError(t, db.First(&got, u.Id).Error)
	require.Equal(t, 11, got.UsedQuota)
	require.Equal(t, 3, got.RequestCount)
	var logs []Log
	require.NoError(t, db.Find(&logs).Error)
	require.Len(t, logs, 1)
	require.Equal(t, c.Ref, logs[0].RequestId)
	require.Equal(t, 2, logs[0].Quota)
	require.Equal(t, u.Id, logs[0].UserId)
	require.Equal(t, tok.Id, logs[0].TokenId)
}
