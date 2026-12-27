package model

import (
	"os"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// Organization channels live only in the operator-mounted private file. Their
// IDs are scoped to the organization policy, never resolved in the relay pool.
type OrganizationChannel struct {
	OrganizationID int64  `json:"organization_id"`
	ChannelID      int64  `json:"channel_id"`
	Model          string `json:"model"`
	Upstream       string `json:"upstream"`
	BaseURL        string `json:"base_url"`
	Key            string `json:"key"`
	Scope          string `json:"cache_namespace"`
	CacheReadRate  int64  `json:"cache_read_rate"`
	CacheWriteRate int64  `json:"cache_write_rate"`
	CacheLongRate  int64  `json:"cache_12h_rate"`
}

func LoadOrganizationChannel(p OrganizationBillingPolicy) (OrganizationChannel, error) {
	var denied OrganizationChannel
	path := os.Getenv("ORGANIZATION_CHANNELS_FILE")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 1<<20 {
		return denied, ErrOrganizationForbidden
	}
	data, err := os.ReadFile(path)
	var config struct {
		Channels []OrganizationChannel `json:"channels"`
	}
	if err != nil || common.UnmarshalStrictObject(data, &config) != nil {
		return denied, ErrOrganizationForbidden
	}
	var selected OrganizationChannel
	keys := map[string]bool{}
	for _, ch := range config.Channels {
		if ch.Key == "" || strings.ContainsAny(ch.Key, " \r\n\t") || keys[ch.Key] {
			return denied, ErrOrganizationForbidden
		}
		keys[ch.Key] = true
		if ch.OrganizationID != p.OrganizationID || ch.ChannelID != p.ChannelID {
			continue
		}
		if selected.Key != "" || ch.Model != p.Model || !billingIdentifier.MatchString(ch.Upstream) || !billingIdentifier.MatchString(ch.Scope) ||
			min(ch.CacheReadRate, ch.CacheWriteRate, ch.CacheLongRate) <= 0 || max(ch.CacheReadRate, ch.CacheWriteRate, ch.CacheLongRate) > common.MaxWalletQuota {
			return denied, ErrOrganizationForbidden
		}
		selected = ch
	}
	if selected.Key == "" {
		return denied, ErrOrganizationForbidden
	}
	return selected, nil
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
