package approk

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// What the status page says about approk comes from what the client sees:
// each way a read of the unlock action can go wrong has its own failure kind
// and a reason that names no address and no token.
func TestActionApprovalFailuresAreToldApart(t *testing.T) {
	const token = "s3cret-token"
	for _, tc := range []struct {
		name       string
		handler    http.HandlerFunc
		kind       Failure
		wantReason string
	}{
		{"redirect to https", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://approk.internal:8443/api/v1/actions/mcportal-unlock?token="+token, http.StatusMovedPermanently)
		}, Unexpected, "redirect (HTTP 301)"},
		{"bad gateway", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "upstream down at 10.1.2.3", http.StatusBadGateway)
		}, Unexpected, "HTTP 502"},
		{"a page that is not the API", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("<html>sign in</html>"))
		}, Unexpected, "not from approk's API"},
		{"token rejected", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}, Refused, "does not accept the token (HTTP 401)"},
		{"no such action", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}, Refused, "HTTP 404"},
		{"too many requests", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
		}, Unexpected, "approk answered HTTP 429"},
		{"request timeout", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusRequestTimeout)
		}, Unexpected, "approk answered HTTP 408"},
		{"bad request, as a TLS server answers plain http", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "Client sent an HTTP request to an HTTPS server.", http.StatusBadRequest)
		}, Refused, "right scheme"},
		{"200 with an empty object", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{}`))
		}, Unexpected, "not from approk's API"},
		{"200 with null", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`null`))
		}, Unexpected, "not from approk's API"},
		{"200 for another service", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		}, Unexpected, "not from approk's API"},
		{"too slow", func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}, Unreachable, "no answer in time"},
		{"headers, then nothing", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		}, Unreachable, "no answer in time"},
		{"answer cut off", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte(`{"summ`))
		}, Unexpected, "reading the answer failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()
			c, err := New(Options{BaseURL: srv.URL, Token: token})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			_, err = c.ActionApproval(ctx)
			if err == nil {
				t.Fatal("ActionApproval succeeded")
			}
			if got := Classify(err); got != tc.kind {
				t.Errorf("Classify = %d, want %d (%v)", got, tc.kind, err)
			}
			r := Reason(err)
			if !strings.Contains(r, tc.wantReason) {
				t.Errorf("Reason = %q, want it to contain %q", r, tc.wantReason)
			}
			for _, leak := range []string{token, "approk.internal", "10.1.2.3", "127.0.0.1"} {
				if strings.Contains(r, leak) || strings.Contains(err.Error(), leak) {
					t.Errorf("the failure leaks %q: reason %q, error %q", leak, r, err)
				}
			}
		})
	}
}

func TestActionApprovalToAClosedPortIsUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	c, err := New(Options{BaseURL: url, Token: "t"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.ActionApproval(t.Context())
	if Classify(err) != Unreachable || Reason(err) != "connection failed" {
		t.Errorf("Classify = %d, Reason = %q for %v", Classify(err), Reason(err), err)
	}
}

func TestReasonOfUnknownErrorsNamesNothing(t *testing.T) {
	if got := Reason(http.ErrAbortHandler); got != "no answer" {
		t.Errorf("Reason = %q", got)
	}
	if Reason(nil) != "" {
		t.Error("Reason(nil) is not empty")
	}
}

// A TLS handshake that fails, or a scheme that does not match, is not a
// connection that fails: something answered. The failure is "unexpected
// answer" with a hint, and neither the certificate error nor the host name
// is passed on.
func TestActionApprovalTLSFailuresAreNotUnreachable(t *testing.T) {
	plain := httptest.NewServer(http.NotFoundHandler())
	defer plain.Close()
	secure := httptest.NewTLSServer(http.NotFoundHandler()) // a certificate the client does not trust
	defer secure.Close()
	for _, tc := range []struct {
		name string
		url  string
		kind Failure
		want string
	}{
		{"https to a server with an unknown certificate", secure.URL, Unexpected, "TLS handshake failed"},
		{"https to a plain http server", "https://" + strings.TrimPrefix(plain.URL, "http://"), Unexpected, "TLS handshake failed"},
		{"http to an https server", "http://" + strings.TrimPrefix(secure.URL, "https://"), Refused, "right scheme"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := New(Options{BaseURL: tc.url, Token: "t"})
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.ActionApproval(t.Context())
			if err == nil {
				t.Fatal("ActionApproval succeeded")
			}
			if got := Classify(err); got != tc.kind {
				t.Errorf("Classify = %d, want %d (%v)", got, tc.kind, err)
			}
			r := Reason(err)
			if !strings.Contains(r, tc.want) {
				t.Errorf("Reason = %q, want it to contain %q", r, tc.want)
			}
			for _, leak := range []string{"127.0.0.1", "x509", "certificate signed by", "first record"} {
				if strings.Contains(r, leak) || strings.Contains(err.Error(), leak) {
					t.Errorf("the failure leaks %q: reason %q, error %q", leak, r, err)
				}
			}
		})
	}
}
