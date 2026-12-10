package upstream

import (
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
)

// headerTransport adds the fixed headers of a server to every request.
type headerTransport struct {
	base    http.RoundTripper
	headers map[string]string
}

func (h headerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	for k, v := range h.headers {
		req.Header.Set(k, v)
	}
	return h.base.RoundTrip(req)
}

// httpTransport returns the transport and a function that closes its idle
// connections. Every session has its own http.Transport, so its connections
// must not outlive it.
func httpTransport(srv *config.Server) (mcp.Transport, func()) {
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.ResponseHeaderTimeout = 0 // long tool calls answer late
	base.IdleConnTimeout = 90 * time.Second
	return &mcp.StreamableClientTransport{
		Endpoint:   srv.URL,
		HTTPClient: &http.Client{Transport: headerTransport{base: base, headers: srv.Headers}},
		// MCPortal reconnects itself (immediately on a call, otherwise
		// with its own backoff), so the transport does not retry.
		MaxRetries:           -1,
		DisableStandaloneSSE: true,
	}, base.CloseIdleConnections
}
