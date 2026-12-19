package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/stretchr/testify/require"
)

func TestOrganizationTaskAuthority(t *testing.T) {
	dir, err := os.OpenRoot(t.TempDir())
	require.NoError(t, err)
	defer dir.Close()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	a := authority{dir, "lab", strings.Repeat("a", 40), key}
	srv := httptest.NewServer(&a)
	defer srv.Close()
	runtime := func(token, namespace string) *service.OrganizationTaskPolicy {
		cfg, err := common.Marshal(configForTest(srv.URL, namespace, hex.EncodeToString(pub)))
		require.NoError(t, err)
		r, err := service.NewOrganizationTaskRuntime("submit", string(cfg), token)
		require.NoError(t, err)
		return r.SubmissionPolicy()
	}
	p := runtime(a.token, a.namespace)
	ctx := t.Context()
	in := service.OrganizationWalletSyncDispatch{ChargeID: 1, BindingHash: strings.Repeat("a", 64), MaxUnits: 1, Text: "卡瑟", Model: "text-report/v1"}
	for _, bad := range []*service.OrganizationTaskPolicy{runtime("b"+a.token, "lab"), runtime(a.token, "other")} {
		_, err = bad.Submit(ctx, in)
		require.Error(t, err)
	}
	_, err = p.Lookup(ctx, 1)
	require.Error(t, err)
	accepted, err := p.Submit(ctx, in)
	require.NoError(t, err)
	dup, err := p.Submit(ctx, in)
	require.NoError(t, err)
	require.Equal(t, accepted, dup)
	result, err := p.Poll(ctx, service.OrganizationTaskQuery{ChargeID: 1, UpstreamID: accepted.UpstreamID})
	require.NoError(t, err)
	require.Equal(t, "characters=2 bytes=6", string(result.Artifact))
	require.EqualValues(t, 1, *result.Units)
	bad := in
	bad.Text = strings.Repeat("x", 257)
	_, err = p.Submit(ctx, bad)
	require.Error(t, err)
	found, err := p.Lookup(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, accepted.UpstreamID, found.UpstreamID)
	bad.ChargeID = 2
	_, err = p.Submit(ctx, bad)
	require.Error(t, err)
	old, err := p.Lookup(ctx, 2)
	require.NoError(t, err)
	require.NotNil(t, old.Rejection)
	msg, err := old.Rejection.SigningMessage("lab")
	require.NoError(t, err)
	sig, err := hex.DecodeString(old.Rejection.Signature)
	require.NoError(t, err)
	require.True(t, ed25519.Verify(pub, msg, sig))
	next, rotated, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	require.False(t, ed25519.Verify(next, msg, sig))
	restarted := authority{dir, "lab", a.token, rotated}
	require.Equal(t, old.Rejection, restarted.handle("/lookup", []byte(`{"ChargeID":2}`)))
	in.ChargeID = 2
	_, err = p.Submit(ctx, in)
	require.Error(t, err)
	in.ChargeID = 3
	bad.ChargeID = 3
	var wg sync.WaitGroup
	var admitErr, rejectErr error
	wg.Go(func() { _, admitErr = p.Submit(ctx, in) })
	wg.Go(func() { _, rejectErr = p.Submit(ctx, bad) })
	wg.Wait()
	require.Error(t, rejectErr)
	winner, err := p.Lookup(ctx, 3)
	require.NoError(t, err)
	require.Equal(t, admitErr == nil, winner.Matches == 1)
	require.Equal(t, admitErr != nil, winner.Rejection != nil)
	require.NoError(t, dir.WriteFile("3.json", []byte("partial"), 0600))
	_, err = p.Submit(ctx, in)
	require.Error(t, err)
	_, err = p.Lookup(ctx, 3)
	require.Error(t, err)
}

func configForTest(endpoint, namespace, key string) map[string]any {
	return map[string]any{"organization_id": 1, "actor_user_id": 1, "endpoint": endpoint, "namespace": namespace, "model": "text-report/v1", "max_units": 1, "quota_per_unit": 10, "timeout_seconds": 3, "receipt_lookup": true, "rejection_public_key": key}
}
