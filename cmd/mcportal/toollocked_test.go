package main

import (
	"errors"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
	"github.com/WackEarl/mcportal/internal/supervisor"
)

type fakeInfos map[string]supervisor.Info

func (f fakeInfos) Info(name string) (supervisor.Info, error) {
	info, ok := f[name]
	if !ok {
		return supervisor.Info{}, supervisor.ErrUnknownServer
	}
	return info, nil
}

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
	if _, err := src.Info("nope"); !errors.Is(err, supervisor.ErrUnknownServer) {
		t.Fatalf("fake error = %v", err)
	}
}
