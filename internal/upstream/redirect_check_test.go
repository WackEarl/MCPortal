package upstream

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/config"
)

func mustReq(t *testing.T, method, rawURL string) *http.Request {
	t.Helper()
	r, err := http.NewRequest(method, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestRefuseForeignRedirectTable calls the CheckRedirect itself, so that it
// is checked whatever MCPGODEBUG says and whatever the SDK's own default
// would do (the SDK applies its default only when no CheckRedirect is set).
func TestRefuseForeignRedirectTable(t *testing.T) {
	same := func(n int) []*http.Request {
		via := make([]*http.Request, n)
		for i := range via {
			via[i] = mustReq(t, "POST", "https://h/mcp")
		}
		return via
	}
	tests := []struct {
		name    string
		via     []*http.Request
		method  string
		target  string
		wantErr string // empty: followed
	}{
		{"same origin", same(1), "POST", "https://h/mcp/", ""},
		{"other host", same(1), "POST", "https://evil/x", "different origin"},
		{"other port", same(1), "POST", "https://h:8443/x", "different origin"},
		{"https to http", same(1), "POST", "http://h/x", "different origin"},
		{"http to https same host", []*http.Request{mustReq(t, "POST", "http://h/mcp")}, "POST", "https://h/mcp", "different origin"},
		{"method POST to GET", same(1), "GET", "https://h/mcp/", "changes the method from POST to GET"},
		{"userinfo added", same(1), "POST", "https://evil:pw@h/mcp/", "adds or changes userinfo"},
		{"userinfo changed", []*http.Request{mustReq(t, "POST", "https://a:b@h/mcp")}, "POST", "https://evil:pw@h/mcp/", "adds or changes userinfo"},
		{"userinfo kept", []*http.Request{mustReq(t, "POST", "https://a:b@h/mcp")}, "POST", "https://a:b@h/mcp/", ""},
		{"9 earlier hops are followed", same(maxRedirects - 1), "POST", "https://h/mcp/", ""},
		{"10 earlier hops stop", same(maxRedirects), "POST", "https://h/mcp/", "stopped after 10 redirects"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := refuseForeignRedirect(mustReq(t, tt.method, tt.target), tt.via)
			switch {
			case tt.wantErr == "" && err != nil:
				t.Errorf("refuseForeignRedirect() = %v, want nil", err)
			case tt.wantErr != "" && err == nil:
				t.Errorf("refuseForeignRedirect() = nil, want error containing %q", tt.wantErr)
			case tt.wantErr != "" && !strings.Contains(err.Error(), tt.wantErr):
				t.Errorf("refuseForeignRedirect() = %q, want it to contain %q", err, tt.wantErr)
			}
			if err != nil {
				for _, leak := range []string{"evil:pw", "a:b", "pw", "/x", "/mcp"} {
					if strings.Contains(err.Error(), leak) {
						t.Errorf("error %q contains %q", err, leak)
					}
				}
			}
		})
	}
}

// TestOriginTextHasOnlySchemeAndHost: the text of the error carries no
// userinfo, path, query or fragment.
func TestOriginTextHasOnlySchemeAndHost(t *testing.T) {
	u, err := url.Parse("HTTPS://User:Secret@Host.Example:8443/path/x?q=SECRET#frag")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := originText(u), "https://host.example:8443"; got != want {
		t.Errorf("originText() = %q, want %q", got, want)
	}
}

// connectThrough connects to a server whose "/mcp" answers with the given
// redirect and reports the error and the hits of the redirect target.
func connectThrough(t *testing.T, status int, target func(base string) string) (int32, error) {
	t.Helper()
	var hits atomic.Int32
	var base string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp" {
			http.Redirect(w, r, target(base), status)
			return
		}
		hits.Add(1)
		http.Error(w, "target", http.StatusNotFound)
	}))
	t.Cleanup(ts.Close)
	base = ts.URL
	srv := &config.Server{
		Name: "remote", Kind: config.KindHTTP, URL: ts.URL + "/mcp",
		Headers: map[string]string{"Authorization": redirectToken},
	}
	_, err := NewConnector(Options{}).Connect(t.Context(), srv, 5*time.Second)
	return hits.Load(), err
}

// TestRedirectChangingTheMethodIsRefused: a 302 turns the POST of the
// handshake into a bodyless GET; it must be refused with a clear cause
// instead of ending in an unclear "Not Found".
func TestRedirectChangingTheMethodIsRefused(t *testing.T) {
	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			hits, err := connectThrough(t, status, func(string) string { return "/mcp/" })
			if err == nil {
				t.Fatal("Connect() error = nil, want error")
			}
			if !strings.Contains(err.Error(), "changes the method from POST to GET") {
				t.Errorf("error %q does not name the method change", err)
			}
			if hits != 0 {
				t.Errorf("the redirect target was requested %d times, want 0", hits)
			}
		})
	}
}

// TestRedirectAddingUserinfoIsRefused: a redirect inside the origin that
// carries user:password is refused.
func TestRedirectAddingUserinfoIsRefused(t *testing.T) {
	hits, err := connectThrough(t, http.StatusTemporaryRedirect, func(base string) string {
		u, err := url.Parse(base)
		if err != nil {
			t.Fatal(err)
		}
		return "http://evil:pw@" + u.Host + "/mcp/"
	})
	if err == nil {
		t.Fatal("Connect() error = nil, want error")
	}
	if !strings.Contains(err.Error(), "adds or changes userinfo") {
		t.Errorf("error %q does not name the userinfo", err)
	}
	if hits != 0 {
		t.Errorf("the redirect target was requested %d times, want 0", hits)
	}
}
