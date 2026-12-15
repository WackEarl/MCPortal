package config

import (
	"bytes"
	"os"
	"path"
	"strings"
	"testing"

	"github.com/WackEarl/mcportal/examples"
)

// examples/mcp.json is what MCPortal writes as the default config. It is
// checked with the project's own loader, so that a change of the format
// breaks this test and not the first start of a new installation.

func TestDefaultConfigIsTheRepoFile(t *testing.T) {
	onDisk, err := os.ReadFile("../../examples/mcp.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(examples.DefaultMCPJSON, onDisk) {
		t.Error("the embedded default config differs from examples/mcp.json")
	}
}

func TestDefaultConfigIsUsableAsIs(t *testing.T) {
	cfg, err := Parse(examples.DefaultMCPJSON, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Warnings) != 0 {
		t.Errorf("warnings = %v, want none (unpinned packages, unknown fields)", cfg.Warnings)
	}
	for _, name := range []string{"everything", "time", "memory", "fetch"} {
		s := cfg.Servers[name]
		if s == nil {
			t.Errorf("server %q is missing", name)
			continue
		}
		if s.Error != "" {
			t.Errorf("server %q: %s", name, s.Error)
		}
		if s.Kind != KindStdio || s.Description == "" {
			t.Errorf("server %q: kind %v, description %q; want a stdio server with a description", name, s.Kind, s.Description)
		}
	}
	if len(cfg.Servers) != 4 {
		t.Errorf("%d servers, want the 4 that the documentation names", len(cfg.Servers))
	}
	// The unlock examples: one server locked as a whole, one in part.
	for _, tc := range []struct {
		server, tool string
		locked       bool
	}{
		{"everything", "echo", false},
		{"time", "get_current_time", false},
		{"memory", "read_graph", false},
		{"memory", "create_entities", false},
		{"memory", "delete_entities", true},
		{"memory", "delete_relations", true},
		{"fetch", "fetch", true},
	} {
		if got := cfg.Servers[tc.server].Locked(tc.tool, false); got != tc.locked {
			t.Errorf("%s/%s locked = %v, want %v", tc.server, tc.tool, got, tc.locked)
		}
	}
	if !cfg.HasUnlock() {
		t.Error("the default config has no unlock to show")
	}
}

// TestDefaultConfigHasNoSecretsAndPinsVersions: the file is copied into
// every new installation and shown in the documentation.
func TestDefaultConfigHasNoSecretsAndPinsVersions(t *testing.T) {
	text := string(examples.DefaultMCPJSON)
	for _, bad := range []string{"${", "Authorization", "Bearer", "token", "secret", "password", "@latest"} {
		if strings.Contains(strings.ToLower(text), strings.ToLower(bad)) {
			t.Errorf("examples/mcp.json contains %q", bad)
		}
	}
	cfg, err := Parse(examples.DefaultMCPJSON, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	for name, s := range cfg.Servers {
		if len(s.Headers) != 0 || s.URL != "" {
			t.Errorf("server %q: the default config starts only local stdio servers without credentials", name)
		}
		for k := range s.Env {
			if k != "MEMORY_FILE_PATH" {
				t.Errorf("server %q: env %q is not expected in the default config", name, k)
			}
		}
	}
}

// The image is built with COPY . ., so examples/ must reach the build.
func TestDockerBuildContextKeepsExamples(t *testing.T) {
	ignore, err := os.ReadFile("../../.dockerignore")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.FieldsSeq(string(ignore)) {
		if strings.HasPrefix(line, "#") || strings.HasPrefix(line, "!") {
			continue
		}
		// Docker matches a pattern against the whole path from the context
		// root, so "*.json" only reaches files at the top.
		pattern := strings.TrimSuffix(strings.TrimPrefix(line, "/"), "/")
		for _, name := range []string{"examples", "examples/mcp.json"} {
			if ok, err := path.Match(pattern, name); err != nil || ok || strings.Contains(pattern, "examples") {
				t.Errorf(".dockerignore line %q keeps %s out of the build (or cannot be read: %v)", line, name, err)
			}
		}
	}
	docker, err := os.ReadFile("../../Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(docker), "\nCOPY . .\n") {
		t.Error("the Dockerfile no longer copies the whole source: check that examples/mcp.json still reaches the build")
	}
}
