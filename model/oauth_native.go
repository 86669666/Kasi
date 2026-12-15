package model

import (
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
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

// Old pinned installations used a fixed-destination socket. Scope this
// credential check to that explicit pin. Shared requests use native adapters.
func (ch Channel) WalletConfiguration() bool {
	return ch.Id > 0 && strconv.Itoa(ch.Id) == os.Getenv("OAUTH_EXCLUSIVE_CHANNEL_ID") &&
		ch.Type == constant.ChannelTypeOpenAI && !ch.ChannelInfo.IsMultiKey &&
		(ch.BaseURL == nil || *ch.BaseURL == "" || *ch.BaseURL == "https://api.openai.com") && ch.GetSetting().Proxy == "" && officialKey.MatchString(ch.Key)
}

// Never resolve this credential from a channel cache. During reservation
// lock the channel and the precise ability in the wallet transaction.
func WalletChannelKey(db *gorm.DB, id int, group, name string, lock bool) (string, error) {
	return walletChannelKey(db, id, group, name, lock, false)
}

func walletChannelKey(db *gorm.DB, id int, group, name string, lock, shared bool, selected ...string) (string, error) {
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
	if shared && ch.ChannelInfo.IsMultiKey && len(selected) == 1 {
		for i, k := range ch.GetKeys() {
			status, ok := ch.ChannelInfo.MultiKeyStatusList[i]
			if k == selected[0] && (!ok || status == common.ChannelStatusEnabled) {
				return k, nil
			}
		}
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
		return os.Getenv("OAUTH_EXCLUSIVE_CHANNEL_ID") == ""
	}
	return ch.WalletConfiguration()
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
			if !slices.Contains(ch.GetGroups(), group) {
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
