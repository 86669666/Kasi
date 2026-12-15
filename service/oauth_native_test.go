package service

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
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
