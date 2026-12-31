// Package argrules decides from the arguments of a call whether an unlock rule
// applies to it. A rule names tools and conditions on their arguments; the
// call is locked if the rule's tools match and every condition holds.
//
// The conditions are deliberately small: a JSON pointer into the canonical
// arguments and one of a handful of comparisons (a set of values, a glob with
// only "*", a path below a directory, present or absent). There is no
// expression language and no regular expression, so the cost of a decision is
// bounded by the size of the arguments (see MaxCost).
//
// Every doubt locks. A rule exists to lock calls, so whatever cannot be decided
// counts as "the condition holds": an argument that is missing, has another
// type than the comparison needs, is too long, stands for an uploaded file, a
// path that cannot be put in a canonical form, or a decision that costs more
// than the budget. A mistake in this package can therefore only lock too much,
// never too little.
package argrules

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/WackEarl/mcportal/internal/fileref"
	"github.com/WackEarl/mcportal/internal/toolfilter"
)

// Bounds of the configuration and of the evaluation.
const (
	// MaxRules is the most rules of one server.
	MaxRules = 32
	// MaxConds is the most conditions of one rule.
	MaxConds = 8
	// MaxValues is the most values (patterns, roots, set members) of a
	// condition.
	MaxValues = 32
	// MaxValueBytes is the longest value of the configuration.
	MaxValueBytes = 256
	// MaxPointerBytes and MaxPointerSegments bound an argument pointer;
	// MaxWildcards the "*" segments of one.
	MaxPointerBytes    = 128
	MaxPointerSegments = 8
	MaxWildcards       = 2
	// MaxStringBytes is the longest string argument that is looked at. A longer
	// one is not compared: the condition holds (fail closed).
	MaxStringBytes = 4096
	// MaxSelected is the most values one pointer may select in one call; more
	// make the condition hold.
	MaxSelected = 4096
	// MaxCost is the budget of one decision, roughly in bytes looked at. It is
	// far above what a normal call costs and keeps a hostile one (a million
	// strings of a few kilobytes each) to a few tens of milliseconds. A call that
	// uses it up is locked.
	MaxCost = 16 << 20
)

// op is the comparison of a condition.
type op uint8

const (
	opIn op = iota + 1
	opNotIn
	opGlob
	opNotGlob
	opUnder
	opNotUnder
	opExists
)

// opNames are the keys of the operators in the configuration.
var opNames = map[string]op{
	"in": opIn, "notIn": opNotIn, "glob": opGlob, "notGlob": opNotGlob,
	"under": opUnder, "notUnder": opNotUnder, "exists": opExists,
}

func (o op) String() string {
	for name, v := range opNames {
		if v == o {
			return name
		}
	}
	return "?"
}

// Cond is one condition of a rule. It holds if the comparison is true for the
// argument(s) its pointer selects (or cannot be decided, see the package doc).
type Cond struct {
	// Arg is the JSON pointer as written, for messages.
	Arg  string
	segs []segment
	op   op
	// Values of the comparison, by kind.
	strs   []string   // in/notIn strings, notUnder/under roots, glob patterns as written
	globs  [][]string // the glob patterns split at "*"
	bools  []bool
	ints   []int64
	exists bool // exists: true holds if present, false if absent
	// passMissing makes a missing (or null) argument not hold, instead of hold.
	passMissing bool
}

type segment struct {
	key      string
	wildcard bool
}

// Rule locks the calls of its tools whose arguments satisfy every condition.
type Rule struct {
	// Tools are the tool patterns (an exact name or "prefix*").
	Tools []string
	When  []Cond
}

// AppliesTo reports whether the rule is about tool, whatever the arguments.
func (r *Rule) AppliesTo(tool string) bool { return toolfilter.MatchAny(r.Tools, tool) }

// CoveredBy reports whether every tool the rule is about is also matched by one
// of patterns, so that the rule can lock nothing that is not locked anyway.
func (r *Rule) CoveredBy(patterns []string) bool {
	for _, p := range r.Tools {
		if !toolfilter.MatchAny(patterns, p) {
			return false
		}
	}
	return true
}

// Applicable reports whether any rule is about tool.
func Applicable(rules []Rule, tool string) bool {
	for i := range rules {
		if rules[i].AppliesTo(tool) {
			return true
		}
	}
	return false
}

// Describe is the rule in words for a bot: which calls it locks. It names the
// operator's own values, never a value of a call, and is cut at 400 bytes.
func (r *Rule) Describe() string {
	parts := make([]string, len(r.When))
	for i := range r.When {
		parts[i] = r.When[i].describe()
	}
	s := strings.Join(parts, " and ")
	if len(s) > 400 {
		s = strings.ToValidUTF8(s[:400], "") + "…"
	}
	return s
}

func (c *Cond) describe() string {
	var what string
	switch c.op {
	case opIn:
		what = "is one of " + c.valueList()
	case opNotIn:
		what = "is none of " + c.valueList()
	case opGlob:
		what = "matches " + c.valueList()
	case opNotGlob:
		what = "matches none of " + c.valueList()
	case opUnder:
		what = "is under " + c.valueList()
	case opNotUnder:
		what = "is not under " + c.valueList()
	case opExists:
		what = "is absent"
		if c.exists {
			what = "is present"
		}
	}
	s := "argument " + c.Arg + " " + what
	if c.passMissing {
		s += " (not if missing)"
	}
	return s
}

func (c *Cond) valueList() string {
	var items []string
	for _, s := range c.strs {
		items = append(items, strconv.Quote(s))
	}
	for _, b := range c.bools {
		items = append(items, strconv.FormatBool(b))
	}
	for _, n := range c.ints {
		items = append(items, strconv.FormatInt(n, 10))
	}
	return "[" + strings.Join(items, ", ") + "]"
}

// Parse reads the "rules" of a server's unlock settings. It is strict, because
// a mistake must not leave a call open that the operator meant to lock: an
// unknown or repeated field, a missing one, an empty list, a value of the wrong
// kind or a limit exceeded is an error. The errors name the problem, not the
// values.
func Parse(raw json.RawMessage) ([]Rule, error) {
	var items []json.RawMessage
	if err := decodeStrict(raw, &items); err != nil || len(items) == 0 {
		return nil, errors.New("\"rules\" must be a non-empty list of rules")
	}
	if len(items) > MaxRules {
		return nil, fmt.Errorf("\"rules\" holds more than %d rules", MaxRules)
	}
	rules := make([]Rule, 0, len(items))
	for i, item := range items {
		r, err := parseRule(item)
		if err != nil {
			return nil, fmt.Errorf("rule %d: %w", i+1, err)
		}
		rules = append(rules, r)
	}
	return rules, nil
}

func parseRule(raw json.RawMessage) (Rule, error) {
	fields, err := objectFields(raw)
	if err != nil {
		return Rule{}, fmt.Errorf("must be an object with \"tools\" and \"when\": %w", err)
	}
	for k := range fields {
		if k != "tools" && k != "when" {
			return Rule{}, errors.New("unknown field (only \"tools\" and \"when\")")
		}
	}
	var r Rule
	toolsRaw, ok := fields["tools"]
	if !ok {
		return Rule{}, errors.New("\"tools\" is missing")
	}
	if err := decodeStrict(toolsRaw, &r.Tools); err != nil || len(r.Tools) == 0 || len(r.Tools) > MaxValues {
		return Rule{}, fmt.Errorf("\"tools\" must be a list of 1 to %d tool names or prefixes", MaxValues)
	}
	for _, p := range r.Tools {
		if !toolfilter.ValidPattern(p) {
			return Rule{}, errors.New("\"tools\" holds an invalid tool name (use an exact name or a prefix ending in \"*\")")
		}
	}
	whenRaw, ok := fields["when"]
	if !ok {
		return Rule{}, errors.New("\"when\" is missing (a rule without a condition would lock its tools always: list them in \"tools\" instead)")
	}
	var conds []json.RawMessage
	if err := decodeStrict(whenRaw, &conds); err != nil || len(conds) == 0 || len(conds) > MaxConds {
		return Rule{}, fmt.Errorf("\"when\" must be a list of 1 to %d conditions", MaxConds)
	}
	for i, c := range conds {
		cond, err := parseCond(c)
		if err != nil {
			return Rule{}, fmt.Errorf("condition %d: %w", i+1, err)
		}
		r.When = append(r.When, cond)
	}
	return r, nil
}

func parseCond(raw json.RawMessage) (Cond, error) {
	fields, err := objectFields(raw)
	if err != nil {
		return Cond{}, fmt.Errorf("must be an object with \"arg\" and one comparison: %w", err)
	}
	var c Cond
	var opKey string
	for k := range fields {
		switch _, isOp := opNames[k]; {
		case k == "arg" || k == "ifMissing":
		case isOp && opKey == "":
			opKey = k
		case isOp:
			return Cond{}, errors.New("only one comparison per condition")
		default:
			return Cond{}, errors.New("unknown field (only \"arg\", \"ifMissing\" and one of \"in\", \"notIn\", \"glob\", \"notGlob\", \"under\", \"notUnder\", \"exists\")")
		}
	}
	if opKey == "" {
		return Cond{}, errors.New("a comparison is missing (one of \"in\", \"notIn\", \"glob\", \"notGlob\", \"under\", \"notUnder\", \"exists\")")
	}
	c.op = opNames[opKey]
	argRaw, ok := fields["arg"]
	if !ok {
		return Cond{}, errors.New("\"arg\" is missing")
	}
	var arg string
	if err := decodeStrict(argRaw, &arg); err != nil {
		return Cond{}, errors.New("\"arg\" must be a JSON pointer like \"/path\"")
	}
	if c.segs, err = parsePointer(arg); err != nil {
		return Cond{}, err
	}
	c.Arg = arg
	if raw, ok := fields["ifMissing"]; ok {
		var v string
		if err := decodeStrict(raw, &v); err != nil || (v != "lock" && v != "pass") {
			return Cond{}, errors.New("\"ifMissing\" must be \"lock\" (default) or \"pass\"")
		}
		c.passMissing = v == "pass"
		if c.op == opExists {
			return Cond{}, errors.New("\"ifMissing\" does not go with \"exists\"")
		}
	}
	if err := c.parseValues(opKey, fields[opKey]); err != nil {
		return Cond{}, err
	}
	return c, nil
}

// parsePointer reads an RFC 6901 pointer whose segment "*" selects every
// element of an array or member of an object.
func parsePointer(p string) ([]segment, error) {
	bad := errors.New("\"arg\" must be a JSON pointer like \"/path\" or \"/files/*/path\" (at most " +
		strconv.Itoa(MaxPointerSegments) + " segments, " + strconv.Itoa(MaxWildcards) + " of them \"*\")")
	if !strings.HasPrefix(p, "/") || len(p) > MaxPointerBytes {
		return nil, bad
	}
	var segs []segment
	wild := 0
	for raw := range strings.SplitSeq(p[1:], "/") {
		if raw == "" {
			return nil, bad
		}
		if raw == "*" {
			wild++
			segs = append(segs, segment{wildcard: true})
			continue
		}
		key, ok := unescapePointer(raw)
		if !ok {
			return nil, bad
		}
		segs = append(segs, segment{key: key})
	}
	if len(segs) > MaxPointerSegments || wild > MaxWildcards {
		return nil, bad
	}
	return segs, nil
}

func unescapePointer(s string) (string, bool) {
	if !strings.Contains(s, "~") {
		return s, true
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '~' {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch {
		case i < len(s) && s[i] == '0':
			b.WriteByte('~')
		case i < len(s) && s[i] == '1':
			b.WriteByte('/')
		default:
			return "", false
		}
	}
	return b.String(), true
}

func (c *Cond) parseValues(name string, raw json.RawMessage) error {
	if c.op == opExists {
		var v *bool // a pointer, because null would otherwise be read as false
		if err := decodeStrict(raw, &v); err != nil || v == nil {
			return errors.New("\"exists\" must be true or false")
		}
		c.exists = *v
		return nil
	}
	items, err := valueList(raw)
	if err != nil || len(items) == 0 || len(items) > MaxValues {
		return fmt.Errorf("%q must be a value or a list of 1 to %d values", name, MaxValues)
	}
	for _, it := range items {
		if err := c.addValue(name, it); err != nil {
			return err
		}
	}
	// One kind per list: with strings and numbers in one list a string that
	// reads like a number ("1" against [1, "x"]) would be decided, not locked.
	kinds := 0
	for _, n := range []int{len(c.strs), len(c.bools), len(c.ints)} {
		if n > 0 {
			kinds++
		}
	}
	if kinds > 1 {
		return fmt.Errorf("%q must not mix strings, booleans and numbers in one list", name)
	}
	return nil
}

// valueList returns the elements of a list, or the one value that is not a list.
func valueList(raw json.RawMessage) ([]json.RawMessage, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) > 0 && raw[0] == '[' {
		var items []json.RawMessage
		if err := decodeStrict(raw, &items); err != nil {
			return nil, err
		}
		return items, nil
	}
	return []json.RawMessage{raw}, nil
}

func (c *Cond) addValue(name string, raw json.RawMessage) error {
	raw = bytes.TrimSpace(raw)
	switch c.op {
	case opIn, opNotIn:
		switch {
		case bytes.Equal(raw, []byte("true")), bytes.Equal(raw, []byte("false")):
			c.bools = append(c.bools, raw[0] == 't')
			return nil
		case len(raw) > 0 && raw[0] == '"':
			// a string, below
		default:
			n, ok := parseInt(string(raw))
			if !ok {
				return fmt.Errorf("%q takes strings, true, false and whole numbers (up to 15 digits)", name)
			}
			c.ints = append(c.ints, n)
			return nil
		}
	}
	var s string
	if err := decodeStrict(raw, &s); err != nil {
		return fmt.Errorf("%q takes strings", name)
	}
	if len(s) > MaxValueBytes || (s == "" && c.op != opIn && c.op != opNotIn) {
		return fmt.Errorf("%q holds an empty value or one longer than %d bytes", name, MaxValueBytes)
	}
	switch c.op {
	case opGlob, opNotGlob:
		c.globs = append(c.globs, strings.Split(s, "*"))
	case opUnder, opNotUnder:
		root, ok := cleanRoot(s)
		if !ok {
			return fmt.Errorf("%q takes absolute paths without \"..\", backslashes, control characters or %%-escapes", name)
		}
		s = root
	}
	c.strs = append(c.strs, s)
	return nil
}

// parseInt reads a whole number of at most 15 digits in its plain form (no
// sign other than "-", no leading zero, no exponent or fraction): the form in
// which a comparison needs no rounding.
func parseInt(s string) (int64, bool) {
	digits := strings.TrimPrefix(s, "-")
	if len(digits) == 0 || len(digits) > 15 || s == "-0" || (len(digits) > 1 && digits[0] == '0') {
		return 0, false
	}
	for i := range len(digits) {
		if digits[i] < '0' || digits[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil
}

// decodeStrict decodes exactly one JSON value into v, refusing trailing data.
func decodeStrict(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing data")
	}
	return nil
}

// objectFields splits raw, exactly one JSON object, into its fields (see
// DecodeObject).
func objectFields(raw []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	out, err := DecodeObject(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data")
	}
	return out, nil
}

// ErrDuplicateField is the error of DecodeObject for a repeated field.
var ErrDuplicateField = errors.New("a field is listed twice")

// DecodeObject reads one JSON object from dec into its raw fields and refuses a
// repeated one, which encoding/json would resolve silently. What follows the
// object is left in dec.
func DecodeObject(dec *json.Decoder) (map[string]json.RawMessage, error) {
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("not an object")
	}
	out := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		name, _ := tok.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		if _, dup := out[name]; dup {
			return nil, ErrDuplicateField
		}
		out[name] = v
	}
	if _, err := dec.Token(); err != nil { // the closing brace
		return nil, err
	}
	return out, nil
}

// Match returns the number (1-based) of the first rule that locks a call of
// tool with args, or 0. args are the canonical arguments of the call (empty
// and null count as {}). Whatever cannot be decided locks: arguments that do
// not parse and a decision that costs more than MaxCost lock by the first rule
// that is about the tool.
func Match(rules []Rule, tool string, args []byte) int {
	first := 0
	for i := range rules {
		if rules[i].AppliesTo(tool) {
			first = i + 1
			break
		}
	}
	if first == 0 {
		return 0
	}
	root, ok := parseArgs(args)
	if !ok {
		return first
	}
	ev := &evaluator{budget: MaxCost}
	for i := first - 1; i < len(rules); i++ {
		if !rules[i].AppliesTo(tool) {
			continue
		}
		if held := ev.all(&rules[i], root); held || ev.spent() {
			return i + 1
		}
	}
	return 0
}

// parseArgs decodes the arguments with numbers kept as text.
func parseArgs(args []byte) (any, bool) {
	args = bytes.TrimSpace(args)
	if len(args) == 0 || string(args) == "null" {
		return map[string]any{}, true
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}
	return v, true
}

// evaluator carries the budget of one decision.
type evaluator struct {
	budget int
}

func (e *evaluator) spent() bool { return e.budget < 0 }

// charge takes n from the budget and reports whether there was enough.
func (e *evaluator) charge(n int) bool {
	e.budget -= n + 1
	return e.budget >= 0
}

// all reports whether every condition of r holds.
func (e *evaluator) all(r *Rule, root any) bool {
	for i := range r.When {
		if !e.cond(&r.When[i], root) {
			return false
		}
		if e.spent() {
			return true // out of budget: lock
		}
	}
	return true
}

// cond reports whether c holds for the arguments.
func (e *evaluator) cond(c *Cond, root any) bool {
	vals, missing, unknown := e.selectValues(c.segs, root)
	if unknown || e.spent() {
		return true
	}
	if c.op == opExists {
		present := slices.ContainsFunc(vals, func(v any) bool { return v != nil })
		if c.exists {
			return present
		}
		return missing || len(vals) == 0 || slices.Contains(vals, nil)
	}
	if missing && !c.passMissing {
		return true
	}
	for _, v := range vals {
		if v == nil {
			if c.passMissing {
				continue
			}
			return true
		}
		holds, decided := e.test(c, v)
		if !decided || holds || e.spent() {
			return true
		}
	}
	return false
}

// selectValues follows the pointer. missing is set if a key or index on the
// way is absent (or a parent is null); unknown if the arguments are not shaped
// like the pointer (a "*" or a key on a scalar, an unusable array index) or
// select too many values.
func (e *evaluator) selectValues(segs []segment, root any) (vals []any, missing, unknown bool) {
	cur := []any{root}
	for _, s := range segs {
		var next []any
		for _, v := range cur {
			switch t := v.(type) {
			case nil:
				missing = true
			case map[string]any:
				if s.wildcard {
					for _, m := range t {
						next = append(next, m)
					}
				} else if m, ok := t[s.key]; ok {
					next = append(next, m)
				} else if hasKeyFold(t, s.key) {
					// A key that differs only in case ("PATH" for "path"): a Go server
					// reads it as the argument, so it is neither missing nor the
					// argument the rule names. Not decided: the condition holds.
					unknown = true
				} else {
					missing = true
				}
			case []any:
				if s.wildcard {
					next = append(next, t...)
					break
				}
				i, ok := arrayIndex(s.key, len(t))
				switch {
				case !ok:
					unknown = true
				case i < 0:
					missing = true
				default:
					next = append(next, t[i])
				}
			default:
				unknown = true
			}
			if len(next) > MaxSelected || !e.charge(len(next)) {
				return nil, false, true
			}
		}
		cur = next
	}
	return cur, missing, unknown
}

// hasKeyFold reports whether m has a key that equals key when case is ignored.
func hasKeyFold(m map[string]any, key string) bool {
	for k := range m {
		if strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}

// arrayIndex reads a pointer segment as an index of an array of n elements:
// digits without a leading zero. It returns -1 for an index past the end and
// false for a segment that is no index.
func arrayIndex(key string, n int) (int, bool) {
	if key == "" || len(key) > 9 || (len(key) > 1 && key[0] == '0') {
		return 0, false
	}
	i, err := strconv.Atoi(key)
	if err != nil || i < 0 {
		return 0, false
	}
	if i >= n {
		return -1, true
	}
	return i, true
}

// test compares one argument value. decided is false if the comparison cannot
// be made (the caller then locks). That is also so for a reference to an
// uploaded file, whether file links are on or not: the server gets the content
// of the file in its place, which no comparison here has seen.
func (e *evaluator) test(c *Cond, v any) (holds, decided bool) {
	if s, ok := v.(string); ok && fileref.Is(s) {
		return false, false
	}
	switch c.op {
	case opIn, opNotIn:
		in, ok := e.inSet(c, v)
		return in == (c.op == opIn), ok
	case opGlob, opNotGlob:
		s, ok := e.stringOf(v)
		if !ok {
			return false, false
		}
		matched := false
		for _, parts := range c.globs {
			if !e.charge(len(s) + len(parts)) {
				return false, false
			}
			if globMatch(parts, s) {
				matched = true
				break
			}
		}
		return matched == (c.op == opGlob), true
	case opUnder, opNotUnder:
		s, ok := e.stringOf(v)
		if !ok {
			return false, false
		}
		p, ok := CleanPath(s)
		if !ok {
			return false, false
		}
		under := false
		for _, root := range c.strs {
			if e.charge(len(p)) && Under(p, root) {
				under = true
				break
			}
		}
		return under == (c.op == opUnder), true
	}
	return false, false
}

// stringOf returns v if it is a string short enough to be compared, and
// charges its length.
func (e *evaluator) stringOf(v any) (string, bool) {
	s, ok := v.(string)
	if !ok || len(s) > MaxStringBytes || !e.charge(len(s)) {
		return "", false
	}
	return s, true
}

// inSet reports whether v is one of the values of c. A list holds one kind of
// value (parseValues), and a value of another kind (a string against a list of
// numbers) cannot be decided: 5 and "5" are one value to some tools.
func (e *evaluator) inSet(c *Cond, v any) (in, decided bool) {
	switch t := v.(type) {
	case string:
		if len(c.strs) == 0 || len(t) > MaxStringBytes || !e.charge(len(t)*len(c.strs)) {
			return false, false
		}
		return slices.Contains(c.strs, t), true
	case bool:
		return slices.Contains(c.bools, t), len(c.bools) > 0
	case json.Number:
		n, ok := parseInt(t.String())
		if !ok || len(c.ints) == 0 {
			return false, false
		}
		return slices.Contains(c.ints, n), true
	}
	return false, false
}

// globMatch matches s against a pattern split at its "*" characters: the first
// part is a prefix, the last a suffix and the parts between occur in order. It
// looks at every byte of s a bounded number of times (no backtracking), so its
// time is linear in len(s) plus the pattern.
func globMatch(parts []string, s string) bool {
	if len(parts) == 1 {
		return s == parts[0]
	}
	rest, ok := strings.CutPrefix(s, parts[0])
	if !ok {
		return false
	}
	last := parts[len(parts)-1]
	rest, ok = strings.CutSuffix(rest, last)
	if !ok {
		return false
	}
	for _, mid := range parts[1 : len(parts)-1] {
		i := strings.Index(rest, mid)
		if i < 0 {
			return false
		}
		rest = rest[i+len(mid):]
	}
	return true
}
