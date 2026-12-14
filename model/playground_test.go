package model

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestPlaygroundAccessPolicy(t *testing.T) {
	common.OptionMapRWMutex.Lock()
	defer common.OptionMapRWMutex.Unlock()
	old, ready := common.OptionMap, playgroundOptionsReady
	defer func() { common.OptionMap, playgroundOptionsReady = old, ready }()
	common.OptionMap = map[string]string{}
	playgroundOptionsReady = false
	require.False(t, PlaygroundEnabledLocked())
	playgroundOptionsReady = true
	require.True(t, PlaygroundEnabledLocked())
	for _, raw := range []string{"", "null", "{", "{}", `{"chat":null}`, `{"chat":{"enabled":true}}`, `{"chat":{"enabled":false,"playground":true}}`, `{"chat":{"enabled":true,"playground":false}}`, `{"chat":{"enabled":true,"playground":"true"}}`, `{"chat":{"enabled":true,"playground":false,"playground":true}}`, `{"chat":null,"chat":{"enabled":true,"playground":true}}`} {
		common.OptionMap["SidebarModulesAdmin"] = raw
		require.False(t, PlaygroundEnabledLocked(), raw)
	}
	common.OptionMap["SidebarModulesAdmin"] = `{"chat":{"enabled":true,"chat":false,"playground":true}}`
	require.True(t, PlaygroundEnabledLocked())
	playgroundOptionsReady = false
	require.False(t, PlaygroundEnabledLocked())
}
func TestDirectChatOrigin(t *testing.T) {
	const row = `[{"Conversation":"direct:https://chat.example.org/"}]`
	t.Setenv("DIRECT_CHAT_ORIGIN", "")
	require.Error(t, validateOptionValue("Chats", row))
	t.Setenv("DIRECT_CHAT_ORIGIN", "https://chat.example.org/")
	require.NoError(t, validateOptionValue("Chats", row))
	require.NoError(t, validateOptionValue("Chats", `[{"legacy":"https://other.example/{key}"}]`))
	for _, v := range []string{"https://chat.example.org.evil/", "https://user@chat.example.org/", "https://chat.example.org/?", "https://chat.example.org/#", "https://chat.example.org/{key}", "https://chat.example.org:443/", "https://chat.example.org/ "} {
		require.Error(t, validateOptionValue("Chats", `[{"Conversation":"direct:`+v+`"}]`))
	}
}
