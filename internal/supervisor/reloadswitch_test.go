package supervisor

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
)

// doneHookCtx runs a function once when Done is called: the supervisor asks for
// Done right when it hands a command to an actor, which makes that moment a
// place where a test can stop a reload.
type doneHookCtx struct {
	context.Context
	hook atomic.Pointer[func()]
}

func (c *doneHookCtx) Done() <-chan struct{} {
	if f := c.hook.Swap(nil); f != nil {
		(*f)()
	}
	return c.Context.Done()
}

// A restart changes the settings and the session of a server in one step: a call
// that is decided on the new settings gets the new session, and as long as the
// old session serves, the old settings hold. The test calls at the moment the
// reload hands the new config to the actor.
func TestReloadSwitchRestartChangesSettingsAndSessionTogether(t *testing.T) {
	var mu sync.Mutex
	got := map[string]int{}
	conn := &fakeConnector{}
	conn.setConnect(func(_ context.Context, srv *config.Server) (*fakeConn, error) {
		c, url := newFakeConn(), srv.URL
		c.call = func(context.Context, string) (*mcp.CallToolResult, error) {
			mu.Lock()
			defer mu.Unlock()
			got[url]++
			return &mcp.CallToolResult{}, nil
		}
		return c, nil
	})
	calls := func(url string) int {
		mu.Lock()
		defer mu.Unlock()
		return got[url]
	}
	sv := New(Options{Connector: conn})
	base, cancel := context.WithCancel(t.Context())
	ctx := &doneHookCtx{Context: base}
	done := make(chan error, 1)
	go func() {
		done <- sv.Run(ctx, parseConfig(t, `{"mcpServers": {"z": {"url": "http://h/one", "denyTools": ["echo"]}}}`))
	}()
	t.Cleanup(func() { cancel(); <-done })
	if err := sv.WaitReady(t.Context()); err != nil {
		t.Fatal(err)
	}

	errHidden := errors.New("the settings hide the tool")
	visible := func(context.Context) error {
		info, err := sv.Lookup("z")
		if err != nil {
			return err
		}
		if !info.Config.Filter().Allowed("echo") {
			return errHidden
		}
		return nil
	}
	// call decides like the hub: on the settings before the call and right
	// before it is sent.
	call := func(tool string) error {
		if tool == "echo" {
			if err := visible(t.Context()); err != nil {
				return err
			}
			_, err := sv.Call(WithBeforeSend(t.Context(), visible), "z", tool, nil)
			return err
		}
		_, err := sv.Call(t.Context(), "z", tool, nil)
		return err
	}
	if err := call("read"); err != nil || calls("http://h/one") != 1 {
		t.Fatalf("call before the reload = %v with %d calls at /one, want the session at /one up", err, calls("http://h/one"))
	}

	var ran bool
	var during error
	hook := func() { ran, during = true, call("echo") }
	ctx.hook.Store(&hook)
	if _, err := sv.Reload(t.Context(), parseConfig(t, `{"mcpServers": {"z": {"url": "http://h/two"}}}`)); err != nil {
		t.Fatal(err)
	}
	if !ran {
		t.Fatal("the reload did not pass the place where the test calls")
	}
	if !errors.Is(during, errHidden) {
		t.Errorf("echo while the old session serves = %v, want it decided on the old settings", during)
	}
	if n := calls("http://h/one"); n != 1 {
		t.Errorf("calls at /one = %d, want only the one before the reload", n)
	}
	if err := call("echo"); err != nil || calls("http://h/two") != 1 {
		t.Errorf("echo after the reload = %v with %d calls at /two, want it to pass", err, calls("http://h/two"))
	}
}

// Removed servers end at the same time, and Reload returns when all have ended.
func TestReloadSwitchRemovedServersEndTogether(t *testing.T) {
	h := newHarness(t, `{"mcpServers": {"a": {"url": "http://h/a"}, "b": {"url": "http://h/b"}}}`)
	h.waitStatus("a", StatusUp)
	h.waitStatus("b", StatusUp)
	gate := make(chan struct{})
	open := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(open)
	h.conn.mu.Lock()
	conns := append([]*fakeConn(nil), h.conn.conns...)
	h.conn.mu.Unlock()
	for _, c := range conns {
		c.closeGate = gate
	}

	live, returned := make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := h.sv.ReloadWith(t.Context(), parseConfig(t, `{"mcpServers": {}}`), func() { close(live) })
		returned <- err
	}()
	<-live
	eventually(t, "both sessions to be closing", func() bool { return conns[0].closing.Load() && conns[1].closing.Load() })
	select {
	case err := <-returned:
		t.Fatalf("ReloadWith returned (%v) before the removed servers ended", err)
	default:
	}
	open()
	if err := <-returned; err != nil {
		t.Fatal(err)
	}
}
