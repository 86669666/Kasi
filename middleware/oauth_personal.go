package middleware

import (
	"mime"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

func OAuthPersonalPath(path string) bool { return oauthResourceNamespace(path, "/oauth/v1") }

// Reserve disabled and malformed variants before organization selection or SPA fallback.
func OAuthPersonalBoundary(c *gin.Context) {
	path := c.Request.URL.EscapedPath()
	if !OAuthPersonalPath(path) {
		c.Next()
		return
	}
	c.Header("Cache-Control", "private, no-store")
	c.Header("Vary", "Authorization")
	c.Header("Referrer-Policy", "no-referrer")
	list := path == "/oauth/v1/models" && c.Request.Method == http.MethodGet
	chat := path == "/oauth/v1/chat/completions" && c.Request.Method == http.MethodPost
	if (!list && !chat) || c.FullPath() != path {
		c.AbortWithStatusJSON(404, gin.H{"error": "not_found"})
		return
	}
	invalid := c.Request.URL.RawQuery != "" || c.Request.URL.ForceQuery
	for name := range c.Request.Header {
		switch strings.ToLower(name) {
		case "x-organization-id", "x-http-method-override", "x-method-override", "x-http-method", "x-api-key", "api-key", "x-goog-api-key", "new-api-user", "x-channel-id":
			invalid = true
		}
	}
	if chat {
		media, _, err := mime.ParseMediaType(c.ContentType())
		invalid = invalid || err != nil || media != "application/json" || len(c.Request.Header.Values("Content-Type")) != 1
	} else if c.Request.ContentLength != 0 || len(c.Request.TransferEncoding) > 0 {
		invalid = true
	}
	if invalid {
		c.AbortWithStatusJSON(400, gin.H{"error": "invalid_request"})
		return
	}
	c.Next()
}

func OAuthPersonalAuth(resource *service.OAuthUserInfoResource) gin.HandlerFunc {
	return func(c *gin.Context) {
		scope := service.OAuthModelsRead
		if c.Request.Method == http.MethodPost {
			scope = service.OAuthInferenceWrite
		}
		oauthResourceAuth(resource, scope)(c)
	}
}

func prepareOAuthPersonal(c *gin.Context, a *service.OAuthUserInfoAccess, scope string) bool {
	user, err := a.PersonalUser(c.Request.Context(), scope)
	if err != nil {
		WriteOAuthResourceError(c, err, scope)
		return false
	}
	// Relay adaptors may forward selected headers. Keep the issuer's bearer and
	// any cookies out of that path even when a channel uses a wildcard override.
	for key := range c.Request.Header {
		if !strings.EqualFold(key, "Content-Type") && !strings.EqualFold(key, "Accept") {
			delete(c.Request.Header, key)
		}
	}
	user.WriteContext(c)
	c.Set("id", user.Id)
	c.Set("token_name", "oauth")
	common.SetContextKey(c, constant.ContextKeyUsingGroup, user.Group)
	common.SetContextKey(c, constant.ContextKeyTokenGroup, user.Group)
	return true
}

// Only legacy private deployments bypass the standard distributor.
func PersonalDistribution() gin.HandlerFunc {
	distribute := Distribute()
	return func(c *gin.Context) {
		if !service.ManagedChatEnabled() || service.SharedWalletEnabled() {
			distribute(c)
		}
	}
}
