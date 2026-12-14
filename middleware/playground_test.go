package middleware

import (
	"github.com/QuantumNous/new-api/i18n"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestPlaygroundAccessBeforeDistribution(t *testing.T) {
	require.NoError(t, i18n.Init())
	common.OptionMapRWMutex.Lock()
	old := common.OptionMap
	common.OptionMap = map[string]string{"SidebarModulesAdmin": `{"chat":{"enabled":true,"playground":false}}`}
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() { common.OptionMapRWMutex.Lock(); common.OptionMap = old; common.OptionMapRWMutex.Unlock() })
	for _, role := range []int{common.RoleCommonUser, common.RoleAdminUser, common.RoleRootUser} {
		r := gin.New()
		r.POST("/pg/chat/completions", func(c *gin.Context) { c.Set("role", role) }, PlaygroundAccess, func(c *gin.Context) { c.Status(http.StatusNoContent) })
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/pg/chat/completions", nil))
		if role == common.RoleCommonUser {
			require.Equal(t, 403, w.Code)
			require.Contains(t, w.Body.String(), `"code":"playground_disabled"`)
		} else {
			require.Equal(t, 204, w.Code)
		}
	}
}
