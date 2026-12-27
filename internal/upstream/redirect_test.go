package upstream

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/testutil/fakemcp"
)

const (
	redirectToken  = "Bearer redirect-token-1"
	redirectHeader = "redirect-secret-2"
)

// TestRedirectToOtherOriginIsRefused: A answers every request with 307 to B
// (another port). B must receive none of the configured headers, and the
// error names the cause without a header value.
func TestRedirectToOtherOriginIsRefused(t *testing.T) {
	var bHits atomic.Int32
	var bLeak atomic.Value
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bHits.Add(1)
		if r.Header.Get("Authorization") != "" || r.Header.Get("X-Key") != "" {
			bLeak.Store(r.Header.Get("Authorization") + " " + r.Header.Get("X-Key"))
		}
		http.Error(w, "nope", http.StatusUnauthorized)
	}))
	t.Cleanup(b.Close)
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, b.URL+"/stolen?q=PATHSECRET", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(a.Close)
	srv := &config.Server{
		Name: "remote", Kind: config.KindHTTP, URL: a.URL + "/mcp",
		Headers: map[string]string{"Authorization": redirectToken, "X-Key": redirectHeader},
	}
	_, err := NewConnector(Options{}).Connect(t.Context(), srv, 5*time.Second)
	if err == nil {
		t.Fatal("Connect() through a redirect to another origin error = nil, want error")
	}
	if v := bLeak.Load(); v != nil {
		t.Errorf("the redirect target received configured headers: %q", v)
	}
	if n := bHits.Load(); n != 0 {
		t.Errorf("the redirect target was contacted %d times, want 0", n)
	}
	msg := err.Error()
	if !strings.Contains(msg, "redirected to a different origin") {
		t.Errorf("error %q does not name the cause", msg)
	}
	for _, secret := range []string{redirectToken, "redirect-token-1", redirectHeader, "/mcp"} {
		if strings.Contains(msg, secret) {
			t.Errorf("error %q contains %q", msg, secret)
		}
	}
}

// TestSameOriginRedirectIsFollowed: a slash redirect (/mcp to /mcp/) inside
// one origin keeps working and the headers arrive.
func TestSameOriginRedirectIsFollowed(t *testing.T) {
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return fakemcp.NewServer() }, nil)
	var redirects atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp" {
			redirects.Add(1)
			http.Redirect(w, r, "/mcp/", http.StatusTemporaryRedirect)
			return
		}
		if r.Header.Get("Authorization") != redirectToken || r.Header.Get("X-Key") != redirectHeader {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mcpHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	srv := &config.Server{
		Name: "remote", Kind: config.KindHTTP, URL: ts.URL + "/mcp",
		Headers: map[string]string{"Authorization": redirectToken, "X-Key": redirectHeader},
	}
	s := connect(t.Context(), t, srv, Options{})
	if _, err := s.Tools(t.Context()); err != nil {
		t.Fatalf("Tools() after a same-origin redirect error = %v", err)
	}
	if redirects.Load() == 0 {
		t.Error("the redirect was never taken; the test proves nothing")
	}
}

// TestRedirectHopLimit: our own CheckRedirect must keep the limit of 10
// hops that net/http has by default.
func TestRedirectHopLimit(t *testing.T) {
	var hits atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Redirect(w, r, "/loop", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(ts.Close)
	srv := &config.Server{Name: "remote", Kind: config.KindHTTP, URL: ts.URL + "/loop"}
	if _, err := NewConnector(Options{}).Connect(t.Context(), srv, 5*time.Second); err == nil {
		t.Fatal("Connect() into a redirect loop error = nil, want error")
	}
	// 10 hops; the SDK's handshake sends two requests per hop. Without
	// the limit the loop runs until the handshake budget is spent.
	if n := hits.Load(); n > 25 {
		t.Errorf("redirect loop made %d requests, want at most 25", n)
	}
}

func TestRedirectSameOriginTable(t *testing.T) {
	tests := []struct {
		name, a, b string
		want       bool
	}{
		{"same", "https://h/x", "https://h/y?q=1", true},
		{"default https port", "https://h", "https://h:443", true},
		{"default http port", "http://h", "http://h:80/p", true},
		{"host case", "https://Host.Example", "https://host.example", true},
		{"scheme case", "HTTPS://h", "https://h", true},
		{"https to http", "https://h", "http://h", false},
		{"http to https same port", "http://h:443", "https://h:443", false},
		{"other port", "http://h:8080", "http://h:8081", false},
		{"explicit vs default port", "https://h:8443", "https://h", false},
		{"other host", "https://a", "https://b", false},
		{"subdomain", "https://h", "https://x.h", false},
		{"userinfo ignored", "https://u:p@h", "https://h", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, err := url.Parse(tt.a)
			if err != nil {
				t.Fatal(err)
			}
			b, err := url.Parse(tt.b)
			if err != nil {
				t.Fatal(err)
			}
			if got := sameOrigin(a, b); got != tt.want {
				t.Errorf("sameOrigin(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
			}
			if got := sameOrigin(b, a); got != tt.want {
				t.Errorf("sameOrigin(%q, %q) = %v, want %v", tt.b, tt.a, got, tt.want)
			}
		})
	}
}
