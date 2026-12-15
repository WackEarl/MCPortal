package main

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/WackEarl/mcportal/internal/approk"
	"github.com/WackEarl/mcportal/internal/web"
)

// The lights of the status page. Database and Servers are the two parts of
// /readyz; Approk and Webhook exist as features and show as off when they are
// not configured. The texts are fixed words: nothing from an error (an
// address, a token) reaches the page.
const (
	approkCheckTimeout = 10 * time.Second
	approkCheckTTL     = 30 * time.Second
)

// statusSources is what the status checks read.
type statusSources struct {
	// DatabaseOK pings the database; ServersReady is true once the servers
	// were started (together they are /readyz).
	DatabaseOK   func(context.Context) bool
	ServersReady func() bool
	// Approk is nil when the approk binding is off.
	Approk approvalReader
	// CallbackOn is true when the callback endpoint is served.
	CallbackOn bool
	// LastDelivery is when the newest approk callback arrived.
	LastDelivery func(context.Context) (time.Time, bool, error)
	Now          func() time.Time
	// Log, if set, gets a line when the approk light turns red or changes its
	// reason, and when it is back to normal. The light is read when the status
	// page is opened, so that is when a line can appear.
	Log *slog.Logger
}

// statusChecks returns the function behind the lights of the status page.
func statusChecks(src statusSources) func(context.Context) []web.Check {
	probe := &approkProbe{reader: src.Approk, now: src.Now, log: src.Log}
	return func(ctx context.Context) []web.Check {
		db := web.Check{Label: "Database", State: "ok", Text: "ok"}
		if !src.DatabaseOK(ctx) {
			db.State, db.Text = "failed", "not ready"
		}
		sv := web.Check{Label: "Servers", State: "ok", Text: "started"}
		if !src.ServersReady() {
			sv.State, sv.Text = "failed", "not started"
		}
		return []web.Check{db, sv, probe.check(ctx), webhookCheck(ctx, src)}
	}
}

func webhookCheck(ctx context.Context, src statusSources) web.Check {
	c := web.Check{Label: "Webhook", State: "off", Text: "off"}
	switch {
	case src.Approk == nil:
		c.Detail = "approk is not configured"
	case !src.CallbackOn:
		c.Detail = "no callback secret; MCPortal polls approk"
	default:
		c.State, c.Text, c.Detail = "ok", "on", "no callback in the last 24 hours"
		if at, ok, err := src.LastDelivery(ctx); err == nil && ok {
			c.Detail = "last callback " + at.UTC().Format("2006-01-02 15:04:05 UTC")
		}
	}
	return c
}

// approkProbe reads the unlock action from approk, as checkApprokAction does
// at start, and keeps the answer for a short time so that reloading the page
// does not hit approk every time. The read runs in the background: the page
// shows the last answer with its age and never waits for approk.
type approkProbe struct {
	reader approvalReader
	now    func() time.Time
	log    *slog.Logger

	mu      sync.Mutex
	at      time.Time // when the last read finished
	last    web.Check
	have    bool
	running bool
	// done, if set, is called after every refresh (tests wait on it).
	done func()
}

// check returns the cached light and starts a refresh when the cache is
// stale. It does not wait for approk and holds the lock only for the cache.
func (p *approkProbe) check(ctx context.Context) web.Check {
	if p.reader == nil {
		return web.Check{Label: "approk", State: "off", Text: "off", Detail: "unlock requests are decided with the CLI"}
	}
	p.mu.Lock()
	if !p.running && (!p.have || p.now().Sub(p.at) >= approkCheckTTL) {
		p.running = true
		go p.refresh(context.WithoutCancel(ctx))
	}
	have, c, at := p.have, p.last, p.at
	p.mu.Unlock()
	if !have {
		return web.Check{Label: "approk", State: "unknown", Text: "checking", Detail: "approk has not answered yet"}
	}
	c.Detail = joinDetail(c.Detail, "checked "+ago(p.now().Sub(at)))
	return c
}

// refresh reads the unlock action once, without holding the lock, and
// stores the result.
func (p *approkProbe) refresh(parent context.Context) {
	ctx, cancel := context.WithTimeout(parent, approkCheckTimeout)
	defer cancel()
	approval, err := p.reader.ActionApproval(ctx)
	c := web.Check{Label: "approk", State: "ok", Text: "connected"}
	switch {
	case err == nil && approval != "required":
		c.State, c.Text, c.Detail = "warn", "connected, approval not required", "the unlock action does not require an approval"
	case err == nil:
	case approk.Classify(err) == approk.Refused:
		c.State, c.Text, c.Detail = "failed", "refused", "check the token and the unlock action: "+approk.Reason(err)
	case approk.Classify(err) == approk.Unexpected:
		// approk is there, but it did not answer like approk: say what.
		c.State, c.Text, c.Detail = "failed", "unexpected answer", approk.Reason(err)
	default:
		c.State, c.Text, c.Detail = "failed", "not reachable", approk.Reason(err)
	}
	// Only one refresh runs at a time (p.running), so p.last is stable here.
	// The line is written before the result is published: whoever sees the red
	// light can rely on the log line being there. A red light is logged when it
	// turns red or its reason changes, a return to normal once.
	p.mu.Lock()
	was, have := p.last, p.have
	p.mu.Unlock()
	if p.log != nil {
		switch {
		case c.State == "failed" && (!have || was.Text != c.Text || was.Detail != c.Detail):
			p.log.Warn("the approk light is red", "state", c.Text, "reason", approk.Reason(err))
		case c.State != "failed" && have && was.State == "failed":
			p.log.Info("the approk light is back to normal", "state", c.Text)
		}
	}
	p.mu.Lock()
	p.running = false
	p.have = true
	p.at, p.last = p.now(), c
	done := p.done
	p.mu.Unlock()
	if done != nil {
		done()
	}
}

func joinDetail(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

// ago formats how long ago something happened.
func ago(d time.Duration) string {
	switch {
	case d < time.Second:
		return "just now"
	case d < time.Minute:
		return fmt.Sprintf("%d s ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	}
	return fmt.Sprintf("%d h ago", int(d.Hours()))
}
