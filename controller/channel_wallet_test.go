package controller

import (
	"context"
	"testing"

	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/require"
)

func TestNativeWalletBackground(t *testing.T) {
	t.Setenv("OAUTH_EXCLUSIVE_CHANNEL_ID", "5")
	ch := &model.Channel{Id: 5}
	clearChannelInfo(ch)
	require.True(t, ch.CatalogTestOnly)
	other := &model.Channel{Id: 6, CatalogTestOnly: true}
	clearChannelInfo(other)
	require.False(t, other.CatalogTestOnly)
	require.Error(t, testChannel(context.Background(), ch, 3, "", "", false).localErr)
	require.Zero(t, testChannelForHealthCheck(context.Background(), ch, 3, true, 1))
	_, err := updateChannelBalance(ch)
	require.Error(t, err)
	_, err = fetchChannelUpstreamModelIDs(ch)
	require.Error(t, err)
	_, _, _, _, changed, err := applyChannelUpstreamModelUpdates(ch, []string{"new"}, nil, nil)
	require.Error(t, err)
	require.False(t, changed)
}
