package service

import (
	"context"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"
)

// DoChannelRequest optionally hands the final native request to a local
// budgeted egress proxy. The proxy never selects channels or resolves keys.
// Deployments without an explicit socket use their original HTTP client.
func DoChannelRequest(client *http.Client, req *http.Request, userID int) (*http.Response, error) {
	path := os.Getenv("CHANNEL_EGRESS_SOCKET")
	if path == "" {
		return client.Do(req)
	}
	tr := &http.Transport{DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 65536, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", path)
	}}
	local := *client
	local.Transport = tr
	local.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	out := req.Clone(req.Context())
	out.Header.Set("X-Egress-Target", req.URL.String())
	out.Header.Set("X-Egress-User", strconv.Itoa(userID))
	out.URL.Scheme = "http"
	out.URL.Host = "egress"
	out.Host = "egress"
	out.GetBody = nil
	return local.Do(out)
}
