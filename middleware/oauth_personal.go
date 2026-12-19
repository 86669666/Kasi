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
	status := path == "/oauth/v1/organizations/request-status"
	org := status || path == "/oauth/v1/organizations" || path == "/oauth/v1/organizations/chat/completions"
	list := (path == "/oauth/v1/models" || path == "/oauth/v1/organizations") && c.Request.Method == http.MethodGet
	chat := (status || path == "/oauth/v1/chat/completions" || path == "/oauth/v1/organizations/chat/completions") && c.Request.Method == http.MethodPost
	native := service.NativePersonalRelayEnabled() && c.Request.Method == http.MethodPost &&
		(path == "/oauth/v1/images/generations" || path == "/oauth/v1/images/edits" || path == "/oauth/v1/responses")
	if (!list && !chat && !native) || c.FullPath() != path {
		c.AbortWithStatusJSON(404, gin.H{"error": "not_found"})
		return
	}
	invalid := c.Request.URL.RawQuery != "" || c.Request.URL.ForceQuery
	for name := range c.Request.Header {
		switch strings.ToLower(name) {
		case "cookie", "proxy-authorization", "content-encoding", "x-access-token":
			invalid = invalid || org
		case "x-org-id", "x-organization-id", "x-http-method-override", "x-method-override", "x-http-method", "x-api-key", "api-key", "x-goog-api-key", "new-api-user", "x-channel-id":
			invalid = true
		}
	}
	if chat || native {
		media, params, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
		editForm := path == "/oauth/v1/images/edits" && media == "multipart/form-data" && params["boundary"] != ""
		invalid = invalid || err != nil || (!editForm && media != "application/json") || len(c.Request.Header.Values("Content-Type")) != 1
	} else if c.Request.ContentLength != 0 || len(c.Request.TransferEncoding) > 0 {
		invalid = true
	}
	if invalid {
		c.AbortWithStatusJSON(400, gin.H{"error": "invalid_request"})
		return
	}
	c.Next()
}

func OAuthOrganizationAuth(resource *service.OAuthUserInfoResource) gin.HandlerFunc {
	return oauthResourceAuth(resource, service.OAuthOrganizationInference)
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
	user, err := a.RelayUser(c.Request.Context(), scope)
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
	if scope == service.OAuthInferenceWrite && service.NativePersonalRelayEnabled() {
		if err := a.BindPersonalChat(c); err != nil {
			WriteOAuthResourceError(c, err, scope)
			return false
		}
		c.Set("personal_oauth_relay", true)
	}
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

// Preserve the public OAuth route for access logs. Native parsing, pricing and
// transport must see the same URL as requests authenticated by an API key.
func NativePersonalPath(c *gin.Context) {
	if !c.GetBool("personal_oauth_relay") {
		WriteOAuthResourceError(c, service.ErrOAuthInvalidToken)
		return
	}
	// A shared supplier credential does not establish ownership of supplier-side
	// conversations, uploaded files or background jobs. Allow inline content.
	if c.ContentType() == "application/json" {
		var body map[string]any
		if common.UnmarshalBodyReusable(c, &body) != nil || body == nil || organizationSelector(body) || foreignResource(body) {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "invalid_request"})
			return
		}
	}
	original := c.Request
	req := original.WithContext(original.Context())
	u := *original.URL
	u.Path = strings.TrimPrefix(u.Path, "/oauth")
	u.RawPath = ""
	req.URL = &u
	req.RequestURI = u.RequestURI()
	c.Request = req
	defer func() { c.Request = original }()
	c.Next()
}

func foreignResource(node any) bool {
	switch v := node.(type) {
	case map[string]any:
		for key, value := range v {
			switch strings.ToLower(key) {
			case "file_id", "file_ids", "previous_response_id", "conversation", "vector_store_ids", "container_id", "assistant_id", "thread_id":
				if value != nil && value != "" {
					return true
				}
			case "background":
				if value != nil && value != false {
					return true
				}
			case "type":
				if value == "item_reference" || value == "file_search" || value == "code_interpreter" || value == "mcp" {
					return true
				}
			}
			if foreignResource(value) {
				return true
			}
		}
	case []any:
		for _, value := range v {
			if foreignResource(value) {
				return true
			}
		}
	}
	return false
}

// A misrouted organization turn must never silently become a personal charge.
func organizationSelector(body map[string]any) bool {
	for k := range body {
		switch strings.ToLower(k) {
		case "organization_id", "org_id", "member_revision", "ownership_version", "policy_id", "budget_id":
			return true
		}
	}
	return false
}
