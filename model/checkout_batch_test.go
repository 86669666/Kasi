package model

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"

	"gorm.io/gorm"
)

// Top-up schema from v1.0.0-rc.53. Keep this independent of future order fields.
type legacyCheckout struct {
	Id              int     `json:"id"`
	UserId          int     `json:"user_id" gorm:"index"`
	Amount          int64   `json:"amount"`
	Money           float64 `json:"money"`
	TradeNo         string  `json:"trade_no" gorm:"unique;type:varchar(255);index"`
	PaymentMethod   string  `json:"payment_method" gorm:"type:varchar(50)"`
	PaymentProvider string  `json:"payment_provider" gorm:"type:varchar(50);default:''"`
	CreateTime      int64   `json:"create_time"`
	CompleteTime    int64   `json:"complete_time"`
	Status          string  `json:"status"`
}

func (legacyCheckout) TableName() string { return "top_ups" }

func TestCheckoutAndStatsMatrix(t *testing.T) {
	for _, kind := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(kind), func(t *testing.T) {
			dialect := oauthTextAuthorityDialect(t, kind)
			db, err := gorm.Open(dialect, &gorm.Config{})
			require.NoError(t, err)
			pool, err := db.DB()
			require.NoError(t, err)
			oldDB, oldLog, oldType, oldRedis, unit := DB, LOG_DB, common.MainDatabaseType(), common.RedisEnabled, common.QuotaPerUnit
			t.Cleanup(func() {
				DB, LOG_DB, common.RedisEnabled, common.QuotaPerUnit = oldDB, oldLog, oldRedis, unit
				common.SetMainDatabaseType(oldType)
				initCol()
				require.NoError(t, pool.Close())
			})
			DB, LOG_DB, common.RedisEnabled, common.QuotaPerUnit = db, db, false, 500000
			common.SetMainDatabaseType(kind)
			initCol()
			tables, err := db.Migrator().GetTables()
			require.NoError(t, err)
			require.Empty(t, tables)
			t.Cleanup(func() {
				require.NoError(t, db.Migrator().DropTable(&BatchUpdateReceipt{}, &TopUp{}, &User{}, &Channel{}, &Log{}, &OAuthDerivedTextCharge{}))
			})
			require.NoError(t, db.AutoMigrate(&User{}, &Channel{}, &Log{}))
			user := User{Username: "checkout", Quota: 17}
			channel := Channel{Name: "usage", Key: "fixture"}
			require.NoError(t, db.Create(&user).Error)
			require.NoError(t, db.Create(&channel).Error)
			for _, upgrade := range []bool{false, true} {
				if upgrade {
					require.NoError(t, db.AutoMigrate(&legacyCheckout{}))
					require.NoError(t, db.Create(&legacyCheckout{UserId: user.Id, Amount: 1, Money: 1.25, TradeNo: "legacy", PaymentMethod: PaymentMethodStripe, PaymentProvider: PaymentProviderStripe, Status: common.TopUpStatusPending}).Error)
				}
				for range 2 {
					require.NoError(t, db.AutoMigrate(&TopUp{}, &BatchUpdateReceipt{}))
					require.True(t, db.Migrator().HasIndex(&BatchUpdateReceipt{}, "UpdatedAt"))
					for _, key := range []string{"UserId", "TradeNo"} {
						require.True(t, db.Migrator().HasIndex(&TopUp{}, key))
					}
				}
				quota, units, paid := 750001, 1.500002, 1.35
				order := TopUp{UserId: user.Id, TradeNo: "snapshot", Amount: 1, Money: units, CreditQuota: &quota, FractionalUnits: &units, CheckoutMoney: &paid, PaymentMethod: PaymentMethodStripe, PaymentProvider: PaymentProviderStripe, Status: common.TopUpStatusPending}
				require.NoError(t, db.Create(&order).Error)
				order.Id = 0
				require.Error(t, db.Create(&order).Error)
				var got TopUp
				require.NoError(t, db.Where("trade_no = ?", "snapshot").First(&got).Error)
				require.Equal(t, paid, got.PaymentAmount())
				require.Equal(t, &units, got.FractionalUnits)
				if !upgrade {
					require.NoError(t, db.Migrator().DropTable(&TopUp{}, &BatchUpdateReceipt{}))
					// These represent separate installations. Drop pgx's cached SELECT *
					// plans across installations, never between repeated migration passes.
					if kind == common.DatabaseTypePostgreSQL {
						require.Zero(t, pool.Stats().InUse)
						pool.SetMaxIdleConns(0)
						pool.SetMaxIdleConns(2)
					}
					continue
				}
				var old TopUp
				require.NoError(t, db.Where("trade_no = ?", "legacy").First(&old).Error)
				require.Nil(t, old.CreditQuota)
				require.Nil(t, old.CheckoutMoney)
				require.Nil(t, old.FractionalUnits)
				for range 2 {
					require.NoError(t, Recharge("legacy", "", ""))
					require.NoError(t, Recharge("snapshot", "", ""))
				}
				require.Equal(t, 17+625000+750001, getUserQuotaFromDB(t, user.Id))
				order.TradeNo = "invalid"
				quota = 0
				require.NoError(t, db.Create(&order).Error)
				require.ErrorIs(t, Recharge("invalid", "", ""), ErrInvalidTopUpQuota)
				require.Equal(t, 17+625000+750001, getUserQuotaFromDB(t, user.Id))
			}
			resetBatchUpdateTestState(t)
			common.BatchUpdateEnabled = true
			addNewRecord(BatchUpdateTypeUserQuota, user.Id, -70)
			addNewRecord(BatchUpdateTypeTokenQuota, 1, -80)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			runner, stop := context.WithCancel(ctx)
			done := InitBatchUpdater(runner)
			stop()
			require.NoError(t, common.WaitForShutdown(ctx, done))
			for i, after := range []bool{false, true} {
				UpdateUserUsedQuotaAndRequestCount(user.Id, 100)
				UpdateChannelUsedQuota(channel.Id, 100)
				fault := db.Session(&gorm.Session{NewDB: true, Context: ctx})
				fault.Statement.ConnPool = taskCommitFaultPool{ConnPool: db.Statement.ConnPool, after: after}
				DB = fault
				err := batchUpdate()
				DB = db
				require.ErrorContains(t, err, "injected commit acknowledgement failure")
				var u User
				var c Channel
				check := func(total, count int) {
					require.NoError(t, db.First(&u, user.Id).Error)
					require.NoError(t, db.First(&c, channel.Id).Error)
					require.Equal(t, 17+625000+750001, u.Quota)
					require.Equal(t, total, u.UsedQuota)
					require.Equal(t, count, u.RequestCount)
					require.EqualValues(t, total, c.UsedQuota)
				}
				if after {
					check(175, 2)
				} else {
					check(0, 0)
				}
				UpdateUserUsedQuota(user.Id, -25)
				UpdateChannelUsedQuota(channel.Id, -25)
				require.NoError(t, FlushBatchUpdate(ctx))
				require.NoError(t, FlushBatchUpdate(ctx))
				check(75*(i+1), i+1)
				require.Equal(t, -70, pendingBatchUpdateDelta(BatchUpdateTypeUserQuota, user.Id))
				require.Equal(t, -80, pendingBatchUpdateDelta(BatchUpdateTypeTokenQuota, 1))
			}
			// A bad channel row must not prevent healthy users from draining.
			blocked := errors.New("channel write blocked")
			require.NoError(t, db.Callback().Update().Before("gorm:update").Register("test:block_channel", func(tx *gorm.DB) {
				if tx.Statement.Table == "channels" {
					tx.AddError(blocked)
				}
			}))
			UpdateChannelUsedQuota(channel.Id, 10)
			UpdateUserUsedQuotaAndRequestCount(user.Id, 10)
			err = batchUpdate()
			require.NoError(t, db.Callback().Update().Remove("test:block_channel"))
			require.ErrorIs(t, err, blocked)
			require.NoError(t, db.First(&user, user.Id).Error)
			require.Equal(t, 160, user.UsedQuota)
			require.Equal(t, 3, user.RequestCount)
			require.Equal(t, 10, pendingBatchUpdateDelta(BatchUpdateTypeChannelUsedQuota, channel.Id))
			UpdateChannelUsedQuota(channel.Id, 5)
			require.NoError(t, FlushBatchUpdate(ctx))
			require.NoError(t, db.First(&channel, channel.Id).Error)
			require.EqualValues(t, 165, channel.UsedQuota)
			require.NoError(t, db.First(&user, user.Id).Error)
			require.Equal(t, 160, user.UsedQuota)
			require.Equal(t, 3, user.RequestCount)

		})
	}
}
