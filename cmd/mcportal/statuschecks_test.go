package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/approk"
	"github.com/WackEarl/mcportal/internal/web"
)

type fakeApprok struct {
	approval string
	err      error
	calls    int
}

func (f *fakeApprok) Action() string { return "mcportal-unlock" }
func (f *fakeApprok) ActionApproval(context.Context) (string, error) {
	f.calls++
	return f.approval, f.err
}

func lights(checks []web.Check) map[string]web.Check {
	m := map[string]web.Check{}
	for _, c := range checks {
		m[c.Label] = c
	}
	return m
}

func baseSources(now *time.Time) statusSources {
	return statusSources{
		DatabaseOK:   func(context.Context) bool { return true },
		ServersReady: func() bool { return true },
		LastDelivery: func(context.Context) (time.Time, bool, error) { return time.Time{}, false, nil },
		Now:          func() time.Time { return *now },
	}
}

func TestStatusChecksReadiness(t *testing.T) {
	now := time.Now()
	src := baseSources(&now)
	l := lights(statusChecks(src)(t.Context()))
	if l["Database"].State != "ok" || l["Servers"].State != "ok" {
		t.Errorf("a ready service shows %+v", l)
	}
	src.DatabaseOK = func(context.Context) bool { return false }
	src.ServersReady = func() bool { return false }
	l = lights(statusChecks(src)(t.Context()))
	if l["Database"].State != "failed" || l["Servers"].State != "failed" {
		t.Errorf("a service that is not ready shows %+v", l)
	}
}

func TestStatusChecksWithoutApprok(t *testing.T) {
	now := time.Now()
	checks := statusChecks(baseSources(&now))(t.Context())
	l := lights(checks)
	if l["approk"].State != "off" || l["Webhook"].State != "off" {
		t.Errorf("without the approk binding both lights are off, got %+v", l)
	}
	if len(checks) != 4 {
		t.Errorf("%d lights, want 4 (database, servers, approk, webhook)", len(checks))
	}
}

func TestApprokLight(t *testing.T) {
	for _, tc := range []struct {
		name      string
		approval  string
		err       error
		wantState string
		wantText  string
	}{
		{"connected", "required", nil, "ok", "connected"},
		{"no approval", "none", nil, "warn", "connected"},
		{"refused", "", fmt.Errorf("%w: HTTP 403 forbidden", approk.ErrRefused), "failed", "refused"},
		{"down", "", fmt.Errorf("%w: connection failed", approk.ErrUnavailable), "failed", "not reachable"},
		{"timeout", "", context.DeadlineExceeded, "failed", "not reachable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			src := baseSources(&now)
			src.Approk = &fakeApprok{approval: tc.approval, err: tc.err}
			got := lights(statusChecks(src)(t.Context()))["approk"]
			if got.State != tc.wantState || got.Text != tc.wantText {
				t.Errorf("approk light = %+v, want %s %q", got, tc.wantState, tc.wantText)
			}
		})
	}
}

// The error of a failed read can carry an address or a token; none of it may
// reach the page.
func TestApprokLightHidesTheError(t *testing.T) {
	now := time.Now()
	src := baseSources(&now)
	src.Approk = &fakeApprok{err: errors.New("Get https://approk.internal:8443/api?token=s3cret: refused")}
	c := lights(statusChecks(src)(t.Context()))["approk"]
	if s := fmt.Sprintf("%+v", c); strings.Contains(s, "s3cret") || strings.Contains(s, "approk.internal") {
		t.Errorf("the light repeats the error: %s", s)
	}
}

func TestApprokLightIsCached(t *testing.T) {
	now := time.Now()
	f := &fakeApprok{approval: "required"}
	src := baseSources(&now)
	src.Approk = f
	checks := statusChecks(src)
	checks(t.Context())
	now = now.Add(approkCheckTTL - time.Second)
	checks(t.Context())
	if f.calls != 1 {
		t.Fatalf("%d reads within the cache time, want 1", f.calls)
	}
	f.approval = "none"
	now = now.Add(2 * time.Second)
	if got := lights(checks(t.Context()))["approk"]; f.calls != 2 || got.State != "warn" {
		t.Errorf("after the cache time: %d reads, light %+v, want a new read and warn", f.calls, got)
	}
}

func TestWebhookLight(t *testing.T) {
	now := time.Now()
	src := baseSources(&now)
	src.Approk = &fakeApprok{approval: "required"}
	if got := lights(statusChecks(src)(t.Context()))["Webhook"]; got.State != "off" || !strings.Contains(got.Detail, "polls") {
		t.Errorf("approk without a callback secret: %+v", got)
	}
	src.CallbackOn = true
	if got := lights(statusChecks(src)(t.Context()))["Webhook"]; got.State != "ok" || got.Text != "on" || !strings.Contains(got.Detail, "no callback in the last 24 hours") {
		t.Errorf("callbacks on, none received: %+v", got)
	}
	src.LastDelivery = func(context.Context) (time.Time, bool, error) {
		return time.Date(2026, 12, 13, 9, 8, 7, 0, time.FixedZone("x", 3600)), true, nil
	}
	if got := lights(statusChecks(src)(t.Context()))["Webhook"]; got.Detail != "last callback 2026-12-13 08:08:07 UTC" {
		t.Errorf("callbacks on, one received: %+v", got)
	}
	src.LastDelivery = func(context.Context) (time.Time, bool, error) { return time.Time{}, false, errors.New("db") }
	if got := lights(statusChecks(src)(t.Context()))["Webhook"]; got.State != "ok" || strings.Contains(got.Detail, "db") {
		t.Errorf("a failed read of the last callback: %+v", got)
	}
}
