package upstream

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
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

// maxRedirects is the limit of hops that net/http applies by default; an own
// CheckRedirect has to keep it.
const maxRedirects = 10

// defaultPort returns the port of a URL, with the default of its scheme.
func defaultPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	}
	return ""
}

// sameOrigin reports whether two URLs have the same scheme, host and port
// (default ports filled in; scheme and host compared in lower case).
func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		defaultPort(a) == defaultPort(b)
}

// originText writes scheme://host:port for an error text: no user
// information, path or query.
func originText(u *url.URL) string {
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

// refuseForeignRedirect is the CheckRedirect of an HTTP upstream. The fixed
// headers (Authorization) are added by headerTransport on every hop, so a
// redirect to another origin would hand them to a third party: it is
// refused. A redirect inside the origin of the configured endpoint (a slash
// redirect, /mcp to /mcp/) is followed, up to maxRedirects hops. The error
// names no header value, path or query; it ends up in the log and on the
// status page through failureCause, which scrubs it as well.
func refuseForeignRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return errors.New("stopped after 10 redirects")
	}
	if first := via[0].URL; !sameOrigin(first, req.URL) {
		return fmt.Errorf("upstream redirected to a different origin (%s to %s); redirects to another origin are not followed, set the target URL in the server config",
			originText(first), originText(req.URL))
	}
	return nil
}

// httpTransport returns the transport and a function that closes its idle
// connections. Every session has its own http.Transport, so its connections
// must not outlive it.
func httpTransport(srv *config.Server) (mcp.Transport, func()) {
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.ResponseHeaderTimeout = 0 // long tool calls answer late
	base.IdleConnTimeout = 90 * time.Second
	return &mcp.StreamableClientTransport{
		Endpoint: srv.URL,
		HTTPClient: &http.Client{
			Transport:     headerTransport{base: base, headers: srv.Headers},
			CheckRedirect: refuseForeignRedirect,
		},
		// MCPortal reconnects itself (immediately on a call, otherwise
		// with its own backoff), so the transport does not retry.
		MaxRetries:           -1,
		DisableStandaloneSSE: true,
	}, base.CloseIdleConnections
}
