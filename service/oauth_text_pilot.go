package service

import (
	"encoding/hex"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"os"
)

var pilotCapability string

// InitOAuthTextPilot runs only during startup. The dedicated gateway holds
// an internal capability, never the provider key or a real channel credential.
func InitOAuthTextPilot() error {
	if os.Getenv("OAUTH_TEXT_PILOT") == "" {
		return nil
	}
	b := CurrentOAuthProviderBridge()
	if os.Getenv("OAUTH_TEXT_PILOT") != "single" || b == nil || b.public == nil || b.public.firstParty.Skip || b.attestor == nil || b.resource.firstKeyIssuer == nil || !b.RevocationEnabled() || os.Getenv("OAUTH_CLEANUP_WORKER_ENABLED") != "true" {
		return ErrOAuthProviderConfiguration
	}
	raw, err := os.ReadFile("/pilot/policy.json")
	var p model.OAuthTextPilot
	if err != nil || common.UnmarshalStrictObject(raw, &p) != nil || p.Issuer != b.resource.issuer || len(b.resource.clients) != 1 || b.resource.clients[0] != p.ClientID {
		return ErrOAuthProviderConfiguration
	}
	cap, err := os.ReadFile("/pilot/capability")
	if err != nil || len(cap) != 64 {
		return ErrOAuthProviderConfiguration
	}
	if _, err = hex.DecodeString(string(cap)); err != nil {
		return ErrOAuthProviderConfiguration
	}
	p.PolicyHash = b.public.clientPolicy(p.ClientID)
	if err = model.InstallOAuthTextPilot(p); err != nil {
		return err
	}
	pilotCapability = string(cap)
	return nil
}

func pilotScopes(scopes []string) bool {
	return sameOAuthProviderSet(scopes, []string{"openid", "profile", "email", "balance:read", "tokens:write"})
}
