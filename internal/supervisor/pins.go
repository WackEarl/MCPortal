package supervisor

import (
	"context"
	"errors"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/store"
	"github.com/WackEarl/mcportal/internal/toolpin"
)

// PinStore reads the approved tool definitions of a server (tool pinning,
// "pinTools").
type PinStore interface {
	ToolPins(ctx context.Context, server string) (map[string]store.ToolPin, error)
}

// pinReadTimeout bounds the read of the approvals: a request must not hang on
// the database, and a read that fails leaves the server without tools.
const pinReadTimeout = 5 * time.Second

// PinState is what tool pinning holds back on a server. Names are only for
// the callers inside MCPortal: a bot is told how many, never which.
type PinState struct {
	// New are the tools without an approval; they are not served.
	New []string
	// Changed are the approved tools whose definition the server changed; they
	// are served as approved.
	Changed []string
	// Unreadable is set when the approvals could not be read: no tool is served.
	Unreadable bool
}

// Pending is the number of tools that wait for an approval.
func (p *PinState) Pending() int {
	if p == nil {
		return 0
	}
	return len(p.New) + len(p.Changed)
}

// pinView applies tool pinning to the tools of a server with "pinTools": it
// returns what is served and what is held back. The approvals are read on
// every call (no cache), so that an approval of the operator, made in another
// process, takes effect at once. The hashes of tools are remembered in hashes,
// which is &sv.pinHashes for a list that is kept and nil for one that was made
// for this request (its tools would only fill the cache). Fails closed: if they cannot be read, or the
// supervisor has no store for them, nothing is approved and no tool is served.
func (sv *Supervisor) pinView(cfg *config.Server, tools []*mcp.Tool, hashes *toolpin.Hashes) ([]*mcp.Tool, *PinState) {
	sv.mu.RLock()
	read := sv.readPins
	sv.mu.RUnlock()
	pins := map[string]store.ToolPin{}
	err := errors.New("the supervisor does not run")
	if read != nil {
		pins, err = read(cfg.Name)
	}
	if err != nil {
		sv.opts.Logger.Error("cannot read the approved tools; serving none", "server", cfg.Name, "error", err.Error())
		return nil, &PinState{Unreadable: true}
	}
	v := hashes.Apply(tools, pins, cfg.Filter().Allowed)
	return v.Tools, &PinState{New: v.New, Changed: v.Changed}
}

// pinReader returns the function that reads the approvals of a server under
// ctx, the context of [Supervisor.Run], bounded by pinReadTimeout. It is kept in
// a field because the readers ([Supervisor.Lookup], [Supervisor.List]) have no
// context of their own. Without a store nothing is approved.
func (sv *Supervisor) pinReader(ctx context.Context) func(server string) (map[string]store.ToolPin, error) {
	return func(server string) (map[string]store.ToolPin, error) {
		if sv.opts.Pins == nil {
			return map[string]store.ToolPin{}, nil
		}
		ctx, cancel := context.WithTimeout(ctx, pinReadTimeout)
		defer cancel()
		return sv.opts.Pins.ToolPins(ctx, server)
	}
}

// withPins returns info with the tool list of a server with "pinTools" cut down
// to what its operator approved (see [toolpin.Apply]). Other servers are
// returned unchanged. It is the one place where the list that bots see and
// that the gate decides on is made, so a tool that is not approved does not
// exist anywhere: not in a list or a count, not for the schema check, the
// filter, the unlock gate or the call.
func (sv *Supervisor) withPins(info Info) Info {
	return sv.withPinsHashed(info, &sv.pinHashes)
}

// withSnapshotPins is withPins for an info whose tools may come from
// [Supervisor.snapshotTools]: that list is decoded anew for every request, so
// its hashes are not remembered.
func (sv *Supervisor) withSnapshotPins(info Info) Info {
	return sv.withPinsHashed(info, nil)
}

func (sv *Supervisor) withPinsHashed(info Info, hashes *toolpin.Hashes) Info {
	if info.Config == nil || !info.Config.PinTools || info.Config.Error != "" {
		return info
	}
	if !info.ToolsKnown {
		info.Pins = &PinState{}
		return info
	}
	info.Tools, info.Pins = sv.pinView(info.Config, info.Tools, hashes)
	return info
}

type servedToolKey struct{}

// WithServedTool tells [Supervisor.Call] which definition of its tool the
// caller decided on (the filter, the schema check, the unlock gate). For a
// server with tool pinning the call is only sent if the session it ends up on
// serves the tool with the same definition, see [ErrToolsChanged].
func WithServedTool(ctx context.Context, t *mcp.Tool) context.Context {
	return context.WithValue(ctx, servedToolKey{}, t)
}

// checkServed checks, on the session that a call is about to use, that tool is
// served and, if the caller said what it decided on ([WithServedTool]), that it
// is served as the caller saw it. The caller's list can be older than the
// session: it was read from the snapshot while the server slept, and waking it
// can bring a new list. A change that matters, such as a lost readOnlyHint, is
// then not decided on by the gate that has already run.
func (sv *Supervisor) checkServed(ctx context.Context, cfg *config.Server, tools []*mcp.Tool, tool string) error {
	served, state := sv.pinView(cfg, tools, &sv.pinHashes)
	if state.Unreadable {
		return ErrPinsUnreadable
	}
	var now *mcp.Tool
	for _, t := range served {
		if t.Name == tool {
			now = t
			break
		}
	}
	if now == nil {
		return ErrToolsChanged
	}
	want, _ := ctx.Value(servedToolKey{}).(*mcp.Tool)
	if want == nil {
		return nil
	}
	// Both can be copies made for one check (a changed tool): do not add them.
	a, errA := sv.pinHashes.Hash(want)
	b, errB := sv.pinHashes.Hash(now)
	if errA != nil || errB != nil || a != b {
		return ErrToolsChanged
	}
	return nil
}
