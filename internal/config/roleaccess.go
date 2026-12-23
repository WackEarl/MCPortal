package config

import (
	"fmt"
	"maps"
	"slices"

	"github.com/WackEarl/mcportal/internal/toolfilter"
)

// Decision is the answer to "may this bot use this server", with the reason of
// a refusal: which pattern of which role or entry, or that no allow pattern
// matched. It names patterns, never values of the config's servers.
type Decision struct {
	Allowed bool
	Reason  string
}

// BotView says how a bot is seen by the access rules.
type BotView struct {
	// Role is the role of the bot; "" if it has none (unrestricted or the
	// legacy format).
	Role string
	// Unrestricted: no entry and no defaultRole, the bot may use every server.
	Unrestricted bool
	// Legacy: the entry lists its servers itself.
	Legacy bool
	// Error is why the bot gets no servers at all; "" if it is fine.
	Error string
}

// View returns how bot is seen. Whatever a bot sends with a request is never
// part of it: only its name from the token, the config and the defaultRole.
func (a *Access) View(bot string) BotView {
	if a == nil {
		return BotView{Unrestricted: true}
	}
	e, ok := a.bots[bot]
	switch {
	case ok && e.Error != "":
		return BotView{Error: e.Error}
	case ok && e.Role == "":
		return BotView{Legacy: true}
	case !ok && !a.hasDefault:
		return BotView{Unrestricted: true}
	}
	name := a.defaultRole
	if ok {
		name = e.Role
	}
	// The name goes into patterns: only a valid bot name may, and it is one
	// for every authenticated bot; for anything else the bot gets nothing.
	if !botNamePattern.MatchString(bot) {
		return BotView{Role: name, Error: "the bot name is not valid"}
	}
	if r := a.roles[name]; !r.usable() {
		if r == nil {
			return BotView{Role: name, Error: fmt.Sprintf("role %q does not exist", name)}
		}
		return BotView{Role: name, Error: fmt.Sprintf("role %q is not usable: %s", name, r.problem())}
	}
	return BotView{Role: name}
}

// Decide tells whether bot may use server and, if not, why.
func (a *Access) Decide(bot, server string) Decision { return a.decide(bot, server) }

func (a *Access) decide(bot, server string) Decision {
	v := a.View(bot)
	switch {
	case v.Unrestricted:
		return Decision{Allowed: true}
	case v.Error != "":
		return Decision{Reason: v.Error}
	case v.Legacy:
		if _, found := slices.BinarySearch(a.bots[bot].Servers, server); found {
			return Decision{Allowed: true}
		}
		return Decision{Reason: "not in the list (bot entry)"}
	}
	// The patterns of a role match the servers of mcpServers only: a name that
	// is not there is no server.
	if _, ok := a.servers[server]; !ok {
		return Decision{Reason: "no such server"}
	}
	r := a.roles[v.Role]
	for _, c := range r.chain {
		for _, p := range c.deny {
			if p = expandPattern(p, bot, v.Role); toolfilter.Match(p, server) {
				return Decision{Reason: fmt.Sprintf("deny %s (role %s)", p, c.name)}
			}
		}
	}
	if e := a.bots[bot]; e != nil {
		for _, p := range e.deny {
			if p = expandPattern(p, bot, v.Role); toolfilter.Match(p, server) {
				return Decision{Reason: fmt.Sprintf("deny %s (bot entry)", p)}
			}
		}
	}
	for _, c := range r.chain {
		for _, p := range c.allow {
			if toolfilter.Match(expandPattern(p, bot, v.Role), server) {
				return Decision{Allowed: true}
			}
		}
	}
	return Decision{Reason: fmt.Sprintf("not in allow (role %s)", v.Role)}
}

// ToolSource is the tool filter that one level adds for a server: Origin is
// "role NAME" or "bot entry".
type ToolSource struct {
	Origin      string
	Allow, Deny []string
}

// ToolSources lists the tool filters that the roles of bot (parents first) and
// its entry add for server, those without a rule left out. The server's own
// filter is not part of it.
func (a *Access) ToolSources(bot, server string) []ToolSource {
	if a == nil {
		return nil
	}
	var out []ToolSource
	add := func(origin string, f *toolfilter.Filter) {
		if allow, deny := f.Patterns(); len(allow)+len(deny) > 0 {
			out = append(out, ToolSource{Origin: origin, Allow: allow, Deny: deny})
		}
	}
	e := a.bots[bot]
	if v := a.View(bot); v.Role != "" && v.Error == "" {
		for _, c := range a.roles[v.Role].chain {
			add("role "+c.name, c.tools[server])
		}
	}
	if e != nil && e.Error == "" {
		add("bot entry", e.Tools[server])
	}
	return out
}

// Advice returns the notes that "mcportal validate" adds to the warnings of the
// config: things that are valid but are often not meant. They are not warnings
// of the server, which would repeat them at every start. They name roles,
// never values.
func (a *Access) Advice() []string {
	if a == nil || len(a.roles) == 0 {
		return nil
	}
	var out []string
	if !a.hasDefault {
		out = append(out, "defaultRole is not set although roles exist: bots without an entry are not restricted")
	}
	used := map[string]bool{}
	use := func(name string) {
		used[name] = true
		if r := a.roles[name]; r != nil {
			for _, c := range r.chain {
				used[c.name] = true
			}
		}
	}
	if a.hasDefault {
		use(a.defaultRole)
	}
	for _, e := range a.bots {
		if e.Role != "" {
			use(e.Role)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(a.roles)) {
		if slices.Contains(a.roles[name].allow, "*") {
			out = append(out, fmt.Sprintf("roles.%s: role %s allows every server, including ones added later", name, name))
		}
		if !used[name] {
			out = append(out, fmt.Sprintf("roles.%s: no bot uses this role", name))
		}
	}
	return out
}
