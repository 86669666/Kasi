package model

import (
	"os"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// Organization channels live only in the operator-mounted private file. Their
// IDs are scoped to the organization policy, never resolved in the relay pool.
type OrganizationChannel struct {
	OrganizationID int64                  `json:"organization_id"`
	ChannelID      int64                  `json:"channel_id"`
	Model          string                 `json:"model"`
	Upstream       string                 `json:"upstream"`
	BaseURL        string                 `json:"base_url"`
	Key            string                 `json:"key"`
	Scope          string                 `json:"cache_namespace"`
	CacheReadRate  int64                  `json:"cache_read_rate"`
	CacheWriteRate int64                  `json:"cache_write_rate"`
	CacheLongRate  int64                  `json:"cache_12h_rate"`
	Text           *organizationTextGrant `json:"oauth_text,omitempty"`
}

type OrganizationTextRoute struct {
	Model   string `json:"model"`
	Version string `json:"route_version"`
}
type organizationTextGrant struct {
	PolicyID   int64    `json:"policy_id"`
	Members    []int    `json:"members"`
	Aliases    []string `json:"aliases"`
	InputRate  int64    `json:"input_rate"`
	OutputRate int64    `json:"output_rate"`
}
type organizationTextSelection struct {
	OrganizationTextRoute
	Channel OrganizationChannel
}

func organizationChannels() ([]OrganizationChannel, error) {
	path := os.Getenv("ORGANIZATION_CHANNELS_FILE")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 1<<20 {
		return nil, ErrOrganizationForbidden
	}
	data, err := os.ReadFile(path)
	var config struct {
		Channels []OrganizationChannel `json:"channels"`
	}
	if err != nil || common.UnmarshalStrictObject(data, &config) != nil {
		return nil, ErrOrganizationForbidden
	}

	keys := map[string]bool{}
	for _, ch := range config.Channels {
		if ch.Key == "" || strings.ContainsAny(ch.Key, " \r\n\t") || keys[ch.Key] {
			return nil, ErrOrganizationForbidden
		}
		keys[ch.Key] = true
	}
	return config.Channels, nil
}
func (ch OrganizationChannel) validRates() bool {
	return billingIdentifier.MatchString(ch.Upstream) && billingIdentifier.MatchString(ch.Scope) &&
		min(ch.CacheReadRate, ch.CacheWriteRate, ch.CacheLongRate) > 0 && max(ch.CacheReadRate, ch.CacheWriteRate, ch.CacheLongRate) <= common.MaxWalletQuota
}

func LoadOrganizationChannel(p OrganizationBillingPolicy) (OrganizationChannel, error) {
	channels, err := organizationChannels()
	if err != nil {
		return OrganizationChannel{}, err
	}
	var selected OrganizationChannel
	for _, ch := range channels {
		if ch.OrganizationID != p.OrganizationID || ch.ChannelID != p.ChannelID {
			continue
		}
		if selected.Key != "" || ch.Model != p.Model || !ch.validRates() {
			return OrganizationChannel{}, ErrOrganizationForbidden
		}
		selected = ch
	}
	if selected.Key == "" {
		return selected, ErrOrganizationForbidden
	}
	return selected, nil
}

// The operator grants specific aliases to a member under one existing policy.
// Neither the OAuth caller nor the personal model catalogue supplies prices.
func organizationTextRoutes(p OrganizationBillingPolicy, uid int) ([]organizationTextSelection, error) {
	channels, err := organizationChannels()
	if err != nil {
		return nil, err
	}
	var out []organizationTextSelection
	seen := map[string]bool{}
	ids := map[int64]bool{}
	for _, ch := range channels {
		if ch.OrganizationID != p.OrganizationID {
			continue
		}
		if ids[ch.ChannelID] {
			return nil, ErrOrganizationForbidden
		}
		ids[ch.ChannelID] = true
		t := ch.Text
		if t == nil || t.PolicyID != p.ID || !slices.Contains(t.Members, uid) {
			continue
		}
		if len(t.Aliases) == 0 || ch.ChannelID <= 0 || !ch.validRates() || min(t.InputRate, t.OutputRate) <= 0 || max(t.InputRate, t.OutputRate) > common.MaxWalletQuota {
			return nil, ErrOrganizationForbidden
		}
		for _, alias := range t.Aliases {
			target := map[string]string{"loxi-fast": "gpt-6-luna", "loxi-default": "gpt-6.1-terra", "loxi-balanced": "gpt-6.1-terra", "loxi-reasoning": "gpt-6.2-sol"}[alias]
			if target != ch.Upstream || seen[alias] || alias == p.Model {
				return nil, ErrOrganizationForbidden
			}
			seen[alias] = true
			route := ch
			route.Model = alias
			data, e := common.Marshal([]any{"org-text-v1", uid, p.ID, route})
			if e != nil {
				return nil, e
			}
			version := common.GenerateHMACWithKey([]byte(ch.Key), string(data))
			out = append(out, organizationTextSelection{OrganizationTextRoute{alias, version}, route})
		}
	}
	return out, nil
}

func resolveOrganizationText(p OrganizationBillingPolicy, uid int, alias, version string) (OrganizationChannel, error) {
	routes, err := organizationTextRoutes(p, uid)
	if err != nil {
		return OrganizationChannel{}, err
	}
	for _, r := range routes {
		if r.Model == alias && r.Version == version {
			return r.Channel, nil
		}
	}
	return OrganizationChannel{}, ErrOrganizationForbidden
}

// Never send with a credential already provisioned to a personal channel,
// including disabled channels and individual entries of a multi-key pool.
func (ch OrganizationChannel) checkCredential(tx *gorm.DB) error {
	var channels []Channel
	if err := tx.Select("Key").Find(&channels).Error; err != nil {
		return err
	}
	for _, personal := range channels {
		if strings.TrimSpace(personal.Key) == ch.Key {
			return ErrOrganizationForbidden
		}
		for _, key := range personal.GetKeys() {
			var decoded string
			if strings.TrimSpace(key) == ch.Key || (strings.HasPrefix(key, "\"") && common.UnmarshalJsonStr(key, &decoded) == nil && strings.TrimSpace(decoded) == ch.Key) {
				return ErrOrganizationForbidden
			}
		}
	}
	return nil
}
