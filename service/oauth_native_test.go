package service

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestNativePersonalPolicy(t *testing.T) {
	m := managedPolicy{Version: nativeRelayVersion, Native: true, GroupModels: true, Shared: true}
	require.True(t, m.validRoute(""))
	require.False(t, m.validRoute("5"))
	m.Limits = &ManagedLimits{Max: 8192}
	require.False(t, m.validVersion())
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/images/generations", nil)
	require.Error(t, BindPersonalAttempt(c, &relaycommon.RelayInfo{IsPersonalOAuth: true}, 5))
}
func TestNativePersonalWallet(t *testing.T) {
	requireWalletChargeStore(t)
	truncate(t)
	const userID = 753
	seedUser(t, userID, 100)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/images/generations", nil)
	info := &relaycommon.RelayInfo{UserId: userID, IsPersonalOAuth: true, ForcePreConsume: true}
	balance := func() int { q, err := model.GetUserQuota(userID, false); require.NoError(t, err); return q }
	require.Equal(t, 100, balance())
	s, e := NewBillingSession(c, info, 30)
	require.Nil(t, e)
	require.NoError(t, s.Reserve(60))
	require.NoError(t, s.Reserve(60))
	require.Equal(t, 40, balance())
	require.Zero(t, s.tokenConsumed)
	require.True(t, s.NeedsRefund())
	s.Refund(c)
	s.Refund(c)
	require.Eventually(t, func() bool { q, err := model.GetUserQuota(userID, false); return err == nil && q == 100 }, 3*time.Second, 10*time.Millisecond)
	s, e = NewBillingSession(c, info, 50)
	require.Nil(t, e)
	require.NoError(t, s.Settle(20))
	require.NoError(t, s.Settle(20))
	require.False(t, s.NeedsRefund())
	require.Equal(t, 80, balance())
}

func TestNativePersonalSubscription(t *testing.T) {
	for _, kind := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(kind), func(t *testing.T) {
			driver := oauthTextCASWireDialect(t, kind)
			require.NotNil(t, driver)
			db, err := gorm.Open(driver, &gorm.Config{})
			require.NoError(t, err)
			pool, err := db.DB()
			require.NoError(t, err)
			pool.SetMaxOpenConns(1)
			old, oldKind := model.DB, common.MainDatabaseType()
			model.DB = db
			common.SetMainDatabaseType(kind)
			t.Cleanup(func() {
				model.DB = old
				common.SetMainDatabaseType(oldKind)
				_ = model.PurgeSubscriptionPlanCache()
				require.NoError(t, pool.Close())
			})
			version := "SELECT version()"
			if kind == common.DatabaseTypeSQLite {
				version = "SELECT sqlite_version()"
			}
			var v string
			require.NoError(t, db.Raw(version).Scan(&v).Error)
			t.Log(v)
			requireWalletChargeStore(t)
			require.NoError(t, db.AutoMigrate(&model.User{}, &model.SubscriptionPlan{}, &model.UserSubscription{}, &model.SubscriptionPreConsumeRecord{}))
			plan := model.SubscriptionPlan{Title: "test subscription"}
			require.NoError(t, db.Create(&plan).Error)
			for _, u := range []model.User{{Id: 3611, Username: "sub-a", AffCode: "suba", Quota: 100, Group: "low"}, {Id: 3612, Username: "sub-b", AffCode: "subb", Quota: 100, Group: "high"}} {
				require.NoError(t, db.Create(&u).Error)
				require.NoError(t, db.Create(&model.UserSubscription{UserId: u.Id, PlanId: plan.Id, Status: "active", EndTime: time.Now().Unix() + 3600, AmountTotal: 100, AllowWalletOverflow: true}).Error)
			}
			const a, b = 3611, 3612
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest("POST", "/oauth/v1/chat/completions", nil)
			info := func(uid int, key, pref string) *relaycommon.RelayInfo {
				r := &relaycommon.RelayInfo{UserId: uid, RequestId: key, UsingGroup: map[int]string{a: "low", b: "high"}[uid], IsPersonalOAuth: true, ForcePreConsume: true}
				r.UserSetting.BillingPreference = pref
				return r
			}
			start := func(r *relaycommon.RelayInfo, n int, source string) *BillingSession {
				t.Helper()
				s, e := NewBillingSession(c, r, n)
				require.Nil(t, e)
				require.Zero(t, s.tokenConsumed)
				require.Equal(t, source, r.BillingSource)
				return s
			}
			check := func(uid, wallet int, used int64) {
				t.Helper()
				require.Eventually(t, func() bool {
					var sub model.UserSubscription
					q, e := model.GetUserQuota(uid, false)
					return e == nil && q == wallet && db.Where("user_id = ?", uid).First(&sub).Error == nil && sub.AmountUsed == used
				}, 3*time.Second, 10*time.Millisecond)
			}
			r := info(a, "subscription-a", "subscription_first")
			s := start(r, 80, BillingSourceSubscription)
			check(a, 100, 80)
			for _, uid := range []int{a, b} {
				_, e := NewBillingSession(c, info(uid, r.RequestId, "subscription_first"), 80)
				require.NotNil(t, e)
			}
			require.NoError(t, s.Settle(60))
			require.Error(t, s.funding.Refund())
			s.Refund(c)
			check(a, 100, 60)
			other := model.NewLogOther()
			appendBillingInfo(r, other)
			require.Equal(t, "subscription", other.Snapshot()["billing_source"])
			require.EqualValues(t, 60, other.Snapshot()["subscription_consumed"])
			require.Equal(t, "low", r.UsingGroup)
			require.NoError(t, start(info(a, "exhaust", "subscription_only"), 40, BillingSourceSubscription).Settle(40))
			r = info(a, "overflow", "subscription_first")
			require.NoError(t, start(r, 30, BillingSourceWallet).Settle(10))
			check(a, 90, 100)
			other = model.NewLogOther()
			appendBillingInfo(r, other)
			require.Equal(t, "wallet", other.Snapshot()["billing_source"])
			require.NoError(t, db.Model(&model.UserSubscription{}).Where("user_id = ?", a).Update("allow_wallet_overflow", false).Error)
			for _, pref := range []string{"subscription_first", "subscription_only"} {
				_, e := NewBillingSession(c, info(a, "deny", pref), 10)
				require.NotNil(t, e)
			}
			check(b, 100, 0)
			r = info(b, "failure-b", "subscription_only")
			s = start(r, 30, BillingSourceSubscription)
			require.NoError(t, s.Reserve(70))
			check(b, 100, 70)
			reservation := s.funding.(*SubscriptionFunding).reservation
			s.Refund(c)
			s.Refund(c)
			require.Error(t, s.Settle(70))
			require.Error(t, s.Settle(0))
			check(b, 100, 0)
			require.NoError(t, start(info(b, "b-new", "subscription_first"), 20, BillingSourceSubscription).Settle(25))
			require.NoError(t, reservation.Refund())
			for _, pref := range []string{"wallet_first", "wallet_only"} {
				s = start(info(b, pref, pref), 30, BillingSourceWallet)
				check(b, 70, 25)
				s.Refund(c)
				check(b, 100, 25)
			}
			// Whichever terminal operation takes the lock first owns the reservation.
			s = start(info(b, "race-b", "subscription_only"), 30, BillingSourceSubscription)
			done := make(chan error, 1)
			go func() { done <- s.Settle(10) }()
			s.Refund(c)
			if err := <-done; err != nil {
				check(b, 100, 25)
			} else {
				check(b, 100, 35)
			}
			late := start(info(b, "late-refund", "subscription_only"), 20, BillingSourceSubscription)
			partial := start(info(b, "late-settle", "subscription_only"), 20, BillingSourceSubscription)
			_, err = model.AdminResetUserSubscriptionsByPlan(b, plan.Id, false)
			require.NoError(t, err)
			require.NoError(t, start(info(b, "new-cycle", "subscription_only"), 40, BillingSourceSubscription).Settle(40))
			require.Error(t, late.Reserve(30))
			require.NoError(t, late.funding.Refund())
			require.NoError(t, partial.Settle(5))
			check(b, 100, 40)
			check(a, 90, 100)
			// Read the same account summaries the first-party balance endpoint uses.
			require.Equal(t, &OAuthSubscriptionBalance{SubscriptionActive: true}, personalSubscriptionBalance(a))
			require.Equal(t, &OAuthSubscriptionBalance{SubscriptionActive: true, SubscriptionRemaining: 60, AllowWalletOverflow: true}, personalSubscriptionBalance(b))
			for _, extra := range []model.UserSubscription{
				{UserId: b, AmountTotal: 50, AmountUsed: 10, Status: "active", EndTime: time.Now().Unix() + 3600, AllowWalletOverflow: true},
				{UserId: b, AmountTotal: 500, Status: "active", EndTime: 1},
				{UserId: b, AmountTotal: 0, Status: "active", EndTime: time.Now().Unix() + 3600},
			} {
				require.NoError(t, db.Create(&extra).Error)
			}
			require.Equal(t, &OAuthSubscriptionBalance{SubscriptionActive: true, SubscriptionRemaining: 100, SubscriptionUnlimited: true}, personalSubscriptionBalance(b))
			require.Equal(t, &OAuthSubscriptionBalance{AllowWalletOverflow: true}, personalSubscriptionBalance(3613))
			require.NoError(t, db.Create(&model.UserSubscription{UserId: b, AmountTotal: common.MaxWalletQuota, Status: "active", EndTime: time.Now().Unix() + 3600}).Error)
			require.Nil(t, personalSubscriptionBalance(b))
			walletOnly, err := common.Marshal(OAuthBalance{Quota: 123})
			require.NoError(t, err)
			require.NotContains(t, string(walletOnly), "subscription_")
			require.NotContains(t, string(walletOnly), "billing_preference")
		})
	}
}
