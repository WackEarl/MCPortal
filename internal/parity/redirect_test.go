package parity

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A redirect to another address gets no request, so no token.
func TestParityRedirectToAnotherOrigin(t *testing.T) {
	check := func(t *testing.T, ep Endpoint, hc *http.Client, hits *atomic.Int32, token *atomic.Value) {
		t.Helper()
		good := previousHub().serve(t)
		for name, opts := range map[string]Options{
			"previous": {Previous: ep, Next: good, HTTPClient: hc},
			"next":     {Previous: good, Next: ep, HTTPClient: hc},
		} {
			_, err := Run(t.Context(), opts)
			if err == nil || !strings.Contains(err.Error(), "different origin") {
				t.Errorf("%s: Run() error = %v, want the redirect named", name, err)
			} else if strings.Contains(err.Error(), ep.Token) {
				t.Errorf("%s: error %q has the token", name, err)
			}
		}
		if n, got := hits.Load(), token.Load(); n != 0 || got != nil {
			t.Errorf("the redirect target got %d requests, Authorization %v; want none", n, got)
		}
	}
	t.Run("other port", func(t *testing.T) {
		var hits atomic.Int32
		var token atomic.Value
		other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if a := r.Header.Get("Authorization"); a != "" {
				token.Store(a)
			}
			http.Error(w, "no", http.StatusUnauthorized)
		}))
		t.Cleanup(other.Close)
		first := httptest.NewServer(http.RedirectHandler(other.URL+"/mcp", http.StatusTemporaryRedirect))
		t.Cleanup(first.Close)
		check(t, Endpoint{URL: first.URL, Token: "secret-token"}, nil, &hits, &token)
	})
	// The default check of the MCP SDK follows this one.
	t.Run("http to https", func(t *testing.T) {
		var hits atomic.Int32
		var token atomic.Value
		hc := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host != "hub.test" {
				return http.DefaultTransport.RoundTrip(r)
			}
			rec := httptest.NewRecorder()
			if r.URL.Scheme == "http" {
				rec.Header().Set("Location", "https://hub.test/mcp")
				rec.WriteHeader(http.StatusTemporaryRedirect)
			} else {
				hits.Add(1)
				token.Store(r.Header.Get("Authorization"))
				rec.WriteHeader(http.StatusUnauthorized)
			}
			res := rec.Result()
			res.Request = r
			return res, nil
		})}
		check(t, Endpoint{URL: "http://hub.test/mcp", Token: "secret-token"}, hc, &hits, &token)
	})
}

// A redirect inside the address (/hub to /hub/) still works, with the token.
func TestParityRedirectInsideTheOrigin(t *testing.T) {
	ep := previousHub().serve(t)
	target, err := url.Parse(ep.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	var redirects atomic.Int32
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hub" {
			redirects.Add(1)
			http.Redirect(w, r, "/hub/", http.StatusTemporaryRedirect)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(hs.Close)
	fs, err := Run(t.Context(), Options{Previous: ep, Next: Endpoint{URL: hs.URL + "/hub", Token: ep.Token}})
	if err != nil {
		t.Fatalf("Run() through a redirect inside the origin error = %v", err)
	}
	if Differs(fs) || redirects.Load() == 0 {
		t.Errorf("Differs() = %v after %d redirects, want false and some", Differs(fs), redirects.Load())
	}
}
