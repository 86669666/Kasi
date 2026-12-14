package model

import (
	"net/url"
	"os"
	"strings"
	"unicode"

	"github.com/QuantumNous/new-api/common"
)

// Protected by OptionMapRWMutex. Missing data during a failed load isn't a default.
var playgroundOptionsReady bool

// PlaygroundEnabledLocked is shared by status and the relay gate.
// The caller holds OptionMapRWMutex for reading.
func PlaygroundEnabledLocked() bool {
	if !playgroundOptionsReady {
		return false
	}
	raw, configured := common.OptionMap["SidebarModulesAdmin"]
	if !configured {
		return true
	}
	sections, err := common.DecodeRawJSONObject([]byte(raw))
	if err != nil {
		return false
	}
	chat, err := common.DecodeRawJSONObject(sections["chat"])
	return err == nil && string(chat["enabled"]) == "true" && string(chat["playground"]) == "true"
}

// DirectChatOrigin pins direct navigation independently of editable templates.
func DirectChatOrigin() string {
	raw := os.Getenv("DIRECT_CHAT_ORIGIN")
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || raw != "https://"+u.Hostname()+"/" || strings.ContainsAny(raw, "{}%\\") {
		return ""
	}
	return raw
}

// Malformed direct attempts must not become public legacy templates.
func safeChatRow(row map[string]string, origin string) bool {
	for _, value := range row {
		folded := strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) || r == '\ufeff' || unicode.IsControl(r) {
				return -1
			}
			return unicode.ToLower(r)
		}, value)
		if strings.HasPrefix(folded, "direct:") && (origin == "" || value != "direct:"+origin || len(row) != 1) {
			return false
		}
	}
	return true
}

// Preserve array indices used by existing /chat/:id links.
func PublicChatPresets(rows []map[string]string, origin string) []map[string]string {
	if rows == nil {
		return nil
	}
	visible := make([]map[string]string, len(rows))
	for i, row := range rows {
		if safeChatRow(row, origin) {
			visible[i] = row
		} else {
			visible[i] = map[string]string{}
		}
	}
	return visible
}

func validateDirectChats(raw string) error {
	var rows []map[string]string
	if common.UnmarshalJsonStr(raw, &rows) != nil {
		return common.NewMessage("Invalid parameters")
	}
	origin := DirectChatOrigin()
	for _, row := range rows {
		if !safeChatRow(row, origin) {
			return common.NewMessage("Invalid parameters")
		}
	}
	return nil
}
