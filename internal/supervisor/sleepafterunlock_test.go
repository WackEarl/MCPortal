package supervisor

import (
	"testing"
)

func TestSleepAfterUnlockOrdinaryServers(t *testing.T) {
	h := newHarness(t, `{"mcpServers": {
		"http": {"url": "http://UP/plain"},
		"wake": {"url": "http://UP/wake", "wake": {"containers": ["c"]}},
		"stdio": {"command": "x"}}}`, func(o *Options) { o.Containers = newFakeContainers() })
	h.waitStatus("http", StatusUp)
	for _, name := range []string{"wake", "stdio"} {
		if err := h.sv.Wake(t.Context(), name); err != nil {
			t.Fatalf("Wake(%s) = %v", name, err)
		}
	}
	connects := h.conn.count.Load()

	for _, name := range []string{"http", "wake", "stdio"} {
		if err := h.sv.SleepAfterUnlock(t.Context(), name, []string{"a"}, []string{"b"}); err != nil {
			t.Fatalf("SleepAfterUnlock(%s) = %v", name, err)
		}
		if got := h.status(name); got != StatusUp {
			t.Errorf("status of %s with a holder = %q, want up", name, got)
		}
	}
	for name, want := range map[string]Status{"http": StatusUp, "wake": StatusSleeping, "stdio": StatusSleeping} {
		if err := h.sv.SleepAfterUnlock(t.Context(), name, []string{"a"}, nil); err != nil {
			t.Fatalf("SleepAfterUnlock(%s) = %v", name, err)
		}
		h.waitStatus(name, want)
	}
	if got := h.conn.count.Load(); got != connects {
		t.Errorf("connects = %d, want %d: the connected server must not reconnect", got, connects)
	}
	if err := h.sv.SleepAfterUnlock(t.Context(), "gone", []string{"a"}, nil); err != nil {
		t.Errorf("SleepAfterUnlock(unknown) = %v, want nil", err)
	}
	h.shutdown()
	if err := h.sv.SleepAfterUnlock(t.Context(), "stdio", []string{"a"}, nil); err != nil {
		t.Errorf("SleepAfterUnlock() after the stop = %v, want nil", err)
	}
}

func (e *varsEnv) wantStatus(bot, server string, want Status) {
	e.t.Helper()
	info, err := e.sv.InfoFor(bot, server)
	if err != nil {
		e.t.Fatal(err)
	}
	if info.Status != want {
		e.t.Errorf("status of %s for %s = %q, want %q", server, bot, info.Status, want)
	}
}

func (e *varsEnv) sleepAfterUnlock(server string, ended, holders []string) {
	e.t.Helper()
	if err := e.sv.SleepAfterUnlock(e.t.Context(), server, ended, holders); err != nil {
		e.t.Fatalf("SleepAfterUnlock(%s) = %v", server, err)
	}
}

// Only the instance of the bot whose window ended sleeps; the windows of bots
// at other instances do not count, and an instance of a bot that lost nothing
// stays up, window or not.
func TestSleepAfterUnlockTemplate(t *testing.T) {
	e := newVarsEnv(t, varsCfg)
	e.withTokens()
	for _, bot := range []string{"gary", "hiwy", "cody"} {
		if err := e.call(bot, "vikunja"); err != nil {
			t.Fatal(err)
		}
	}
	e.sleepAfterUnlock("vikunja", []string{"gary"}, []string{"hiwy"})
	e.wantStatus("gary", "vikunja", StatusSleeping)
	e.wantStatus("hiwy", "vikunja", StatusUp)
	e.wantStatus("cody", "vikunja", StatusUp) // no window, nothing ended
}

func TestSleepAfterUnlockSharedInstance(t *testing.T) {
	e := newVarsEnv(t, varsCfg)
	e.withTokens()
	for _, bot := range []string{"gary", "cody"} { // same team, same token
		if err := e.call(bot, "shared"); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(e.connections()); n != 1 {
		t.Fatalf("%d connections, want one shared instance", n)
	}
	e.sleepAfterUnlock("shared", []string{"gary"}, []string{"cody"})
	e.wantStatus("cody", "shared", StatusUp)
	e.sleepAfterUnlock("shared", []string{"gary", "cody"}, nil)
	e.wantStatus("cody", "shared", StatusSleeping)
}

func TestSleepAfterUnlockBotWithoutInstance(t *testing.T) {
	e := newVarsEnv(t, varsCfg)
	e.withTokens()
	e.sleepAfterUnlock("vikunja", []string{"gary"}, nil)
	e.sv.instMu.Lock()
	defer e.sv.instMu.Unlock()
	if n := len(e.sv.insts); n != 0 {
		t.Errorf("%d instances, want none", n)
	}
}
