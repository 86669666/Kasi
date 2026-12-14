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
	if ch.Id <= 0 || strconv.Itoa(ch.Id) != os.Getenv("OAUTH_EXCLUSIVE_CHANNEL_ID") || !officialKey.MatchString(ch.Key) || ch.ChannelInfo.IsMultiKey || ch.Other != "" {
		return false
	}
	if ch.BaseURL != nil && *ch.BaseURL != "" && *ch.BaseURL != "https://api.openai.com" {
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
	if lock {
		db = lockForUpdate(db)
	}
	var ch Channel
	if id <= 0 || strings.TrimSpace(group) == "" || name == "" || db.Session(&gorm.Session{}).First(&ch, id).Error != nil || ch.Status != common.ChannelStatusEnabled || !ch.WalletConfiguration() || !slices.Contains(ch.GetGroups(), group) || !slices.Contains(ch.GetModels(), name) {
		return "", ErrOAuthGrantInvalid
	}
	var ability Ability
	if db.Where(&Ability{ChannelId: id, Group: group, Model: name, Enabled: true}).Take(&ability).Error != nil || ability.Group != group || ability.Model != name {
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
