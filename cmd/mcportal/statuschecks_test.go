package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/approk"
	"github.com/WackEarl/mcportal/internal/web"
)

type fakeApprok struct {
	mu       sync.Mutex
	approval string
	err      error
	calls    int
	// block, if set, holds every read until it is closed.
	block chan struct{}
}

func (f *fakeApprok) Action() string { return "mcportal-unlock" }
func (f *fakeApprok) ActionApproval(context.Context) (string, error) {
	f.mu.Lock()
	f.calls++
	approval, err, block := f.approval, f.err, f.block
	f.mu.Unlock()
	if block != nil {
		<-block
	}
	return approval, err
}

func (f *fakeApprok) set(approval string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.approval, f.err = approval, err
}

func (f *fakeApprok) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// approkLight reads the approk light until the background read has answered.
func approkLight(t *testing.T, checks func(context.Context) []web.Check) web.Check {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		c := lights(checks(t.Context()))["approk"]
		if c.State != "unknown" {
			return c
		}
		if time.Now().After(deadline) {
			t.Fatalf("the approk light stays %q", c.Text)
		}
		time.Sleep(5 * time.Millisecond)
	}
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
		{"no approval", "none", nil, "warn", "connected, approval not required"},
		{"refused", "", fmt.Errorf("%w: HTTP 403 forbidden", approk.ErrRefused), "failed", "refused"},
		{"down", "", fmt.Errorf("%w: connection failed", approk.ErrUnavailable), "failed", "not reachable"},
		{"timeout", "", context.DeadlineExceeded, "failed", "not reachable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			src := baseSources(&now)
			src.Approk = &fakeApprok{approval: tc.approval, err: tc.err}
			got := approkLight(t, statusChecks(src))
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
	c := approkLight(t, statusChecks(src))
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
	if got := approkLight(t, checks); got.State != "ok" {
		t.Fatalf("first light %+v", got)
	}
	now = now.Add(approkCheckTTL - time.Second)
	approkLight(t, checks)
	time.Sleep(20 * time.Millisecond)
	if f.count() != 1 {
		t.Fatalf("%d reads within the cache time, want 1", f.count())
	}
	f.set("none", nil)
	now = now.Add(2 * time.Second)
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := lights(checks(t.Context()))["approk"]
		if f.count() == 2 && got.State == "warn" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after the cache time: %d reads, light %+v, want a new read and warn", f.count(), got)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// R-M-1: a slow approk does not hold up the status page. The page shows
// "checking" until the first answer, and afterwards the last answer while a
// new read runs in the background.
func TestApprokLightDoesNotBlockThePage(t *testing.T) {
	now := time.Now()
	block := make(chan struct{})
	f := &fakeApprok{approval: "required", block: block}
	src := baseSources(&now)
	src.Approk = f
	checks := statusChecks(src)
	// If the page waits for approk, release it after a while so that the test
	// fails instead of hanging.
	time.AfterFunc(1500*time.Millisecond, func() { closeOnce(block) })
	start := time.Now()
	got := lights(checks(t.Context()))["approk"]
	if el := time.Since(start); el > 500*time.Millisecond {
		t.Errorf("the status page waited %v for approk", el)
	}
	if got.State != "unknown" || got.Text != "checking" {
		t.Errorf("before the first answer: %+v, want unknown checking", got)
	}
	// Concurrent pages start no second read while one is running.
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() { checks(t.Context()) })
	}
	wg.Wait()
	closeOnce(block)
	if got := approkLight(t, checks); got.State != "ok" {
		t.Fatalf("after the answer: %+v", got)
	}
	if f.count() != 1 {
		t.Errorf("%d reads while one was running, want 1", f.count())
	}

	// A stale cache with a slow approk: the page still returns at once and
	// shows the last answer with its age.
	block2 := make(chan struct{})
	f.mu.Lock()
	f.block = block2
	f.mu.Unlock()
	now = now.Add(approkCheckTTL + 5*time.Second)
	time.AfterFunc(1500*time.Millisecond, func() { closeOnce(block2) })
	start = time.Now()
	got = lights(checks(t.Context()))["approk"]
	if el := time.Since(start); el > 500*time.Millisecond {
		t.Errorf("the status page waited %v for a refresh", el)
	}
	if got.State != "ok" || got.Text != "connected" || !strings.Contains(got.Detail, "checked 35 s ago") {
		t.Errorf("stale cache: %+v, want the last answer with its age", got)
	}
	closeOnce(block2)
}

var closeMu sync.Mutex
var closed = map[chan struct{}]bool{}

func closeOnce(c chan struct{}) {
	closeMu.Lock()
	defer closeMu.Unlock()
	if !closed[c] {
		closed[c] = true
		close(c)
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
