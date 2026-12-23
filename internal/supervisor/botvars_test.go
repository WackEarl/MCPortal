package supervisor

import (
	"errors"
	"strings"
	"testing"
)

// Until the instances per bot exist a template is not served: fail closed, with
// a reason, and no connection is made. The other servers are not touched.
func TestBotVarsTemplateIsNotServedYet(t *testing.T) {
	h := newHarness(t, `{"mcpServers": {"t": {"url": "http://UP/${bot.name}"}, "ok": {"command": "x"}}}`)
	if got := h.status("t"); got != StatusConfigError {
		t.Errorf("status of a template = %q, want config_error", got)
	}
	if _, err := h.sv.Call(t.Context(), "t", "echo", nil); !errors.Is(err, ErrConfig) {
		t.Errorf("Call(template) error = %v, want ErrConfig", err)
	}
	if info, _ := h.sv.Info("t"); !strings.Contains(info.Config.Error, "bot variables: runtime not available") {
		t.Errorf("Error = %q", info.Config.Error)
	}
	h.conn.mu.Lock()
	n := len(h.conn.conns)
	h.conn.mu.Unlock()
	if n != 0 {
		t.Errorf("%d connections were made for a template", n)
	}
	if _, err := h.sv.Call(t.Context(), "ok", "echo", nil); err != nil {
		t.Errorf("another server: %v", err)
	}
	// A reload keeps it closed.
	if _, err := h.sv.Reload(t.Context(), parseConfig(t, `{"mcpServers": {"t": {"url": "http://UP/${bot.name}/2"}}}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.sv.Call(t.Context(), "t", "echo", nil); !errors.Is(err, ErrConfig) {
		t.Errorf("Call(template) after reload error = %v, want ErrConfig", err)
	}
}
