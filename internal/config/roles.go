package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/WackEarl/mcportal/internal/toolfilter"
)

// maxRoleChain is the longest chain of "extends" that is accepted: a role, its
// parent, and so on up to the root, at most this many roles in all.
const maxRoleChain = 5

// Placeholders are the only variables that a server pattern may hold. They are
// replaced for one concrete bot when its access is worked out; the value of
// both always matches botNamePattern, so it can never bring a "*", a second
// placeholder or any other structure into a pattern.
const (
	placeholderBotName = "${bot.name}"
	placeholderBotRole = "${bot.role}"
)

// serverPatternRE is what remains of a server pattern when its placeholders are
// taken out: a server name or a prefix followed by "*" (just "*" is every
// server).
var serverPatternRE = regexp.MustCompile(`^[A-Za-z0-9_.-]{0,64}\*?$`)

// validServerPattern reports whether p is an exact server name, "prefix*" or
// "*", where ${bot.name} and ${bot.role} may stand in for any part. Every other
// "$" is refused, so that a variable of a later stage (a label, an
// environment variable) can never be taken for part of a name.
func validServerPattern(p string) bool {
	q := strings.NewReplacer(placeholderBotName, "x", placeholderBotRole, "x").Replace(p)
	return q != "" && serverPatternRE.MatchString(q)
}

// expandPattern replaces the placeholders of p for bot, which has role. The
// pattern was checked at load time, and bot is a valid bot name (the caller
// checks that), so the result is a valid pattern again.
func expandPattern(p, bot, role string) string {
	if !strings.Contains(p, "${") {
		return p
	}
	return strings.NewReplacer(placeholderBotName, bot, placeholderBotRole, role).Replace(p)
}

// roleFields are the fields of an entry in "roles".
var roleFields = map[string]bool{"description": true, "extends": true, "servers": true, "tools": true, "labels": true}

// role is one entry of "roles".
type role struct {
	name        string
	description string
	// extends is the parent role, "" for none.
	extends string
	// allow and deny are the server patterns of this role alone.
	allow, deny []string
	// tools are the tool filters of this role alone, per server.
	tools map[string]*toolfilter.Filter
	// labels are the labels of this role alone.
	labels map[string]string
	// err is a mistake in the entry itself.
	err string
	// chain is the role and its parents, parents first and the role last; set
	// only when the role is usable. chainErr says why it is not usable because
	// of its parents.
	chain    []*role
	chainErr string
	// chainTools are the tool filters of the chain per server, ANDed: a role
	// can narrow what its parent shows and never widen it.
	chainTools map[string]*toolfilter.Filter
	// chainLabels are the labels of the chain: a role overrides its parents
	// key by key. Set together with chain.
	chainLabels map[string]string
}

// usable reports whether the role can be applied: the entry and every parent
// are free of mistakes.
func (r *role) usable() bool { return r != nil && r.err == "" && r.chainErr == "" }

// problem is why the role is not usable.
func (r *role) problem() string {
	if r.err != "" {
		return r.err
	}
	return r.chainErr
}

// parseRoles reads the "roles" object. The object itself and the role names
// are checked strictly (an error makes the whole config invalid, so a reload
// keeps the previous one); a problem inside one role puts that role, and every
// role that extends it, out of service. dupErr holds the first duplicate key
// inside a role, by role name. Warnings never contain values.
func parseRoles(raw json.RawMessage, servers map[string]*Server, dupErr map[string]string) (map[string]*role, []string, error) {
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil || entries == nil {
		return nil, nil, fmt.Errorf("%w: roles: must be an object of role names", ErrInvalidConfig)
	}
	roles := make(map[string]*role, len(entries))
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		if !botNamePattern.MatchString(name) {
			return nil, nil, fmt.Errorf("%w: roles: %q is not a valid role name (a-z, 0-9, _ and -, at most 64 characters)", ErrInvalidConfig, name)
		}
		r := parseRole(entries[name], servers)
		if msg := dupErr[name]; msg != "" && r.err == "" {
			r.err = msg
		}
		r.name = name
		roles[name] = r
	}
	resolveRoleChains(roles)
	var warnings []string
	for _, name := range slices.Sorted(maps.Keys(roles)) {
		r := roles[name]
		if !r.usable() {
			warnings = append(warnings, fmt.Sprintf("roles.%s: %s; bots with this role get no servers", name, r.problem()))
		}
		warnings = append(warnings, unmatchedDeny("roles."+name, r.deny, servers)...)
	}
	return roles, warnings, nil
}

// unmatchedDeny warns about the patterns of a "servers.deny" that match no
// server: nearly always a typo, and the server that was meant stays open. It is
// no error, because the server may be added later. A pattern with a placeholder
// is left out: what it matches depends on the bot.
func unmatchedDeny(where string, deny []string, servers map[string]*Server) []string {
	var warnings []string
	for _, p := range deny {
		if strings.Contains(p, "${") {
			continue
		}
		matched := false
		for name := range servers {
			if toolfilter.Match(p, name) {
				matched = true
				break
			}
		}
		if !matched {
			warnings = append(warnings, fmt.Sprintf("%s: \"servers.deny\": %q matches no server", where, p))
		}
	}
	return warnings
}

func parseRole(raw json.RawMessage, servers map[string]*Server) *role {
	fields, err := decodeHeaderObject(raw)
	switch {
	case errors.Is(err, errDuplicateKey):
		return &role{err: "a field is listed twice"}
	case err != nil:
		return &role{err: "the entry must be an object (with \"servers\", \"tools\", \"extends\" and \"description\")"}
	}
	for _, k := range slices.Sorted(maps.Keys(fields)) {
		if !roleFields[k] {
			return &role{err: fmt.Sprintf("unknown field %q", k)}
		}
	}
	r := &role{}
	if v, ok := fields["labels"]; ok {
		labels, err := parseLabels(v)
		if err != nil {
			return &role{err: err.Error()}
		}
		r.labels = labels
	}
	if v, ok := fields["description"]; ok {
		if r.description, ok = decodeString(v); !ok {
			return &role{err: "\"description\" must be a string"}
		}
	}
	if v, ok := fields["extends"]; ok {
		if r.extends, ok = decodeString(v); !ok || !botNamePattern.MatchString(r.extends) {
			return &role{err: "\"extends\" must be the name of one role"}
		}
	}
	if v, ok := fields["servers"]; ok {
		allow, deny, err := parseServerRules(v)
		if err != nil {
			return &role{err: err.Error()}
		}
		r.allow, r.deny = allow, deny
	}
	if v, ok := fields["tools"]; ok {
		tools, err := parseExistingTools(v, servers)
		if err != nil {
			return &role{err: err.Error()}
		}
		r.tools = tools
	}
	return r
}

// decodeString reads a JSON string; null, a number or anything else is not one.
func decodeString(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	var s string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &s) != nil {
		return "", false
	}
	return s, true
}

// parseServerRules reads "servers" of a role or of a bot entry in the role
// format: an object of "allow" and/or "deny", each a non-empty list of server
// patterns. The result is sorted without duplicates.
func parseServerRules(raw json.RawMessage) (allow, deny []string, err error) {
	fields, derr := decodeHeaderObject(raw)
	switch {
	case errors.Is(derr, errDuplicateKey):
		return nil, nil, errors.New("\"servers\" lists a field twice")
	case derr != nil:
		return nil, nil, errors.New("\"servers\" must be an object with \"allow\" and/or \"deny\"")
	}
	for _, k := range slices.Sorted(maps.Keys(fields)) {
		var dst *[]string
		switch k {
		case "allow":
			dst = &allow
		case "deny":
			dst = &deny
		default:
			return nil, nil, errors.New("\"servers\" has an unknown field (only allow and deny)")
		}
		list, ok := decodeNames(fields[k])
		if !ok || len(list) == 0 {
			return nil, nil, fmt.Errorf("\"servers.%s\" must be a non-empty list of server patterns", k)
		}
		for _, p := range list {
			if !validServerPattern(p) {
				return nil, nil, fmt.Errorf("\"servers.%s\" has a pattern that is not a server name, \"prefix*\", \"*\" or a ${bot.name} / ${bot.role} placeholder", k)
			}
		}
		slices.Sort(list)
		*dst = slices.Compact(list)
	}
	return allow, deny, nil
}

// decodeNames reads a JSON array of strings; null is not one.
func decodeNames(raw json.RawMessage) ([]string, bool) {
	var list []string
	if err := json.Unmarshal(raw, &list); err != nil || list == nil {
		return nil, false
	}
	return list, true
}

// parseExistingTools reads "tools" of a role or of a bot entry in the role
// format. Every key must be a server of mcpServers: a filter for a server that
// does not exist is nearly always a typo (mial for mail) and would leave every
// tool of the server that was meant.
func parseExistingTools(raw json.RawMessage, servers map[string]*Server) (map[string]*toolfilter.Filter, error) {
	tools, err := parseBotTools(raw)
	if err != nil {
		return nil, err
	}
	for _, server := range slices.Sorted(maps.Keys(tools)) {
		if _, ok := servers[server]; !ok {
			return nil, errors.New("\"tools\" names a server that does not exist")
		}
	}
	return tools, nil
}

// resolveRoleChains sets the chain of every role, or the reason why it has
// none: an unknown parent, a parent with a mistake, a cycle, or more than
// maxRoleChain roles.
func resolveRoleChains(roles map[string]*role) {
	for _, name := range slices.Sorted(maps.Keys(roles)) {
		r := roles[name]
		if r.err != "" {
			continue
		}
		r.chain, r.chainErr = nil, ""
		chain := []*role{r}
		for cur := r; cur.extends != "" && r.chainErr == ""; {
			parent := roles[cur.extends]
			switch {
			case parent == nil:
				r.chainErr = fmt.Sprintf("extends role %q, which does not exist", cur.extends)
			case slices.Contains(chain, parent):
				r.chainErr = "extends itself through a cycle"
			case parent.err != "":
				r.chainErr = fmt.Sprintf("extends role %q, which has a mistake", cur.extends)
			case len(chain) >= maxRoleChain:
				r.chainErr = fmt.Sprintf("extends more than %d roles deep", maxRoleChain)
			default:
				chain = append(chain, parent)
				cur = parent
			}
		}
		if r.chainErr == "" {
			slices.Reverse(chain)
			merged := map[string]string{}
			for _, c := range chain {
				maps.Copy(merged, c.labels)
			}
			if len(merged) > maxLabels {
				r.chainErr = fmt.Sprintf("has more than %d labels together with its parents", maxLabels)
				continue
			}
			r.chainLabels = merged
			r.chain = chain
			r.chainTools = map[string]*toolfilter.Filter{}
			for _, c := range chain {
				for server, f := range c.tools {
					r.chainTools[server] = r.chainTools[server].And(f)
				}
			}
		}
	}
}
