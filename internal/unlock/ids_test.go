package unlock

import (
	"encoding/json"
	"errors"
	"regexp"
	"testing"
)

func TestNewCodeAndID(t *testing.T) {
	pattern := regexp.MustCompile(`^[A-HJ-NP-Z2-9]{6}$`) // approk's action pattern
	seen := map[string]bool{}
	for range 1000 {
		c := newCode()
		if !pattern.MatchString(c) {
			t.Fatalf("newCode() = %q does not match the approk pattern", c)
		}
		seen[c] = true
	}
	if len(seen) < 990 {
		t.Errorf("only %d distinct codes in 1000", len(seen))
	}
	if id := newID(); len(id) != 32 || id == newID() {
		t.Errorf("newID() = %q", id)
	}
}

func TestArgHashCanonical(t *testing.T) {
	h := func(s string) string {
		t.Helper()
		_, got, err := canonicalArgs(json.RawMessage(s))
		if err != nil {
			t.Fatalf("canonicalArgs(%s) error = %v", s, err)
		}
		return got
	}
	if h(`{"b": 1, "a": {"y": [1, 2], "x": "<&>"}}`) != h(`{"a":{"x":"<&>","y":[1,2]},"b":1}`) {
		t.Error("key order or whitespace changes the hash")
	}
	if h(``) != h(`{}`) || h(`null`) != h(`{}`) {
		t.Error("missing arguments do not hash like {}")
	}
	if h(`{"n": 1}`) == h(`{"n": 1.0}`) || h(`{"n": 1}`) == h(`{"n": "1"}`) {
		t.Error("different numbers or types hash alike")
	}
	if h(`{"n": 12345678901234567890}`) == h(`{"n": 12345678901234567891}`) {
		t.Error("large integers lose precision")
	}
	if _, _, err := canonicalArgs(json.RawMessage(`{`)); err == nil {
		t.Error("canonicalArgs(invalid) error = nil")
	}
	for _, raw := range []string{`{} }`, `null ]`, `{}]`, `{"a":1}}`} {
		if _, _, err := canonicalArgs(json.RawMessage(raw)); err == nil {
			t.Errorf("canonicalArgs(%s) error = nil, want trailing data refused", raw)
		}
	}
	if _, _, err := canonicalArgs(json.RawMessage(`{} {}`)); err == nil {
		t.Error("canonicalArgs(two values) error = nil")
	}
}

func TestArgHashRefusesAmbiguousArguments(t *testing.T) {
	for name, raw := range map[string]string{
		"repeated key":                 `{"a":1,"a":2}`,
		"repeated nested key":          `{"x":{"a":1,"a":1}}`,
		"invalid UTF-8":                "{\"a\":\"\xc3\x28\"}",
		"lone surrogate":               `{"a":"\ud83d"}`,
		"lone low surrogate":           `{"a":"\ude00"}`,
		"keys differ in case":          `{"path":"/a","Path":"/b"}`,
		"keys differ in case, nested":  `{"x":{"k":1,"K":2}}`,
		"keys differ in case, list":    `{"a":[{"id":1,"ID":2}]}`,
		"keys differ in case, unicode": `{"ä":1,"Ä":2}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := canonicalArgs(json.RawMessage(raw))
			if !errors.Is(err, ErrAmbiguousArgs) {
				t.Errorf("canonicalArgs() error = %v, want ErrAmbiguousArgs", err)
			}
			if _, err := Canonical(json.RawMessage(raw)); !errors.Is(err, ErrAmbiguousArgs) {
				t.Errorf("Canonical() error = %v, want ErrAmbiguousArgs", err)
			}
		})
	}
}

func TestCanonicalIsStable(t *testing.T) {
	in := json.RawMessage(`{"b":[1,{"y":2,"x":1}],"a":"\ud83d\ude00"}`)
	c1, err := Canonical(in)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := Canonical(c1)
	if err != nil || string(c1) != string(c2) {
		t.Errorf("Canonical(Canonical(x)) = %s, %v; want %s", c2, err, c1)
	}
	if got, err := Canonical(nil); err != nil || string(got) != "{}" {
		t.Errorf("Canonical(nil) = %s, %v; want {}", got, err)
	}
}

func FuzzCanonical(f *testing.F) {
	for _, s := range []string{`{}`, `{"a":1}`, `{"a":"\ud83d\ude00"}`, `{"a":1,"a":2}`, "{\"a\":\"\xff\"}", `[1,{"b":null}]`} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		c1, err := Canonical(in)
		if err != nil {
			return
		}
		// Whatever is accepted must be a fixed point: the bytes that are
		// forwarded hash and parse the same way again.
		c2, err := Canonical(c1)
		if err != nil || string(c1) != string(c2) {
			t.Errorf("Canonical(%q) = %q, then %q, %v", in, c1, c2, err)
		}
	})
}

// Keys that only look alike but are different letters stay accepted.
func TestCanonicalKeepsDistinctKeys(t *testing.T) {
	for _, raw := range []string{`{"a":1,"b":2}`, `{"path":1,"paths":2}`, `{"a":{"k":1},"b":{"K":2}}`, `{"a":[{"k":1},{"K":2}]}`} {
		if _, err := Canonical(json.RawMessage(raw)); err != nil {
			t.Errorf("Canonical(%s) = %v", raw, err)
		}
	}
}
