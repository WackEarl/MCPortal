package config

import (
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/WackEarl/mcportal/internal/packages"
)

func parseOne(t *testing.T, server string) (*Server, []string) {
	t.Helper()
	cfg, err := Parse([]byte(`{"mcpServers": {"s": `+server+`}}`), env(nil))
	if err != nil {
		t.Fatalf("Parse(%s) error = %v", server, err)
	}
	return cfg.Servers["s"], cfg.Warnings
}

func TestParsePackage(t *testing.T) {
	tests := []struct {
		in   string
		want packages.Ref
	}{
		{
			in:   `{"package": "npm:@scope/tool@1.2.3"}`,
			want: packages.Ref{Spec: packages.Spec{Ecosystem: packages.NPM, Name: "@scope/tool", Version: "1.2.3"}},
		},
		{
			in:   `{"type": "stdio", "package": "npm:tool@1.0.0", "bin": "tool-cli", "args": ["--x"], "env": {"A": "b"}}`,
			want: packages.Ref{Spec: packages.Spec{Ecosystem: packages.NPM, Name: "tool", Version: "1.0.0"}, Bin: "tool-cli"},
		},
		{
			in:   `{"package": "pypi:mcp-server-fetch==2025.4.7", "python": "3.13"}`,
			want: packages.Ref{Spec: packages.Spec{Ecosystem: packages.PyPI, Name: "mcp-server-fetch", Version: "2025.4.7"}, Python: "3.13"},
		},
	}
	for _, tt := range tests {
		s, warnings := parseOne(t, tt.in)
		if s.Error != "" {
			t.Errorf("Parse(%s) server error = %q, want none", tt.in, s.Error)
			continue
		}
		if s.Kind != KindStdio || s.Command != "" {
			t.Errorf("Parse(%s) kind %q, command %q; want a stdio server without command", tt.in, s.Kind, s.Command)
		}
		if diff := cmp.Diff(&tt.want, s.Package); diff != "" {
			t.Errorf("Parse(%s) package mismatch (-want +got):\n%s", tt.in, diff)
		}
		if len(warnings) != 0 {
			t.Errorf("Parse(%s) warnings = %v, want none: a fixed package is pinned", tt.in, warnings)
		}
	}
}

func TestParsePackageErrors(t *testing.T) {
	tests := map[string]string{
		`{"package": "npm:tool"}`:                                          "exact version",
		`{"package": "npm:tool@latest"}`:                                   "exact version",
		`{"package": "npm:tool@^1.0.0"}`:                                   "exact version",
		`{"package": "pypi:tool>=1.0"}`:                                    "exact version",
		`{"package": "tool@1.0.0"}`:                                        "npm:<name>",
		`{"package": ""}`:                                                  "neither command nor url",
		`{"package": "npm:tool@1.0.0", "command": "node"}`:                 "both command and package",
		`{"package": "npm:tool@1.0.0", "url": "http://x"}`:                 "only for stdio",
		`{"package": "npm:tool@1.0.0", "type": "http", "url": "http://x"}`: "only for stdio",
		`{"package": "npm:tool@1.0.0", "type": "docker"}`:                  "docker",
		`{"command": "node", "bin": "x"}`:                                  `"bin" needs "package"`,
		`{"command": "node", "python": "3.12"}`:                            `"python" needs "package"`,
		`{"package": "npm:tool@1.0.0", "bin": "../x"}`:                     "without a path",
		`{"package": "npm:tool@1.0.0", "bin": "a/b"}`:                      "without a path",
		`{"package": "npm:tool@1.0.0", "python": "3.12"}`:                  "only for pypi",
		`{"package": "pypi:tool==1.0", "python": "latest"}`:                "version like",
		`{"package": "pypi:tool==1.0", "python": "3.12; rm -rf /"}`:        "version like",
		`{"package": 5}`:                                                   "must be a string",
	}
	for in, want := range tests {
		s, _ := parseOne(t, in)
		if !strings.Contains(s.Error, want) {
			t.Errorf("Parse(%s) server error = %q, want it to contain %q", in, s.Error, want)
		}
	}
}

// ${VAR} works in args and env of a package server like in any other.
func TestPackageServerSubstitutesArgsAndEnv(t *testing.T) {
	cfg, err := Parse([]byte(`{"mcpServers": {"s": {"package": "npm:tool@1.0.0", "args": ["--key=${KEY}"], "env": {"T": "${KEY}"}}}}`), env(map[string]string{"KEY": "v"}))
	if err != nil {
		t.Fatal(err)
	}
	s := cfg.Servers["s"]
	if s.Error != "" || s.Args[0] != "--key=v" || s.Env["T"] != "v" {
		t.Errorf("server = %+v, want substituted args and env", s)
	}
}

func TestPackageChangesRestart(t *testing.T) {
	parse := func(server string) *Config {
		cfg, err := Parse([]byte(`{"mcpServers": {"s": `+server+`}}`), env(nil))
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	base := parse(`{"package": "npm:tool@1.0.0"}`)
	for _, changed := range []string{
		`{"package": "npm:tool@1.0.1"}`,
		`{"package": "npm:tool@1.0.0", "bin": "other"}`,
		`{"package": "pypi:tool==1.0.0"}`,
		`{"package": "pypi:tool==1.0.0", "python": "3.13"}`,
	} {
		next := parse(changed)
		if base.Servers["s"].StartHash() == next.Servers["s"].StartHash() {
			t.Errorf("start hash does not change for %s", changed)
		}
		got := Diff(base, next)
		if len(got) != 1 || got[0].Kind != Restart {
			t.Errorf("Diff for %s = %+v, want one restart", changed, got)
		}
	}
	if got := Diff(base, parse(`{"package": "npm:tool@1.0.0"}`)); len(got) != 0 {
		t.Errorf("Diff of equal configs = %+v, want none", got)
	}
}

// Servers without a package keep the start hash they had before the field
// existed: tool snapshots are stored under it.
func TestStartHashOfACommandServerIsUnchanged(t *testing.T) {
	s, _ := parseOne(t, `{"command": "echo", "args": ["a"]}`)
	if got, want := s.StartHash(), "af756a94d4290208e165208825b5ea3f46b7e18d5f76606e5d5f28035a19d3ce"; got != want {
		t.Errorf("StartHash() = %s, want %s", got, want)
	}
}
