package main

import (
	"context"
	"errors"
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
	approkCheckTimeout = 3 * time.Second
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
}

// statusChecks returns the function behind the lights of the status page.
func statusChecks(src statusSources) func(context.Context) []web.Check {
	probe := &approkProbe{reader: src.Approk, now: src.Now}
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
// does not hit approk every time.
type approkProbe struct {
	reader approvalReader
	now    func() time.Time

	mu   sync.Mutex
	at   time.Time
	last web.Check
}

func (p *approkProbe) check(ctx context.Context) web.Check {
	if p.reader == nil {
		return web.Check{Label: "approk", State: "off", Text: "off", Detail: "unlock requests are decided with the CLI"}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.at.IsZero() && p.now().Sub(p.at) < approkCheckTTL {
		return p.last
	}
	ctx, cancel := context.WithTimeout(ctx, approkCheckTimeout)
	defer cancel()
	approval, err := p.reader.ActionApproval(ctx)
	c := web.Check{Label: "approk", State: "ok", Text: "connected"}
	switch {
	case err == nil && approval != "required":
		c.State, c.Detail = "warn", "the unlock action does not require an approval"
	case errors.Is(err, approk.ErrRefused):
		c.State, c.Text, c.Detail = "failed", "refused", "check the token and the unlock action"
	case err != nil:
		c.State, c.Text = "failed", "not reachable"
	}
	p.at, p.last = p.now(), c
	return c
}
