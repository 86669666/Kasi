package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
)

const (
	OAuthModelsRead                 = "models:read"
	OAuthInferenceWrite             = "inference:write"
	VerificationScopeOAuthInference = "oauth.inference.authorize"
)

func personalScopes(scopes []string) bool {
	return slices.Contains(scopes, OAuthModelsRead) || slices.Contains(scopes, OAuthInferenceWrite)
}

// A configured list bounds the client-visible catalogue. A separate, positive
// per-request cap is necessary for paid requests. The preview binds both.
func (p *OAuthPublic) configurePersonal(config OAuthPublicConfig) error {
	if config.PersonalModels == "" && config.PersonalMaxQuota == "" {
		return nil
	}
	for _, name := range strings.Split(config.PersonalModels, ",") {
		if name == "" || name != strings.TrimSpace(name) || slices.Contains(p.personalModels, name) {
			return ErrOAuthProviderConfiguration
		}
		p.personalModels = append(p.personalModels, name)
	}
	slices.Sort(p.personalModels)
	if config.PersonalMaxQuota != "" {
		n, err := strconv.Atoi(config.PersonalMaxQuota)
		if err != nil || n <= 0 || n > common.MaxQuota {
			return ErrOAuthProviderConfiguration
		}
		p.personalMaxQuota = n
	}
	return nil
}

// ValidateOAuthPersonalRevocation runs after the grant and session stores are
// bound, before listening. Personal spending must not start on an installation
// where the existing application-revocation transaction cannot verify history.
func ValidateOAuthPersonalRevocation(ctx context.Context) error {
	p := CurrentOAuthProviderBridge().Public()
	if p == nil || p.personalMaxQuota == 0 {
		return nil
	}
	if !model.OAuthCleanupReady() {
		return ErrOAuthResourceUnavailable
	}
	return model.ValidateOAuthDerivedTokenStore(ctx)
}

func (p *OAuthPublic) validPersonalRegistration(scopes, audience []string) bool {
	if !personalScopes(scopes) {
		return true
	}
	return len(p.personalModels) > 0 && len(audience) == 1 && audience[0] == p.bridge.resource.audience &&
		slices.Contains(scopes, "openid") && !slices.Contains(scopes, "tokens:write") &&
		(!slices.Contains(scopes, OAuthInferenceWrite) || p.personalMaxQuota > 0)
}

func validPersonalCallback(client *oauthProviderClient, q url.Values) bool {
	if !personalScopes(strings.Fields(*client.Scope)) {
		return true
	}
	scopes := strings.Fields(q.Get("scope"))
	return slices.Contains(client.Redirects, q.Get("redirect_uri")) && slices.Contains(scopes, "openid") && validOAuthProviderCapability(q.Get("nonce"))
}

type OAuthInferenceConsent struct {
	ClientID   string   `json:"client_id"`
	ConsentRef string   `json:"consent_ref"`
	Scopes     []string `json:"scopes"`
}

func (v *OAuthInferenceConsent) normalize() bool {
	ref, err := hex.DecodeString(v.ConsentRef)
	if err != nil || len(ref) != sha256.Size || !validOAuthClientIDProof(v.ClientID) ||
		!slices.Contains(v.Scopes, OAuthInferenceWrite) || slices.Contains(v.Scopes, "tokens:write") {
		return false
	}
	slices.Sort(v.Scopes)
	for i, s := range v.Scopes {
		if !slices.Contains(oauthPublicScopes, s) || i > 0 && v.Scopes[i-1] == s {
			return false
		}
	}
	return true
}

// The one-time preview already binds the session, original request and policy.
func inferenceRef(preview string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte("oauth.inference.v1\x00"+preview)))
}

func verifyInferenceConsent(actor AuthIdentity, clientID string, in OAuthProviderDecision) bool {
	if in.InferenceProof == "" {
		return false
	}
	data, err := common.Marshal(OAuthInferenceConsent{clientID, inferenceRef(in.PreviewToken), in.SelectedScopes})
	if err != nil {
		return false
	}
	_, err = ConsumeOperationProof(in.InferenceProof, actor, VerificationOperation{Scope: VerificationScopeOAuthInference, Context: data})
	return err == nil
}

// Recheck the actual bearer, exact local grant, and current client registration.
// A model-list grant is never a payment credential.
func (a *OAuthUserInfoAccess) PersonalUser(ctx context.Context, scope string) (*model.UserBase, error) {
	return a.grantedUser(ctx, scope, true)
}
func (a *OAuthUserInfoAccess) grantedUser(ctx context.Context, scope string, personal bool) (*model.UserBase, error) {
	if a == nil || a.resource == nil || !a.resource.grantsRequired || a.identity.grantID == "" || (scope != OAuthModelsRead && scope != OAuthInferenceWrite) {
		return nil, ErrOAuthInvalidToken
	}
	if !slices.Contains(a.identity.scopes, scope) {
		return nil, ErrOAuthInsufficientScope
	}
	public := CurrentOAuthProviderBridge().Public()
	if !public.Available() || public.bridge.resource != a.resource {
		return nil, ErrOAuthResourceUnavailable
	}
	client, err := public.client(ctx, a.identity.clientID)
	if err != nil {
		return nil, err
	}
	if public.managed != nil && !slices.Equal(client.Redirects, []string{public.firstParty.Redirect}) {
		return nil, ErrOAuthInvalidToken
	}
	registered := strings.Fields(*client.Scope)
	for _, s := range a.identity.scopes {
		if !slices.Contains(registered, s) {
			return nil, ErrOAuthInvalidToken
		}
	}
	user, err := a.currentGrantUser(ctx)
	if err != nil {
		return nil, err
	}
	if personal && (user.Group == "" || user.Group == "auto") {
		return nil, ErrOAuthInsufficientScope
	}
	return user.ToBaseUser(), nil
}

func (p *OAuthPublic) policyHash() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(p.bridge.policy)))
}

func (p *OAuthPublic) PersonalModels(ctx context.Context, group string) ([]string, error) {
	if !p.Available() {
		return nil, ErrOAuthResourceUnavailable
	}
	enabled, err := model.PersonalChatModels(ctx, group, p.personalModels)
	if err != nil {
		return nil, ErrOAuthResourceUnavailable
	}
	names := make([]string, 0)
	ratio, ok := ratio_setting.GetGroupGroupRatio(group, group)
	if !ok {
		ratio = ratio_setting.GetGroupRatio(group)
	}
	for _, name := range p.personalModels {
		if !slices.Contains(enabled, name) || billing_setting.GetBillingMode(name) == billing_setting.BillingModeTieredExpr {
			continue
		}
		price, ok := ratio_setting.GetModelPrice(name, false)
		if !ok || price <= 0 || ratio <= 0 {
			continue
		}
		q, err := common.QuotaFromFloatStrict(price * common.QuotaPerUnit * ratio)
		if err == nil && q > 0 && (p.personalMaxQuota == 0 || q <= p.personalMaxQuota) {
			names = append(names, name)
		}
	}
	return names, nil
}

func (a *OAuthUserInfoAccess) OrganizationAccess(ctx context.Context) (*model.OrganizationOAuthAccess, error) {
	p := CurrentOAuthProviderBridge().Public()
	if a == nil || !p.Available() || !p.firstParty.Organization || !p.firstParty.Skip || !p.firstParty.Inference || p.firstParty.ClientID != a.identity.clientID || p.firstParty.Issuer != a.identity.issuer || !slices.Contains(a.identity.scopes, OAuthOrganizationInference) || !slices.Contains(a.identity.scopes, OAuthModelsRead) {
		return nil, ErrOAuthInsufficientScope
	}
	// Verify the same client and current user grant. Personal groups and catalogues do not authorize organization spending.
	if _, err := a.grantedUser(ctx, OAuthInferenceWrite, false); err != nil {
		return nil, err
	}
	return &model.OrganizationOAuthAccess{Claims: oauthGrantClaims(a.identity, false), Revision: a.identity.grantRevision, PolicyHash: p.clientPolicy(a.identity.clientID), MaxQuota: int64(common.MaxQuota)}, nil
}
