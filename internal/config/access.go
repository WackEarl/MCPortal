package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"

	"github.com/WackEarl/mcportal/internal/toolfilter"
)

// botNamePattern is the pattern of bot names (the same as auth.ValidBotName;
// this package cannot import auth).
var botNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// BotAccess is the entry of one bot in the top-level "bots" object.
type BotAccess struct {
	// Servers are the servers the bot may see and call, sorted, without
	// duplicates. An empty list allows none.
	Servers []string
	// Tools are the tool filters of the bot per server ("tools"): a tool is
	// visible to the bot only if the filter of the server and this one both
	// allow it. A server without an entry has no extra filter. They only ever
	// narrow what the server's own filter shows.
	Tools map[string]*toolfilter.Filter
	// Role is the role of an entry in the role format ("role", or the
	// defaultRole when the entry names none); "" for an entry in the legacy
	// format, which lists its servers itself.
	Role string
	// Error is set when the entry is unusable. The bot then gets no server
	// at all: a typo must never widen access.
	Error string
	// deny are the server patterns of "servers.deny" of an entry in the role
	// format: they narrow the role and nothing else.
	deny []string
	// labels are the labels of the entry alone; they override those of the role.
	labels map[string]string
}

// Access tells which servers a bot may use. A bot with an entry in the legacy
// format may use only the servers in its list, so servers that are added later
// stay closed to it until they are listed. A bot with an entry in the role
// format, or without an entry when a defaultRole is set, may use what its role
// allows, minus what the role's parents, the role and the entry deny. A bot
// without an entry and without a defaultRole may use all servers. The zero
// value and nil allow everything. An Access is immutable.
type Access struct {
	bots map[string]*BotAccess
	// roles are the entries of "roles"; defaultRole is the role of the bots
	// without an entry, when hasDefault is set (without it they are not
	// restricted).
	roles       map[string]*role
	defaultRole string
	hasDefault  bool
	// servers are the names in mcpServers: a pattern of a role matches only
	// these.
	servers map[string]struct{}
}

// Allows reports whether bot may use server.
func (a *Access) Allows(bot, server string) bool {
	return a.decide(bot, server).Allowed
}

// Tools returns the extra tool filter of bot for server, or nil if the bot has
// none there (nil allows every tool): the filters of the bot's role and of its
// parents and the bot's own, all of which a tool must pass. Call it only for a
// server the bot may use (Allows): a bot with an unusable entry has no servers
// at all.
func (a *Access) Tools(bot, server string) *toolfilter.Filter {
	if a == nil {
		return nil
	}
	e := a.bots[bot]
	if e != nil && e.Role == "" {
		return e.Tools[server]
	}
	name := a.defaultRole
	if e != nil {
		name = e.Role
	} else if !a.hasDefault {
		return nil
	}
	r := a.roles[name]
	if !r.usable() {
		return nil
	}
	f := r.chainTools[server]
	if e != nil {
		f = f.And(e.Tools[server])
	}
	return f
}

// Restricted reports whether bot has an access list: an entry of its own, or no
// entry but a defaultRole.
func (a *Access) Restricted(bot string) bool {
	if a == nil {
		return false
	}
	_, ok := a.bots[bot]
	return ok || a.hasDefault
}

// Bots returns the names of the bots with an entry, sorted.
func (a *Access) Bots() []string {
	if a == nil {
		return nil
	}
	return slices.Sorted(maps.Keys(a.bots))
}

// Entry returns the entry of bot, if it has one.
func (a *Access) Entry(bot string) (BotAccess, bool) {
	if a == nil {
		return BotAccess{}, false
	}
	e, ok := a.bots[bot]
	if !ok {
		return BotAccess{}, false
	}
	return *e, true
}

// botFields are the fields of an entry in "bots".
var botFields = map[string]bool{"servers": true, "tools": true, "role": true, "labels": true}

// parseAccess reads "roles", "defaultRole" and "bots" of the top level (any
// of them may be missing). The three objects themselves, the role and bot
// names and the type of defaultRole are checked strictly (an error makes the
// whole config invalid, so a reload keeps the previous one); a problem inside
// one role or one entry puts that role (and the roles that extend it) or that
// bot out of service only. Warnings never contain values.
func parseAccess(top map[string]json.RawMessage, servers map[string]*Server, dups duplicateKeys) (*Access, []string, error) {
	acc := &Access{bots: map[string]*BotAccess{}, servers: make(map[string]struct{}, len(servers))}
	for name := range servers {
		acc.servers[name] = struct{}{}
	}
	var warnings []string
	if raw, ok := top["defaultRole"]; ok {
		name, isString := decodeString(raw)
		if !isString || !botNamePattern.MatchString(name) {
			return nil, nil, fmt.Errorf("%w: defaultRole: must be the name of a role (a-z, 0-9, _ and -, at most 64 characters)", ErrInvalidConfig)
		}
		acc.defaultRole, acc.hasDefault = name, true
	}
	if raw, ok := top["roles"]; ok {
		roles, w, err := parseRoles(raw, servers, dups.inRole)
		if err != nil {
			return nil, nil, err
		}
		acc.roles = roles
		warnings = append(warnings, w...)
	}
	if acc.hasDefault && !acc.roles[acc.defaultRole].usable() {
		// Bots without an entry get the role; without it they get nothing,
		// never everything.
		warnings = append(warnings, "defaultRole: the role does not exist or is not usable; bots without an entry get no servers")
	}
	raw, ok := top["bots"]
	if !ok {
		return acc, warnings, nil
	}
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil || entries == nil {
		return nil, nil, fmt.Errorf("%w: bots: must be an object of bot names", ErrInvalidConfig)
	}
	for _, bot := range slices.Sorted(maps.Keys(entries)) {
		if !botNamePattern.MatchString(bot) {
			return nil, nil, fmt.Errorf("%w: bots: %q is not a valid bot name (a-z, 0-9, _ and -, at most 64 characters)", ErrInvalidConfig, bot)
		}
		e := acc.parseBotAccess(entries[bot], servers)
		acc.bots[bot] = e
		if e.Error != "" {
			warnings = append(warnings, fmt.Sprintf("bots.%s: %s; the bot gets no servers", bot, e.Error))
			continue
		}
		warnings = append(warnings, unmatchedDeny("bots."+bot, e.deny, servers)...)
		for _, s := range e.Servers {
			if _, ok := servers[s]; !ok {
				warnings = append(warnings, fmt.Sprintf("bots.%s: server %q does not exist", bot, s))
			}
		}
	}
	return acc, warnings, nil
}

// parseBotAccess reads one entry of "bots". "servers" as a list is the legacy
// format (the entry lists its servers itself); "servers" as an object or no
// "servers" is the role format (the role gives the servers, the entry may only
// narrow them).
func (a *Access) parseBotAccess(raw json.RawMessage, servers map[string]*Server) *BotAccess {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return &BotAccess{Error: "the entry must be an object with \"servers\" or \"role\" (and optionally \"tools\")"}
	}
	for _, k := range slices.Sorted(maps.Keys(fields)) {
		if !botFields[k] {
			return &BotAccess{Error: fmt.Sprintf("unknown field %q", k)}
		}
	}
	rawServers, hasServers := fields["servers"]
	rawRole, hasRole := fields["role"]
	if hasServers && !bytes.HasPrefix(bytes.TrimSpace(rawServers), []byte("{")) {
		if _, ok := fields["labels"]; ok {
			return &BotAccess{Error: "\"labels\" is not allowed in an entry in the legacy format (a list in \"servers\"); use a role"}
		}
		if hasRole {
			return &BotAccess{Error: "\"role\" cannot be combined with a list in \"servers\" (the legacy format)"}
		}
		return parseLegacyBotAccess(fields)
	}
	roleName := a.defaultRole
	if hasRole {
		var ok bool
		if roleName, ok = decodeString(rawRole); !ok || !botNamePattern.MatchString(roleName) {
			return &BotAccess{Error: "\"role\" must be the name of a role"}
		}
	} else if !a.hasDefault {
		return &BotAccess{Error: "missing \"servers\" (a list of servers, or \"role\", or a \"defaultRole\" in the config)"}
	}
	e := &BotAccess{Role: roleName}
	if hasServers {
		allow, deny, err := parseServerRules(rawServers)
		switch {
		case err != nil:
			return &BotAccess{Error: err.Error()}
		case allow != nil:
			return &BotAccess{Error: "\"servers.allow\" is not allowed in a bot entry: a bot can only narrow its role (define a role for more servers)"}
		}
		e.deny = deny
	}
	if rawTools, ok := fields["tools"]; ok {
		tools, err := parseExistingTools(rawTools, servers)
		if err != nil {
			return &BotAccess{Error: err.Error()}
		}
		e.Tools = tools
	}
	if rawLabels, ok := fields["labels"]; ok {
		labels, err := parseLabels(rawLabels)
		if err != nil {
			return &BotAccess{Error: err.Error()}
		}
		e.labels = labels
	}
	r, ok := a.roles[roleName]
	switch {
	case !ok:
		return &BotAccess{Error: fmt.Sprintf("role %q does not exist", roleName)}
	case !r.usable():
		return &BotAccess{Error: fmt.Sprintf("role %q is not usable: %s", roleName, r.problem())}
	}
	merged := maps.Clone(r.chainLabels)
	maps.Copy(merged, e.labels)
	if len(merged) > maxLabels {
		return &BotAccess{Error: fmt.Sprintf("\"labels\" has more than %d labels together with the role", maxLabels)}
	}
	return e
}

// parseLegacyBotAccess reads an entry that lists its servers.
func parseLegacyBotAccess(fields map[string]json.RawMessage) *BotAccess {
	list := fields["servers"]
	var names []string
	if err := json.Unmarshal(list, &names); err != nil || names == nil {
		return &BotAccess{Error: "\"servers\" must be a list of server names"}
	}
	if slices.Contains(names, "") {
		return &BotAccess{Error: "\"servers\" contains an empty name"}
	}
	slices.Sort(names)
	e := &BotAccess{Servers: slices.Compact(names)}
	if rawTools, ok := fields["tools"]; ok {
		tools, err := parseBotTools(rawTools)
		if err != nil {
			return &BotAccess{Error: err.Error()}
		}
		// A filter for a server the bot is not listed for can never take
		// effect; it is nearly always a typo in the name (mial for mail), and
		// the bot would then see every tool of the server it meant. So it is
		// an error, like every other mistake in the entry. A listed server that
		// does not exist (yet) only warns, at "servers".
		for _, server := range slices.Sorted(maps.Keys(tools)) {
			if _, listed := slices.BinarySearch(e.Servers, server); !listed {
				return &BotAccess{Error: "\"tools\" names a server that is not in \"servers\""}
			}
		}
		e.Tools = tools
	}
	return e
}

// toolPatternRE is what allowTools/denyTools of a bot may hold: a tool name or
// a prefix followed by "*" (just "*" is every tool).
var toolPatternRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{0,127}\*?$`)

// parseBotTools reads "tools" of a bot: server name to {allowTools?,
// denyTools?}. It is strict, because a mistake must not widen access: an
// unknown field, a pattern that is neither a name nor "prefix*", an empty list
// or an entry without any rule makes the whole entry of the bot unusable. The
// errors name the problem, not the values.
func parseBotTools(raw json.RawMessage) (map[string]*toolfilter.Filter, error) {
	perServer, err := decodeHeaderObject(raw)
	switch {
	case errors.Is(err, errDuplicateKey):
		return nil, errors.New("\"tools\" lists a server twice")
	case err != nil:
		return nil, errors.New("\"tools\" must be an object of server names")
	}
	out := make(map[string]*toolfilter.Filter, len(perServer))
	for _, server := range slices.Sorted(maps.Keys(perServer)) {
		if server == "" {
			return nil, errors.New("\"tools\" contains an empty server name")
		}
		rules, err := decodeHeaderObject(perServer[server])
		switch {
		case errors.Is(err, errDuplicateKey):
			return nil, errors.New("an entry of \"tools\" lists a field twice")
		case err != nil:
			return nil, errors.New("each entry of \"tools\" must be an object with \"allowTools\" and/or \"denyTools\"")
		}
		var allow, deny []string
		for _, k := range slices.Sorted(maps.Keys(rules)) {
			var dst *[]string
			switch k {
			case "allowTools":
				dst = &allow
			case "denyTools":
				dst = &deny
			default:
				return nil, errors.New("an entry of \"tools\" has an unknown field (only allowTools and denyTools)")
			}
			if err := json.Unmarshal(rules[k], dst); err != nil || len(*dst) == 0 {
				return nil, fmt.Errorf("%q in \"tools\" must be a non-empty list of tool names or prefix patterns", k)
			}
			for _, p := range *dst {
				if p == "" || !toolPatternRE.MatchString(p) {
					return nil, fmt.Errorf("%q in \"tools\" has a pattern that is neither a tool name nor \"prefix*\"", k)
				}
			}
		}
		if len(allow) == 0 && len(deny) == 0 {
			return nil, errors.New("an entry of \"tools\" has no rule (allowTools or denyTools)")
		}
		out[server] = toolfilter.New(allow, deny)
	}
	return out, nil
}
