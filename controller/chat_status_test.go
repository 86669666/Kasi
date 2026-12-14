package controller

import (
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestPublicDirectChatStatus(t *testing.T) {
	old := setting.Chats
	t.Cleanup(func() { setting.Chats = old })
	require.NoError(t, setting.UpdateChatsByJsonString(`[{"legacy":"https://legacy.example/"},{"query":"direct:https://chat.example.org/?bad-marker"},{"ok":"direct:https://chat.example.org/"},{"auth":"direct:https://bad-marker@chat.example.org/"},{"old":"direct:https://bad-marker.example/"},{"key":"direct:https://chat.example.org/{key}bad-marker"},{"space":"d irect:https://bad-marker/"},{"client":"cherrystudio://providers/api-keys?v=2"}]`))
	for _, origin := range []string{"https://chat.example.org/", "", "https://new.example.org/"} {
		t.Setenv("DIRECT_CHAT_ORIGIN", origin)
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("GET", "/api/status", nil)
		GetStatus(c)
		require.Equal(t, 200, w.Code)
		require.NotContains(t, w.Body.String(), "bad-marker")
		var res struct {
			Data struct {
				Chats []map[string]string `json:"chats"`
			} `json:"data"`
		}
		require.NoError(t, common.Unmarshal(w.Body.Bytes(), &res))
		rows := res.Data.Chats
		require.Len(t, rows, 8)
		require.Equal(t, "https://legacy.example/", rows[0]["legacy"])
		require.Equal(t, "cherrystudio://providers/api-keys?v=2", rows[7]["client"])
		for _, i := range []int{1, 3, 4, 5, 6} {
			require.Empty(t, rows[i])
		}
		if origin == "https://chat.example.org/" {
			require.Equal(t, "direct:"+origin, rows[2]["ok"])
		} else {
			require.Empty(t, rows[2])
		}
	}
	require.Error(t, setting.UpdateChatsByJsonString(`[{"partial":"direct:https://partial.example/"},5]`))
	require.Len(t, setting.Chats, 8)
}
