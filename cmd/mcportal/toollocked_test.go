package main

import (
	"errors"
	"os"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/supervisor"
)

type fakeInfos map[string]supervisor.Info

func (f fakeInfos) Lookup(name string) (supervisor.Info, error) {
	info, ok := f[name]
	if !ok {
		return supervisor.Info{}, supervisor.ErrUnknownServer
	}
	return info, nil
}

func (f fakeInfos) OwnConfig(name string) (*config.Server, error) {
	info, err := f.Lookup(name)
	return info.Config, err
}

func (f fakeInfos) OwnInfo(name string) (supervisor.Info, error) { return f.Lookup(name) }

// toolLockedOf is what request_unlock and the unlock in advance ask, so it has
// to give the answer of the gate: with lockUnlessReadOnly it reads the
// annotations of the tool list.
func TestToolLockedOfFollowsTheGate(t *testing.T) {
	tools := []*mcp.Tool{
		{Name: "read", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		{Name: "write"},
	}
	yes := true
	badTools := []*mcp.Tool{{Name: "odd", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: &yes}}}
	pattern := &config.Server{Unlock: &config.Unlock{Tools: []string{"send_*"}}}
	auto := &config.Server{Unlock: &config.Unlock{LockUnlessReadOnly: true}}
	src := fakeInfos{
		"pattern":  {Name: "pattern", Config: pattern, Tools: tools, ToolsKnown: true},
		"auto":     {Name: "auto", Config: auto, Tools: tools, ToolsKnown: true},
		"unknown":  {Name: "unknown", Config: auto},
		"odd":      {Name: "odd", Config: auto, Tools: badTools, ToolsKnown: true},
		"open":     {Name: "open", Config: &config.Server{}, Tools: tools, ToolsKnown: true},
		"broken":   {Name: "broken", Config: &config.Server{Error: "x", Unlock: auto.Unlock}},
		"patternR": {Name: "patternR", Config: &config.Server{Unlock: &config.Unlock{LockUnlessReadOnly: true, Tools: []string{"read"}}}, Tools: tools, ToolsKnown: true},
	}
	locked := toolLockedOf(src)
	tests := []struct {
		server, tool string
		want         bool
	}{
		{"pattern", "send_mail", true},
		{"pattern", "write", false},
		{"auto", "write", true},
		{"auto", "read", false},     // read-only: not locked, nothing to unlock
		{"auto", "missing", true},   // not in the list: locked
		{"unknown", "read", true},   // list not known: locked
		{"odd", "odd", true},        // readOnlyHint with destructiveHint is not believed
		{"open", "write", false},    // no unlock settings
		{"broken", "write", false},  // out of service: never locked here (it is not served)
		{"nope", "write", false},    // unknown server
		{"patternR", "read", true},  // a pattern wins over the hint
		{"patternR", "write", true}, // the option locks the rest
	}
	for _, tc := range tests {
		if got := locked(tc.server, tc.tool); got != tc.want {
			t.Errorf("toolLockedOf(%s, %s) = %v, want %v", tc.server, tc.tool, got, tc.want)
		}
	}
	if _, err := src.Lookup("nope"); !errors.Is(err, supervisor.ErrUnknownServer) {
		t.Fatalf("fake error = %v", err)
	}
}

// A tool that an unlock rule locks for some arguments can be unlocked (a time
// window, an unlock in advance): toolLockedOf says yes for it, and no for the
// others.
func TestToolLockedOfCountsRules(t *testing.T) {
	cfg, err := config.Parse([]byte(`{"mcpServers": {"files": {"command": "x", "unlock": {"rules": [
		{"tools": ["write_file"], "when": [{"arg": "/path", "notUnder": "/files"}]}]}}}}`), os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	s := cfg.Servers["files"]
	if s.Error != "" {
		t.Fatal(s.Error)
	}
	src := fakeInfos{"files": {Name: "files", Config: s, Tools: []*mcp.Tool{{Name: "write_file"}, {Name: "read_file"}}, ToolsKnown: true}}
	locked := toolLockedOf(src)
	if !locked("files", "write_file") || locked("files", "read_file") {
		t.Errorf("toolLockedOf: write_file %v, read_file %v, want true and false", locked("files", "write_file"), locked("files", "read_file"))
	}
}
