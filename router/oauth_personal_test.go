package router

import (
	"bufio"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func (c *oauthHydraClient) inferenceProof(preview service.OAuthProviderPreview, scopes []string) string {
	t := c.t
	t.Helper()
	require.Len(t, preview.InferenceConsentRef, 64)
	require.Positive(t, preview.InferenceMaxQuota)
	actor, err := service.ParseAccessToken(c.fixture.bearer["owner"])
	require.NoError(t, err)
	body, err := common.Marshal(service.OAuthInferenceConsent{ClientID: c.clientID, ConsentRef: preview.InferenceConsentRef, Scopes: scopes})
	require.NoError(t, err)
	proof, err := service.VerifySecurityInput(actor, service.VerificationInput{Scope: service.VerificationScopeOAuthInference, Method: service.VerificationMethodPassword, Context: body, Password: c.inferencePassword})
	require.NoError(t, err)
	c.secrets = append(c.secrets, proof.ProofToken)
	return proof.ProofToken
}

// Run under TestOAuthPublicHydraHTTP with a dedicated S256 public client,
// no tokens:write, and an isolated flat-fee upstream. Only the model is fake.
func (c *oauthHydraClient) personalOAuth() {
	t, f := c.t, c.fixture
	t.Cleanup(model.RefreshDatabaseColumns)
	oauthPublicUsageDatabase(t, f)
	model.RefreshDatabaseColumns()
	db := f.db
	require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.Ability{}, &model.TwoFA{}, &model.PasskeyCredential{}, &model.OAuthDerivedTextCharge{}, &model.PersonalInferenceCharge{}, &model.Task{}, &model.Token{}))
	count, batch, export, logging := constant.CountToken, common.BatchUpdateEnabled, common.DataExportEnabled, common.LogConsumeEnabled
	login, encryption := common.PasswordLoginEnabled, common.PasswordLoginEncryptionEnabled
	originalTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() { constant.StreamingTimeout = originalTimeout })
	prices := ratio_setting.ModelPrice2JSONString()
	t.Cleanup(func() {
		constant.CountToken, common.BatchUpdateEnabled, common.DataExportEnabled, common.LogConsumeEnabled = count, batch, export, logging
		common.PasswordLoginEnabled, common.PasswordLoginEncryptionEnabled = login, encryption
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(prices))
	})
	constant.CountToken, common.BatchUpdateEnabled, common.DataExportEnabled, common.LogConsumeEnabled = false, false, false, true
	common.PasswordLoginEnabled, common.PasswordLoginEncryptionEnabled = true, false
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"gpt-4o-mini":0.001,"private-model":0.001}`))
	owner, other := f.users["owner"].Id, f.users["foreign"].Id
	var initialKeys []string
	require.NoError(t, db.Model(&model.Token{}).Where("user_id = ?", owner).Order("id").Pluck("key", &initialKeys).Error)
	password := rand.Text()
	hashed, err := common.Password2Hash(password)
	require.NoError(t, err)
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", owner).Updates(map[string]any{"password": hashed, "quota": 0, "group": "default", "email": "a@example.invalid"}).Error)
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", other).Updates(map[string]any{"quota": 19000, "group": "other", "email": "b@example.invalid"}).Error)
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		assert.Equal(t, "/v1/chat/completions", r.URL.Path)
		assert.True(t, r.Header.Get("Authorization") == "Bearer isolated-channel")
		assert.Empty(t, r.Header.Get("Cookie"))
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		if strings.Contains(string(body), "missing-answer") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, "{}")
			return
		}
		if strings.Contains(string(body), "empty-stream") {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			return
		}
		if strings.Contains(string(body), "http-failure") {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if strings.Contains(string(body), "failed-stream") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: "+`{"error":{"type":"upstream_error","message":"unavailable"}}`+"\n\n")
			return
		}
		if strings.Contains(string(body), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprint(w, "data: "+`{"id":"owned","object":"chat.completion.chunk","model":"gpt-4o-mini","choices":[{"index":0,"delta":{"content":"started"}}]}`+"\n\n")
			w.(http.Flusher).Flush()
			_, _ = fmt.Fprint(w, "data: "+`{"id":"owned","object":"chat.completion.chunk","model":"gpt-4o-mini","choices":[{"index":0,"delta":{"content":"partial"}}]}`+"\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"owned","object":"chat.completion","model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`))
	}))
	t.Cleanup(upstream.Close)
	base := upstream.URL
	// Higher-priority incompatible routes must not shadow the text channel.
	priority := int64(99)
	override := `{"n":2}`
	passthrough := `{"pass_through_body_enabled":true}`
	for _, ch := range []*model.Channel{
		{Type: constant.ChannelTypeAnthropic},
		{Type: constant.ChannelTypeOpenAI, ParamOverride: &override},
		{Type: constant.ChannelTypeOpenAI, Setting: &passthrough},
	} {
		ch.Name, ch.Key, ch.Status, ch.BaseURL, ch.Models, ch.Group, ch.Priority = "excluded", "unusable", common.ChannelStatusEnabled, &base, "gpt-4o-mini,private-model", "default", &priority
		require.NoError(t, ch.Insert())
		t.Cleanup(func() { require.NoError(t, ch.Delete()) })
	}
	for group, name := range map[string]string{"default": "gpt-4o-mini", "other": "private-model"} {
		ch := &model.Channel{Type: constant.ChannelTypeOpenAI, Name: "isolated-" + group, Key: "isolated-channel", Status: common.ChannelStatusEnabled, BaseURL: &base, Models: name, Group: group}
		require.NoError(t, ch.Insert())
		t.Cleanup(func() { require.NoError(t, ch.Delete()) })
	}
	quota := func(id int) int { var u model.User; require.NoError(t, db.First(&u, id).Error); return u.Quota }
	request := func(token, path string, want int) string {
		t.Helper()
		method, body := "GET", ""
		if strings.HasSuffix(path, "completions") {
			method = "POST"
			body = `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hello"}],"max_tokens":12}`
		}
		status, h, data := c.request(method, c.input.Issuer+path, "application/json", body, token)
		require.Equal(t, want, status, "endpoint %s", path)
		assert.Contains(t, h.Get("Cache-Control"), "no-store")
		return string(data)
	}
	const models, chat = "oauth/v1/models", "oauth/v1/chat/completions"
	const metadataKey = model.ModelCapabilityMetadataOptionKey
	common.OptionMapRWMutex.Lock()
	previous, existed := common.OptionMap[metadataKey]
	if common.OptionMap == nil {
		common.OptionMap = make(map[string]string)
	}
	common.OptionMap[metadataKey] = `{"gpt-4o-mini":{"display_name":"Owner declaration","vision":false},"private-model":{"display_name":"Foreign declaration","capabilities":[]}}`
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.OptionMapRWMutex.Lock()
		defer common.OptionMapRWMutex.Unlock()
		if existed {
			common.OptionMap[metadataKey] = previous
		} else {
			delete(common.OptionMap, metadataKey)
		}
	})
	loginOnly := c.grant("openid profile email")
	request(loginOnly.Access, models, 403)
	request(loginOnly.Access, chat, 403)
	read := c.grant("openid profile models:read")
	ownerList := request(read.Access, models, 200)
	assert.Contains(t, ownerList, "gpt-4o-mini")
	assert.Contains(t, ownerList, "Owner declaration")
	assert.Contains(t, ownerList, `"vision":false`)
	assert.Contains(t, ownerList, `"metadata_source"`)
	assert.NotContains(t, ownerList, "Foreign declaration")
	request(read.Access, chat, 403)
	bearer := f.bearer["owner"]
	f.bearer["owner"] = f.bearer["foreign"]
	foreign := c.grant("openid profile models:read")
	f.bearer["owner"] = bearer
	foreignList := request(foreign.Access, models, 200)
	assert.Contains(t, foreignList, "private-model")
	assert.NotContains(t, foreignList, "gpt-4o-mini")
	assert.Contains(t, foreignList, "Foreign declaration")
	assert.Contains(t, foreignList, `"capabilities":[]`)
	assert.NotContains(t, foreignList, "Owner declaration")
	common.OptionMapRWMutex.Lock()
	delete(common.OptionMap, metadataKey)
	common.OptionMapRWMutex.Unlock()
	afterRemoval := request(read.Access, models, 200)
	assert.Contains(t, afterRemoval, "gpt-4o-mini")
	assert.NotContains(t, afterRemoval, "private-model")
	assert.NotContains(t, afterRemoval, "metadata_source")
	assert.NotContains(t, afterRemoval, "Owner declaration")
	challenge, _, _ := c.consent("openid profile inference:write")
	previewBody, _ := common.Marshal(map[string]any{"challenge": challenge})
	consentURL := c.input.Issuer + "api/oauth/provider/consent"
	status, _, data := c.request("POST", consentURL+"/preview", "application/json", string(previewBody), bearer)
	require.Equal(t, 200, status)
	var preview service.OAuthProviderPreview
	require.NoError(t, common.Unmarshal(data, &preview))
	decision := service.OAuthProviderDecision{Decision: "approve", PreviewToken: preview.PreviewToken, Challenge: challenge, SelectedScopes: []string{"openid", "profile", "inference:write"}}
	denied := func() {
		encoded, err := common.Marshal(decision)
		require.NoError(t, err)
		status, _, _ = c.request("POST", consentURL, "application/json", string(encoded), bearer)
		require.Equal(t, 403, status)
	}
	denied()
	c.inferencePassword = password
	decision.InferenceProof = c.inferenceProof(preview, []string{"openid", "profile", "inference:write", "models:read"})
	denied()
	grant := c.grant("openid profile offline_access inference:write balance:read usage:read")
	request(grant.Access, models, 403)
	request(grant.Refresh, chat, 401)
	request(grant.ID, chat, 401)
	request(grant.Access, chat, 403)
	require.Zero(t, requests.Load())
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", owner).UpdateColumn("quota", 20000).Error)
	status, next := c.refresh(grant)
	require.Equal(t, 200, status)
	for _, invalid := range []string{
		`{"messages":[{"role":"user","content":"hello"}],"n":2}`,
		`{"messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"AA==","format":"wav"}}]}]}`,
		`{"messages":[{"role":"assistant","content":"ignored","tool_calls":[{"type":"function"}]}]}`,
		`{"messages":[{"role":"user","content":"hello"}],"web_search_options":{}}`,
	} {
		body := `{"model":"gpt-4o-mini",` + invalid[1:]
		code, _, _ := c.request("POST", c.input.Issuer+chat, "application/json", body, next.Access)
		require.Equal(t, 403, code)
	}
	require.Zero(t, requests.Load())
	require.Equal(t, 20000, quota(owner))
	assert.Contains(t, request(next.Access, chat, 200), "owned")
	assert.EqualValues(t, 1, requests.Load())
	spent := 20000 - quota(owner)
	require.Equal(t, 500, spent)
	assert.Equal(t, 19000, quota(other))
	var logs []model.Log
	// The HTTP writer can flush the final chunk before the consumption log commits.
	require.Eventually(t, func() bool {
		return model.LOG_DB.Where("user_id = ? AND type = ?", owner, model.LogTypeConsume).Find(&logs).Error == nil && len(logs) != 0
	}, 3*time.Second, 10*time.Millisecond)
	require.Len(t, logs, 1)
	assert.Equal(t, spent, logs[0].Quota)
	assert.Zero(t, logs[0].TokenId)
	balance := request(next.Access, "api/v1/oauth/balance", 200)
	assert.Contains(t, balance, `"inference_max_quota":1500`)
	assert.Contains(t, balance, fmt.Sprintf(`"quota":%d`, 20000-spent))
	window := fmt.Sprintf("start_timestamp=%d&end_timestamp=%d&page_size=10", time.Now().Unix()-3600, time.Now().Unix())
	usage := c.usage("api/v1/oauth/usage/logs?"+window, next.Access, 200)
	assert.EqualValues(t, 1, usage["data"].(map[string]any)["total"])
	// Interrupt an actual SSE connection after the first output. The original
	// payer must be charged once; a second account cannot inherit the expense.
	req, err := http.NewRequest(http.MethodPost, c.input.Issuer+chat, strings.NewReader(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}],"stream":true,"max_tokens":12}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+next.Access)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-OpenWebUI-User-Email", "b@example.invalid")
	response, err := c.http.Do(req)
	require.NoError(t, err)
	require.Equal(t, 200, response.StatusCode)
	line, err := bufio.NewReader(response.Body).ReadString('\n')
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	assert.Contains(t, line, "started")
	require.Eventually(t, func() bool {
		return model.LOG_DB.Where("user_id = ? AND type = ?", owner, model.LogTypeConsume).Order("id").Find(&logs).Error == nil && len(logs) >= 2
	}, 5*time.Second, 20*time.Millisecond)
	require.Len(t, logs, 2)
	assert.True(t, logs[1].IsStream)
	assert.Equal(t, spent, logs[1].Quota)
	assert.Equal(t, 20000-2*spent, quota(owner))
	assert.Equal(t, 19000, quota(other))
	// An estimate for the input alone is never a delivered answer.
	for _, count := range []bool{true, false} {
		constant.CountToken = count
		for _, tc := range []struct {
			prompt string
			stream bool
		}{{"failed-stream", true}, {"empty-stream", true}, {"missing-answer", false}, {"http-failure", false}} {
			body := fmt.Sprintf(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"%s"}],"stream":%t,"max_tokens":12}`, tc.prompt, tc.stream)
			code, _, _ := c.request("POST", c.input.Issuer+chat, "application/json", body, next.Access)
			if !tc.stream {
				assert.Equal(t, 502, code)
			}
			assert.Eventually(t, func() bool { return quota(owner) == 20000-2*spent }, time.Second, 10*time.Millisecond, "no charge for %s count=%v", tc.prompt, count)
		}
	}
	require.NoError(t, model.LOG_DB.Where("user_id = ? AND type = ?", owner, model.LogTypeConsume).Find(&logs).Error)
	assert.Len(t, logs, 2)
	beforeRevoke := requests.Load()
	assert.EqualValues(t, 10, beforeRevoke)
	status, _, _ = c.request("POST", c.input.Issuer+"oauth2/revoke", "application/x-www-form-urlencoded", url.Values{"token": {next.Refresh}, "client_id": {c.clientID}}.Encode(), "")
	require.Equal(t, 200, status)
	request(next.Access, chat, 401)
	assert.Equal(t, beforeRevoke, requests.Load())
	var afterKeys []string
	require.NoError(t, db.Model(&model.Token{}).Where("user_id = ?", owner).Order("id").Pluck("key", &afterKeys).Error)
	assert.True(t, slices.Equal(initialKeys, afterKeys), "existing credentials must be unchanged")
}

// A real installer supplies the provenance required by the application's
// revocation path. Never synthesize the derived-token journal in this test.
func TestOAuthPersonalAppRevocation(t *testing.T) {
	if os.Getenv("NEWAPI_BOOTSTRAP_CLIENT") == "" {
		t.Skip("requires trusted bootstrap runner")
	}
	f := newOrganizationHTTPFixture(t)
	require.NoError(t, model.ValidateOAuthDerivedTokenStore(t.Context()))
	common.IsMasterNode = true
	require.NoError(t, model.InitOAuthGrantStore(true))
	common.IsMasterNode = false
	require.NoError(t, f.db.AutoMigrate(&model.PersonalInferenceCharge{}))
	owner := f.users["owner"].Id
	policy := strings.Repeat("b", 64)
	require.NoError(t, f.db.Model(&model.User{}).Where("id = ?", owner).Updates(map[string]any{"group": "default", "quota": 500}).Error)
	type permit struct {
		claims   model.OAuthGrantAuthorization
		revision int64
	}
	issue := func(actor, client, ref string) permit {
		user := f.users[actor].Id
		g := &model.OAuthGrant{Issuer: "https://gateway.example/", ClientID: client, GrantID: ref, ConsentRequestID: ref, HydraLoginSessionID: ref,
			Subject: fmt.Sprint(user), UserID: user, OriginSID: f.sids[actor], SessionVersion: 1, UserAuthVersion: 1,
			Scopes: `["openid","profile","inference:write"]`, PolicyHash: policy}
		require.NoError(t, f.db.Transaction(func(tx *gorm.DB) error { return model.CreateOAuthGrantWithTx(tx, g) }))
		require.NoError(t, model.ApproveOAuthGrant(t.Context(), g))
		a := model.OAuthGrantAuthorization{Issuer: g.Issuer, GrantID: g.GrantID, ClientID: client, Subject: g.Subject, UserID: user,
			AuthVersion: 1, GrantExpiresAt: g.ExpiresAt, TokenExpiresAt: time.Now().Unix() + 600, Scopes: []string{"openid", "profile", "inference:write"}, Activate: true}
		snapshot, err := model.AuthorizeOAuthGrant(t.Context(), a)
		require.NoError(t, err)
		a.Activate = false
		return permit{a, snapshot.Revision}
	}
	first := issue("owner", "personal-test", "first-grant")
	second := issue("owner", "personal-test", "second-grant")
	independent := issue("owner", "independent-client", "other-client")
	foreign := issue("foreign", "personal-test", "other-user")
	reserve := func(p permit, amount int) (bool, error) {
		charge := model.PersonalInferenceCharge{
			Ref: model.PersonalInferenceRef(common.NewRequestId()), UserID: p.claims.UserID, Amount: amount,
			GrantRef: model.OAuthGrantRef(p.claims.Issuer, p.claims.GrantID), GrantRevision: p.revision, UserGroup: "default", ModelName: "test", ChannelID: 1,
		}
		return model.ReservePersonalInference(t.Context(), p.claims, policy, charge, 500)
	}
	ok, err := reserve(first, 501)
	require.ErrorIs(t, err, model.ErrOAuthGrantInvalid)
	require.False(t, ok)
	expired := first
	expired.claims.TokenExpiresAt = time.Now().Unix() - 1
	ok, err = reserve(expired, 500)
	require.ErrorIs(t, err, model.ErrOAuthGrantInvalid)
	require.False(t, ok)
	// Two grants race for the last fixed fee. Exactly one is admitted.
	type result struct {
		ok  bool
		err error
	}
	done := make(chan result, 2)
	start := make(chan struct{})
	for _, p := range []permit{first, second} {
		go func() { <-start; ok, err := reserve(p, 500); done <- result{ok, err} }()
	}
	close(start)
	a, b := <-done, <-done
	require.NoError(t, a.err)
	require.NoError(t, b.err)
	require.NotEqual(t, a.ok, b.ok)
	require.NoError(t, model.RevokeAuthorizedOAuthApp(t.Context(), owner, "personal-test"))
	// A previously reserved fee may still be returned after revocation.
	var receipts []model.PersonalInferenceCharge
	require.NoError(t, f.db.Where("user_id = ?", owner).Find(&receipts).Error)
	require.Len(t, receipts, 1)
	require.NoError(t, receipts[0].RequestRefund(t.Context()))
	refunded, err := receipts[0].Refund(t.Context())
	require.NoError(t, err)
	require.True(t, refunded)
	for _, p := range []permit{first, second} {
		_, err = model.AuthorizeOAuthGrant(t.Context(), p.claims)
		require.Error(t, err)
		ok, err = reserve(p, 500)
		require.Error(t, err)
		require.False(t, ok)
	}
	for _, p := range []permit{independent, foreign} {
		_, err = model.AuthorizeOAuthGrant(t.Context(), p.claims)
		require.NoError(t, err)
	}
	var after model.User
	require.NoError(t, f.db.First(&after, owner).Error)
	require.Equal(t, 500, after.Quota)
}

func TestOAuthPersonalNamespaceDisabled(t *testing.T) {
	f := newOrganizationHTTPFixture(t)
	for _, path := range []string{"/oauth/v1/organizations", "/oauth/v1/organizations/chat/completions", "/oauth/v1/models", "/oauth/v1/chat/completions/", "/OAuth//v1/models"} {
		status, h, _ := f.request(t, "GET", path+"?access_token=private-selector", "", "", nil)
		assert.NotEqual(t, 200, status)
		assert.Empty(t, h.Get("Location"))
		assert.Contains(t, h.Get("Cache-Control"), "no-store")
	}
	assert.NotContains(t, f.logs.snapshot(), "private-selector")
}
