package config

import (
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
	// Error is set when the entry is unusable. The bot then gets no server
	// at all: a typo must never widen access.
	Error string
}

// Access tells which servers a bot may use. A bot without an entry may use
// all servers; a bot with an entry only the servers in its list, so servers
// that are added later stay closed to it until they are listed. The zero
// value and nil allow everything. An Access is immutable.
type Access struct {
	bots map[string]*BotAccess
}

// Allows reports whether bot may use server.
func (a *Access) Allows(bot, server string) bool {
	if a == nil {
		return true
	}
	e, ok := a.bots[bot]
	if !ok {
		return true
	}
	if e.Error != "" {
		return false
	}
	_, found := slices.BinarySearch(e.Servers, server)
	return found
}

// Tools returns the extra tool filter of bot for server, or nil if the bot has
// none there (nil allows every tool). Call it only for a server the bot may
// use (Allows): a bot with an unusable entry has no servers at all.
func (a *Access) Tools(bot, server string) *toolfilter.Filter {
	if a == nil {
		return nil
	}
	e, ok := a.bots[bot]
	if !ok {
		return nil
	}
	return e.Tools[server]
}

// Restricted reports whether bot has an access list.
func (a *Access) Restricted(bot string) bool {
	if a == nil {
		return false
	}
	_, ok := a.bots[bot]
	return ok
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
var botFields = map[string]bool{"servers": true, "tools": true}

// parseAccess reads the "bots" object. The object itself and the bot names
// are checked strictly (an error makes the whole config invalid, so a reload
// keeps the previous one); a problem inside one entry puts that bot out of
// service only. Warnings never contain values.
func parseAccess(raw json.RawMessage, servers map[string]*Server) (*Access, []string, error) {
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, nil, fmt.Errorf("%w: bots: must be an object of bot names", ErrInvalidConfig)
	}
	acc := &Access{bots: make(map[string]*BotAccess, len(entries))}
	var warnings []string
	for _, bot := range slices.Sorted(maps.Keys(entries)) {
		if !botNamePattern.MatchString(bot) {
			return nil, nil, fmt.Errorf("%w: bots: %q is not a valid bot name (a-z, 0-9, _ and -, at most 64 characters)", ErrInvalidConfig, bot)
		}
		e := parseBotAccess(entries[bot])
		acc.bots[bot] = e
		if e.Error != "" {
			warnings = append(warnings, fmt.Sprintf("bots.%s: %s; the bot gets no servers", bot, e.Error))
			continue
		}
		for _, s := range e.Servers {
			if _, ok := servers[s]; !ok {
				warnings = append(warnings, fmt.Sprintf("bots.%s: server %q does not exist", bot, s))
			}
		}
	}
	return acc, warnings, nil
}

func parseBotAccess(raw json.RawMessage) *BotAccess {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return &BotAccess{Error: "the entry must be an object with \"servers\" (and optionally \"tools\")"}
	}
	for _, k := range slices.Sorted(maps.Keys(fields)) {
		if !botFields[k] {
			return &BotAccess{Error: fmt.Sprintf("unknown field %q", k)}
		}
	}
	list, ok := fields["servers"]
	if !ok {
		return &BotAccess{Error: "missing \"servers\""}
	}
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
