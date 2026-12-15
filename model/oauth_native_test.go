package model

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"testing"
	"time"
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

func TestSharedWalletRouting(t *testing.T) {
	t.Setenv("OAUTH_EXCLUSIVE_CHANNEL_ID", "")
	for _, dialect := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(dialect), func(t *testing.T) {
			db, err := gorm.Open(oauthTextAuthorityDialect(t, dialect), &gorm.Config{})
			require.NoError(t, err)
			pool, err := db.DB()
			require.NoError(t, err)
			defer pool.Close()
			old, logdb, kind, cache, cleanup := DB, LOG_DB, common.MainDatabaseType(), common.MemoryCacheEnabled, oauthCleanupDB.Load()
			defer func() {
				DB, LOG_DB = old, logdb
				common.SetMainDatabaseType(kind)
				RefreshDatabaseColumns()
				common.MemoryCacheEnabled = cache
				oauthCleanupDB.Store(cleanup)
			}()
			DB, LOG_DB = db, db
			common.MemoryCacheEnabled = false
			common.SetMainDatabaseType(dialect)
			RefreshDatabaseColumns()
			require.NoError(t, db.AutoMigrate(&Channel{}, &Ability{}, &User{}, &UserSession{}, &OAuthGrant{}, &SessionRevocationEvent{}, &OAuthOperation{}, &OAuthCleanupJob{}, &OAuthDerivedTextCharge{}, &Task{}, &PersonalInferenceCharge{}, &Log{}, &QuotaData{}))
			oauthCleanupDB.Store(db)
			name := "gpt-6-luna"
			for _, id := range []int{55, 56, 57} {
				priority := int64(60 - id)
				if id == 55 {
					priority = 1
				}
				ch := Channel{Id: id, Name: "shared", Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled, Key: "sk-fixture", Group: "default", Models: name, Priority: &priority}
				if id == 56 {
					ch.OtherSettings = `{"upstream_model_update_last_check_time":1797323071}`
					mapping := `{"gpt-6-luna":"upstream-model"}`
					ch.ModelMapping = &mapping
				}
				if id == 55 {
					url := "https://example.invalid"
					ch.BaseURL = &url
				}
				require.NoError(t, db.Create(&ch).Error)
				require.NoError(t, db.Create(&Ability{ChannelId: id, Group: "default", Model: name, Enabled: true, Priority: &priority}).Error)
			}
			// A second group can share a channel without inheriting other abilities.
			vip := "gpt-6.1-terra"
			require.NoError(t, db.Model(&Channel{}).Where("id = ?", 56).Updates(map[string]any{"group": "default,vip", "models": name + "," + vip}).Error)
			require.NoError(t, db.Create(&Ability{ChannelId: 56, Group: "vip", Model: vip, Enabled: true}).Error)
			for group, want := range map[string][]string{"default": {name}, "vip": {vip}, "VIP": nil, "guest": nil} {
				got, err := WalletGroupModels(db, group)
				require.NoError(t, err)
				require.Equal(t, want, got)
			}
			none, err := GetChannel("default", vip, 0, nil)
			require.NoError(t, err)
			require.Nil(t, none)
			require.NoError(t, db.Where(&Ability{ChannelId: 56, Group: "vip", Model: vip}).Delete(&Ability{}).Error)
			remaining, err := WalletGroupModels(db, "vip")
			require.NoError(t, err)
			require.Empty(t, remaining)
			none, err = GetChannel("vip", vip, 0, nil)
			require.NoError(t, err)
			require.Nil(t, none)
			pick := func(retry int) *Channel {
				ch, err := GetChannel("default", name, retry, nil)
				require.NoError(t, err)
				require.NotNil(t, ch)
				return ch
			}
			a, b := pick(0), pick(1)
			first, k, next, k2 := a.Id, a.Key, b.Id, b.Key
			require.Equal(t, 56, first)
			require.Equal(t, 57, next)
			require.Equal(t, 55, pick(2).Id)
			u := User{Username: "payer339", Group: "default", Quota: 3000, Role: common.RoleCommonUser, Status: common.UserStatusEnabled, AuthVersion: 1}
			require.NoError(t, db.Create(&u).Error)
			until := time.Now().Unix() + 600
			sess := UserSession{SID: "session339", UserID: u.Id, Version: 1, UserAuthVersion: 1, Status: UserSessionStatusActive, ExpiresAt: until}
			require.NoError(t, db.Create(&sess).Error)
			claims := OAuthGrantAuthorization{Issuer: "fixture", GrantID: "grant339", UserID: u.Id, ClientID: "client", AuthVersion: 1, Subject: "sub", Scopes: []string{"inference:write"}, GrantExpiresAt: until, TokenExpiresAt: until}
			g := OAuthGrant{GrantRef: OAuthGrantRef(claims.Issuer, claims.GrantID), GrantID: claims.GrantID, Issuer: claims.Issuer, UserID: u.Id, ClientID: claims.ClientID, Subject: claims.Subject, OriginSID: sess.SID, SessionVersion: 1, UserAuthVersion: 1, Scopes: `["inference:write"]`, PolicyHash: PersonalInferenceRef("policy339"), Revision: 1, State: "active", ExpiresAt: until}
			require.NoError(t, db.Create(&g).Error)
			ctx := t.Context()
			// An administrator uses a personal grant and the same wallet as a member.
			require.NoError(t, db.Model(&u).Update("role", common.RoleRootUser).Error)
			r := PersonalInferenceCharge{Ref: PersonalInferenceRef("root348"), UserID: u.Id, UserGroup: u.Group, ModelName: name, ChannelID: first, GrantRef: g.GrantRef, GrantRevision: 1, Amount: 1290, Version: 1, Metering: `{"Version":"text-tokens-v3","Model":"gpt-6-luna","InputLimit":2048,"OutputLimit":4096,"Reserve":1290}`}
			_, err = r.ReserveManaged(ctx, claims, g.PolicyHash, u.Username, 4516, k, true, false)
			require.ErrorIs(t, err, ErrOAuthGrantInvalid)
			ok, err := r.ReserveManaged(ctx, claims, g.PolicyHash, u.Username, 4516, k, true, true)
			require.NoError(t, err)
			require.True(t, ok)
			require.NoError(t, db.Model(&u).Update("role", common.RoleGuestUser).Error)
			require.ErrorIs(t, r.BindWalletAttempt(ctx, claims, g.PolicyHash, u.Username, next, k2, true), ErrOAuthGrantInvalid)
			require.NoError(t, db.Model(&u).Update("role", common.RoleRootUser).Error)
			require.NoError(t, r.BindWalletAttempt(ctx, claims, g.PolicyHash, u.Username, next, k2, true))
			r.ChannelID = next
			r.Version++
			require.NoError(t, r.RequestRefund(ctx))
			changed, err := r.Refund(ctx)
			require.NoError(t, err)
			require.True(t, changed)
			require.NoError(t, db.Model(&u).Update("role", common.RoleCommonUser).Error)
			for _, outcome := range []string{"settle", "refund"} {
				r := PersonalInferenceCharge{Ref: PersonalInferenceRef(outcome + "339"), UserID: u.Id, UserGroup: u.Group, ModelName: name, ChannelID: first, GrantRef: g.GrantRef, GrantRevision: 1, Amount: 1290, Version: 1, Metering: `{"Version":"text-tokens-v3","Model":"gpt-6-luna","InputLimit":2048,"OutputLimit":4096,"Reserve":1290}`}
				ok, err := r.ReserveManaged(ctx, claims, g.PolicyHash, u.Username, 4516, k, true, false)
				require.NoError(t, err)
				require.True(t, ok)
				require.Error(t, r.BindWalletAttempt(ctx, claims, g.PolicyHash, u.Username, next, k2+"changed", false))
				require.NoError(t, r.BindWalletAttempt(ctx, claims, g.PolicyHash, u.Username, next, k2, false))
				old := r
				r.ChannelID = next
				r.Version++
				require.Error(t, old.BindWalletAttempt(ctx, claims, g.PolicyHash, u.Username, next, k2, false))
				require.Error(t, old.RequestRefund(ctx))
				facts := ManagedUsage{Username: u.Username, Input: 1000, Output: 4096, Quota: 1074, Other: "{}"}
				require.Error(t, old.SettleManaged(ctx, facts))
				if outcome == "settle" {
					require.NoError(t, r.SettleManaged(ctx, facts))
					require.NoError(t, r.SettleManaged(ctx, facts))
				} else {
					require.NoError(t, db.Model(&g).Update("state", "revoked").Error)
					require.Error(t, r.BindWalletAttempt(ctx, claims, g.PolicyHash, u.Username, next, k2, false))
					require.NoError(t, r.RequestRefund(ctx))
					changed, err := r.Refund(ctx)
					require.NoError(t, err)
					require.True(t, changed)
					changed, err = r.Refund(ctx)
					require.NoError(t, err)
					require.False(t, changed)
				}
			}
			var got User
			require.NoError(t, db.First(&got, u.Id).Error)
			require.Equal(t, 1926, got.Quota)
			require.Equal(t, 1074, got.UsedQuota)
			var logs []Log
			require.NoError(t, db.Where("user_id = ?", u.Id).Find(&logs).Error)
			require.Len(t, logs, 1)
			require.Equal(t, next, logs[0].ChannelId)
			testSharedKeyAccounting(t, db, u, first, next)
			for _, table := range []any{&Log{}, &QuotaData{}, &PersonalInferenceCharge{}, &OAuthGrant{}, &UserSession{}} {
				require.NoError(t, db.Unscoped().Where("user_id = ?", u.Id).Delete(table).Error)
			}
			require.NoError(t, db.Unscoped().Delete(&u).Error)
			require.NoError(t, db.Where("channel_id IN ?", []int{55, 56, 57}).Delete(&Ability{}).Error)
			require.NoError(t, db.Delete(&Channel{}, []int{55, 56, 57}).Error)

		})
	}
}

// Exercise the same SQL as admission, separately from the provenance
// installer. An unsealed store must never authorize the public entrypoint.
func testSharedKeyAccounting(t *testing.T, db *gorm.DB, u User, first, next int) {
	ctx := t.Context()
	require.NoError(t, db.AutoMigrate(&Token{}))
	key := Token{UserId: u.Id, Name: "manual", Key: "fixture339", Status: common.TokenStatusEnabled, RemainQuota: 1290, ExpiredTime: -1}
	require.NoError(t, db.Create(&key).Error)
	defer db.Unscoped().Delete(&key)
	receipt := func(id string) PersonalInferenceCharge {
		f := ManualFunding{Version: 1, TokenID: key.Id, KeyRef: OAuthDerivedTokenKeyRef(key.Key), Unlimited: key.UnlimitedQuota}
		raw, err := common.Marshal(map[string]any{"Manual": f, "Group": u.Group, "Model": "gpt-6-luna", "Version": FlexibleMeterVersion, "InputLimit": 2048, "OutputLimit": 4096, "Reserve": 1290})
		require.NoError(t, err)
		return PersonalInferenceCharge{Ref: PersonalInferenceRef(id), UserID: u.Id, UserGroup: u.Group, ModelName: "gpt-6-luna", ChannelID: first, Amount: 1290, Version: 1, Metering: string(raw)}
	}
	reserve := func(r PersonalInferenceCharge) error {
		return db.Transaction(func(tx *gorm.DB) error {
			if err := LockOAuthUser(tx, u.Id); err != nil {
				return err
			}
			var payer User
			if err := tx.First(&payer, u.Id).Error; err != nil {
				return err
			}
			return r.reserveKeyLocked(tx, &payer, &key)
		})
	}
	balances := func(wallet, remain, used int) {
		t.Helper()
		var current User
		var token Token
		require.NoError(t, db.First(&current, u.Id).Error)
		require.NoError(t, db.Unscoped().First(&token, key.Id).Error)
		require.Equal(t, []int{wallet, remain, used}, []int{current.Quota, token.RemainQuota, token.UsedQuota})
	}
	r := receipt("manual339")
	_, untrusted := r.AdmitManual(ctx, u.Username, key.Key, "127.0.0.1", first, "sk-fixture", true)
	require.Error(t, untrusted)
	require.NoError(t, db.Model(&key).Update("remain_quota", 1289).Error)
	require.Error(t, reserve(r))
	balances(1926, 1289, 0)
	require.NoError(t, db.Model(&key).Update("remain_quota", 1290).Error)
	require.NoError(t, reserve(r))
	balances(636, 0, 1290)
	require.Error(t, guardKeyBalance(db, &key))
	require.Error(t, reserve(receipt("insufficient339")))
	require.NoError(t, db.Transaction(func(tx *gorm.DB) error { return r.bindLocked(tx, next, "sk-fixture", keyMetered) }))
	old := r
	r.ChannelID = next
	r.Version++
	require.Error(t, old.RequestRefund(ctx))
	require.NoError(t, r.RequestRefund(ctx))
	balances(636, 0, 1290)
	require.NoError(t, db.Model(&key).Update("status", common.TokenStatusDisabled).Error)
	scan := PersonalRecoveryScan{}
	result, err := scan.Run(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, result.Refunded)
	balances(1926, 1290, 0)
	var current Token
	require.NoError(t, db.First(&current, key.Id).Error)
	require.Equal(t, common.TokenStatusDisabled, current.Status)
	require.NoError(t, guardKeyBalance(db, &key))
	require.Error(t, reserve(old))
	balances(1926, 1290, 0)
	require.NoError(t, db.Model(&key).Updates(map[string]any{"status": common.TokenStatusEnabled, "unlimited_quota": true, "remain_quota": 0}).Error)
	key.UnlimitedQuota = true
	r = receipt("unlimited339")
	require.NoError(t, reserve(r))
	balances(636, -1290, 1290)
	usage := ManagedUsage{Username: u.Username, Input: 1024, Output: 1024, Quota: 212, Other: "{}"}
	failLog := func(tx *gorm.DB) {
		if tx.Statement.Schema != nil && tx.Statement.Schema.Name == "Log" {
			tx.AddError(ErrPersonalChargeConflict)
		}
	}
	require.NoError(t, db.Callback().Create().Before("gorm:create").Register("shared339:fail-log", failLog))
	require.Error(t, r.SettleManaged(ctx, usage))
	require.NoError(t, db.Callback().Create().Remove("shared339:fail-log"))
	balances(636, -1290, 1290)
	require.NoError(t, db.Delete(&key).Error)
	require.NoError(t, r.SettleManaged(ctx, usage))
	require.NoError(t, r.SettleManaged(ctx, usage))
	usage.Quota++
	require.Error(t, r.SettleManaged(ctx, usage))
	balances(1714, -212, 212)
	var records []Log
	require.NoError(t, db.Where("request_id = ?", r.Ref).Find(&records).Error)
	require.Len(t, records, 1)
	require.Equal(t, key.Id, records[0].TokenId)
	require.Equal(t, key.Name, records[0].TokenName)
	require.False(t, records[0].IsStream)
	var data QuotaData
	require.NoError(t, db.Where("token_id = ?", key.Id).Take(&data).Error)
	require.Equal(t, 212, data.Quota)
}
