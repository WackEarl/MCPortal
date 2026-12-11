package config

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
)

// botNamePattern is the pattern of bot names (the same as auth.ValidBotName;
// this package cannot import auth).
var botNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// BotAccess is the entry of one bot in the top-level "bots" object.
type BotAccess struct {
	// Servers are the servers the bot may see and call, sorted, without
	// duplicates. An empty list allows none.
	Servers []string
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
var botFields = map[string]bool{"servers": true}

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
		return &BotAccess{Error: "the entry must be an object with \"servers\""}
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
	return &BotAccess{Servers: slices.Compact(names)}
}
