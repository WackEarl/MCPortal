package approk_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/WackEarl/mcportal/internal/approk"
	"github.com/WackEarl/mcportal/internal/clock"
)

type floodReconciler struct{ calls atomic.Int32 }

func (c *floodReconciler) ReconcileRun(context.Context, string) error {
	c.calls.Add(1)
	return nil
}

type rejectLogEnv struct {
	h   http.Handler
	clk *clock.Fake
	log *bytes.Buffer
	rec *floodReconciler
}

func newRejectLogEnv() *rejectLogEnv {
	e := &rejectLogEnv{
		clk: clock.NewFake(time.Unix(1_800_000_000, 0)),
		log: &bytes.Buffer{},
		rec: &floodReconciler{},
	}
	e.h = approk.NewCallbackHandler(approk.CallbackOptions{
		Secret: secret, Clock: e.clk, Deliveries: memDeliveries{}, Reconciler: e.rec,
		Logger: slog.New(slog.NewTextHandler(e.log, nil)),
	})
	return e
}

// post sends body with the given signature header and returns the status.
func (e *rejectLogEnv) post(t *testing.T, sig string, body []byte) int {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/approk/callback", bytes.NewReader(body))
	req.Header.Set(approk.HeaderSignature, sig)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec.Code
}

func (e *rejectLogEnv) badSignature(t *testing.T) int {
	t.Helper()
	body := []byte(`{"delivery_id":"d","run_id":"r"}`)
	return e.post(t, approk.Sign("other", e.clk.Now(), body), body)
}

func (e *rejectLogEnv) lines(substr string) int {
	return strings.Count(e.log.String(), substr)
}

func TestCallbackRejectLogIsLimited(t *testing.T) {
	e := newRejectLogEnv()
	for i := range 100 {
		if code := e.badSignature(t); code != http.StatusUnauthorized {
			t.Fatalf("request %d: status %d, want 401", i, code)
		}
	}
	if n := e.lines("approk callback rejected"); n != 1 {
		t.Fatalf("%d log lines for 100 rejected callbacks, want 1:\n%s", n, e.log.String())
	}
	if strings.Contains(e.log.String(), "suppressed") {
		t.Errorf("the first line must not carry suppressed:\n%s", e.log.String())
	}

	e.clk.Advance(11 * time.Second)
	if code := e.badSignature(t); code != http.StatusUnauthorized {
		t.Fatalf("status %d after the window, want 401", code)
	}
	if n := e.lines("approk callback rejected"); n != 2 {
		t.Fatalf("%d log lines after the window, want 2:\n%s", n, e.log.String())
	}
	if !strings.Contains(e.log.String(), "suppressed=99") {
		t.Errorf("the new line must say suppressed=99:\n%s", e.log.String())
	}

	// A quiet window afterwards logs without the key.
	e.clk.Advance(11 * time.Second)
	e.badSignature(t)
	if n := e.lines("suppressed"); n != 1 {
		t.Errorf("%d lines with suppressed, want 1:\n%s", n, e.log.String())
	}
}

func TestCallbackRejectLogSharedBetweenReasons(t *testing.T) {
	e := newRejectLogEnv()
	if code := e.badSignature(t); code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401", code)
	}
	// Right signature, body that is no callback: the other warning.
	body := []byte(`[]`)
	if code := e.post(t, approk.Sign(secret, e.clk.Now(), body), body); code != http.StatusUnauthorized {
		t.Fatalf("status %d for an invalid body, want 401", code)
	}
	if n := e.lines("level=WARN"); n != 1 {
		t.Fatalf("%d warnings in one window, want 1:\n%s", n, e.log.String())
	}

	e.clk.Advance(11 * time.Second)
	e.post(t, approk.Sign(secret, e.clk.Now(), body), body)
	if n := e.lines("approk callback without a valid body"); n != 1 || !strings.Contains(e.log.String(), "suppressed=1") {
		t.Errorf("want one invalid-body line with suppressed=1:\n%s", e.log.String())
	}
}

func TestCallbackValidRequestsStillWorkAfterFlood(t *testing.T) {
	e := newRejectLogEnv()
	for range 100 {
		e.badSignature(t)
	}
	body := []byte(`{"delivery_id":"d-ok","run_id":"r-ok"}`)
	if code := e.post(t, approk.Sign(secret, e.clk.Now(), body), body); code != http.StatusOK {
		t.Fatalf("valid callback after the flood: status %d, want 200", code)
	}
	if n := e.rec.calls.Load(); n != 1 {
		t.Errorf("reconciler called %d times, want 1", n)
	}
}
