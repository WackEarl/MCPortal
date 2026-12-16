package argrules

import (
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"testing"
	"time"
)

func mustParse(t *testing.T, rules string) []Rule {
	t.Helper()
	r, err := Parse(json.RawMessage(rules))
	if err != nil {
		t.Fatalf("Parse(%s) = %v", rules, err)
	}
	return r
}

// one is a single rule for tool "t" with one condition.
func one(t *testing.T, cond string) []Rule {
	t.Helper()
	return mustParse(t, `[{"tools":["t"],"when":[`+cond+`]}]`)
}

func locked(rules []Rule, args string) bool { return Match(rules, "t", []byte(args)) != 0 }

func TestNotUnderIsAnAllowList(t *testing.T) {
	rules := one(t, `{"arg":"/path","notUnder":"/files"}`)
	for _, tc := range []struct {
		path   string
		locked bool
	}{
		{"/files", false},
		{"/files/", false},
		{"/files/a/b.txt", false},
		{"/files//a///b", false},
		{"/files/./a", false},
		{"/files/a/../b", false},
		{"/files/a/../../etc/passwd", true},
		{"/files/..", true},
		{"/files/../etc", true},
		{"/files/../files/x", false},
		{"/filesystem", true},
		{"/files2/x", true},
		{"/etc/passwd", true},
		{"/", true},
		{"//files/x", false}, // folded like the system folds it
		{"/../files/x", false},
		{"/../etc", true},
		// Forms that cannot be read with certainty lock.
		{"files/a", true},
		{"./files/a", true},
		{"../files/a", true},
		{"~/files/a", true},
		{"", true},
		{"file:///files/a", true},
		{"C:/files/a", true},
		{`/files\..\etc`, true},
		{"/files/a\x00/../../etc", true},
		{"/files/a\n/b", true},
		{"/files/%2e%2e/etc", true},
		{"/files/%2E%2e/etc", true},
		{"/files/..%2fetc", true},
		{"/files/..%2Fetc", true},
		{"/files/100%", false}, // a % that starts no escape is a name
		{"/files/100%zz", false},
		{"/files/" + strings.Repeat("a", MaxStringBytes), true},
	} {
		args, _ := json.Marshal(map[string]any{"path": tc.path})
		if got := locked(rules, string(args)); got != tc.locked {
			t.Errorf("notUnder /files, path %q: locked = %v, want %v", tc.path, got, tc.locked)
		}
	}
}

func TestUnderLocksTheDenyListEntries(t *testing.T) {
	rules := one(t, `{"arg":"/path","under":["/etc","/root"]}`)
	for p, want := range map[string]bool{
		"/etc/passwd": true, "/etc": true, "/root/.ssh/id": true, "/tmp/../etc/shadow": true,
		"/tmp/x": false, "/etcetera": false, "/files/../root/x": true,
		"etc/passwd": true, // not readable: locks
	} {
		args, _ := json.Marshal(map[string]any{"path": p})
		if got := locked(rules, string(args)); got != want {
			t.Errorf("under /etc,/root, path %q: locked = %v, want %v", p, got, want)
		}
	}
}

func TestRootSlashHoldsEveryPath(t *testing.T) {
	if !locked(one(t, `{"arg":"/p","under":"/"}`), `{"p":"/anything"}`) {
		t.Error("under / does not hold for /anything")
	}
	if locked(one(t, `{"arg":"/p","notUnder":"/"}`), `{"p":"/anything"}`) {
		t.Error("notUnder / holds for /anything")
	}
}

func TestMissingWrongTypeAndNullLock(t *testing.T) {
	rules := one(t, `{"arg":"/path","notUnder":"/files"}`)
	for name, args := range map[string]string{
		"missing":        `{}`,
		"no arguments":   ``,
		"null arguments": `null`,
		"null":           `{"path":null}`,
		"number":         `{"path":7}`,
		"bool":           `{"path":true}`,
		"object":         `{"path":{"a":1}}`,
		"array":          `{"path":["/files/a"]}`,
		"not an object":  `[]`,
		"not json":       `{"path":`,
		"two values":     `{"path":"/files/a"} {}`,
		"other case key": `{"Path":"/files/a"}`,
	} {
		if !locked(rules, args) {
			t.Errorf("%s: not locked, want locked", name)
		}
	}
	if locked(rules, `{"path":"/files/a"}`) {
		t.Error("a path under /files is locked")
	}
}

// A key that differs only in case is no missing argument: a Go server reads
// "PATH" as "path" and "Force" as "force".
func TestKeyInAnotherCaseIsNotMissing(t *testing.T) {
	pass := one(t, `{"arg":"/path","notUnder":"/files","ifMissing":"pass"}`)
	for _, args := range []string{`{"PATH":"/etc/passwd"}`, `{"Path":"/etc/passwd"}`, `{"pATh":"/files/a"}`} {
		if !locked(pass, args) {
			t.Errorf("ifMissing pass, %s: not locked", args)
		}
	}
	if locked(pass, `{"other":"/etc"}`) || locked(pass, `{}`) {
		t.Error("ifMissing pass: an unrelated or no key locks")
	}
	exists := one(t, `{"arg":"/force","exists":true}`)
	if !locked(exists, `{"Force":true}`) || !locked(exists, `{"FORCE":false}`) || locked(exists, `{"forced":true}`) {
		t.Error("exists true and a key in another case")
	}
	absent := one(t, `{"arg":"/force","exists":false}`)
	if !locked(absent, `{"Force":true}`) {
		t.Error("exists false: a key in another case does not lock")
	}
	// Nested and under wildcards.
	nested := one(t, `{"arg":"/opts/mode","in":"delete","ifMissing":"pass"}`)
	if !locked(nested, `{"opts":{"Mode":"read"}}`) || !locked(nested, `{"Opts":{"mode":"read"}}`) || locked(nested, `{"opts":{}}`) {
		t.Error("nested key in another case")
	}
	wild := one(t, `{"arg":"/files/*/path","notUnder":"/files","ifMissing":"pass"}`)
	if !locked(wild, `{"files":[{"path":"/files/a"},{"Path":"/files/b"}]}`) || locked(wild, `{"files":[{"path":"/files/a"},{"name":"x"}]}`) {
		t.Error("key in another case under a wildcard")
	}
}

func TestIfMissingPass(t *testing.T) {
	rules := one(t, `{"arg":"/force","in":true,"ifMissing":"pass"}`)
	for args, want := range map[string]bool{
		`{}`:               false,
		`{"force":null}`:   false,
		`{"force":false}`:  false,
		`{"force":true}`:   true,
		`{"force":"true"}`: true, // another type than the list has: not decided, locks
		`{"force":1}`:      true,
		`{"force":[]}`:     true,
	} {
		if got := locked(rules, args); got != want {
			t.Errorf("ifMissing pass, %s: locked = %v, want %v", args, got, want)
		}
	}
	// A missing parent counts as missing, a scalar parent is not decided.
	nested := one(t, `{"arg":"/opts/force","in":true,"ifMissing":"pass"}`)
	if locked(nested, `{}`) || locked(nested, `{"opts":null}`) || locked(nested, `{"opts":{}}`) {
		t.Error("a missing parent locks with ifMissing pass")
	}
	if !locked(nested, `{"opts":"x"}`) || !locked(nested, `{"opts":{"force":true}}`) {
		t.Error("a scalar parent or a hit does not lock")
	}
}

func TestInSets(t *testing.T) {
	str := one(t, `{"arg":"/mode","in":["delete","purge"]}`)
	if !locked(str, `{"mode":"delete"}`) || locked(str, `{"mode":"read"}`) || locked(str, `{"mode":"Delete"}`) {
		t.Error("in: exact, case-sensitive strings")
	}
	if !locked(str, `{"mode":1}`) || !locked(str, `{"mode":true}`) {
		t.Error("in: a number or bool against strings is not decided and locks")
	}
	notIn := one(t, `{"arg":"/mode","notIn":["read","list"]}`)
	if locked(notIn, `{"mode":"read"}`) || !locked(notIn, `{"mode":"write"}`) || !locked(notIn, `{}`) {
		t.Error("notIn: allow list")
	}
	nums := one(t, `{"arg":"/n","in":[1,-2,0]}`)
	for args, want := range map[string]bool{
		`{"n":1}`: true, `{"n":-2}`: true, `{"n":0}`: true, `{"n":3}`: false,
		`{"n":1.0}`:               true, // not the plain form: not decided
		`{"n":1e0}`:               true, // same
		`{"n":99999999999999999}`: true, // too long to compare exactly
		`{"n":"1"}`:               true, // a string against numbers
	} {
		if got := locked(nums, args); got != want {
			t.Errorf("in numbers, %s: locked = %v, want %v", args, got, want)
		}
	}
	bools := one(t, `{"arg":"/v","notIn":[true]}`)
	if locked(bools, `{"v":true}`) || !locked(bools, `{"v":false}`) || !locked(bools, `{"v":"true"}`) || !locked(bools, `{"v":1}`) {
		t.Error("notIn with a boolean list")
	}
}

func TestGlob(t *testing.T) {
	rules := one(t, `{"arg":"/cmd","glob":["rm *","*--force*","sudo*","*.sh"]}`)
	for cmd, want := range map[string]bool{
		"rm -rf /": true, "ls --force x": true, "sudo ls": true, "a.sh": true,
		"ls": false, "rm": false, "echo hi": false, "x.sh.txt": false,
	} {
		args, _ := json.Marshal(map[string]any{"cmd": cmd})
		if got := locked(rules, string(args)); got != want {
			t.Errorf("glob, %q: locked = %v, want %v", cmd, got, want)
		}
	}
	notGlob := one(t, `{"arg":"/name","notGlob":"report-*.txt"}`)
	if locked(notGlob, `{"name":"report-1.txt"}`) || !locked(notGlob, `{"name":"report-1.exe"}`) || !locked(notGlob, `{"name":5}`) {
		t.Error("notGlob")
	}
	// A pattern that is not one: exact comparison; "**" and "*" alone.
	if !locked(one(t, `{"arg":"/n","glob":"*"}`), `{"n":""}`) || !locked(one(t, `{"arg":"/n","glob":"a**b"}`), `{"n":"ab"}`) {
		t.Error("glob * does not match everything it should")
	}
	if locked(one(t, `{"arg":"/n","glob":"ab"}`), `{"n":"abc"}`) {
		t.Error("a pattern without * matches a longer string")
	}
	// The prefix and the suffix must not overlap.
	if locked(one(t, `{"arg":"/n","glob":"ab*ba"}`), `{"n":"aba"}`) {
		t.Error("glob ab*ba matches aba")
	}
	if !locked(one(t, `{"arg":"/n","glob":"ab*ba"}`), `{"n":"abba"}`) {
		t.Error("glob ab*ba does not match abba")
	}
}

func TestExists(t *testing.T) {
	present := one(t, `{"arg":"/token","exists":true}`)
	absent := one(t, `{"arg":"/token","exists":false}`)
	for args, want := range map[string][2]bool{
		`{"token":"x"}`: {true, false}, `{"token":0}`: {true, false}, `{"token":false}`: {true, false},
		`{}`: {false, true}, `{"token":null}`: {false, true}, ``: {false, true},
		`{"other":1}`: {false, true},
	} {
		if got := locked(present, args); got != want[0] {
			t.Errorf("exists true, %s: locked = %v, want %v", args, got, want[0])
		}
		if got := locked(absent, args); got != want[1] {
			t.Errorf("exists false, %s: locked = %v, want %v", args, got, want[1])
		}
	}
	// Not shaped like the pointer: both lock.
	if !locked(present, `[1]`) || !locked(absent, `[1]`) {
		t.Error("exists on a non-object does not lock")
	}
}

func TestWildcardsLockOnAnyElement(t *testing.T) {
	rules := one(t, `{"arg":"/files/*/path","notUnder":"/files"}`)
	for name, args := range map[string]struct {
		json string
		want bool
	}{
		"all inside":       {`{"files":[{"path":"/files/a"},{"path":"/files/b"}]}`, false},
		"one outside":      {`{"files":[{"path":"/files/a"},{"path":"/etc/x"}]}`, true},
		"one without path": {`{"files":[{"path":"/files/a"},{}]}`, true},
		"one not object":   {`{"files":[{"path":"/files/a"},"/etc/x"]}`, true},
		"one null":         {`{"files":[{"path":"/files/a"},null]}`, true},
		"empty list":       {`{"files":[]}`, false},
		"no list":          {`{}`, true},
		"object members":   {`{"files":{"x":{"path":"/files/a"},"y":{"path":"/etc/x"}}}`, true},
		"object inside":    {`{"files":{"x":{"path":"/files/a"}}}`, false},
		"scalar":           {`{"files":"/etc"}`, true},
	} {
		if got := locked(rules, args.json); got != args.want {
			t.Errorf("%s: locked = %v, want %v", name, got, args.want)
		}
	}
	// Indexes.
	idx := one(t, `{"arg":"/items/1","in":"x"}`)
	if !locked(idx, `{"items":["a","x"]}`) || locked(idx, `{"items":["x","a"]}`) {
		t.Error("array index")
	}
	if !locked(idx, `{"items":["a"]}`) { // past the end: missing
		t.Error("an index past the end does not lock")
	}
	if !locked(one(t, `{"arg":"/items/01","in":"x"}`), `{"items":["x","x"]}`) {
		t.Error("an index with a leading zero is not decided and must lock")
	}
}

func TestPointerEscapes(t *testing.T) {
	rules := one(t, `{"arg":"/a~1b/c~0d","in":"x"}`)
	if !locked(rules, `{"a/b":{"c~d":"x"}}`) || locked(rules, `{"a/b":{"c~d":"y"}}`) {
		t.Error("pointer escapes ~1 and ~0")
	}
}

func TestToolsAndRuleOrder(t *testing.T) {
	rules := mustParse(t, `[
		{"tools":["write_*"],"when":[{"arg":"/path","notUnder":"/files"}]},
		{"tools":["delete_file","write_file"],"when":[{"arg":"/force","in":true}]}
	]`)
	for _, tc := range []struct {
		tool, args string
		want       int
	}{
		{"write_file", `{"path":"/files/a"}`, 2}, // rule 1 passes, rule 2: force missing, locks
		{"write_file", `{"path":"/files/a","force":false}`, 0},
		{"write_file", `{"path":"/etc/a","force":false}`, 1},
		{"write_file", `{"path":"/files/a","force":true}`, 2},
		{"delete_file", `{"force":true}`, 2},
		{"delete_file", `{"force":false}`, 0},
		{"read_file", `{}`, 0},
		{"write_filex", `{"path":"/etc"}`, 1},
	} {
		if got := Match(rules, tc.tool, []byte(tc.args)); got != tc.want {
			t.Errorf("Match(%s, %s) = %d, want %d", tc.tool, tc.args, got, tc.want)
		}
	}
	if !Applicable(rules, "write_x") || Applicable(rules, "read_file") {
		t.Error("Applicable")
	}
}

func TestAllConditionsMustHold(t *testing.T) {
	rules := mustParse(t, `[{"tools":["t"],"when":[
		{"arg":"/path","notUnder":"/files"},
		{"arg":"/mode","in":"write"}]}]`)
	if locked(rules, `{"path":"/etc/x","mode":"read"}`) {
		t.Error("only one of two conditions holds, call is locked")
	}
	if locked(rules, `{"path":"/files/x","mode":"write"}`) {
		t.Error("only the other condition holds, call is locked")
	}
	if !locked(rules, `{"path":"/etc/x","mode":"write"}`) {
		t.Error("both conditions hold, call is not locked")
	}
	// A condition that cannot be decided holds, so a rule is never opened by a
	// shape the author did not think of.
	if !locked(rules, `{"path":"/etc/x"}`) {
		t.Error("a missing mode does not hold the condition")
	}
}

func TestLongStringsLock(t *testing.T) {
	long := strings.Repeat("a", MaxStringBytes+1)
	for _, cond := range []string{
		`{"arg":"/s","glob":"x*"}`, `{"arg":"/s","notGlob":"*"}`, `{"arg":"/s","in":"x"}`, `{"arg":"/s","notIn":"a"}`,
		`{"arg":"/s","under":"/a"}`, `{"arg":"/s","notUnder":"/a"}`,
	} {
		if !locked(one(t, cond), `{"s":"`+long+`"}`) {
			t.Errorf("%s: a string over %d bytes does not lock", cond, MaxStringBytes)
		}
	}
}

func TestBudgetLocksAndIsFast(t *testing.T) {
	// Many strings of the longest size that is compared, against a rule with
	// the most patterns, none of which ever matches: only the budget can lock
	// the call, and it stops the work far before it is done.
	files := func(n int) string {
		var b strings.Builder
		b.WriteString(`{"files":[`)
		s := `"` + strings.Repeat("a", MaxStringBytes-100) + `"`
		for i := range n {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(s)
		}
		b.WriteString(`]}`)
		return b.String()
	}
	var globs []string
	for i := range MaxValues {
		globs = append(globs, strings.Repeat("a*", 60)+fmt.Sprintf("b%d", i))
	}
	g, _ := json.Marshal(globs)
	rules := one(t, `{"arg":"/files/*","glob":`+string(g)+`}`)
	// Control: a few strings are compared, none matches, the call passes.
	if n := Match(rules, "t", []byte(files(10))); n != 0 {
		t.Fatalf("a call within the budget is locked by rule %d", n)
	}
	start := time.Now()
	n := Match(rules, "t", []byte(files(1000)))
	if n == 0 {
		t.Error("a call that uses up the budget is not locked")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("deciding took %v, want well below a second", d)
	}
	// The evaluator itself reports the budget as spent.
	root, _ := parseArgs([]byte(files(1000)))
	ev := &evaluator{budget: MaxCost}
	ev.all(&rules[0], root)
	if !ev.spent() {
		t.Errorf("budget left = %d, want it used up", ev.budget)
	}
}

func TestSelectedLimitLocks(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"a":[`)
	for i := range MaxSelected + 1 {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`"x"`)
	}
	b.WriteString(`]}`)
	if !locked(one(t, `{"arg":"/a/*","in":"nothing-of-it"}`), b.String()) {
		t.Error("more values than MaxSelected do not lock")
	}
	// Two wildcards multiply: a 70x70 grid is over the limit.
	var g strings.Builder
	g.WriteString(`{"a":[`)
	for i := range 70 {
		if i > 0 {
			g.WriteByte(',')
		}
		g.WriteString(`[` + strings.TrimSuffix(strings.Repeat(`"x",`, 70), ",") + `]`)
	}
	g.WriteString(`]}`)
	if !locked(one(t, `{"arg":"/a/*/*","in":"nothing-of-it"}`), g.String()) {
		t.Error("a grid over MaxSelected does not lock")
	}
}

func TestGlobIsLinear(t *testing.T) {
	// The classic backtracking worst case: a*a*a*...b against aaaa...
	pat := strings.Repeat("a*", 100) + "b"
	rules := one(t, `{"arg":"/s","glob":"`+pat+`"}`)
	args := `{"s":"` + strings.Repeat("a", MaxStringBytes) + `"}`
	start := time.Now()
	for range 100 {
		if locked(rules, args) {
			t.Fatal("the pattern matches a string without b")
		}
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("100 matches took %v", d)
	}
}

func TestParseRefusesMistakes(t *testing.T) {
	ok := `{"tools":["t"],"when":[{"arg":"/p","notUnder":"/files"}]}`
	for name, rules := range map[string]string{
		"not a list":         `{}`,
		"empty list":         `[]`,
		"null":               `null`,
		"not an object":      `[1]`,
		"unknown field":      `[{"tools":["t"],"when":[{"arg":"/p","in":"x"}],"extra":1}]`,
		"typo tool":          `[{"tool":["t"],"when":[{"arg":"/p","in":"x"}]}]`,
		"no tools":           `[{"when":[{"arg":"/p","in":"x"}]}]`,
		"empty tools":        `[{"tools":[],"when":[{"arg":"/p","in":"x"}]}]`,
		"tool string":        `[{"tools":"t","when":[{"arg":"/p","in":"x"}]}]`,
		"bad tool pattern":   `[{"tools":["a*b"],"when":[{"arg":"/p","in":"x"}]}]`,
		"empty tool":         `[{"tools":[""],"when":[{"arg":"/p","in":"x"}]}]`,
		"no when":            `[{"tools":["t"]}]`,
		"empty when":         `[{"tools":["t"],"when":[]}]`,
		"when object":        `[{"tools":["t"],"when":{"arg":"/p","in":"x"}}]`,
		"no arg":             `[{"tools":["t"],"when":[{"in":"x"}]}]`,
		"empty arg":          `[{"tools":["t"],"when":[{"arg":"","in":"x"}]}]`,
		"arg no slash":       `[{"tools":["t"],"when":[{"arg":"p","in":"x"}]}]`,
		"arg empty segment":  `[{"tools":["t"],"when":[{"arg":"/a//b","in":"x"}]}]`,
		"arg bad escape":     `[{"tools":["t"],"when":[{"arg":"/a~2","in":"x"}]}]`,
		"arg trailing tilde": `[{"tools":["t"],"when":[{"arg":"/a~","in":"x"}]}]`,
		"arg too deep":       `[{"tools":["t"],"when":[{"arg":"/a/b/c/d/e/f/g/h/i","in":"x"}]}]`,
		"arg 3 wildcards":    `[{"tools":["t"],"when":[{"arg":"/*/*/*","in":"x"}]}]`,
		"no comparison":      `[{"tools":["t"],"when":[{"arg":"/p"}]}]`,
		"two comparisons":    `[{"tools":["t"],"when":[{"arg":"/p","in":"x","glob":"y"}]}]`,
		"unknown op":         `[{"tools":["t"],"when":[{"arg":"/p","equals":"x"}]}]`,
		"op typo case":       `[{"tools":["t"],"when":[{"arg":"/p","notunder":"/x"}]}]`,
		"empty in":           `[{"tools":["t"],"when":[{"arg":"/p","in":[]}]}]`,
		"in object":          `[{"tools":["t"],"when":[{"arg":"/p","in":{"a":1}}]}]`,
		"in null":            `[{"tools":["t"],"when":[{"arg":"/p","in":null}]}]`,
		"in float":           `[{"tools":["t"],"when":[{"arg":"/p","in":1.5}]}]`,
		"in exponent":        `[{"tools":["t"],"when":[{"arg":"/p","in":1e3}]}]`,
		"in leading zero":    `[{"tools":["t"],"when":[{"arg":"/p","in":[01]}]}]`,
		"in huge":            `[{"tools":["t"],"when":[{"arg":"/p","in":1234567890123456}]}]`,
		"in mixed":           `[{"tools":["t"],"when":[{"arg":"/p","in":[1,"x"]}]}]`,
		"notIn mixed bool":   `[{"tools":["t"],"when":[{"arg":"/p","notIn":[true,"x"]}]}]`,
		"glob number":        `[{"tools":["t"],"when":[{"arg":"/p","glob":1}]}]`,
		"glob empty":         `[{"tools":["t"],"when":[{"arg":"/p","glob":""}]}]`,
		"under relative":     `[{"tools":["t"],"when":[{"arg":"/p","under":"files"}]}]`,
		"under dotdot":       `[{"tools":["t"],"when":[{"arg":"/p","notUnder":"/files/../etc"}]}]`,
		"under backslash":    `[{"tools":["t"],"when":[{"arg":"/p","notUnder":"/a\\b"}]}]`,
		"under escape":       `[{"tools":["t"],"when":[{"arg":"/p","notUnder":"/a%2fb"}]}]`,
		"under empty":        `[{"tools":["t"],"when":[{"arg":"/p","notUnder":""}]}]`,
		"exists string":      `[{"tools":["t"],"when":[{"arg":"/p","exists":"yes"}]}]`,
		"ifMissing word":     `[{"tools":["t"],"when":[{"arg":"/p","in":"x","ifMissing":"allow"}]}]`,
		"ifMissing exists":   `[{"tools":["t"],"when":[{"arg":"/p","exists":true,"ifMissing":"pass"}]}]`,
		"dup field":          `[{"tools":["t"],"tools":["u"],"when":[{"arg":"/p","in":"x"}]}]`,
		"dup cond field":     `[{"tools":["t"],"when":[{"arg":"/p","arg":"/q","in":"x"}]}]`,
		"dup op":             `[{"tools":["t"],"when":[{"arg":"/p","in":"x","in":"y"}]}]`,
		"trailing":           ok + `x`,
		"too many rules":     "[" + strings.TrimSuffix(strings.Repeat(ok+",", MaxRules+1), ",") + "]",
		"too many conds":     `[{"tools":["t"],"when":[` + strings.TrimSuffix(strings.Repeat(`{"arg":"/p","in":"x"},`, MaxConds+1), ",") + `]}]`,
		"too many values":    `[{"tools":["t"],"when":[{"arg":"/p","in":[` + strings.TrimSuffix(strings.Repeat(`"x",`, MaxValues+1), ",") + `]}]}]`,
		"long value":         `[{"tools":["t"],"when":[{"arg":"/p","in":"` + strings.Repeat("x", MaxValueBytes+1) + `"}]}]`,
	} {
		if _, err := Parse(json.RawMessage(rules)); err == nil {
			t.Errorf("%s: Parse(%s) = nil error, want one", name, rules)
		}
	}
	if _, err := Parse(json.RawMessage(`[` + ok + `]`)); err != nil {
		t.Errorf("the valid rule = %v", err)
	}
}

// An error never repeats a value of the configuration: it may come from a
// file that holds a secret by mistake.
func TestParseErrorsDoNotQuoteValues(t *testing.T) {
	for _, rules := range []string{
		`[{"tools":["t"],"when":[{"arg":"/p","in":"s3cr3t-value","glob":"x"}],"s3cr3t-field":1}]`,
		`[{"tools":["t"],"when":[{"arg":"/s3cr3t-ptr//x","in":"x"}]}]`,
		`[{"tools":["s3cr3t*x"],"when":[{"arg":"/p","in":"x"}]}]`,
		`[{"tools":["t"],"when":[{"arg":"/p","notUnder":"s3cr3t-rel"}]}]`,
		`[{"tools":["t"],"when":[{"arg":"/p","s3cr3t-op":"x"}]}]`,
	} {
		_, err := Parse(json.RawMessage(rules))
		if err == nil || strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("Parse(%s) = %v, want an error without the value", rules, err)
		}
	}
}

func TestDescribe(t *testing.T) {
	rules := mustParse(t, `[{"tools":["t"],"when":[
		{"arg":"/path","notUnder":["/files","/tmp"]},
		{"arg":"/force","in":true,"ifMissing":"pass"},
		{"arg":"/n","notIn":["a","b"]},
		{"arg":"/x","exists":false},
		{"arg":"/c","glob":"rm *"}]}]`)
	got := rules[0].Describe()
	want := `argument /path is not under ["/files", "/tmp"] and argument /force is one of [true] (not if missing)` +
		` and argument /n is none of ["a", "b"] and argument /x is absent and argument /c matches ["rm *"]`
	if got != want {
		t.Errorf("Describe() =\n%s\nwant\n%s", got, want)
	}
	long := mustParse(t, `[{"tools":["t"],"when":[{"arg":"/p","in":[`+strings.TrimSuffix(strings.Repeat(`"`+strings.Repeat("v", 200)+`",`, 20), ",")+`]}]}]`)
	if d := long[0].Describe(); len(d) > 410 || !strings.HasSuffix(d, "…") {
		t.Errorf("Describe() is %d bytes, want it cut at 400 with an ellipsis", len(d))
	}
}

func TestCleanPath(t *testing.T) {
	for in, want := range map[string]string{
		"/":          "/",
		"/a/b/../c":  "/a/c",
		"/a/./b//c/": "/a/b/c",
		"/../..":     "/",
		"/a/..":      "/",
	} {
		if got, ok := CleanPath(in); !ok || got != want {
			t.Errorf("CleanPath(%q) = %q, %v, want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "a", ".", "..", "~", "~/x", "\\a", "/a\\b", "/a\x00", "/a\tb", "/a\x7f", "/%2e%2e", "/a%2Fb", "http://x/a"} {
		if got, ok := CleanPath(in); ok {
			t.Errorf("CleanPath(%q) = %q, true, want refused", in, got)
		}
	}
}

// FuzzNotUnder checks the one promise that matters: if a rule "notUnder /files"
// lets a call pass, the path is a clean absolute path below /files after
// resolving it by hand, with none of the forms that a tool might read
// differently.
func FuzzNotUnder(f *testing.F) {
	for _, s := range []string{"/files/a", "/files/../etc", "/files/%2e%2e/x", "/files\\..", "//files//x", "/files/a\x00", "files", "/files/./../f", "/FILES/a"} {
		f.Add(s)
	}
	rules := mustParseRules(`[{"tools":["t"],"when":[{"arg":"/p","notUnder":"/files"}]}]`)
	f.Fuzz(func(t *testing.T, p string) {
		args, err := json.Marshal(map[string]any{"p": p})
		if err != nil {
			t.Skip()
		}
		if Match(rules, "t", args) != 0 {
			return
		}
		// Passed: check by hand.
		if !strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\\\x00") {
			t.Fatalf("%q passes", p)
		}
		for i := range len(p) {
			if p[i] < 0x20 || p[i] == 0x7f {
				t.Fatalf("%q passes with a control byte", p)
			}
		}
		c := path.Clean(p)
		if c != "/files" && !strings.HasPrefix(c, "/files/") {
			t.Fatalf("%q passes but resolves to %q", p, c)
		}
		// Resolve ".." by hand, segment by segment.
		var stack []string
		for seg := range strings.SplitSeq(p, "/") {
			switch seg {
			case "", ".":
			case "..":
				if len(stack) > 0 {
					stack = stack[:len(stack)-1]
				}
			default:
				stack = append(stack, seg)
			}
		}
		if len(stack) == 0 || stack[0] != "files" {
			t.Fatalf("%q passes but resolves by hand to /%s", p, strings.Join(stack, "/"))
		}
	})
}

func mustParseRules(s string) []Rule {
	r, err := Parse(json.RawMessage(s))
	if err != nil {
		panic(err)
	}
	return r
}

// FuzzParseAndMatch checks that no rule and no arguments make the package
// panic or take long.
func FuzzParseAndMatch(f *testing.F) {
	f.Add(`[{"tools":["t"],"when":[{"arg":"/a","in":1}]}]`, `{"a":2}`)
	f.Add(`[{"tools":["t"],"when":[{"arg":"/a/*/b","notUnder":["/x","/y"]}]}]`, `{"a":[{"b":"/x/1"},{"b":"/z"}]}`)
	f.Add(`[{"tools":["t*"],"when":[{"arg":"/a","glob":"*a*b*"},{"arg":"/c","exists":false}]}]`, `{"a":"xaxbx"}`)
	f.Fuzz(func(t *testing.T, rules, args string) {
		r, err := Parse(json.RawMessage(rules))
		if err != nil {
			return
		}
		start := time.Now()
		Match(r, "t", []byte(args))
		Match(r, "tt", []byte(args))
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("Match took %v", d)
		}
	})
}

func TestInDecidedPassesOnlyForARealNonMember(t *testing.T) {
	rules := one(t, `{"arg":"/a","in":1}`)
	for args, want := range map[string]bool{
		`{"a":1}`: true, `{"a":2}`: false, `{"a":"1"}`: true, `{"a":1.0}`: true, `{}`: true, `{"a":null}`: true, `{"a":[1]}`: true,
	} {
		if got := locked(rules, args); got != want {
			t.Errorf("in 1, %s: locked = %v, want %v", args, got, want)
		}
	}
}
