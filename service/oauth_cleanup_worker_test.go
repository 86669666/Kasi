package service

import (
	"context"
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

func TestOAuthCleanupWorker(t *testing.T) {
	valid := &OAuthProviderBridge{resource: &OAuthUserInfoResource{}, revoke: "https://issuer.example/oauth2/revoke"}
	for _, s := range []string{"", "false", "0"} {
		enabled, err := cleanupWorkerEnabled(s, true, nil, false)
		require.NoError(t, err)
		require.False(t, enabled)
	}
	for _, tc := range []struct {
		value  string
		master bool
		bridge *OAuthProviderBridge
		ready  bool
	}{
		{"bad", false, valid, true}, {"true", true, valid, true}, {"true", false, nil, true}, {"true", false, &OAuthProviderBridge{}, true}, {"true", false, valid, false},
	} {
		enabled, err := cleanupWorkerEnabled(tc.value, tc.master, tc.bridge, tc.ready)
		require.ErrorIs(t, err, errCleanupWorker)
		require.False(t, enabled)
	}
	enabled, err := cleanupWorkerEnabled("true", false, valid, true)
	require.NoError(t, err)
	require.True(t, enabled)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	runCleanupLoop(ctx, time.Millisecond, func() { calls++; time.Sleep(4 * time.Millisecond); cancel() })
	require.Equal(t, 1, calls)
}
