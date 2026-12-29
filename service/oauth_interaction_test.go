package service

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestFirstPartyPermissionBoundary(t *testing.T) {
	b := &OAuthProviderBridge{resource: &OAuthUserInfoResource{issuer: "https://issuer.test/", clients: []string{"first", "other"}, audience: "user"}}
	p := &OAuthPublic{bridge: b}
	b.public = p
	method, scope := "none", "openid profile inference:write"
	c := &oauthProviderClient{ID: "first", Scope: &scope, Audience: &[]string{"user"}, Method: &method, SubjectType: "public", Redirects: []string{"https://first.test/callback"}}
	q := url.Values{"scope": {scope}, "nonce": {"test-nonce"}, "redirect_uri": {c.Redirects[0]}}
	if p.automatic(c, q) {
		t.Fatal("default enabled")
	}
	if b.configureFirstParty(`{"issuer":"https://issuer.test/","client_id":"first","redirect_uri":"https://first.test/*","skip_consent":true}`) == nil {
		t.Fatal("wildcard allowed")
	}
	if b.configureFirstParty(`{"issuer":"https://issuer.test/","client_id":"first","redirect_uri":"https://first.test/callback","skip_consent":true}`) != nil {
		t.Fatal("valid policy rejected")
	}
	if p.automatic(c, q) {
		t.Fatal("implicit payment")
	}
	q.Set("scope", "openid profile")
	if !p.automatic(c, q) {
		t.Fatal("identity denied")
	}
	off := p.clientPolicy("first")
	p.firstParty.Inference = true
	if p.clientPolicy("first") == off || p.clientPolicy("other") != p.policyHash() {
		t.Fatal("policy not scoped")
	}
	q.Set("scope", scope)
	if !p.automatic(c, q) {
		t.Fatal("explicit payment denied")
	}
	for k, v := range map[string]string{"prompt": "consent", "nonce": "", "scope": "openid profile offline_access", "redirect_uri": "https://first.test/callback/"} {
		original := q.Get(k)
		q.Set(k, v)
		if p.automatic(c, q) {
			t.Fatal(k)
		}
		q.Set(k, original)
	}
	scope += " offline_access"
	q.Set("scope", scope)
	require.False(t, p.automatic(c, q), "offline consent requires explicit operator opt-in")
	oldPolicy := p.clientPolicy("first")
	require.NoError(t, b.configureFirstParty(`{"issuer":"https://issuer.test/","client_id":"first","redirect_uri":"https://first.test/callback","skip_consent":true,"allow_inference":true,"allow_refresh":true}`))
	require.NotEqual(t, oldPolicy, p.clientPolicy("first"))
	require.True(t, p.automatic(c, q))
	q.Set("prompt", "consent")
	require.False(t, p.automatic(c, q))
	q.Del("prompt")
	q.Set("scope", scope+" tokens:write")
	require.False(t, p.automatic(c, q))
	q.Set("scope", scope)
	scope += " models:read organization:inference"
	q.Set("scope", scope)
	require.False(t, p.automatic(c, q))
	prev := p.clientPolicy("first")
	p.firstParty.Organization = true
	require.NotEqual(t, prev, p.clientPolicy("first"))
	require.True(t, p.automatic(c, q))
	q.Set("scope", "openid profile inference:write organization:inference")
	require.False(t, p.automatic(c, q))
	q.Set("scope", scope)
	c.ID = "other"
	require.False(t, p.automatic(c, q))
	c.ID = "first"
	c.Redirects = append(c.Redirects, "https://other.test/")
	if p.automatic(c, q) {
		t.Fatal("ambiguous registration")
	}
}
func TestOAuthInteractionBoundAcrossMFA(t *testing.T) {
	a := AuthIdentity{UserID: 1, SessionID: "new", SessionVersion: 1, UserAuthVersion: 2}
	s := oauthInteraction{Stage: "password", Capability: digestOAuth("first"), Expires: time.Now().Unix() + 60}
	r := httptest.NewRequest("POST", "https://issuer.test/api/user/login", nil)
	r.AddCookie(s.cookie())
	if PasswordInteraction(r) != "" {
		t.Fatal("unrelated password login")
	}
	r.Header.Set("X-OAuth-Login", s.Capability)
	flow := loginFlowPayload{Interaction: PasswordInteraction(r)}
	if flow.Interaction == "" {
		t.Fatal("missing primary binding")
	}
	b := AuthBundle{interaction: flow.Interaction, loginIdentity: a}
	for _, tc := range []string{"valid", "replaced", "expired", "forged", "duplicate"} {
		x := s
		req := httptest.NewRequest("POST", "https://issuer.test/api/user/login/2fa", nil)
		switch tc {
		case "replaced":
			x.Capability = digestOAuth("second")
		case "expired":
			x.Expires = time.Now().Unix() - 1
		case "duplicate":
			req.AddCookie(x.cookie())
		}
		cookie := x.cookie()
		if tc == "forged" {
			cookie.Value += "x"
		}
		req.AddCookie(cookie)
		w := httptest.NewRecorder()
		b.FinishOAuthLogin(w, req, "")
		cookies := w.Result().Cookies()
		if tc != "valid" {
			if len(cookies) != 0 {
				t.Fatal(tc)
			}
			continue
		}
		if len(cookies) != 1 {
			t.Fatal("missing proof")
		}
		res := httptest.NewRequest("POST", "/", nil)
		res.AddCookie(cookies[0])
		proof := readInteraction(res)
		if proof.Stage != "login" || proof.Actor != interactionActor(a) || proof.Expires != s.Expires {
			t.Fatal("proof binding")
		}
		old := a
		old.SessionID = "old"
		if proof.Actor == interactionActor(old) {
			t.Fatal("same user wrong session")
		}
	}
}

func TestOAuthLoginPromptRequiresBoundBridge(t *testing.T) {
	p := &OAuthPublic{firstParty: firstPartyPolicy{ClientID: "first", Redirect: "https://first.test/callback"}}
	q := url.Values{"client_id": {"first"}, "redirect_uri": {p.firstParty.Redirect}, "scope": {"openid profile"}, "nonce": {"test-nonce"}, "prompt": {"login"}}
	c := &oauthProviderClient{ID: "first", Redirects: []string{p.firstParty.Redirect}}
	if (*OAuthPublic)(nil).acceptsPrompt(q, c) || !p.acceptsPrompt(q, c) {
		t.Fatal("missing bridge or valid reauthentication misclassified")
	}
	for k, v := range map[string]string{"client_id": "third", "redirect_uri": "https://first.test/other", "nonce": "", "scope": "profile", "prompt": "login consent"} {
		original := q.Get(k)
		q.Set(k, v)
		if p.acceptsPrompt(q, c) {
			t.Fatal(k)
		}
		q.Set(k, original)
	}
	q.Add("prompt", "login")
	if p.acceptsPrompt(q, c) {
		t.Fatal("duplicate prompt")
	}
	q.Set("client_id", "third")
	q.Set("prompt", "consent")
	if !p.acceptsPrompt(q, c) {
		t.Fatal("manual consent unavailable")
	}
}

func TestOAuthVerifierCannotDowngradeInteraction(t *testing.T) {
	const issuer = "https://issuer.test/"
	q := url.Values{"redirect_uri": {"https://first.test/callback"}, "scope": {"openid profile"}, "prompt": {"login"}}
	original := verifierRedirectHash(issuer, q, true, "v1")
	for _, key := range []string{"login_verifier", "consent_verifier"} {
		q.Set(key, "opaque")
		if verifierRedirectHash(issuer, q, true, "v1") != original {
			t.Fatal("valid resume rejected")
		}
		if verifierRedirectHash(issuer, q, false, "v1") == original || verifierRedirectHash(issuer, q, true, "v2") == original {
			t.Fatal("policy downgrade")
		}
		q.Set("prompt", "consent")
		if verifierRedirectHash(issuer, q, false, "v1") == original || verifierRedirectHash(issuer, q, true, "v1") == original {
			t.Fatal("query downgrade")
		}
		q.Set("prompt", "login")
		q.Del(key)
	}
}

func TestFirstPartyRegistrationContinuation(t *testing.T) {
	t.Setenv("FRONTEND_BASE_URL", "")
	old := system_setting.ServerAddress
	system_setting.ServerAddress = "https://issuer.test"
	t.Cleanup(func() { system_setting.ServerAddress = old })
	b := &OAuthProviderBridge{resource: &OAuthUserInfoResource{issuer: system_setting.ServerAddress + "/"}}
	p := &OAuthPublic{bridge: b, firstParty: firstPartyPolicy{ClientID: "loxi", Skip: true}}
	b.public = p
	p.ready.Store(true)
	previous := SetCurrentOAuthProviderBridge(b)
	t.Cleanup(func() { SetCurrentOAuthProviderBridge(previous) })
	s := oauthInteraction{Stage: "login", Automatic: true, Capability: digestOAuth("original"), Policy: p.clientPolicy("loxi"), Expires: time.Now().Unix() + 60}
	request := func(cookie oauthInteraction) *http.Request {
		r := httptest.NewRequest("POST", system_setting.ServerAddress+"/api/user/register", nil)
		r.Header.Set("Origin", system_setting.ServerAddress)
		r.Header.Set("X-OAuth-Continue", s.Capability)
		r.AddCookie(cookie.cookie())
		return r
	}
	r := request(s)
	require.True(t, FirstPartyLoginRequest(r))
	for _, mutate := range []func(*oauthInteraction){
		func(x *oauthInteraction) { x.Stage = "password" },
		func(x *oauthInteraction) { x.Automatic = false },
		func(x *oauthInteraction) { x.Capability = digestOAuth("other") },
		func(x *oauthInteraction) { x.Expires = time.Now().Unix() - 1 },
		func(x *oauthInteraction) { x.Policy = "stale" },
	} {
		other := s
		mutate(&other)
		require.False(t, FirstPartyLoginRequest(request(other)))
	}
	for _, origin := range []string{"", "https://other.test"} {
		other := request(s)
		other.Header.Set("Origin", origin)
		require.False(t, FirstPartyLoginRequest(other))
	}
	RememberLoginReturn(r, "flow", "original")
	r.Method = "GET"
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	require.Empty(t, TakeLoginReturn(r, "other"))
	require.Equal(t, "original", TakeLoginReturn(r, "flow"))
	require.Empty(t, TakeLoginReturn(r, "flow"))
	RememberLoginReturn(request(s), "second", "original")
	s.Request = "different"
	other := request(s)
	other.Header.Set("Sec-Fetch-Site", "same-origin")
	require.Empty(t, TakeLoginReturn(other, "second"))
}

func TestOrganizationOAuthTurn(t *testing.T) {
	const luna = `{"model":"gpt-6-luna","messages":[{"role":"user","content":"hello"}],"max_completion_tokens":4096,"stream":false}`
	for _, tc := range []struct{ name, mapping, expected string }{
		{"legacy", "", `{"model":"mock","messages":[{"role":"user","content":"hello"}],"max_tokens":4096,"stream":false}`},
		{"personal-cache-rule", "", ""},
		{"mapped-luna", `{"mock":"gpt-6-luna"}`, luna},
		{"revoked", "terra", `{"model":"gpt-6.1-terra","messages":[{"role":"user","content":"hello"}],"max_completion_tokens":1931,"stream":false}`},
		{"alias", "terra", `{"model":"gpt-6.1-terra","messages":[{"role":"user","content":"hello"}],"max_completion_tokens":1931,"stream":false}`},
		{"cache", `{"mock":"gpt-6-luna"}`, luna},
		{"contradiction", `{"mock":"gpt-6-luna"}`, luna},
		{"overlap", `{"mock":"gpt-6-luna"}`, luna},
		{"unconfirmed", `{"mock":"gpt-6-luna"}`, luna},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, err := gorm.Open(oauthTextCASWireDialect(t, common.DatabaseTypeSQLite), &gorm.Config{})
			require.NoError(t, err)
			pool, err := db.DB()
			require.NoError(t, err)
			old, kind, ready, address := model.DB, common.MainDatabaseType(), model.OAuthCleanupReady(), system_setting.ServerAddress
			t.Cleanup(func() {
				model.DB = old
				common.SetMainDatabaseType(kind)
				system_setting.ServerAddress = address
				require.NoError(t, model.InitOAuthCleanupStore(ready))
				require.NoError(t, pool.Close())
			})
			model.DB = db
			common.SetMainDatabaseType(common.DatabaseTypeSQLite)
			require.NoError(t, db.AutoMigrate(&model.User{}, &model.UserSession{}, &model.SessionRevocationEvent{}, &model.OAuthGrant{}, &model.OAuthOperation{}, &model.OAuthArtifact{}, &model.OAuthCleanupJob{}, &model.Organization{}, &model.OrganizationMember{}, &model.OrganizationWallet{}, &model.OrganizationSubscription{}, &model.OrganizationCharge{}, &model.OrganizationBillingPolicy{}, &model.OrganizationChatRecord{}, &model.OrganizationWalletEntry{}, &model.Channel{}, &model.Ability{}))
			require.NoError(t, model.InitOAuthCleanupStore(true))
			const issuer = "https://issuer.test/"
			const scopes = "openid profile models:read inference:write organization:inference"
			exp := time.Now().Unix() + 3600
			gid := strings.Repeat("A", 43)
			system_setting.ServerAddress = issuer
			t.Setenv("FRONTEND_BASE_URL", "")
			admin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/admin/clients/loxi" {
					fmt.Fprintf(w, `{"client_id":"loxi","token_endpoint_auth_method":"none","subject_type":"public","grant_types":["authorization_code","refresh_token"],"response_types":["code"],"scope":"%s","audience":["userinfo"],"redirect_uris":["https://loxi.test/callback"],"skip_consent":false}`, scopes)
					return
				}
				fmt.Fprintf(w, `{"active":true,"token_use":"access_token","token_type":"Bearer","iss":"%s","aud":["userinfo"],"client_id":"loxi","sub":"1","exp":%d,"scope":"%s","ext":{"newapi_auth_version":"1","newapi_grant_id":"%s","newapi_grant_expires_at":"%d"}}`, issuer, exp, scopes, gid, exp)
			}))
			defer admin.Close()
			resource := &OAuthUserInfoResource{endpoint: admin.URL + "/introspect", issuer: issuer, audience: "userinfo", clients: []string{"loxi"}, client: admin.Client(), grantsRequired: true}
			bridge := &OAuthProviderBridge{resource: resource, admin: admin.URL}
			p := &OAuthPublic{bridge: bridge, personalModels: []string{"personal-only"}, personalMaxQuota: 1, firstParty: firstPartyPolicy{Issuer: issuer, ClientID: "loxi", Redirect: "https://loxi.test/callback", Skip: true, Inference: true, Organization: true}}
			bridge.public = p
			p.ready.Store(true)
			defer SetCurrentOAuthProviderBridge(SetCurrentOAuthProviderBridge(bridge))
			var calls atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if tc.name == "contradiction" {
					fmt.Fprint(w, `{"choices":[{"message":{"content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":1,"total_tokens":5,"prompt_tokens_details":{"cache_write_tokens":0,"cache_write_tokens_details":{"ttl_12h_tokens":2}}}}`)
					return
				}

				raw, e := io.ReadAll(r.Body)
				assert.NoError(t, e)
				assert.NotEqual(t, "personal-cache-rule", tc.name)
				assert.Empty(t, r.Header.Get("X-Claude-Code-Session-Id"))
				assert.Empty(t, r.Header.Get("Session_Id"))
				var wire map[string]any
				assert.NoError(t, common.Unmarshal(raw, &wire))
				assert.Regexp(t, "^[a-f0-9]{64}$", wire["prompt_cache_key"])
				delete(wire, "prompt_cache_key")
				actual, e := common.Marshal(wire)
				assert.NoError(t, e)
				assert.JSONEq(t, tc.expected, string(actual))
				if tc.name == "unconfirmed" {
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"error":{"code":"unsupported_parameter","param":"max_completion_tokens","message":"secret body not for logs"}}`)
					return
				}
				assert.True(t, r.Header.Get("Authorization") == "Bearer upstream")
				if tc.name == "revoked" {
					assert.NoError(t, os.Remove(os.Getenv("ORGANIZATION_CHANNELS_FILE")))
				}
				if tc.name == "cache" || tc.name == "overlap" {
					read := 3
					if tc.name == "overlap" {
						read = 4
					}
					fmt.Fprintf(w, `{"choices":[{"message":{"content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":1,"total_tokens":5,"prompt_tokens_details":{"cached_tokens":%d,"cache_write_tokens":1}}}`, read)
					return
				}
				fmt.Fprint(w, `{"choices":[{"message":{"content":"done"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":1,"total_tokens":5}}`)
			}))
			defer up.Close()
			config := filepath.Join(t.TempDir(), "channels.json")
			t.Setenv("ORGANIZATION_CHANNELS_FILE", config)
			target := "mock"
			if tc.mapping != "" {
				target = "gpt-6-luna"
			}
			route := map[string]any{"organization_id": 1, "channel_id": 12, "base_url": up.URL, "model": "mock", "upstream": target, "key": "upstream", "cache_namespace": "oauth-test", "cache_read_rate": 100000, "cache_write_rate": 1250000, "cache_12h_rate": 2500000}
			if tc.mapping == "terra" {
				route["upstream"] = "gpt-6.1-terra"
				route["oauth_text"] = map[string]any{"policy_id": 1, "members": []int{1}, "aliases": []string{"loxi-default", "loxi-balanced"}, "input_rate": 500000, "output_rate": 2500000}
			}
			mapping := tc.mapping
			var override *string
			if tc.name == "personal-cache-rule" {
				value := `{"operations":[{"mode":"sync_fields","from":"context:claude_prompt_cache_key","to":"json:prompt_cache_key"}]}`
				override = &value
				route["param_override"] = value
			}
			file, e := common.Marshal(map[string]any{"channels": []any{route}})
			require.NoError(t, e)
			require.NoError(t, os.WriteFile(config, file, 0600))
			encoded, err := common.Marshal(strings.Fields(scopes))
			require.NoError(t, err)
			for _, row := range []any{
				&model.User{Id: 1, Username: "member", Status: common.UserStatusEnabled, Group: "restricted", AuthVersion: 1, Quota: 0},
				&model.UserSession{SID: "session", UserID: 1, Version: 1, UserAuthVersion: 1, Status: model.UserSessionStatusActive, ExpiresAt: exp},
				&model.OAuthGrant{GrantRef: model.OAuthGrantRef(issuer, gid), GrantID: gid, Issuer: issuer, Subject: "1", ClientID: "loxi", OriginSID: "session", SessionVersion: 1, UserID: 1, UserAuthVersion: 1, Revision: 2, State: "active", PolicyHash: p.clientPolicy("loxi"), Scopes: string(encoded), ExpiresAt: exp},
				&model.Organization{ID: 1, Name: "North", OwnerUserID: 1, OwnershipVersion: 1},
				&model.OrganizationMember{OrganizationID: 1, UserID: 1, Revision: 1, Role: model.OrganizationRoleOwner},
				&model.OrganizationWallet{OrganizationID: 1, Balance: 5000},
				&model.OrganizationBillingPolicy{ID: 1, OrganizationID: 1, OrganizationBillingTerms: model.OrganizationBillingTerms{Model: "mock", Monthly: 5000, Single: 5000, ChannelID: 12, InputRate: 1000000, OutputRate: 1000000}},
				&model.OrganizationBillingPolicy{ID: 2, OrganizationID: 1, UserID: 1, MemberRevision: 1, OrganizationBillingTerms: model.OrganizationBillingTerms{Monthly: 5000}},
				&model.Channel{Id: 12, Type: constant.ChannelTypeOpenAI, BaseURL: &up.URL, Status: common.ChannelStatusEnabled, Key: "personal-decoy", ModelMapping: &mapping, ParamOverride: override},
				&model.Ability{Group: "default", Model: "mock", ChannelId: 12, Enabled: true},
			} {
				require.NoError(t, db.Create(row).Error)
			}
			if GetHttpClient() == nil {
				InitHttpClient()
			}
			a, e := resource.Authorize(ctx, "synthetic")
			require.NoError(t, e)
			payer, e := a.OrganizationAccess(ctx)
			require.NoError(t, e)
			opts, e := payer.Options(ctx)
			require.NoError(t, e)
			if tc.name == "personal-cache-rule" {
				require.Empty(t, opts)
			} else {
				require.Len(t, opts, 1)
			}
			payer.OrgID, payer.MemberRevision, payer.OwnershipVersion = 1, 1, 1
			var input OrganizationChatInput
			require.NoError(t, common.UnmarshalJsonStr(`{"request_id":"00000000-0000-4000-8000-000000000001","model":"mock","policy_id":"1","budget_id":"2","messages":[{"role":"user","content":"hello"}],"max_tokens":4096,"stream":false}`, &input))
			if tc.mapping == "terra" {
				require.Len(t, opts[0].TextRoutes, 2)
				empty := strings.Replace(string(file), `["loxi-default","loxi-balanced"]`, `[]`, 1)
				require.NoError(t, os.WriteFile(config, []byte(empty), 0600))
				hidden, err := payer.Options(ctx)
				require.NoError(t, err)
				require.Empty(t, hidden)
				require.NoError(t, os.WriteFile(config, file, 0600))
				input.Model = "loxi-balanced"
				input.RouteVersion = opts[0].TextRoutes[0].Version
				_, e = RunOrganizationOAuthChat(ctx, payer, input, nil)
				require.ErrorIs(t, e, model.ErrOrganizationForbidden)
				input.RouteVersion = opts[0].TextRoutes[1].Version
				require.Zero(t, calls.Load())
			}
			reply, e := RunOrganizationOAuthChat(ctx, payer, input, nil)
			if tc.name == "revoked" {
				require.ErrorIs(t, e, ErrOrganizationChargeUnconfirmed)
				require.Empty(t, reply.Text)
				status, err := payer.RequestStatus(ctx, 1, input.RequestID)
				require.NoError(t, err)
				require.Equal(t, model.OrganizationChargeSettled, status.State)
				require.EqualValues(t, 5, status.Actual)
				return
			}
			if tc.name == "personal-cache-rule" {
				require.ErrorIs(t, e, model.ErrOrganizationForbidden)
				var w model.OrganizationWallet
				require.NoError(t, db.First(&w).Error)
				require.EqualValues(t, 5000, w.Balance)
				var count int64
				require.NoError(t, db.Model(&model.OrganizationCharge{}).Count(&count).Error)
				require.Zero(t, count)
				return
			}
			if tc.name == "contradiction" || tc.name == "unconfirmed" || tc.name == "overlap" {
				require.ErrorIs(t, e, ErrOrganizationChargeUnconfirmed)
				status, err := payer.RequestStatus(ctx, 1, input.RequestID)
				require.NoError(t, err)
				require.Equal(t, model.OrganizationChargeDispatched, status.State)
				require.Zero(t, status.Actual)
				require.Positive(t, status.Reserved)
				_, err = RunOrganizationOAuthChat(ctx, payer, input, nil)
				require.ErrorIs(t, err, model.ErrOrganizationIdempotencyConflict)
				require.EqualValues(t, 1, calls.Load())
				return
			}
			require.NoError(t, e)
			require.Equal(t, "done", reply.Text)
			want := int64(5)
			if tc.mapping == "terra" {
				var rec model.OrganizationChatRecord
				require.NoError(t, db.First(&rec).Error)
				require.Equal(t, input.Model, rec.Model)
				require.Equal(t, input.RouteVersion, rec.RouteVersion)
				require.Equal(t, 1931, rec.MaxTokens)
				require.EqualValues(t, 2500000, rec.OutputRate)
			}
			if tc.name == "cache" {
				want = 3
				var rec model.OrganizationChatRecord
				require.NoError(t, db.First(&rec).Error)
				require.Equal(t, model.OrganizationCacheUsage{Read: 3, Write: 1}, rec.OrganizationCacheUsage)
				require.Equal(t, "gpt-6-luna", rec.UpstreamModel)
			}
			require.Equal(t, fmt.Sprint(want), reply.Actual)
			status, e := payer.RequestStatus(ctx, 1, input.RequestID)
			require.NoError(t, e)
			require.Equal(t, reply.ChargeID, fmt.Sprint(status.ChargeID))
			require.Equal(t, model.OrganizationChargeSettled, status.State)
			require.EqualValues(t, want, status.Actual)
			_, e = payer.RequestStatus(ctx, 2, input.RequestID)
			require.Error(t, e)
			_, e = payer.RequestStatus(ctx, 1, "invalid")
			require.Error(t, e)
			personal := input
			personal.Model = "personal-only"
			_, e = RunOrganizationOAuthChat(ctx, payer, personal, nil)
			require.Error(t, e)
			_, e = RunOrganizationOAuthChat(ctx, payer, input, nil)
			require.ErrorIs(t, e, model.ErrOrganizationIdempotencyConflict)
			var w model.OrganizationWallet
			require.NoError(t, db.First(&w).Error)
			require.EqualValues(t, 5000-want, w.Balance)
		})
	}
}

func TestOrganizationCacheTariff(t *testing.T) {
	terms := model.OrganizationBillingTerms{InputRate: 50000, OutputRate: 250000, Single: 1000000}
	ch := model.OrganizationChannel{CacheReadRate: 5000, CacheWriteRate: 62500, CacheLongRate: 125000}
	for _, tc := range []struct {
		name    string
		details string
		want    int64
	}{
		{"cold", `{}`, 51},
		{"hit", `{"prompt_tokens_details":{"cached_tokens":1000}}`, 6},
		{"alternate", `{"prompt_cache_hit_tokens":1000,"input_tokens_details":{"cached_tokens":1000}}`, 6},
		{"write aliases", `{"prompt_tokens_details":{"cached_creation_tokens":1000,"cache_write_tokens":1000,"cache_creation_input_tokens":1000}}`, 63},
		{"two lifetimes", `{"prompt_tokens_details":{"cached_tokens":500,"cache_write_tokens_details":{"ttl_30m_tokens":300,"ttl_12h_tokens":200}}}`, 47},
		{"overlap", `{"prompt_tokens_details":{"cached_tokens":1000,"cache_write_tokens":1}}`, 0},
		{"invalid split", `{"prompt_tokens_details":{"cache_write_tokens":2,"cache_write_tokens_details":{"ttl_12h_tokens":3}}}`, 0},
		{"negative", `{"prompt_tokens_details":{"cache_creation_input_tokens":-1}}`, 0},
		{"null", `{"prompt_tokens_details":{"cached_tokens":null}}`, 0},
		{"conflict", `{"prompt_cache_hit_tokens":2,"input_tokens_details":{"cached_tokens":3}}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := organizationUsage{Prompt: 1000}
			err := common.UnmarshalJsonStr(tc.details, &u)
			var cache model.OrganizationCacheUsage
			if err == nil {
				cache, err = u.cacheUsage()
			}
			if tc.want == 0 {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			got, err := organizationChatCost(terms, ch, 1000, 1, cache)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestOrganizationCacheScope(t *testing.T) {
	ch := model.OrganizationChannel{ChannelID: 5, Model: "loxi-fast", Upstream: "gpt-6-luna", Scope: "de30", Key: "fixture"}
	actor := model.OrganizationCharge{OrganizationID: 1, ActorUserID: 9}
	key := func(a model.OrganizationCharge) string {
		k, err := organizationCacheKey(ch, a, 1, true)
		require.NoError(t, err)
		return k
	}
	base := key(actor)
	assert.Equal(t, base, key(actor))
	for _, other := range []model.OrganizationCharge{{OrganizationID: 2, ActorUserID: 9}, {OrganizationID: 1, ActorUserID: 10}, {OrganizationID: 1, ActorUserID: 9, OrganizationKeyID: 4}} {
		assert.NotEqual(t, base, key(other))
	}
	ch.Model = "loxi-default"
	ch.Upstream = "gpt-6.1-terra"
	first := key(actor)
	ch.Model = "loxi-balanced"
	assert.NotEqual(t, first, key(actor))
	base = key(actor)
	ch.Key = "rotated"
	assert.NotEqual(t, base, key(actor))
}
