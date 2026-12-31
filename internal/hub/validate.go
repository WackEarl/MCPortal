package hub

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// maxValidationMessage caps (in characters) the description of the problem in
// an error result.
const maxValidationMessage = 400

// An error about the argument names lists the names the tool takes, at most
// maxListedNames of each kind, each cut to maxListedNameLen bytes.
const (
	maxListedNames   = 20
	maxListedNameLen = 64
)

// The "$schema" values the validator can apply (jsonschema-go checks them in
// Validate, not in Resolve): none, draft-07 and draft 2020-12. A schema that
// names any other dialect (draft-04, 2019-09, ...) would make every call to
// its tool fail, so it is not checked at all.
var supportedDialects = map[string]bool{
	"": true,
	"http://json-schema.org/draft-07/schema#":      true,
	"https://json-schema.org/draft-07/schema#":     true,
	"https://json-schema.org/draft/2020-12/schema": true,
}

// schemaCache keeps the resolved input schema of each tool, so a schema is
// translated once, not per call. A schema that cannot be used is cached as nil:
// such calls pass through unchecked.
//
// The key is the tool value itself, as the supervisor lists it: the list is
// replaced as a whole when a server's tools are read again and its entries are
// never changed, so a pointer stands for exactly one schema. That keeps the
// per-call cost at one map lookup (no serializing and hashing of the schema).
// A new listing makes new entries; the old ones go with the next reset.
type schemaCache struct {
	mu sync.Mutex
	m  map[*mcp.Tool]*argSchema
}

// argSchema is a resolved input schema.
type argSchema struct {
	*jsonschema.Resolved
	// inexact: an enum or const holds a number from 2^53 on. Schemas are
	// decoded with float64, so its last digits are lost and an exact argument
	// would not equal it: arguments are compared as float64 too.
	inexact bool
}

const maxCachedSchemas = 2048

func (c *schemaCache) resolve(t *mcp.Tool, log *slog.Logger, tool string) *argSchema {
	c.mu.Lock()
	rs, ok := c.m[t]
	c.mu.Unlock()
	if ok {
		return rs
	}
	// Parsing and resolving run without the lock: two calls that meet a new
	// tool at the same time both build it, and the first result stays.
	rs = buildSchema(t, log, tool)
	c.mu.Lock()
	defer c.mu.Unlock()
	if prev, ok := c.m[t]; ok {
		return prev
	}
	if c.m == nil || len(c.m) >= maxCachedSchemas {
		c.m = make(map[*mcp.Tool]*argSchema)
	}
	c.m[t] = rs
	return rs
}

// buildSchema returns the resolved input schema of t, or nil (with a warning in
// the log) if it cannot be used to check arguments.
func buildSchema(t *mcp.Tool, log *slog.Logger, tool string) *argSchema {
	raw, err := json.Marshal(t.InputSchema)
	if err != nil || string(raw) == "null" {
		return nil
	}
	var s jsonschema.Schema
	if err := json.Unmarshal(raw, &s); err != nil {
		log.Warn("input schema not understood, arguments are not checked", "tool", tool, "error", err.Error())
		return nil
	}
	if !supportedDialects[s.Schema] {
		log.Warn("input schema uses a JSON Schema version that is not supported (draft-07 and 2020-12 are), arguments are not checked", "tool", tool, "schema", s.Schema)
		return nil
	}
	rs, err := s.Resolve(nil)
	if err != nil {
		log.Warn("input schema not usable, arguments are not checked", "tool", tool, "error", err.Error())
		return nil
	}
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil // not reached: the schema was read from the same bytes
	}
	return &argSchema{Resolved: rs, inexact: bigEnum(doc, false)}
}

// maxExactFloat is 2^53: from here on not every integer has a float64.
const maxExactFloat = 1 << 53

// bigEnum reports whether an "enum" or "const" anywhere in the schema v holds a
// number from 2^53 on; in says that v is inside of one.
func bigEnum(v any, in bool) bool {
	switch v := v.(type) {
	case float64:
		return in && math.Abs(v) >= maxExactFloat
	case []any:
		for _, e := range v {
			if bigEnum(e, in) {
				return true
			}
		}
	case map[string]any:
		for k, e := range v {
			if bigEnum(e, in || k == "enum" || k == "const") {
				return true
			}
		}
	}
	return false
}

// checkedNumbers replaces the json.Number values in v by what the validator
// gets: an integer stays exact (unless inexact is set), so that two IDs from
// 2^53 on are not taken for the same, and every other number becomes a float64
// like the numbers of the schema: compared exactly, 0.1 would be less than
// "minimum": 0.1. It returns an error for a number that is out of the range of
// float64.
func checkedNumbers(v any, inexact bool) (any, error) {
	var err error
	switch v := v.(type) {
	case json.Number:
		f, err := strconv.ParseFloat(v.String(), 64)
		if err != nil {
			return nil, err
		}
		if inexact || strings.ContainsAny(v.String(), ".eE") {
			return f, nil
		}
	case []any:
		for i := range v {
			if v[i], err = checkedNumbers(v[i], inexact); err != nil {
				return nil, err
			}
		}
	case map[string]any:
		for k := range v {
			if v[k], err = checkedNumbers(v[k], inexact); err != nil {
				return nil, err
			}
		}
	}
	return v, nil
}

// validateArguments checks the arguments of a call against the tool's
// inputSchema. It returns nil if the arguments fit, or if the schema cannot be
// used: a broken schema never blocks a call. It must run after the tool filter,
// so it tells a bot nothing about tools it may not see, and before the unlock
// gate, so a call that cannot work never uses up an approval.
func (h *Hub) validateArguments(server string, t *mcp.Tool, arguments json.RawMessage) *toolError {
	if t == nil || t.InputSchema == nil {
		return nil
	}
	rs := h.schemas.resolve(t, h.log, server+"/"+t.Name)
	if rs == nil {
		return nil
	}
	var instance any = map[string]any{}
	if len(arguments) > 0 && string(arguments) != "null" {
		dec := json.NewDecoder(bytes.NewReader(arguments))
		dec.UseNumber()
		if err := dec.Decode(&instance); err != nil {
			return nil //nolint:nilerr // not valid JSON: refused earlier by Canonical
		}
		var err error
		if instance, err = checkedNumbers(instance, rs.inexact); err != nil {
			return nil //nolint:nilerr // a number like 1e999: left to the server
		}
	}
	if err := rs.Validate(instance); err != nil {
		return errorf(CodeInvalidArguments, "the arguments do not fit the input schema of %q: %s%s; call get_tool_schema for the schema", t.Name, describeViolation(err.Error()), argumentNames(rs.Schema(), err.Error()))
	}
	return nil
}

var (
	// "validating <where>: " is what the validator puts in front of the
	// problem for every schema level it went through.
	validatingPrefix = regexp.MustCompile(`^(?:validating [^\n]*?: )+`)
	keywordName      = regexp.MustCompile(`^[A-Za-z]+(\[[^\]\n]*\])?$`)
)

// describeViolation turns the validator's message into one line for the bot.
// The validator quotes the offending value in many messages (type, enum, const,
// pattern, minLength, ...); the arguments of a call are content, like in
// argsProblem, so a message never repeats a value: it names the rule and where
// it was broken. Names of properties (missing ones, unexpected ones) and counts
// are no values and stay.
func describeViolation(msg string) string {
	where := ""
	if p := validatingPrefix.FindString(msg); p != "" {
		msg = msg[len(p):]
		// The innermost level says where in the schema the rule sits.
		loc := strings.TrimSuffix(p[strings.LastIndex(p, "validating ")+len("validating "):], ": ")
		if loc != "root" {
			where = loc + ": "
		}
	}
	kw, _, _ := strings.Cut(msg, ": ")
	var out string
	switch {
	case strings.HasPrefix(msg, "unexpected additional properties"),
		kw == "required", strings.HasPrefix(kw, "dependentRequired["),
		kw == "minItems", kw == "maxItems", kw == "uniqueItems",
		kw == "minProperties", kw == "maxProperties", kw == "minContains", kw == "maxContains":
		out = msg // names and counts only
	case kw == "type":
		// "type: <value> has type "x", want "y"": keep what follows the value.
		if i := strings.LastIndex(msg, ` has type "`); i >= 0 {
			out = "type:" + msg[i:]
		} else {
			out = "type: the value has the wrong type"
		}
	case keywordName.MatchString(kw):
		out = kw + ": the value does not satisfy this rule of the schema"
	default:
		out = "the value does not fit the schema"
	}
	return oneLineMax(where+out, maxValidationMessage)
}

// argumentNames returns "; required: ...; optional: ..." for a violation about
// the names of the arguments themselves (an unknown or a missing one at the top
// level), and "" for every other violation. The names come from the schema that
// the bot can read with get_tool_schema; values, descriptions, defaults and
// enums never appear.
func argumentNames(s *jsonschema.Schema, msg string) string {
	if p := validatingPrefix.FindString(msg); p != "" {
		if p[strings.LastIndex(p, "validating "):] != "validating root: " {
			return ""
		}
		msg = msg[len(p):]
	}
	if !strings.HasPrefix(msg, "unexpected additional properties") && !strings.HasPrefix(msg, "required: ") {
		return ""
	}
	optional := slices.DeleteFunc(slices.Sorted(maps.Keys(s.Properties)), func(name string) bool {
		return slices.Contains(s.Required, name)
	})
	return listNames("required", s.Required) + listNames("optional", optional)
}

// listNames returns "; label: "a", "b"", or "" without names. %q keeps the
// message on one line whatever a name holds.
func listNames(label string, names []string) string {
	if len(names) == 0 {
		return ""
	}
	more := ""
	if n := len(names) - maxListedNames; n > 0 {
		names, more = names[:maxListedNames], fmt.Sprintf(" and %d more", n)
	}
	short := make([]string, len(names))
	for i, name := range names {
		short[i] = shorten(name, maxListedNameLen)
	}
	return "; " + label + ": " + strings.Join(quoteAll(short), ", ") + more
}

// oneLineMax joins the lines of s into one and cuts it to n characters.
func oneLineMax(s string, n int) string {
	return truncate(strings.Join(strings.Fields(s), " "), n)
}
