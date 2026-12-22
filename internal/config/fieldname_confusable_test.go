package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
)

// The examples of the ticket (N-B), each one as a case of its own: a name that
// is only dressed up as a protecting field (modifier letters, accents, a
// digit for a letter, a capital I for an l, a slip in a word that is on the
// list) is refused, not warned about.
func TestTicketSpellingsOfProtectingFieldsAreRefused(t *testing.T) {
	modifier := cp(0x1D58, 0x207F, 0x02E1, 0x1D52, 0x1D9C, 0x1D4F) // "unlock" in modifier letters
	for _, tc := range []struct{ name, spelling, field string }{
		{"modifier letters", modifier, "unlock"},
		{"zero for o", "unl0ck", "unlock"},
		{"capital I for l", "unIock", "unlock"},
		{"accented n", cp('u', 0x144, 'l', 'o', 'c', 'k'), "unlock"},
		{"accented u and n", cp(0xFC, 0x144, 'l', 'o', 'c', 'k'), "unlock"},
		{"tolls for tools", "allowTolls", "allowTools"},
		{"tolls for tools in denyTools", "denyTolls", "denyTools"},
		{"tolls for tools in pinTools", "pinTolls", "pinTools"},
		{"digit for l in rateLimit", "rate1imit", "rateLimit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hint string
			for _, f := range serverFields {
				if f.key == tc.field {
					hint = f.hint
				}
			}
			s := parseWithKey(t, tc.spelling, serverFieldCases[tc.field])
			if want := fmt.Sprintf("field %q is not supported; %s", tc.spelling, hint); s.Error != want {
				t.Errorf("error %q, want %q", s.Error, want)
			}
		})
	}
	for _, name := range []string{"b0ts", "acces" + "ss", "B0TS"} {
		key, err := json.Marshal(name)
		if err != nil {
			t.Fatal(err)
		}
		_, err = Parse([]byte(`{"mcpServers": {"a": {"command": "x"}}, `+string(key)+`: {"alpha": {"servers": ["a"]}}}`), env(nil))
		if !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("top-level %q: err = %v, want ErrInvalidConfig", name, err)
		}
	}
}

// What a letter and a digit that look alike have in common is only used to
// compare: confusable is no part of fieldKey.
func TestConfusable(t *testing.T) {
	for in, want := range map[string]string{"unl0ck": "unlock", "unlock": "unlock", "b0ts": "bots", "rate1imit": "ratelimit"} {
		if got := confusable(fieldKey(in)); got != confusable(want) {
			t.Errorf("confusable(%q) = %q, want %q", in, got, confusable(want))
		}
	}
	if got := fieldKey("unl0ck"); got != "unl0ck" {
		t.Errorf("fieldKey(unl0ck) = %q: the digit must stay a digit", got)
	}
}

// No name that MCPortal reads is a misspelling of a protecting field after
// confusable either, or the rule would refuse a config that works.
func TestConfusableCoincidesWithNoFieldOfMCPortal(t *testing.T) {
	reads := map[string]bool{"mcpservers": true, "events": true, "provision": true}
	for k := range knownFields {
		reads[fieldKey(k)] = true
	}
	for _, f := range serverFields {
		reads[fieldKey(f.key)] = true
		for _, inside := range f.inside {
			reads[inside] = true
		}
	}
	for name := range reads {
		if name == "bots" {
			continue
		}
		if misspeltBots(name) {
			t.Errorf("%q, a field that is read, is a misspelling of bots", name)
		}
		if f, ok := misspelt(name); ok && fieldKey(f.key) != name && !slices.Contains(f.inside, name) {
			t.Errorf("%q, a field that is read, is a misspelling of %q", name, f.key)
		}
	}
}

// The gaps of the test of the spellings: control characters, private use
// characters and parenthesized letters.
func TestInvisibleAndParenthesizedSpellingsAreRefused(t *testing.T) {
	for name, vary := range map[string]func(string) string{
		"control character":     func(s string) string { return s[:2] + cp(0x07) + s[2:] },
		"private use character": func(s string) string { return s[:2] + cp(0xE000) + s[2:] },
		"parenthesized":         func(s string) string { return shift(s, 0x249C, 0x249C) },
	} {
		spelling := vary("unlock")
		s := parseWithKey(t, spelling, serverFieldCases["unlock"])
		if want := fmt.Sprintf("field %q is not supported; the unlock settings are in \"unlock\"", spelling); s.Error != want {
			t.Errorf("%s: error %q, want %q", name, s.Error, want)
		}
	}
}

// A field without typos (wake) is not guarded by the slips of its name: a slip
// of it is an unknown field and is only warned about.
func TestFieldWithoutTyposIsNotGuardedBySlips(t *testing.T) {
	for _, name := range []string{"wkae", "waek", "wak", "wakee"} {
		if s := parseWithKey(t, name, `{}`); s.Error != "" {
			t.Errorf("%q: error %q, want a warning only", name, s.Error)
		}
	}
}
