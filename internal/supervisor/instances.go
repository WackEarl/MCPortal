package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/auth"
	"github.com/WackEarl/mcportal/internal/config"
)

// DefaultMaxBotInstances is the most upstream instances of servers with bot
// variables (MCPORTAL_MAX_BOT_INSTANCES).
const DefaultMaxBotInstances = 64

// snapshotReadTimeout limits the read of a saved tool list for a bot that has
// no instance yet.
const snapshotReadTimeout = 5 * time.Second

// ErrTooManyInstances is returned for a call that would need one instance more
// than MaxBotInstances allows.
var ErrTooManyInstances = errors.New("too many instances of servers with bot variables (MCPORTAL_MAX_BOT_INSTANCES)")

// errNeedsBot is the config error of the shell of a template: a call without
// a bot (an internal caller) cannot be resolved.
const errNeedsBot = "bot variables: the server is resolved per bot and has no instance without one"

// A server with bot variables (a template, 12.3b) is a shell, an ordinary
// server with a config error that stands for it in the lists, and an instance
// per distinct set of resolved start parameters. An instance is an ordinary
// actor (idle, ping, reconnect, drain) that connects only on a call; bots whose
// resolved parameters are equal share it. The bot comes from the context of the
// call (auth.Bot), never from the arguments.

// template is the state of one template server: how it is configured and which
// bots are bound to which instance.
type template struct {
	cfg  *config.Server
	bots map[string]*binding
}

// binding ties a bot to its instance.
type binding struct {
	key   string
	files []config.SecretFile
}

// instance is a running (or sleeping) upstream of a template.
type instance struct {
	srv  *server
	bots map[string]struct{}
	// pend is the config that the sender still has to hand to the actor; sending
	// says that a sender runs (both under sv.instMu).
	pend    *config.Server
	sending bool
}

func instanceKey(name, hash string) string { return name + "\x00" + hash }

// pick returns the actor a call of ctx goes to: the server itself, or for a
// template the instance of the calling bot, which create makes if it does not
// exist yet.
func (sv *Supervisor) pick(ctx context.Context, name string, create bool) (*server, error) {
	s, err := sv.lookup(name)
	if err != nil {
		return nil, err
	}
	sv.instMu.Lock()
	t := sv.tmpls[name]
	sv.instMu.Unlock()
	if t == nil {
		return s, nil
	}
	bot, ok := auth.Bot(ctx)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrConfig, errNeedsBot)
	}
	return sv.instanceOf(name, bot, create) //nolint:contextcheck // an instance lives as long as the supervisor run, not as long as the call
}

// instanceOf returns the instance of bot for the template name. Without create
// a bot that has none yet gets nil.
func (sv *Supervisor) instanceOf(name, bot string, create bool) (*server, error) {
	sv.instMu.Lock()
	defer sv.instMu.Unlock()
	t := sv.tmpls[name]
	if t == nil {
		return nil, ErrUnknownServer
	}
	if b := t.bots[bot]; b != nil {
		return sv.insts[b.key].srv, nil
	}
	if !create {
		return nil, nil
	}
	if sv.closing {
		return nil, ErrStopped
	}
	if err := sv.bind(name, t, bot); err != nil {
		if errors.Is(err, ErrTooManyInstances) {
			sv.opts.Logger.Warn("bot instance limit reached; raise MCPORTAL_MAX_BOT_INSTANCES", "server", name, "bot", bot, "limit", sv.limit())
		}
		return nil, err
	}
	return sv.insts[t.bots[bot].key].srv, nil
}

// bind resolves the template for bot and ties the bot to the instance of the
// result, which it makes if it does not exist. A previous binding that now
// leads elsewhere is released. The errors name no value. sv.instMu is held.
func (sv *Supervisor) bind(name string, t *template, bot string) error {
	role, labels, err := sv.cur.Access.Vars(bot)
	if err != nil {
		return fmt.Errorf("%w: the bot has no usable access", ErrConfig)
	}
	res, files, err := t.cfg.ForBot(config.BotVars{Name: bot, Role: role, Labels: labels})
	if err != nil {
		// Keep what was read: a file that appears later is noticed.
		sv.failedFiles[instanceKey(name, bot)] = files
		return fmt.Errorf("%w: %w", ErrConfig, err)
	}
	delete(sv.failedFiles, instanceKey(name, bot))
	key := instanceKey(name, res.StartHash())
	old := t.bots[bot]
	in := sv.insts[key]
	if in != nil {
		// Same resolved parameters: share. Other fields (idle time, limits)
		// follow the config.
		sv.update(in, res)
	} else {
		n := len(sv.insts)
		if old != nil && len(sv.insts[old.key].bots) == 1 {
			n-- // the old instance goes away with this bot
		}
		if n >= sv.limit() {
			return ErrTooManyInstances
		}
		in = sv.startInstance(name, key, res)
	}
	if old != nil && old.key != key {
		sv.release(bot, old)
	}
	in.bots[bot] = struct{}{}
	t.bots[bot] = &binding{key: key, files: files}
	return nil
}

func (sv *Supervisor) limit() int {
	if sv.opts.MaxBotInstances > 0 {
		return sv.opts.MaxBotInstances
	}
	return DefaultMaxBotInstances
}

// startInstance makes the actor of a new instance. sv.instMu is held.
func (sv *Supervisor) startInstance(name, key string, cfg *config.Server) *instance {
	rctx, cancel := context.WithCancel(sv.runCtx)
	s := &server{
		name:   name,
		key:    key,
		lazy:   true,
		cmds:   make(chan any),
		done:   make(chan struct{}),
		cancel: cancel,
		run:    sv.runCtx.Done(),
		cfg:    cfg,
		status: StatusSleeping,
	}
	a := newActor(sv, s)
	a.loadSnapshot(rctx)
	sv.wg.Go(func() { a.run(rctx) })
	in := &instance{srv: s, bots: map[string]struct{}{}}
	sv.insts[key] = in
	return in
}

// update gives a running instance the config its bots resolve to now.
func (sv *Supervisor) update(in *instance, cfg *config.Server) {
	in.srv.setConfig(cfg)
	// The actor takes it when it is free; a waiting caller is no reason to
	// block the reload. One sender per instance hands over the latest config,
	// so two quick reloads cannot leave the actor with the older one.
	in.pend = cfg
	if in.sending {
		return
	}
	in.sending = true
	go func() {
		for {
			sv.instMu.Lock()
			c := in.pend
			in.pend = nil
			if c == nil {
				in.sending = false
				sv.instMu.Unlock()
				return
			}
			sv.instMu.Unlock()
			_ = in.srv.send(sv.runCtx, reloadCmd{cfg: c})
		}
	}()
}

// release takes bot off its instance; an instance without a bot is stopped.
// Running calls get the drain time.
func (sv *Supervisor) release(bot string, b *binding) {
	in := sv.insts[b.key]
	if in == nil {
		return
	}
	delete(in.bots, bot)
	if len(in.bots) > 0 {
		return
	}
	delete(sv.insts, b.key)
	go func() {
		reply := make(chan error, 1)
		if in.srv.send(sv.runCtx, sleepCmd{reply: reply}) == nil {
			select {
			case err := <-reply:
				_ = err // the instance goes away either way
			case <-in.srv.done:
			case <-sv.runCtx.Done():
			}
		}
		in.srv.cancel()
	}()
}

// idleInstances reports whether name is a template and returns the instances
// of the bots ended that no holder shares, each once. A bot without an
// instance gets none.
func (sv *Supervisor) idleInstances(name string, ended, holders []string) ([]*server, bool) {
	sv.instMu.Lock()
	defer sv.instMu.Unlock()
	t := sv.tmpls[name]
	if t == nil {
		return nil, false
	}
	var idle []*server
	for _, bot := range ended {
		b := t.bots[bot]
		if b == nil {
			continue
		}
		in := sv.insts[b.key]
		held := slices.ContainsFunc(holders, func(h string) bool { _, ok := in.bots[h]; return ok })
		if !held && !slices.Contains(idle, in.srv) {
			idle = append(idle, in.srv)
		}
	}
	return idle, true
}

// syncTemplates makes the templates follow cfg after a reload: a server that
// is gone or no template any more loses its instances, and every bound bot is
// resolved again, so that a changed secret file, label or role takes effect,
// and only an instance whose resolved parameters changed is replaced. A bot
// that may no longer use the server loses its instance.
func (sv *Supervisor) syncTemplates(cfg *config.Config) {
	sv.instMu.Lock()
	defer sv.instMu.Unlock()
	sv.cur = cfg
	// Forget the files of failed resolutions: a bot without an instance is
	// resolved again at its next call, so an old state would only make the
	// watcher reload at every poll. A bound bot that fails below is recorded
	// again, in the state of now.
	clear(sv.failedFiles)
	for name, t := range sv.tmpls {
		next := cfg.Servers[name]
		if next == nil || !next.PerBot || next.Error != "" {
			for bot, b := range t.bots {
				sv.release(bot, b)
			}
			delete(sv.tmpls, name)
			continue
		}
		t.cfg = next
		for _, bot := range slices.Sorted(maps.Keys(t.bots)) {
			if !cfg.Access.Allows(bot, name) {
				sv.opts.Logger.Info("bot instance released: the bot may no longer use the server", "server", name, "bot", bot)
				sv.release(bot, t.bots[bot])
				delete(t.bots, bot)
			}
		}
	}
	// Only now, when every place that became free is free: resolve the rest.
	for name, t := range sv.tmpls {
		for _, bot := range slices.Sorted(maps.Keys(t.bots)) {
			if err := sv.bind(name, t, bot); err != nil {
				sv.opts.Logger.Warn("bot instance not kept after a reload", "server", name, "bot", bot, "error", err.Error())
				sv.release(bot, t.bots[bot])
				delete(t.bots, bot)
			}
		}
	}
	for name, s := range cfg.Servers {
		if s.PerBot && s.Error == "" && sv.tmpls[name] == nil {
			sv.tmpls[name] = &template{cfg: s, bots: map[string]*binding{}}
		}
	}
}

// InstanceFiles returns the secret files that the instances were resolved
// with (also those that failed), by path: the watcher reloads when one of
// them changed.
func (sv *Supervisor) InstanceFiles() []config.SecretFile {
	sv.instMu.Lock()
	defer sv.instMu.Unlock()
	seen := map[string]config.SecretFile{}
	add := func(files []config.SecretFile) {
		for _, f := range files {
			if _, ok := seen[f.Path]; !ok {
				seen[f.Path] = f
			}
		}
	}
	for _, t := range sv.tmpls {
		for _, b := range t.bots {
			add(b.files)
		}
	}
	for _, files := range sv.failedFiles {
		add(files)
	}
	out := make([]config.SecretFile, 0, len(seen))
	for _, p := range slices.Sorted(maps.Keys(seen)) {
		out = append(out, seen[p])
	}
	return out
}

// infoFor is the Info of a name for bot: for a template the state of the
// instance of the bot (sleeping while it has none) with the configuration of
// the template, which never holds a resolved value.
func (sv *Supervisor) infoFor(bot, name string) (Info, error) {
	s, err := sv.lookup(name)
	if err != nil {
		return Info{}, err
	}
	sv.instMu.Lock()
	t := sv.tmpls[name]
	var in *server
	var cfg *config.Server // a reload replaces t.cfg
	if t != nil {
		cfg = t.cfg
		if b := t.bots[bot]; b != nil {
			in = sv.insts[b.key].srv
		}
	}
	sv.instMu.Unlock()
	if t == nil || bot == "" {
		return sv.withPins(s.info()), nil
	}
	info := Info{Name: name, Config: cfg, Status: StatusSleeping}
	if in != nil {
		info = in.info()
		info.Config = cfg
		_, info.Since, info.LastError = in.state()
		return sv.withPins(info), nil
	}
	if tools, ok := sv.snapshotTools(name, cfg); ok {
		info.Tools, info.ToolsKnown = tools, true
	}
	return sv.withSnapshotPins(info), nil
}

// snapshotTools reads the tool list that was saved for the logical server.
func (sv *Supervisor) snapshotTools(name string, cfg *config.Server) ([]*mcp.Tool, bool) {
	if sv.opts.Store == nil {
		return nil, false
	}
	sv.instMu.Lock()
	runCtx := sv.runCtx
	sv.instMu.Unlock()
	if runCtx == nil {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(runCtx, snapshotReadTimeout)
	defer cancel()
	snap, err := sv.opts.Store.LoadSnapshot(ctx, name, cfg.SnapshotHash())
	if err != nil {
		return nil, false
	}
	var tools []*mcp.Tool
	if json.Unmarshal(snap.Tools, &tools) != nil {
		return nil, false
	}
	return tools, true
}

// IsTemplate reports whether name is a server with bot variables.
func (sv *Supervisor) IsTemplate(name string) bool {
	sv.instMu.Lock()
	defer sv.instMu.Unlock()
	return sv.tmpls[name] != nil
}
