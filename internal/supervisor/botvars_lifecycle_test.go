package supervisor

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// settled waits until no instance of the server has a config on its way to
// the actor: the actor has taken every reload, and a round trip makes sure
// that it handled it.
func (e *varsEnv) settled(bot, server string) {
	e.t.Helper()
	eventually(e.t, "the reloads to reach the instances", func() bool {
		e.sv.instMu.Lock()
		defer e.sv.instMu.Unlock()
		for _, in := range e.sv.insts {
			if in.sending || in.pend != nil {
				return false
			}
		}
		return true
	})
	if err := e.sv.Prewarm(asBot(bot), server); err != nil {
		e.t.Fatal(err)
	}
}

// An instance that a reload replaces or removes ends its actor, so nothing
// leaks, one goroutine per instance that ever existed.
func TestBotVarsReleaseEndsTheActor(t *testing.T) {
	e := newVarsEnv(t, reloadCfg("helfer"))
	e.withTokens()
	for _, bot := range []string{"gary", "hiwy"} {
		if err := e.call(bot, "vikunja"); err != nil {
			t.Fatal(err)
		}
	}
	hiwy, err := e.sv.instanceOf("vikunja", "hiwy", false)
	if err != nil || hiwy == nil {
		t.Fatalf("instanceOf(hiwy) = %v, %v", hiwy, err)
	}
	gary, _ := e.sv.instanceOf("vikunja", "gary", false)

	e.reload(reloadCfg("neu")) // hiwy's instance is replaced
	select {
	case <-hiwy.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the actor of the replaced instance is still running")
	}
	select {
	case <-gary.done:
		t.Fatal("the actor of gary's instance ended with a change of hiwy's label")
	default:
	}

	e.reload(`{"mcpServers": {"other": {"command": "x"}}}`) // the server is gone
	select {
	case <-gary.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the actor of the instance of a removed server is still running")
	}
}

// An instance that stays (same resolved server) takes the other settings of
// the new config, the idle time here.
func TestBotVarsUnchangedInstanceTakesNewSettings(t *testing.T) {
	e := newVarsEnv(t, varsCfg)
	e.withTokens()
	if err := e.call("gary", "vikunja"); err != nil {
		t.Fatal(err)
	}
	e.reload(strings.ReplaceAll(varsCfg, `"idleMinutes": 5`, `"idleMinutes": 1`))
	e.settled("gary", "vikunja")
	if n := len(e.connections()); n != 1 {
		t.Fatalf("%d connections, want the one that stays", n)
	}
	// The next call arms the idle timer with the idle time that the actor has.
	if err := e.call("gary", "vikunja"); err != nil {
		t.Fatal(err)
	}
	e.settled("gary", "vikunja")
	time.Sleep(20 * time.Millisecond)
	e.clk.Advance(2 * time.Minute) // more than the new idle time, less than the old one
	eventually(t, "gary's instance to sleep with the new idle time", func() bool {
		info, _ := e.sv.InfoFor("gary", "vikunja")
		return info.Status == StatusSleeping
	})
}

// Nobody can start an instance after the supervisor was stopped.
func TestBotVarsNoInstanceAfterStop(t *testing.T) {
	e := newVarsEnv(t, varsCfg)
	e.withTokens()
	e.stop()
	select {
	case <-e.done:
	case <-time.After(20 * time.Second):
		t.Fatal("Run did not return")
	}
	e.once.Do(func() {})
	err := e.call("gary", "vikunja")
	if !errors.Is(err, ErrStopped) {
		t.Errorf("call after stop = %v, want ErrStopped", err)
	}
	if n := len(e.connections()); n != 0 {
		t.Errorf("%d connections after stop, want none", n)
	}
}
