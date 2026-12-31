package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/WackEarl/mcportal/internal/events"
)

// duplicateKeys is what findDuplicateKeys found: the first key that an object
// lists twice, by place. encoding/json keeps the last of two equal keys without
// a word, so a second "bots": {} or "denyTools": [] would silently take a
// restriction away.
type duplicateKeys struct {
	// outside is the first duplicate that makes the whole config unusable (a
	// top-level field, a server, bot or receiver that is listed twice); "" if
	// there is none.
	outside string
	// inServer, inBot and inReceiver are the first duplicate inside a server, a
	// bot entry and an event receiver, by name: only that one is not usable.
	inServer, inBot, inRole, inReceiver map[string]string
}

// findDuplicateKeys walks the JSON document data (it must be valid: a syntax
// error ends the walk, and the caller reports it) and records the objects that
// list a key twice. Keys are compared after unescaping, so "b\u006fts" is
// "bots". The messages name keys and the way to them, never a value.
func findDuplicateKeys(data []byte) duplicateKeys {
	found := duplicateKeys{inServer: map[string]string{}, inBot: map[string]string{}, inRole: map[string]string{}, inReceiver: map[string]string{}}
	type scope struct {
		keys    map[string]struct{} // the keys read so far; nil for an array
		wantKey bool                // an object: the next string is a key
		key     string              // an object: the key whose value is read
		index   int                 // an array: the position of the next element
		fold    bool                // an object that Go decodes into a struct: keys that differ in case only are one key
	}
	var stack []scope
	// path is the way to the innermost scope: one entry (a key or "[n]") for
	// each scope except the outermost.
	var path []string
	valueRead := func() {
		if n := len(stack); n > 0 {
			if top := &stack[n-1]; top.keys != nil {
				top.wantKey = true
			} else {
				top.index++
			}
		}
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	for {
		tok, err := dec.Token()
		if err != nil {
			return found
		}
		if d, ok := tok.(json.Delim); ok {
			if d == '{' || d == '[' {
				if n := len(stack); n > 0 {
					if top := &stack[n-1]; top.keys != nil {
						path = append(path, top.key)
					} else {
						path = append(path, "["+strconv.Itoa(top.index)+"]")
					}
				}
				s := scope{}
				if d == '{' {
					s.keys, s.wantKey = map[string]struct{}{}, true
					s.fold = decodedIntoStruct(path)
				}
				stack = append(stack, s)
				continue
			}
			stack = stack[:len(stack)-1]
			if len(stack) > 0 {
				path = path[:len(path)-1]
			}
			valueRead()
			continue
		}
		if n := len(stack); n > 0 && stack[n-1].keys != nil && stack[n-1].wantKey {
			top := &stack[n-1]
			key, _ := tok.(string)
			id := key
			if top.fold {
				id = foldKey(key)
			}
			if _, dup := top.keys[id]; dup {
				found.record(path, key)
			}
			top.keys[id] = struct{}{}
			top.key, top.wantKey = key, false
			continue
		}
		valueRead()
	}
}

// decodedIntoStruct reports whether the object at path is read into a Go
// struct, which encoding/json fills without regard to the case of the keys:
// the settings of "unlock" and of "wake" of a server. Every other object is
// read as a map (the top level, the names under "mcpServers", "bots" and
// "events", the fields of a server, "env", "headers", the tool names of
// "rateLimit", the objects of "unlock.rules", "redactResults",
// "omitResultFields", "secretScan", "roles", "bots" and
// "events" entries and "provision"), where keys that differ in case are
// different keys, and a config that has such keys works.
func decodedIntoStruct(path []string) bool {
	return len(path) == 3 && path[0] == "mcpServers" && (path[2] == "unlock" || path[2] == "wake")
}

// foldKey is the form in which encoding/json compares the key of a struct
// field with a name: the smallest rune of the unicode.SimpleFold orbit of each
// rune, so that "maxMinutes", "MAXMINUTES", the Kelvin sign for "k" and the long
// s for "s" are the same key.
func foldKey(s string) string {
	return strings.Map(func(r rune) rune {
		for {
			next := unicode.SimpleFold(r)
			if next <= r {
				return next
			}
			r = next
		}
	}, s)
}

// record keeps the first duplicate of each place that it matters for: key is
// listed twice in the object at path.
//
// Only what MCPortal reads counts: a top-level field it ignores ("hub", an
// "inputs" of another client) and the inside of a server field it ignores may
// list a key twice. The names directly under "mcpServers", "bots", "events"
// and "provision" and the top-level fields themselves are the same for all: the
// config is not usable. Below those, a duplicate puts the server, the bot or the
// receiver out of service, as every other mistake inside one of them does ("provision" has
// no such entries, there the whole config is not usable).
func (f *duplicateKeys) record(path []string, key string) {
	if len(path) == 0 {
		f.setOutside(describeDuplicate(key, nil, "key %q is listed twice at the top level"))
		return
	}
	switch path[0] {
	case "mcpServers", "bots", "roles", "events", "provision":
	default:
		return
	}
	if len(path) == 1 || path[0] == "provision" {
		f.setOutside(describeDuplicate(key, path, ""))
		return
	}
	name, rest := path[1], path[2:]
	msg := describeDuplicate(key, rest, "field %q is listed twice")
	switch path[0] {
	case "mcpServers":
		if len(rest) > 0 && !knownFields[rest[0]] {
			return
		}
		setFirst(f.inServer, name, msg)
	case "bots":
		setFirst(f.inBot, name, msg)
	case "roles":
		setFirst(f.inRole, name, msg)
	case "events":
		setFirst(f.inReceiver, name, msg)
	}
}

func (f *duplicateKeys) setOutside(msg string) {
	if f.outside == "" {
		f.outside = msg
	}
}

func setFirst(m map[string]string, name, msg string) {
	if _, seen := m[name]; !seen {
		m[name] = msg
	}
}

// describeDuplicate words the finding: where is the way from the top (or from
// the entry) to the object, and atTop the sentence for an object that is the
// top (or the entry) itself. With no atTop the way is not empty.
func describeDuplicate(key string, where []string, atTop string) string {
	if len(where) == 0 {
		return fmt.Sprintf(atTop, key)
	}
	var b strings.Builder
	for i, seg := range where {
		if i > 0 && !strings.HasPrefix(seg, "[") {
			b.WriteByte('.')
		}
		b.WriteString(seg)
	}
	return fmt.Sprintf("key %q is listed twice in %q", key, b.String())
}

// applyTo puts the bots and the event receivers out of service that list a key
// twice and that are not already (the servers are handled while they are read,
// before anything depends on them).
func (f duplicateKeys) applyTo(cfg *Config) {
	for _, bot := range slices.Sorted(maps.Keys(f.inBot)) {
		if e := cfg.Access.bots[bot]; e != nil && e.Error == "" {
			cfg.Access.bots[bot] = &BotAccess{Error: f.inBot[bot]}
			cfg.Warnings = append(cfg.Warnings, fmt.Sprintf("bots.%s: %s; the bot gets no servers", bot, f.inBot[bot]))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(f.inReceiver)) {
		before := len(cfg.Events)
		cfg.Events = slices.DeleteFunc(cfg.Events, func(r events.Receiver) bool { return r.Name == name })
		if len(cfg.Events) < before {
			cfg.Warnings = append(cfg.Warnings, fmt.Sprintf("events.%s: %s; it is off", name, f.inReceiver[name]))
		}
	}
}
