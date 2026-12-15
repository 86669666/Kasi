package controller

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"net/http"
)

// Project a single declaration snapshot onto the already authorized IDs.
// Names, aliases and their target models do not inherit each other's facts.
func personalModelCatalog(names []string) []openAIModelWithCapabilityMetadata {
	metadata := model.ModelCapabilityMetadataSnapshot()
	rows := make([]openAIModelWithCapabilityMetadata, len(names))
	for i, name := range names {
		item := buildOpenAIModel(name, nil)
		rows[i] = openAIModelWithCapabilityMetadata{OpenAIModels: item, ModelCapabilityMetadata: metadata[item.Id], ChatLimits: service.PersonalChatLimits(item.Id)}
	}
	return rows
}

func OAuthPersonalModels(c *gin.Context) {
	a, ok := middleware.GetOAuthUserInfoAccess(c)
	if !ok {
		middleware.WriteOAuthResourceError(c, service.ErrOAuthInvalidToken)
		return
	}
	group := common.GetContextKeyString(c, constant.ContextKeyUserGroup)
	if service.NativePersonalRelayEnabled() {
		listModels(c, constant.ChannelTypeOpenAI, func() bool {
			u, err := a.RelayUser(c.Request.Context(), service.OAuthModelsRead)
			if err != nil {
				middleware.WriteOAuthResourceError(c, err, service.OAuthModelsRead)
				return false
			}
			if u.Id != c.GetInt("id") || u.Group != group {
				middleware.WriteOAuthResourceError(c, service.ErrOAuthInvalidToken)
				return false
			}
			return true
		})
		return
	}
	names, err := a.VisiblePersonalModels(c.Request.Context(), group)
	if err != nil {
		middleware.WriteOAuthResourceError(c, err)
		return
	}
	models := personalModelCatalog(names)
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
		a.ManagedChat(c, helper.ModelPriceHelper, helper.ExceedsMaxTokensLimit, func() { relayRequest(c, types.RelayFormatOpenAI) })
		return
	}
	relayRequest(c, types.RelayFormatOpenAI)
}

func OAuthPersonalRelay(format types.RelayFormat) gin.HandlerFunc {
	return func(c *gin.Context) {
		if _, ok := middleware.GetOAuthUserInfoAccess(c); !ok || !c.GetBool("personal_oauth_relay") || !service.NativePersonalRelayEnabled() {
			middleware.WriteOAuthResourceError(c, service.ErrOAuthInvalidToken)
			return
		}
		RelayTaskPluginEndpoint(c, func(c *gin.Context) { relayRequest(c, format) })
	}
}
