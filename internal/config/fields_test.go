package config

import (
	"slices"
	"strings"
	"testing"
)

// serverFieldCases give every field of serverFields a valid value, to show that
// the real name is accepted and a misspelt one is refused whatever it holds.
var serverFieldCases = map[string]string{
	"allowTools":    `["echo"]`,
	"denyTools":     `["echo"]`,
	"unlock":        `true`,
	"rateLimit":     `{"echo": {"calls": 1, "perMinutes": 1}}`,
	"pinTools":      `true`,
	"secretScan":    `true`,
	"redactResults": `[{"tools": ["echo"], "fields": ["key"]}]`,
}

func parseWithField(t *testing.T, field, value string) *Server {
	t.Helper()
	cfg, err := Parse([]byte(`{"mcpServers": {"s": {"command": "x", `+`"`+field+`": `+value+`}}}`), env(nil))
	if err != nil {
		t.Fatalf("Parse(%s): %v", field, err)
	}
	return cfg.Servers["s"]
}

// Fields of a server that protect it (a limit, pinning, a scan) are never
// ignored because of a typo: every spelling of the table that is a misspelling
// of such a field puts the server out of service (fail closed), and the error
// names the right field.
func TestMisspeltSecurityFieldsPutTheServerOutOfService(t *testing.T) {
	// A new field of the table either gets typos and a hint or is named here
	// on purpose.
	withoutCheck := []string{"wake", "omitResultFields"}
	for _, f := range serverFields {
		if len(f.typos) == 0 {
			if f.hint != "" || !slices.Contains(withoutCheck, f.key) {
				t.Errorf("field %q has no misspellings: give it some, or add it to the fields without a check on purpose", f.key)
			}
			continue
		}
		if f.hint == "" || !strings.Contains(f.hint, `"`+f.key+`"`) {
			t.Errorf("field %q: hint %q does not name the field", f.key, f.hint)
		}
		value, ok := serverFieldCases[f.key]
		if !ok {
			t.Fatalf("field %q: no valid value in serverFieldCases", f.key)
		}
		if s := parseWithField(t, f.key, value); s.Error != "" {
			t.Errorf("the field %q itself is refused: %s", f.key, s.Error)
		}
		var variants []string
		for _, typo := range f.typos {
			variants = append(variants, typo, strings.ToUpper(typo), typo[:3]+"_"+typo[3:], typo[:3]+"-"+typo[3:],
				strings.ToUpper(typo[:1])+typo[1:])
		}
		variants = append(variants, strings.ToLower(f.key), strings.ToUpper(f.key), f.key+"_")
		for _, v := range variants {
			if v == f.key {
				continue
			}
			s := parseWithField(t, v, value)
			want := `field "` + v + `" is not supported; ` + f.hint
			if s.Error != want {
				t.Errorf("field %q: error %q, want %q", v, s.Error, want)
			}
		}
	}
	for _, key := range []string{"allowTools", "denyTools", "unlock", "rateLimit", "pinTools", "secretScan", "redactResults"} {
		if !slices.ContainsFunc(serverFields, func(f serverField) bool { return f.key == key && len(f.typos) > 0 }) {
			t.Errorf("%q is a security field and needs a check for misspellings", key)
		}
	}
}

// Other unknown fields are only warned about, and "oauth" is refused.
func TestUnknownServerFields(t *testing.T) {
	s := parseWithField(t, "colour", `"red"`)
	if s.Error != "" {
		t.Errorf("unknown field: error %q, want a warning only", s.Error)
	}
	if s := parseWithField(t, "oauth", `{}`); s.Error != "upstream OAuth is not supported" {
		t.Errorf("oauth: error %q", s.Error)
	}
}
