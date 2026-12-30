package config

import (
	"testing"

	"github.com/WackEarl/mcportal/internal/packages"
)

// A server with an error still says which package it names, so that "packages
// prune" keeps it.
func TestPackageOfAServerWithAnError(t *testing.T) {
	const pkg = `"package":"npm:a@1.0.0",`
	want := packages.Ref{Ecosystem: packages.NPM, Name: "a", Version: "1.0.0"}
	for _, tt := range []struct {
		name, server, err string
		named             bool
	}{
		{"missing variable", pkg + `"env":{"X":"${NOPE}"}`, "env.X: environment variable NOPE is not set and has no default", true},
		{"wake on stdio", pkg + `"wake":{"containers":["c"]}`, "wake is only supported for http servers", true},
		{"idleMinutes", pkg + `"idleMinutes":0`, `field "idleMinutes" must be an integer from 1 to 10080`, true},
		{"unlock", pkg + `"unlock":5`, `unlock: must be true or an object with only "tools", "maxMinutes", "maxTools", "lockUnlessReadOnly" (true or false) and "rules"`, true},
		{"oauth", pkg + `"oauth":{}`, "upstream OAuth is not supported", true},
		{"env type", pkg + `"env":{"X":1}`, `field "env" must be an object of strings`, true},
		{"bot reference", pkg + `"args":["${bot.name}"]`, "args: a ${bot.…} reference is not allowed in this field (only in url and in the values of headers)", true},
		{"type", pkg + `"type":"sse"`, `type "sse" is not supported`, true},
		{"invalid package", `"package":"npm:a"`, "package: invalid package: npm package needs an exact version: npm:<name>@<version>", false},
		{"package type", `"package":1`, `field "package" must be a string`, false},
	} {
		cfg, err := Parse([]byte(`{"mcpServers":{"s":{`+tt.server+`}}}`), func(string) (string, bool) { return "", false })
		if err != nil {
			t.Fatal(err)
		}
		s := cfg.Servers["s"]
		if s.Error != tt.err {
			t.Errorf("%s: error = %q, want %q", tt.name, s.Error, tt.err)
		}
		if named := s.Package != nil && *s.Package == want; named != tt.named || (!tt.named && s.Package != nil) {
			t.Errorf("%s: package = %v, want named %t", tt.name, s.Package, tt.named)
		}
	}
}
