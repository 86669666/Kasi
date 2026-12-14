package middleware

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"net/http"
)

// PlaygroundAccess runs after UserAuth, before request parsing or channel selection.
func PlaygroundAccess(c *gin.Context) {
	switch c.GetInt("role") {
	case common.RoleAdminUser, common.RoleRootUser:
		return
	}
	common.OptionMapRWMutex.RLock()
	allowed := model.PlaygroundEnabledLocked()
	common.OptionMapRWMutex.RUnlock()
	if !allowed {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": gin.H{
			"type": "permission_error", "code": "playground_disabled", "message": i18n.T(c, i18n.MsgPlaygroundDisabled),
		}})
	}
}
