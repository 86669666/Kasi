package model

import (
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// Keep the routing exclusion independent of OAuth availability. An invalid
// nonempty deployment pin quarantines all channels until configuration is fixed.
func WalletExclusive(id int) bool {
	pin := os.Getenv("OAUTH_EXCLUSIVE_CHANNEL_ID")
	if pin == "" {
		return false
	}
	n, err := strconv.Atoi(pin)
	return err != nil || n <= 0 || strconv.Itoa(n) != pin || n == id
}

var officialKey = regexp.MustCompile(`^sk-[a-zA-Z0-9_-]{1,500}$`)

// No overridden destination, conversion, user-supplied headers or multiple keys.
// The administrator may inspect a disabled channel before enabling it.
func (ch Channel) WalletConfiguration() bool {
	return WalletExclusive(ch.Id) && strconv.Itoa(ch.Id) == os.Getenv("OAUTH_EXCLUSIVE_CHANNEL_ID") && ch.WalletCompatible()
}

// WalletCatalogueCredential only validates the destination and single key.
// It does not establish eligibility for routing or billing.
func WalletCatalogueCredential(baseURL *string, key string) bool {
	return (baseURL == nil || *baseURL == "" || *baseURL == "https://api.openai.com") && officialKey.MatchString(key)
}

func (ch Channel) WalletCompatible() bool {
	if ch.Id <= 0 || !WalletCatalogueCredential(ch.BaseURL, ch.Key) || ch.ChannelInfo.IsMultiKey || ch.Other != "" {
		return false
	}
	for _, s := range []*string{ch.OpenAIOrganization, ch.HeaderOverride, ch.ParamOverride, ch.StatusCodeMapping, ch.ModelMapping, ch.Tag} {
		if s != nil && *s != "" && *s != "{}" {
			return false
		}
	}
	for _, s := range []*string{ch.Setting, &ch.OtherSettings} {
		if s == nil || *s == "" {
			continue
		}
		var settings map[string]any
		if common.UnmarshalStrictObject([]byte(*s), &settings) != nil {
			return false
		}
		for _, v := range settings {
			switch value := v.(type) {
			case bool:
				if value {
					return false
				}
			case string:
				if value != "" {
					return false
				}
			case float64:
				if value != 0 {
					return false
				}
			case []any:
				if len(value) != 0 {
					return false
				}
			case nil:
			default:
				return false
			}
		}
	}
	ch.Status = common.ChannelStatusEnabled
	return personalChatChannel(&ch)
}

// Never resolve this credential from a channel cache. During reservation
// lock the channel and the precise ability in the wallet transaction.
func WalletChannelKey(db *gorm.DB, id int, group, name string, lock bool) (string, error) {
	return walletChannelKey(db, id, group, name, lock, false)
}

func walletChannelKey(db *gorm.DB, id int, group, name string, lock, shared bool) (string, error) {
	query := func() *gorm.DB {
		q := db.Session(&gorm.Session{})
		if lock {
			return lockForUpdate(q)
		}
		return q
	}
	var ch Channel
	if id <= 0 || strings.TrimSpace(group) == "" || name == "" || query().First(&ch, id).Error != nil || ch.Status != common.ChannelStatusEnabled || !ch.walletEligible(shared) || !slices.Contains(ch.GetGroups(), group) || !slices.Contains(ch.GetModels(), name) {
		return "", ErrOAuthGrantInvalid
	}
	var ability Ability
	if query().Where(&Ability{ChannelId: id, Group: group, Model: name, Enabled: true}).Take(&ability).Error != nil || ability.Group != group || ability.Model != name {
		return "", ErrOAuthGrantInvalid
	}
	return ch.Key, nil
}

func ordinaryChannels(db *gorm.DB, column string) *gorm.DB {
	pin := os.Getenv("OAUTH_EXCLUSIVE_CHANNEL_ID")
	if pin == "" {
		return db
	}
	id, _ := strconv.Atoi(pin)
	if id <= 0 || strconv.Itoa(id) != pin {
		return db.Where("1=0")
	}
	return db.Where(column+" <> ?", id)
}

// Shared mode never accepts a pinned channel or a malformed legacy pin.
func (ch Channel) walletEligible(shared bool) bool {
	if shared {
		return os.Getenv("OAUTH_EXCLUSIVE_CHANNEL_ID") == "" && ch.WalletCompatible()
	}
	return ch.WalletConfiguration()
}

// Select from live abilities, not the API key cache. SQL equality alone does
// not establish case-sensitive membership on every supported database.
func PickWalletChannel(db *gorm.DB, group, name string, tried []int) (int, string, error) {
	if group == "" || name == "" || os.Getenv("OAUTH_EXCLUSIVE_CHANNEL_ID") != "" {
		return 0, "", ErrOAuthGrantInvalid
	}
	var abilities []Ability
	if err := db.Where(&Ability{Group: group, Model: name, Enabled: true}).Find(&abilities).Error; err != nil {
		return 0, "", err
	}
	var ids []int
	for _, a := range abilities {
		if a.Enabled && a.Group == group && a.Model == name && !slices.Contains(tried, a.ChannelId) {
			ids = append(ids, a.ChannelId)
		}
	}
	if len(ids) == 0 {
		return 0, "", ErrOAuthGrantInvalid
	}
	var channels []*Channel
	if err := db.Where("id IN ? AND status = ?", ids, common.ChannelStatusEnabled).Find(&channels).Error; err != nil {
		return 0, "", err
	}
	var eligible []*Channel
	for _, ch := range channels {
		if !ch.WalletCompatible() || !slices.Contains(ch.GetGroups(), group) || !slices.Contains(ch.GetModels(), name) {
			continue
		}
		if len(eligible) > 0 {
			if ch.GetPriority() < eligible[0].GetPriority() {
				continue
			}
			if ch.GetPriority() > eligible[0].GetPriority() {
				eligible = nil
			}
		}
		eligible = append(eligible, ch)
	}
	if len(eligible) == 0 {
		return 0, "", ErrOAuthGrantInvalid
	}
	for _, ch := range eligible {
		if ch.GetWeight() < 0 || ch.GetWeight() > common.MaxQuota/len(eligible) {
			return 0, "", ErrOAuthGrantInvalid
		}
	}
	ch, err := PickWeightedChannel(eligible)
	if err != nil {
		return 0, "", err
	}
	return ch.Id, ch.Key, nil
}

// WalletGroupModels reads enabled abilities and compatible channels in bulk.
// Compare exact strings again because some database collations ignore case.
func WalletGroupModels(db *gorm.DB, group string) ([]string, error) {
	if strings.TrimSpace(group) == "" || os.Getenv("OAUTH_EXCLUSIVE_CHANNEL_ID") != "" {
		return nil, ErrOAuthGrantInvalid
	}
	var abilities []Ability
	if err := db.Where(&Ability{Group: group, Enabled: true}).Find(&abilities).Error; err != nil {
		return nil, err
	}
	byID := make(map[int]map[string]bool)
	var ids []int
	for _, a := range abilities {
		if a.Group != group || !a.Enabled || a.ChannelId <= 0 {
			continue
		}
		if byID[a.ChannelId] == nil {
			byID[a.ChannelId] = map[string]bool{}
			ids = append(ids, a.ChannelId)
		}
		byID[a.ChannelId][a.Model] = true
	}
	var names []string
	for batch := range slices.Chunk(ids, 400) {
		var channels []Channel
		if err := db.Where("id IN ? AND status = ?", batch, common.ChannelStatusEnabled).Find(&channels).Error; err != nil {
			return nil, err
		}
		for _, ch := range channels {
			if !ch.WalletCompatible() || !slices.Contains(ch.GetGroups(), group) {
				continue
			}
			for _, name := range ch.GetModels() {
				if byID[ch.Id][name] {
					names = append(names, name)
				}
			}
		}
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}
