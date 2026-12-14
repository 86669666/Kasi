package controller

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"net/http"
)

func OAuthPersonalModels(c *gin.Context) {
	a, ok := middleware.GetOAuthUserInfoAccess(c)
	if !ok {
		middleware.WriteOAuthResourceError(c, service.ErrOAuthInvalidToken)
		return
	}
	group := common.GetContextKeyString(c, constant.ContextKeyUserGroup)
	names, err := a.VisiblePersonalModels(c.Request.Context(), group)
	if err != nil {
		middleware.WriteOAuthResourceError(c, err)
		return
	}
	models := make([]dto.OpenAIModels, 0, len(names))
	for _, name := range names {
		models = append(models, buildOpenAIModel(name, nil))
	}
	user, err := a.PersonalUser(c.Request.Context(), service.OAuthModelsRead)
	if err != nil {
		middleware.WriteOAuthResourceError(c, err, service.OAuthModelsRead)
		return
	}
	if user.Id != c.GetInt("id") || user.Group != group {
		middleware.WriteOAuthResourceError(c, service.ErrOAuthInvalidToken)
		return
	}
	c.JSON(http.StatusOK, gin.H{"object": "list", "data": models})
}

func OAuthPersonalChat(c *gin.Context) {
	a, ok := middleware.GetOAuthUserInfoAccess(c)
	if !ok || c.Request.Method != http.MethodPost || c.Request.URL.EscapedPath() != "/oauth/v1/chat/completions" {
		middleware.WriteOAuthResourceError(c, service.ErrOAuthInvalidToken)
		return
	}
	if err := a.BindPersonalChat(c); err != nil {
		middleware.WriteOAuthResourceError(c, err, service.OAuthInferenceWrite)
		return
	}
	if service.ManagedChatEnabled() {
		a.ManagedChat(c, helper.ModelPriceHelper)
		return
	}
	relayRequest(c, types.RelayFormatOpenAI)
}
