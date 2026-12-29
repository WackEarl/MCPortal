package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// cp builds a string from code points: this file holds no invisible character.
func cp(points ...rune) string { return string(points) }

// shift moves every ASCII letter of s into an alphabet whose "a" and "A" are
// lower and upper.
func shift(s string, lower, upper rune) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return lower + (r - 'a')
		case r >= 'A' && r <= 'Z':
			return upper + (r - 'A')
		}
		return r
	}, s)
}

func fullWidth(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= '!' && r <= '~' {
			return r + 0xFEE0
		}
		return r
	}, s)
}

// parseWithKey is parseWithField for a name that needs the quoting of JSON.
func parseWithKey(t *testing.T, name, value string) *Server {
	t.Helper()
	key, err := json.Marshal(name)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := Parse([]byte(`{"mcpServers": {"s": {"command": "x", `+string(key)+`: `+value+`}}}`), env(nil))
	if err != nil {
		t.Fatalf("Parse(%q): %v", name, err)
	}
	return cfg.Servers["s"]
}

func TestFieldKey(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"plain", "unlock", "unlock"},
		{"case and separators", "Deny_Tools", "denytools"},
		{"dash", "deny-tools", "denytools"},
		{"spaces around", " unlock ", "unlock"},
		{"tab and line break", "\tunlock\n", "unlock"},
		{"no-break space", "un" + cp(0xA0) + "lock", "unlock"},
		{"zero-width space", "un" + cp(0x200B) + "lock", "unlock"},
		{"zero-width non-joiner", "un" + cp(0x200C) + "lock", "unlock"},
		{"zero-width joiner", "un" + cp(0x200D) + "lock", "unlock"},
		{"word joiner", "un" + cp(0x2060) + "lock", "unlock"},
		{"byte order mark", cp(0xFEFF) + "unlock", "unlock"},
		{"soft hyphen", "un" + cp(0xAD) + "lock", "unlock"},
		{"left-to-right mark", "unlock" + cp(0x200E), "unlock"},
		{"right-to-left override", cp(0x202E) + "unlock", "unlock"},
		{"isolates", cp(0x2066) + "unlock" + cp(0x2069), "unlock"},
		{"hangul filler", "un" + cp(0x3164) + "lock", "unlock"},
		{"braille blank", "un" + cp(0x2800) + "lock", "unlock"},
		{"combining acute", "unlock" + cp(0x301), "unlock"},
		{"en dash", "deny" + cp(0x2013) + "tools", "denytools"},
		{"non-breaking hyphen", "deny" + cp(0x2011) + "tools", "denytools"},
		{"full-width", fullWidth("unlock"), "unlock"},
		{"full-width capitals and underscore", fullWidth("Deny_Tools"), "denytools"},
		{"mathematical bold", shift("allowTools", 0x1D41A, 0x1D400), "allowtools"},
		{"mathematical monospace", shift("bots", 0x1D68A, 0x1D670), "bots"},
		{"circled", shift("pinTools", 0x24D0, 0x24B6), "pintools"},
		{"Cyrillic o", "unl" + cp(0x43E) + "ck", "unlock"},
		{"Cyrillic c", "unlo" + cp(0x441) + "k", "unlock"},
		{"Cyrillic capital O", "unl" + cp(0x41E) + "ck", "unlock"},
		{"Greek omicron", "unl" + cp(0x3BF) + "ck", "unlock"},
		{"dotless i", "p" + cp(0x131) + "nTools", "pintools"},
		{"Kelvin sign", "unloc" + cp(0x212A), "unlock"},
		{"modifier letters", cp(0x1D58, 0x207F, 0x02E1, 0x1D52, 0x1D9C, 0x1D4F), "unlock"},
		{"subscript letters", cp(0x2099, 0x2092), "no"},
		{"accented u and n", cp(0xFC, 0x144, 0x13E, 0xF6, 0x107, 0x137), "unlock"},
		{"stroked letters", cp(0xF8, 0x111, 0x142, 0x127, 0x167), "odlht"},
		{"digit stays a digit", "unl0ck", "unl0ck"},
		// What is no lookalike and no invisible character stays as it is.
		{"camel case", "idleMinutes", "idleminutes"},
		{"other script", cp(0x8BF4, 0x660E), cp(0x8BF4, 0x660E)},
		{"accented letter", cp(0xE9) + "cole", "ecole"},
	} {
		if got := fieldKey(tc.in); got != tc.want {
			t.Errorf("%s: fieldKey(%+q) = %+q, want %+q", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestSlips(t *testing.T) {
	got := slips("abc")
	slices.Sort(got)
	want := []string{"aabc", "ab", "abbc", "abcc", "ac", "acb", "bac", "bc"}
	if !slices.Equal(got, want) {
		t.Errorf("slips(abc) = %v, want %v", got, want)
	}
	// A word is no slip of itself, and a double letter swapped gives the word.
	if got := slips("aa"); slices.Contains(got, "aa") {
		t.Errorf("slips(aa) = %v lists the word itself", got)
	}
}

// The slips of the name of a protecting field are refused whatever they hold,
// and a few that were missed by hand are written out here: the list in the
// table must not be what decides this.
func TestSlipsOfProtectingFieldsAreRefused(t *testing.T) {
	promised := map[string][]string{
		"unlock":        {"unlokc", "unlok", "unlcok", "unlockk", "nulock", "unloc"},
		"allowTools":    {"alowtools", "allowtols", "allwotools", "allowtoolss"},
		"denyTools":     {"denytols", "dennytools", "dneytools", "denytoolss"},
		"rateLimit":     {"ratelimt", "ratelmiit", "raetlimit"},
		"pinTools":      {"pintols", "pitnools", "pinntools"},
		"secretScan":    {"secretscn", "secertscan", "secretscann"},
		"redactResults": {"redactreslts", "redcatresults", "reddactresults"},
	}
	for _, f := range serverFields {
		if len(f.typos) == 0 {
			continue
		}
		value := serverFieldCases[f.key]
		want := promised[f.key]
		if len(want) == 0 {
			t.Fatalf("field %q has no promised slips here", f.key)
		}
		for _, slip := range slices.Concat(slips(fieldKey(f.key)), want) {
			s := parseWithField(t, slip, value)
			if wantErr := fmt.Sprintf("field %q is not supported; %s", slip, f.hint); s.Error != wantErr {
				t.Errorf("field %q: error %q, want %q", slip, s.Error, wantErr)
			}
		}
		for _, slip := range want {
			if !slices.Contains(slips(fieldKey(f.key)), slip) {
				t.Errorf("%q is not a slip of %q", slip, f.key)
			}
		}
	}
	for _, slip := range append(slips("bots"), "bost", "obts", "bts", "botss") {
		_, err := Parse([]byte(`{"mcpServers": {"a": {"command": "x"}}, "`+slip+`": {"alpha": {"servers": ["a"]}}}`), env(nil))
		if !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("top-level %q: err = %v, want ErrInvalidConfig", slip, err)
		}
	}
}

// The slips come from the names of the protecting fields only. None of them is
// a field that MCPortal reads, so no config that works is refused for it (this
// is what keeps the rule from being a guess).
func TestSlipsAreNoFieldOfMCPortal(t *testing.T) {
	reads := map[string]bool{"mcpservers": true, "bots": true, "events": true, "provision": true}
	for k := range knownFields {
		reads[fieldKey(k)] = true
	}
	for _, f := range serverFields {
		for _, inside := range f.inside {
			reads[inside] = true
		}
	}
	words := []string{"bots"}
	for _, f := range serverFields {
		if len(f.typos) > 0 {
			words = append(words, fieldKey(f.key))
		}
	}
	for _, word := range words {
		for _, slip := range slips(word) {
			if reads[slip] {
				t.Errorf("%q (a slip of %q) is a field that is read", slip, word)
			}
		}
	}
}

// A name that is hidden by something that is not seen, or that is spelt with
// letters of another alphabet, is the same name: for the server fields and for
// "bots".
func TestHiddenAndLookalikeSpellingsAreRefused(t *testing.T) {
	cyrillic := strings.NewReplacer("o", cp(0x43E), "c", cp(0x441), "a", cp(0x430), "e", cp(0x435), "p", cp(0x440))
	variants := map[string]func(string) string{
		"trailing space":          func(s string) string { return s + " " },
		"leading tab":             func(s string) string { return "\t" + s },
		"trailing line break":     func(s string) string { return s + "\n" },
		"no-break space inside":   func(s string) string { return s[:2] + cp(0xA0) + s[2:] },
		"zero-width space inside": func(s string) string { return s[:2] + cp(0x200B) + s[2:] },
		"zero-width space at end": func(s string) string { return s + cp(0x200B) },
		"right-to-left override":  func(s string) string { return cp(0x202E) + s },
		"byte order mark":         func(s string) string { return cp(0xFEFF) + s },
		"soft hyphen":             func(s string) string { return s[:3] + cp(0xAD) + s[3:] },
		"combining mark":          func(s string) string { return s + cp(0x301) },
		"full-width":              fullWidth,
		"mathematical bold":       func(s string) string { return shift(s, 0x1D41A, 0x1D400) },
		"circled":                 func(s string) string { return shift(s, 0x24D0, 0x24B6) },
		"Cyrillic lookalikes":     cyrillic.Replace,
	}
	for _, f := range serverFields {
		if len(f.typos) == 0 {
			continue
		}
		for name, vary := range variants {
			spelling := vary(f.key)
			if spelling == f.key {
				t.Fatalf("%s does not change %q", name, f.key)
			}
			s := parseWithKey(t, spelling, serverFieldCases[f.key])
			if want := fmt.Sprintf("field %q is not supported; %s", spelling, f.hint); s.Error != want {
				t.Errorf("%s, %q: error %q, want %q", name, f.key, s.Error, want)
			}
		}
	}
	for name, vary := range variants {
		key, err := json.Marshal(vary("bots"))
		if err != nil {
			t.Fatal(err)
		}
		_, err = Parse([]byte(`{"mcpServers": {"a": {"command": "x"}}, `+string(key)+`: {"alpha": {"servers": ["a"]}}}`), env(nil))
		if !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("bots, %s: err = %v, want ErrInvalidConfig", name, err)
		}
	}
}

// A settings of unlock that is given on the server is refused with the place
// where it belongs: the server would run without the lock.
func TestSettingsOfUnlockOnTheServerSayWhereTheyBelong(t *testing.T) {
	for _, name := range []string{"maxMinutes", "max_minutes", "MaxMinutes", "lockUnlessReadOnly", "lock_unless_read_only", "readOnly", "readonly", "rules", " maxMinutes"} {
		s := parseWithKey(t, name, `true`)
		if want := fmt.Sprintf(`field %q is not supported on the server; it belongs inside "unlock"`, name); s.Error != want {
			t.Errorf("%q: error %q, want %q", name, s.Error, want)
		}
	}
	// Inside unlock they are as before.
	if s := parseWithField(t, "unlock", `{"maxMinutes": 60, "lockUnlessReadOnly": true}`); s.Error != "" {
		t.Errorf("unlock with its settings: %s", s.Error)
	}
}

// What is no misspelling on the list is still only a warning: the rule is a
// list, not a guess at what is close.
func TestNamesThatAreNoMisspellingAreOnlyWarned(t *testing.T) {
	for _, name := range []string{"colour", "denyToolz", "allowToolsList", "unlockable", "hub", "keepAlive", "subscriptions", cp(0x8BF4, 0x660E)} {
		if s := parseWithKey(t, name, `"x"`); s.Error != "" {
			t.Errorf("%q: error %q, want a warning only", name, s.Error)
		}
	}
}
