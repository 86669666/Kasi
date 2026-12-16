package service

import (
	"context"
	"errors"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/stretchr/testify/require"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativeEgressHTTPError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "egress")
	t.Setenv("CHANNEL_EGRESS_SOCKET", path)
	ln, err := net.Listen("unix", path)
	require.NoError(t, err)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Egress-Target") != "https://provider.invalid/v1/chat/completions" || r.Header.Get("X-Egress-User") != "42" {
			w.WriteHeader(403)
			return
		}
		w.WriteHeader(400)
		io.WriteString(w, `{"error":{"type":"invalid_request_error","code":"unsupported_value","message":""}}`)
	})}
	go srv.Serve(ln)
	defer srv.Close()
	req, err := http.NewRequest("POST", "https://provider.invalid/v1/chat/completions", strings.NewReader("{}"))
	require.NoError(t, err)
	req.Header.Set("X-Egress-User", "0")
	resp, err := DoChannelRequest(http.DefaultClient, req, 42)
	require.NoError(t, err)
	require.Equal(t, 400, resp.StatusCode)
	e := RelayErrorHandler(context.Background(), resp, false)
	require.Equal(t, 400, e.StatusCode)
	require.Contains(t, e.Error(), "unsupported_value")
	require.NotContains(t, e.Error(), "empty")
	e.StatusCode = 502
	require.Equal(t, "status_code=400, upstream returned an error (unsupported_value)", RelayErrorLogMessage(e))
	require.Empty(t, upstreamCategory("arbitrary private message", "unknown confidential type"))
	require.Equal(t, "https", req.URL.Scheme)
}

func TestPersonalRelayRejection(t *testing.T) {
	for _, tc := range []struct{ body, code, param, summary string }{
		{`{"error":{"code":"unsupported_value","param":"messages[2].content[1].image_url.detail","message":"private"}}`, "unsupported_value", "messages[2].content[1].image_url.detail", "Unsupported parameter value"},
		{`{"error":{"code":"unsupported_parameter","param":"reasoning_effort","message":"private"}}`, "unsupported_parameter", "reasoning_effort", "Unsupported parameter"},
		{`{"error":{"code":"private","type":"invalid_request_error","param":"messages.private","message":"model does not support image input: private"}}`, "invalid_request_error", "", "Model does not support image input"},
		{`{"error":{"code":"private","param":"private","message":"private"}}`, "upstream_error", "", "Upstream rejected the request"},
	} {
		e := RelayErrorHandler(context.Background(), &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(tc.body))}, false)
		out := PersonalRelayRejection(e)
		require.NotNil(t, out)
		require.Equal(t, tc.code, out.Code)
		require.Equal(t, tc.param, out.Param)
		require.Equal(t, tc.summary, out.Message)
		require.NotContains(t, RelayErrorLogMessage(e), "private")
		if tc.param != "" {
			require.Contains(t, RelayErrorLogMessage(e), "param="+tc.param)
		}
	}
}

func TestPersonalRelayQuotaSource(t *testing.T) {
	e := RelayErrorHandler(context.Background(), &http.Response{StatusCode: 403, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"insufficient_quota","message":"private"}}`))}, false)
	out := PersonalRelayRejection(e)
	require.NotNil(t, out)
	require.Equal(t, "insufficient_quota", out.Code)
	require.Equal(t, "Upstream quota exhausted", out.Message)
	local := types.NewErrorWithStatusCode(errors.New("Insufficient user quota"), types.ErrorCodeInsufficientUserQuota, 403)
	require.Nil(t, PersonalRelayRejection(local))
	require.Equal(t, types.ErrorCodeInsufficientUserQuota, local.ToOpenAIError().Code)
}
