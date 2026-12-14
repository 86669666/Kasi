package model

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"testing"
)

func TestNativeWalletBoundary(t *testing.T) {
	t.Setenv("OAUTH_EXCLUSIVE_CHANNEL_ID", "5")
	for _, dialect := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(dialect), func(t *testing.T) {
			db, err := gorm.Open(oauthTextAuthorityDialect(t, dialect), &gorm.Config{})
			require.NoError(t, err)
			pool, err := db.DB()
			require.NoError(t, err)
			defer pool.Close()
			old, kind, cache := DB, common.MainDatabaseType(), common.MemoryCacheEnabled
			oldChannels, oldGroups, oldCustom := channelsIDM, group2model2channels, channel2advancedCustomConfig
			defer func() {
				DB = old
				common.MemoryCacheEnabled = cache
				common.SetMainDatabaseType(kind)
				RefreshDatabaseColumns()
				channelsIDM, group2model2channels, channel2advancedCustomConfig = oldChannels, oldGroups, oldCustom
			}()
			DB = db
			common.SetMainDatabaseType(dialect)
			RefreshDatabaseColumns()
			require.NoError(t, db.AutoMigrate(&Channel{}, &Ability{}, &SystemTask{}))
			name := "gpt-6-luna"
			ch := Channel{Id: 5, Name: "fixture", Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled, Key: "sk-synthetic", Group: "default,vip", Models: name}
			require.NoError(t, db.Create(&ch).Error)
			defer db.Delete(&ch)
			ability := Ability{ChannelId: 5, Group: "default", Model: name, Enabled: true}
			require.NoError(t, db.Create(&ability).Error)
			defer db.Delete(&ability)
			require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
				key, err := WalletChannelKey(tx, 5, "default", name, true)
				require.NoError(t, err)
				require.True(t, key == ch.Key)
				return nil
			}))
			_, err = WalletChannelKey(db, 5, "vip", name, false)
			require.Error(t, err)
			_, _, keyErr := ch.GetNextEnabledKey()
			require.NotNil(t, keyErr)
			for _, cacheOn := range []bool{false, true} {
				common.MemoryCacheEnabled = cacheOn
				if cacheOn {
					InitChannelCache()
				}
				names, err := GetEnabledPricingModels()
				require.NoError(t, err)
				require.Contains(t, names, name)
				require.NotContains(t, GetEnabledModels(), name)
				require.True(t, UpdateChannelStatus(5, "", common.ChannelStatusManuallyDisabled, "manual operation"))
				names, err = GetEnabledPricingModels()
				require.NoError(t, err)
				require.NotContains(t, names, name)
				_, err = WalletChannelKey(db, 5, "default", name, false)
				require.Error(t, err)
				require.True(t, UpdateChannelStatus(5, "", common.ChannelStatusEnabled, "manual operation"))
				_, err = WalletChannelKey(db, 5, "default", name, false)
				require.NoError(t, err)
				_, err = CacheGetChannel(5)
				require.Error(t, err)
				for retry := range 2 {
					selected, err := GetRandomSatisfiedChannel("default", name, retry, nil)
					require.NoError(t, err)
					require.Nil(t, selected)
				}
			}
			require.NoError(t, db.Model(&ability).Update("enabled", false).Error)
			_, err = WalletChannelKey(db, 5, "default", name, false)
			require.Error(t, err)
			require.NoError(t, db.Model(&ability).Update("enabled", true).Error)
			require.NoError(t, db.Model(&ch).Update("status", common.ChannelStatusManuallyDisabled).Error)
			_, err = WalletChannelKey(db, 5, "default", name, false)
			require.Error(t, err)
			require.True(t, ch.WalletConfiguration())
			for _, bad := range []string{"https://example.invalid", "https://api.openai.com/", "http://api.openai.com"} {
				ch.BaseURL = &bad
				require.False(t, ch.WalletConfiguration())
			}
			ch.BaseURL = nil
			proxy := `{"proxy":"http://example.invalid"}`
			ch.Setting = &proxy
			require.False(t, ch.WalletConfiguration())
			ch.Setting = nil
			ch.Key += "\nsecond"
			require.False(t, ch.WalletConfiguration())
		})
	}
}
