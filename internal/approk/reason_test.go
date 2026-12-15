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
		{"too slow", func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}, Unreachable, "no answer in time"},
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
