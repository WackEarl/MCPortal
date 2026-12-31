package config

import (
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestOmitResultFields(t *testing.T) {
	parse := func(t *testing.T, value string) *Server {
		t.Helper()
		return parseWithField(t, "omitResultFields", value)
	}
	list := func(n int, item func(int) string) string {
		items := make([]string, n)
		for i := range items {
			items[i] = item(i)
		}
		return "[" + strings.Join(items, ",") + "]"
	}
	rules := func(n int) string {
		return list(n, func(int) string { return `{"tools": ["a"], "fields": ["b"]}` })
	}
	fields := func(n int) string {
		return `[{"tools": ["a"], "fields": ` + list(n, func(i int) string { return `"f` + strconv.Itoa(i) + `"` }) + `}]`
	}

	t.Run("valid", func(t *testing.T) {
		s := parse(t, `[{"tools": ["tasks_update", "read_*"], "fields": ["description"]}, {"tools": ["*"], "fields": ["created_by"]}]`)
		if s.Error != "" {
			t.Fatal(s.Error)
		}
		if got := s.OmitFields("read_one"); !slices.Equal(got, []string{"description", "created_by"}) {
			t.Errorf("OmitFields(read_one) = %q", got)
		}
		if got := s.OmitFields("other"); !slices.Equal(got, []string{"created_by"}) {
			t.Errorf("OmitFields(other) = %q", got)
		}
		if got := s.RedactFields("other"); got != nil {
			t.Errorf("the rules count as redaction too: %q", got)
		}
	})
	t.Run("null", func(t *testing.T) {
		if s := parse(t, `null`); s.Error != "" || s.OmitResultFields != nil {
			t.Errorf("error %q, rules %v", s.Error, s.OmitResultFields)
		}
	})
	t.Run("limits", func(t *testing.T) {
		for value, ok := range map[string]bool{
			rules(1): true, rules(32): true, rules(0): false, rules(33): false,
			fields(1): true, fields(64): true, fields(0): false, fields(65): false,
		} {
			if s := parse(t, value); (s.Error == "") != ok {
				t.Errorf("%.80s: error %q, want accepted = %v", value, s.Error, ok)
			}
		}
	})
	t.Run("wrong forms", func(t *testing.T) {
		for _, value := range []string{
			`true`, `"hush"`, `{}`, `["hush"]`, `[null]`,
			`[{"tools": ["a"]}]`, `[{"fields": ["hush"]}]`,
			`[{"tools": ["a"], "fields": ["hush"], "hush": 1}]`,
			`[{"tools": ["a"], "fields": ["hush"], "fields": ["hush"]}]`,
			`[{"tools": "a", "fields": ["hush"]}]`, `[{"tools": ["a"], "fields": [null]}]`,
			`[{"tools": ["a"], "fields": [" hush"]}]`, `[{"tools": [""], "fields": ["hush"]}]`,
			`[{"tools": ["a*b"], "fields": ["hush"]}]`,
		} {
			s := parse(t, value)
			if !strings.HasPrefix(s.Error, "omitResultFields: ") || strings.Contains(s.Error, "hush") {
				t.Errorf("%s: error %q, want a config error without values", value, s.Error)
			}
		}
	})
	t.Run("bot reference in tools", func(t *testing.T) {
		s := parse(t, `[{"tools": ["${bot.name}"], "fields": ["b"]}]`)
		if !strings.Contains(s.Error, "omitResultFields") {
			t.Errorf("error %q", s.Error)
		}
	})
	t.Run("a change is an update", func(t *testing.T) {
		cfg := func(value string) *Config {
			return &Config{Servers: map[string]*Server{"s": parse(t, value)}}
		}
		other := `[{"tools": ["a"], "fields": ["c"]}]`
		for _, pair := range [][2]string{{`null`, rules(1)}, {rules(1), other}, {rules(1), `null`}} {
			got := Diff(cfg(pair[0]), cfg(pair[1]))
			if len(got) != 1 || got[0].Kind != Update || !slices.Equal(got[0].Fields, []string{"omitResultFields"}) {
				t.Errorf("Diff(%s, %s) = %+v", pair[0], pair[1], got)
			}
		}
	})
	t.Run("download server", func(t *testing.T) {
		cfg, err := Parse([]byte(`{"mcpServers": {"d": {"type": "download", "hosts": ["example.com"], "directories": [`+strconv.Quote(t.TempDir())+`], "omitResultFields": `+rules(1)+`}}}`), env(nil))
		if err != nil {
			t.Fatal(err)
		}
		if s := cfg.Servers["d"]; s.Error != "" || len(s.OmitResultFields) != 1 {
			t.Errorf("error %q, rules %v", s.Error, s.OmitResultFields)
		}
	})
}
