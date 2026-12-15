package service

import (
	"context"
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
