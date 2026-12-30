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
	res, err := h.base.RoundTrip(req)
	// A 404 to a request with a session ID means that the server has ended
	// the session (MCP specification). The SDK would prefer a JSON-RPC error
	// in the body over that and keep the dead session, so the body is dropped.
	if err == nil && res.StatusCode == http.StatusNotFound && req.Header.Get("Mcp-Session-Id") != "" {
		_ = res.Body.Close()
		res.Body = http.NoBody
	}
	// A server that finds a request too large is not broken. The SDK would end
	// the session on this status; an error of the round trip fails only the one
	// request.
	if err == nil && res.StatusCode == http.StatusRequestEntityTooLarge {
		_ = res.Body.Close()
		return nil, ErrRequestTooLarge
	}
	return res, err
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

// RefuseForeignRedirect is the CheckRedirect of an HTTP upstream (and of
// "mcportal parity", which adds its token in the same way). The fixed
// headers (Authorization) are added by headerTransport on every hop, so a
// redirect to another origin would hand them to a third party: it is
// refused (also http to https on the same host). A redirect inside the origin
// of the configured endpoint (a slash redirect, /mcp to /mcp/) is followed, up
// to maxRedirects hops, unless it changes the method or the userinfo. The error
// names no header value, path or query; it ends up in the log and on the
// status page through failureCause, which scrubs it as well.
func RefuseForeignRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return errors.New("stopped after 10 redirects")
	}
	if first := via[0].URL; !sameOrigin(first, req.URL) {
		return fmt.Errorf("upstream redirected to a different origin (%s to %s); redirects to another origin are not followed, use the target URL itself",
			originText(first), originText(req.URL))
	}
	// The two checks of the MCP SDK's own default (RestrictRedirects) that
	// our CheckRedirect replaces: a redirect that turns the POST into a
	// bodyless GET loses the arguments, and one that adds userinfo changes
	// the credentials of the request.
	if req.Method != via[0].Method {
		return fmt.Errorf("redirect not followed: it changes the method from %s to %s", via[0].Method, req.Method)
	}
	if req.URL.User != nil && req.URL.User.String() != via[len(via)-1].URL.User.String() {
		return errors.New("redirect not followed: target adds or changes userinfo")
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
			CheckRedirect: RefuseForeignRedirect,
		},
		// MCPortal reconnects itself (immediately on a call, otherwise
		// with its own backoff), so the transport does not retry.
		MaxRetries:           -1,
		DisableStandaloneSSE: true,
	}, base.CloseIdleConnections
}
