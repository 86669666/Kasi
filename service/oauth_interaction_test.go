package service

import (
	"github.com/QuantumNous/new-api/setting/system_setting"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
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
