package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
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
		{"unknown unavailable", "", fmt.Errorf("%w: something odd", approk.ErrUnavailable), "failed", "not reachable"},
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

// The light with the real client: an approk that is up but answers something
// else than its API (a redirect from a proxy, a 502, a sign-in page) is not
// "not reachable": the light says what happened, without an address or token.
func TestApprokLightSaysWhatApprokAnswered(t *testing.T) {
	const token = "s3cret-token"
	for _, tc := range []struct {
		name       string
		handler    http.HandlerFunc
		wantText   string
		wantDetail string
	}{
		{"redirect", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://approk.internal:8443/", http.StatusMovedPermanently)
		}, "unexpected answer", "redirect (HTTP 301)"},
		{"bad gateway", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }, "unexpected answer", "HTTP 502"},
		{"sign-in page", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>sign in</html>")) }, "unexpected answer", "not from approk's API"},
		{"token rejected", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }, "refused", "HTTP 401"},
		{"working", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"summary":{"id":"mcportal-unlock","approval":"required"}}`))
		}, "connected", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()
			client, err := approk.New(approk.Options{BaseURL: srv.URL, Token: token})
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			src := baseSources(&now)
			src.Approk = client
			got := approkLight(t, statusChecks(src))
			if got.Text != tc.wantText || !strings.Contains(got.Detail, tc.wantDetail) {
				t.Errorf("approk light = %+v, want text %q with %q in the detail", got, tc.wantText, tc.wantDetail)
			}
			if s := fmt.Sprintf("%+v", got); strings.Contains(s, token) || strings.Contains(s, "approk.internal") || strings.Contains(s, "127.0.0.1") {
				t.Errorf("the light leaks an address or the token: %s", s)
			}
		})
	}
}

// Without an approk the light is "not reachable" only for what is just that:
// a port nobody listens on.
func TestApprokLightForAClosedPort(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	client, err := approk.New(approk.Options{BaseURL: url, Token: "t"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	src := baseSources(&now)
	src.Approk = client
	got := approkLight(t, statusChecks(src))
	if got.Text != "not reachable" || got.State != "failed" || !strings.Contains(got.Detail, "connection failed") {
		t.Errorf("approk light = %+v", got)
	}
}

// A red approk light is logged when it turns red or its reason changes, not
// on every refresh; the return to normal is logged once.
func TestApprokLightLogsWhenItChanges(t *testing.T) {
	var buf syncBuffer
	// The refresh runs in the background and reads the clock while the test
	// moves it, so the clock has a lock.
	var mu sync.Mutex
	now := time.Now()
	src := baseSources(&now)
	src.Now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	src.Log = slog.New(slog.NewTextHandler(&buf, nil))
	f := &fakeApprok{}
	src.Approk = f
	checks := statusChecks(src)
	reads := 0
	// step lets the cache expire, sets what approk answers and waits until the
	// read has finished (the light then says it was checked just now); the
	// line, if any, is written by then.
	step := func(approval string, err error) {
		t.Helper()
		mu.Lock()
		now = now.Add(approkCheckTTL + time.Second)
		mu.Unlock()
		f.set(approval, err)
		reads++
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			c := lights(checks(t.Context()))["approk"]
			if f.count() >= reads && strings.Contains(c.Detail, "checked just now") {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("approk was read %d times, want %d; light %+v", f.count(), reads, c)
			}
		}
	}
	down := fmt.Errorf("%w: boom at https://approk.internal", approk.ErrUnavailable)
	step("", down)                     // turns red: logged
	step("", down)                     // still red, same reason
	step("", context.DeadlineExceeded) // red, other reason: logged
	step("required", nil)              // back to normal: logged
	step("required", nil)              // still normal
	step("", down)                     // red again: logged
	log := buf.String()
	if n := strings.Count(log, "the approk light is red"); n != 3 {
		t.Errorf("logged the red light %d times, want 3 (turned red, other reason, red again):\n%s", n, log)
	}
	if n := strings.Count(log, "the approk light is back to normal"); n != 1 {
		t.Errorf("logged the return to normal %d times, want once:\n%s", n, log)
	}
	if strings.Contains(log, "approk.internal") {
		t.Errorf("the log has the address:\n%s", log)
	}
}

// syncBuffer is a log sink the background refresh writes to while the test
// reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
