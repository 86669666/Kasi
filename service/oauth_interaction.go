package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

// This policy is local. Hydra must still ask our bridge for both decisions.
type firstPartyPolicy struct {
	Issuer       string `json:"issuer"`
	ClientID     string `json:"client_id"`
	Redirect     string `json:"redirect_uri"`
	Skip         bool   `json:"skip_consent"`
	Inference    bool   `json:"allow_inference"`
	Organization bool   `json:"allow_organization,omitempty"`
	Refresh      bool   `json:"allow_refresh,omitempty"`
}

func (b *OAuthProviderBridge) configureFirstParty(raw string) error {
	if raw == "" {
		return nil
	}
	var f firstPartyPolicy
	if b == nil || b.public == nil || common.UnmarshalStrictObject([]byte(raw), &f) != nil || f.Organization && (!f.Skip || !f.Inference) || f.Issuer != b.resource.issuer || !slices.Contains(b.resource.clients, f.ClientID) {
		return ErrOAuthProviderConfiguration
	}
	u, err := url.Parse(f.Redirect)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.ContainsAny(f.Redirect, "*?#") || u.String() != f.Redirect {
		return ErrOAuthProviderConfiguration
	}
	b.public.firstParty = f
	return nil
}

func (p *OAuthPublic) clientPolicy(id string) string {
	if !p.firstParty.Skip || id != p.firstParty.ClientID {
		return p.policyHash()
	}
	data, _ := common.Marshal(p.firstParty)
	if p.managed != nil {
		policy, _ := common.Marshal(p.managed)
		data = append(data, policy...)
	}
	return digestOAuth(p.policyHash() + "|first-party|" + string(data))
}

// Explicit reauthentication requires the public bridge to issue and check
// the login proof, including when automatic consent is disabled.
func (p *OAuthPublic) acceptsPrompt(q url.Values, client *oauthProviderClient) bool {
	if !q.Has("prompt") {
		return true
	}
	if len(q["prompt"]) != 1 {
		return false
	}
	switch q.Get("prompt") {
	case "consent":
		return true
	case "login":
		return p != nil && client != nil && client.ID == p.firstParty.ClientID && slices.Equal(client.Redirects, []string{p.firstParty.Redirect}) && p.firstParty.ClientID != "" && q.Get("client_id") == p.firstParty.ClientID && q.Get("redirect_uri") == p.firstParty.Redirect && validOAuthProviderCapability(q.Get("nonce")) && slices.Contains(strings.Fields(q.Get("scope")), "openid")
	default:
		return false
	}
}

func (p *OAuthPublic) automatic(client *oauthProviderClient, q url.Values) bool {
	f := p.firstParty
	if !f.Skip || client.ID != f.ClientID || q.Get("prompt") == "consent" {
		return false
	}
	if client.SkipConsent || client.SubjectType != "public" || client.Method == nil || *client.Method != "none" || !slices.Equal(client.Redirects, []string{f.Redirect}) || q.Get("redirect_uri") != f.Redirect || client.Audience == nil || !slices.Equal(*client.Audience, []string{p.bridge.resource.audience}) || client.Scope == nil || !validOAuthProviderCapability(q.Get("nonce")) {
		return false
	}
	allowed := []string{"openid", "profile", "email", "models:read", "inference:write", "balance:read", "usage:read"}
	if f.Organization && f.Inference {
		allowed = append(allowed, OAuthOrganizationInference)
	}
	if f.Refresh {
		allowed = append(allowed, "offline_access")
	}
	reg := strings.Fields(*client.Scope)
	for _, scope := range reg {
		if !slices.Contains(allowed, scope) {
			return false
		}
	}
	requested := strings.Fields(q.Get("scope"))
	if slices.Contains(requested, OAuthOrganizationInference) && (!slices.Contains(requested, OAuthInferenceWrite) || !slices.Contains(requested, OAuthModelsRead)) {
		return false
	}
	for _, scope := range requested {
		if !slices.Contains(reg, scope) || scope == OAuthInferenceWrite && !f.Inference {
			return false
		}
	}
	return slices.Contains(requested, "openid") && slices.Contains(requested, "profile")
}

// Only signed hashes cross the browser. A fresh login binds the original
// challenge before MFA, and both verifier resumes preserve the initial expiry.
const interactionCookie = "__Host-newapi-oauth-interaction"

type oauthInteraction struct {
	Stage, Capability, Request, Policy, Actor string
	Expires                                   int64
	Automatic                                 bool
}
type interactionKey struct{}

func digestOAuth(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
func interactionRequest(q url.Values) string {
	v := url.Values{}
	for k, x := range q {
		if k != "login_verifier" && k != "consent_verifier" {
			v[k] = x
		}
	}
	return digestOAuth(v.Encode())
}
func interactionActor(a AuthIdentity) string {
	return digestOAuth(fmt.Sprintf("%d/%s/%d/%d", a.UserID, a.SessionID, a.SessionVersion, a.UserAuthVersion))
}
func (s oauthInteraction) cookie() *http.Cookie {
	c := &http.Cookie{Name: interactionCookie, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: -1}
	if s.Expires > time.Now().Unix() {
		data, _ := common.Marshal(s)
		msg := base64.RawURLEncoding.EncodeToString(data)
		c.Value = msg + "." + common.GenerateHMAC("oauth-interaction/v1/"+msg)
		c.MaxAge = int(s.Expires - time.Now().Unix())
	}
	return c
}
func readInteraction(r *http.Request) oauthInteraction {
	cs := r.CookiesNamed(interactionCookie)
	if len(cs) != 1 || len(cs[0].Value) > 2048 {
		return oauthInteraction{}
	}
	msg, mac, ok := strings.Cut(cs[0].Value, ".")
	if !ok || !hmac.Equal([]byte(mac), []byte(common.GenerateHMAC("oauth-interaction/v1/"+msg))) {
		return oauthInteraction{}
	}
	data, err := base64.RawURLEncoding.DecodeString(msg)
	var s oauthInteraction
	if err != nil || common.UnmarshalStrictObject(data, &s) != nil || s.Expires <= time.Now().Unix() {
		return oauthInteraction{}
	}
	return s
}
func WithOAuthInteraction(r *http.Request) context.Context {
	return context.WithValue(r.Context(), interactionKey{}, readInteraction(r))
}
func ClearOAuthInteraction(w http.ResponseWriter) { http.SetCookie(w, oauthInteraction{}.cookie()) }
func PasswordInteraction(r *http.Request) string {
	s := readInteraction(r)
	if s.Stage != "password" || len(r.Header.Values("X-OAuth-Login")) != 1 || s.Capability != r.Header.Get("X-OAuth-Login") {
		return ""
	}
	return digestOAuth(s.cookie().Value)
}
func (b *AuthBundle) FinishOAuthLogin(w http.ResponseWriter, r *http.Request, primary string) {
	if b.interaction != "" {
		primary = b.interaction
	}
	s := readInteraction(r)
	if s.Stage != "password" || primary == "" || primary != digestOAuth(s.cookie().Value) {
		return
	}
	s.Stage = "login"
	s.Actor = interactionActor(b.loginIdentity)
	http.SetCookie(w, s.cookie())
}
func (p *OAuthPublic) bindInteraction(out *OAuthPublicResponse, r *http.Request, q url.Values, target *url.URL, automatic bool, actor AuthIdentity) error {
	v := target.Query()
	policy := p.clientPolicy(q.Get("client_id"))
	request := interactionRequest(q)
	if ch := v.Get("login_challenge"); ch != "" && !q.Has("login_verifier") && !q.Has("consent_verifier") {
		stage := "login"
		hint := "first_party"
		if q.Get("prompt") == "login" {
			stage = "password"
			hint = "login"
		}
		s := oauthInteraction{Stage: stage, Capability: digestOAuth(ch), Request: request, Policy: policy, Expires: time.Now().Add(10 * time.Minute).Unix(), Automatic: automatic}
		out.Cookies = append(out.Cookies, s.cookie())
		v.Set("interaction", hint)
		target.RawQuery = v.Encode()
		out.Location = target.String()
		return nil
	}
	s := readInteraction(r)
	if s.Request != request || s.Policy != policy || s.Actor != interactionActor(actor) || s.Automatic != automatic || s.Stage != "resume" || s.Capability != digestOAuth(q.Get("login_verifier")) || !q.Has("login_verifier") || v.Get("consent_challenge") == "" {
		return ErrOAuthProviderDenied
	}
	s.Stage = "consent"
	s.Capability = digestOAuth(v.Get("consent_challenge"))
	out.Cookies = append(out.Cookies, s.cookie())
	return nil
}
func (p *OAuthPublic) checkInteraction(ctx context.Context, req *oauthProviderRequest, challenge string, client *oauthProviderClient) error {
	q := req.query
	if q.Get("prompt") != "login" && (!p.firstParty.Skip || client.ID != p.firstParty.ClientID || q.Get("prompt") == "consent") {
		return nil
	}
	live, err := p.client(ctx, client.ID)
	if err != nil {
		return err
	}
	auto := p.automatic(live, q)
	if !auto && q.Get("prompt") != "login" {
		return nil
	}
	s, _ := ctx.Value(interactionKey{}).(oauthInteraction)
	a := req.binding.Identity
	if !slices.Equal(live.Redirects, client.Redirects) || !sameOAuthProviderSet(strings.Fields(*live.Scope), strings.Fields(*client.Scope)) || !sameOAuthProviderSet(*live.Audience, *client.Audience) || s.Expires <= time.Now().Unix() || s.Stage != req.binding.Phase || s.Capability != digestOAuth(challenge) || s.Request != interactionRequest(q) || s.Policy != p.clientPolicy(client.ID) || s.Automatic != auto || (s.Stage == "consent" || q.Get("prompt") == "login") && s.Actor != interactionActor(a) {
		return ErrOAuthProviderDenied
	}
	req.interaction = s
	req.binding.Automatic = auto
	req.binding.PolicyHash = s.Policy
	return nil
}

// A verifier issued for an interaction cannot be presented as an ordinary
// resume, even after config or registration changes. Authorization codes
// retain the standard redirect-only binding for the token endpoint.
func verifierRedirectHash(issuer string, q url.Values, interactive bool, policy string) string {
	if !interactive {
		return model.OAuthArtifactRef(issuer, "redirect", q.Get("redirect_uri"))
	}
	return model.OAuthArtifactRef(issuer, "interaction-redirect/v1", policy+"|"+interactionRequest(q))
}

// FirstPartyLoginRequest requires the original browser interaction and an
// explicit same-origin request. prompt=login still requires a fresh password.
func FirstPartyLoginRequest(r *http.Request) bool {
	p := CurrentOAuthProviderBridge().Public()
	if p == nil || r.Method != http.MethodPost || r.Header.Get("Origin") == "" || !p.ProviderRequestAllowed(r) {
		return false
	}
	s := readInteraction(r)
	return s.Automatic && s.Stage == "login" && s.Policy == p.clientPolicy(p.firstParty.ClientID) && len(r.Header.Values("X-OAuth-Continue")) == 1 && s.Capability != "" && s.Capability == r.Header.Get("X-OAuth-Continue")
}

// External sign-in replaces the document. Keep the original challenge only
// in this process, indexed by the single-use provider state and signed cookie.
// Eviction or a process restart cannot authorize a different interaction.
type loginReturn struct {
	challenge, binding string
	expires            int64
}

var loginReturns = struct {
	sync.Mutex
	pending map[string]loginReturn
}{pending: make(map[string]loginReturn)}

func ValidLoginReturn(r *http.Request, challenge string) bool {
	return len(challenge) > 0 && len(challenge) <= 16384 && FirstPartyLoginRequest(r) && digestOAuth(challenge) == r.Header.Get("X-OAuth-Continue")
}

func RememberLoginReturn(r *http.Request, state, challenge string) {
	if !ValidLoginReturn(r, challenge) {
		return
	}
	s := readInteraction(r)

	loginReturns.Lock()
	defer loginReturns.Unlock()
	now := time.Now().Unix()
	for key, item := range loginReturns.pending {
		if item.expires <= now {
			delete(loginReturns.pending, key)
		}
	}
	if len(loginReturns.pending) < 512 {
		loginReturns.pending[digestOAuth(state)] = loginReturn{challenge, digestOAuth(s.cookie().Value), s.Expires}
	}
}

// Called only after successful provider authentication and state consumption.
func TakeLoginReturn(r *http.Request, state string) string {
	key := digestOAuth(state)
	loginReturns.Lock()
	item, ok := loginReturns.pending[key]
	delete(loginReturns.pending, key)
	loginReturns.Unlock()
	if !ok || item.expires <= time.Now().Unix() || r.Header.Get("Sec-Fetch-Site") != "same-origin" {
		return ""
	}
	s := readInteraction(r)
	if s.Stage != "login" || !s.Automatic || digestOAuth(s.cookie().Value) != item.binding {
		return ""
	}
	return item.challenge
}
