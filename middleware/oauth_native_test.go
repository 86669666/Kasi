package middleware

import (
	"bytes"
	"crypto/x509"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestNativePersonalPath(t *testing.T) {
	for _, tt := range []struct {
		path, body string
		status     int
	}{
		{"/chat/completions", `{"model":"a","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}},{"type":"file","file":{"file_data":"data:application/pdf;base64,AAAA"}},{"type":"text","text":"` + strings.Repeat("a", 40000) + `"}]}],"max_completion_tokens":9000}`, 204},
		{"/responses", `{"input":"hello","model":"a"}`, 204},
		{"/images/generations", `{"prompt":"draw","model":"a"}`, 204},
		{"/responses", `{"previous_response_id":"foreign"}`, 400},
		{"/responses", `{"input":[{"type":"item_reference","id":"foreign"}]}`, 400},
		{"/chat/completions", `{"messages":[{"content":[{"file":{"file_id":"other"}}]}]}`, 400},
	} {
		path := "/oauth/v1" + tt.path
		r := gin.New()
		r.POST(path, func(c *gin.Context) {
			defer common.CleanupBodyStorage(c)
			c.Set("personal_oauth_relay", true)
			c.Next()
			require.Equal(t, path, c.Request.URL.Path)
		}, NativePersonalPath, func(c *gin.Context) {
			require.Equal(t, "/v1"+tt.path, c.Request.RequestURI)
			var dto struct {
				Model string `json:"model"`
			}
			require.NoError(t, common.UnmarshalBodyReusable(c, &dto))
			require.Equal(t, "a", dto.Model)
			c.Status(204)
		})
		req := httptest.NewRequest("POST", path, strings.NewReader(tt.body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, tt.status, w.Code)
	}
}

func TestNativePersonalMultipart(t *testing.T) {
	var b bytes.Buffer
	form := multipart.NewWriter(&b)
	require.NoError(t, form.WriteField("model", "image"))
	image, err := form.CreateFormFile("image", "input.png")
	require.NoError(t, err)
	_, err = image.Write([]byte("test"))
	require.NoError(t, err)
	require.NoError(t, form.Close())
	r := gin.New()
	r.POST("/oauth/v1/images/edits", func(c *gin.Context) {
		defer common.CleanupBodyStorage(c)
		c.Set("personal_oauth_relay", true)
		c.Next()
	}, NativePersonalPath, func(c *gin.Context) {
		require.Equal(t, "/v1/images/edits", c.Request.URL.Path)
		f, err := common.ParseMultipartFormReusable(c)
		require.NoError(t, err)
		defer f.RemoveAll()
		require.Len(t, f.File["image"], 1)
		require.Equal(t, []string{"image"}, f.Value["model"])
		c.Status(204)
	})
	req := httptest.NewRequest("POST", "/oauth/v1/images/edits", &b)
	req.Header.Set("Content-Type", form.FormDataContentType())
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, 204, w.Code)
}

func TestPersonalRefreshBeforeDispatch(t *testing.T) {
	issuer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"active":false}`))
	}))
	defer issuer.Close()
	roots := x509.NewCertPool()
	roots.AddCert(issuer.Certificate())
	resource, err := service.NewOAuthUserInfoResource(service.OAuthUserInfoConfig{Enabled: true, Issuer: "https://issuer.test/", IntrospectionURL: issuer.URL + "/admin/oauth2/introspect", Audience: "userinfo", ClientIDs: []string{"chat"}}, roots)
	require.NoError(t, err)
	r := gin.New()
	r.POST("/oauth/v1/responses", OAuthPersonalAuth(resource), func(c *gin.Context) { t.Fatal("dispatched") })
	req := httptest.NewRequest("POST", "/oauth/v1/responses", nil)
	req.Header.Set("Authorization", "Bearer expired")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, 401, w.Code)
	require.Equal(t, "pre-dispatch", w.Header().Get("X-New-API-OAuth-Rejection"))
	require.Equal(t, `Bearer error="invalid_token"`, w.Header().Get("WWW-Authenticate"))
	require.JSONEq(t, `{"error":"invalid_token"}`, w.Body.String())
	require.False(t, service.ShouldCopyUpstreamHeader(nil, "x-new-api-oauth-rejection", []string{"pre-dispatch"}))
}
