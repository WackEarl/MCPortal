package unlock

import (
	"encoding/json"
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
		got, err := ArgHash(json.RawMessage(s))
		if err != nil {
			t.Fatalf("ArgHash(%s) error = %v", s, err)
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
	if _, err := ArgHash(json.RawMessage(`{`)); err == nil {
		t.Error("ArgHash(invalid) error = nil")
	}
	if _, err := ArgHash(json.RawMessage(`{} {}`)); err == nil {
		t.Error("ArgHash(two values) error = nil")
	}
}
