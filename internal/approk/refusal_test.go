package approk_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/WackEarl/mcportal/internal/approk"
	"github.com/WackEarl/mcportal/internal/unlock"
)

func TestRefusalKinds(t *testing.T) {
	good := unlock.ApprovalRequest{RequestID: "0123456789", Server: "mail", Tool: "send", Minutes: 5, Code: "ABC234", Bot: "alpha"}
	for status, want := range map[int]struct{ good, pause bool }{
		400: {good: true}, 401: {pause: true}, 403: {good: true}, 404: {good: true}, 408: {},
		409: {pause: true}, 422: {good: true}, 429: {}, 500: {},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		c, err := approk.New(approk.Options{BaseURL: srv.URL, Token: "t"})
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.Request(t.Context(), good)
		if g, p := errors.Is(err, unlock.ErrRefusedForGood), errors.Is(err, unlock.ErrRefusedForNow); g != want.good || p != want.pause {
			t.Errorf("HTTP %d: for good %v, for now %v, want %v, %v", status, g, p, want.good, want.pause)
		}
		srv.Close()
	}
	c, err := approk.New(approk.Options{BaseURL: "http://127.0.0.1:1", Token: "t"})
	if err != nil {
		t.Fatal(err)
	}
	bad := good
	bad.Tool = "a b"
	if _, err := c.Request(t.Context(), bad); !errors.Is(err, unlock.ErrRefusedForGood) || !errors.Is(err, approk.ErrInvalidParams) {
		t.Errorf("invalid parameter: %v, want refused for good", err)
	}
	cctx, cancel := context.WithCancel(t.Context())
	cancel()
	for what, ctx := range map[string]context.Context{"no connection": t.Context(), "cancelled": cctx} {
		_, err := c.Request(ctx, good)
		if err == nil || errors.Is(err, unlock.ErrRefusedForGood) || errors.Is(err, unlock.ErrRefusedForNow) {
			t.Errorf("%s: %v, want a failure that is no refusal", what, err)
		}
	}
}
