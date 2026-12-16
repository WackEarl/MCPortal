package main

import (
	"context"
	"log/slog"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/events"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/toolpin"
)

// Limits of the tool_changed event.
const (
	// maxEventTools caps each list of tool names of one event.
	maxEventTools = 50
	// pinReadBudget bounds the read of the approvals after a connect.
	pinReadBudget = 5 * time.Second
)

// pinToolName is what a tool name in an event must look like. A server writes
// its tool names, and an event goes to a webhook that may feed a model, so a
// name that is not a plain identifier is counted but not passed on.
var pinToolName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

// pinStore is what the watcher reads.
type pinStore interface {
	ToolPins(ctx context.Context, server string) (map[string]store.ToolPin, error)
}

// pinWatch looks at the tool list of a server with "pinTools" after every
// connect and reports what waits for an approval: a log line and, once the
// operator has approved something, the event tool_changed. The approval itself
// is not decided here; the supervisor already serves only what is approved.
type pinWatch struct {
	pins pinStore
	log  *slog.Logger
	emit func(typ string, data map[string]any)

	mu   sync.Mutex
	seen map[string]map[string]bool // server -> "state:tool:hash" reported before
}

func newPinWatch(pins pinStore, log *slog.Logger, emit func(string, map[string]any)) *pinWatch {
	return &pinWatch{pins: pins, log: log, emit: emit, seen: map[string]map[string]bool{}}
}

// onTools is supervisor.Options.OnTools. It runs in the connect goroutine of
// the server and never blocks on anything but one small database read.
func (w *pinWatch) onTools(ctx context.Context, cfg *config.Server, tools []*mcp.Tool) {
	if !cfg.PinTools || cfg.Error != "" {
		return
	}
	// The read is short and the finding is worth keeping if the session ends.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pinReadBudget)
	defer cancel()
	pins, err := w.pins.ToolPins(ctx, cfg.Name)
	if err != nil {
		w.log.Error("cannot read the approved tools", "server", cfg.Name, "error", err.Error())
		return
	}
	var changed, added []string
	current := map[string]bool{}
	var fresh []string // what was not reported at an earlier connect
	for _, e := range toolpin.Classify(tools, pins, cfg.Filter().Allowed) {
		var list *[]string
		switch e.State {
		case toolpin.Changed:
			list = &changed
		case toolpin.New:
			list = &added
		default:
			continue
		}
		*list = append(*list, e.Name)
		key := string(e.State) + ":" + e.Name + ":" + e.Hash
		current[key] = true
		if !w.reported(cfg.Name, key) {
			fresh = append(fresh, key)
		}
	}
	w.remember(cfg.Name, current)
	if len(changed)+len(added) == 0 {
		return
	}
	if len(pins) == 0 {
		// Nothing was approved yet: the baseline is waiting, which is no change.
		if len(fresh) > 0 {
			w.log.Warn("tool pinning is on and no tool is approved yet, so none is served; review and approve them with \"mcportal pin\"",
				"server", cfg.Name, "tools", len(added))
		}
		return
	}
	if len(fresh) == 0 {
		return // the operator was told about exactly these at an earlier connect
	}
	w.log.Warn("the server's tools changed; the new definitions wait for the operator, changed tools stay as approved and new tools are not served",
		"server", cfg.Name, "changed", len(changed), "new", len(added))
	w.emit(events.ToolChanged, map[string]any{
		"server": cfg.Name, "changed": eventNames(changed), "new": eventNames(added), "pending": len(changed) + len(added),
	})
}

func (w *pinWatch) reported(server, key string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.seen[server][key]
}

// remember replaces what was reported for server: a tool that was approved or
// that went back to its approved definition is reported again if it changes
// again.
func (w *pinWatch) remember(server string, current map[string]bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(current) == 0 {
		delete(w.seen, server)
		return
	}
	w.seen[server] = current
}

// eventNames returns the names that may go into an event: plain identifiers,
// at most maxEventTools. The count in the event says how many tools wait.
func eventNames(names []string) []string {
	out := []string{}
	for _, n := range names {
		if len(out) == maxEventTools {
			break
		}
		if pinToolName.MatchString(n) {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}
