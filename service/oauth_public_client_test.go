package service

import (
	"testing"

	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/require"
)

func TestOAuthPersonalRegistration(t *testing.T) {
	for _, invalid := range [][]string{{"profile", "openid", OAuthModelsRead, OAuthInferenceWrite, OAuthOrganizationInference}, {"profile", OAuthModelsRead}, {"profile", "openid", OAuthInferenceWrite, "tokens:write"}} {
		_, _, _, _, err := NormalizePublicOAuthClient("personal-test", "Personal", []string{"boxnai://oauth/callback"}, invalid)
		require.ErrorIs(t, err, ErrOAuthPublicClientScope)
	}
	id, name, redirects, scopes, err := NormalizePublicOAuthClient("personal-test", "Personal", []string{"boxnai://oauth/callback"}, []string{"profile", "openid", OAuthInferenceWrite})
	require.NoError(t, err)
	client := &model.OAuthPublicClient{ClientID: id, Name: name, Enabled: true, RedirectURIs: redirects, Scopes: scopes}
	// Without a configured provider, reject before touching either store.
	synced, err := CommitOAuthPublicClient(t.Context(), client, "create")
	require.ErrorIs(t, err, ErrOAuthPublicClientScope)
	require.False(t, synced)
	require.Zero(t, client.ID)
}
