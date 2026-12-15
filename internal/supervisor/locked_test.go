package supervisor

import (
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/WackEarl/mcportal/internal/config"
)

func TestInfoLockedReadsAnnotations(t *testing.T) {
	yes := true
	tools := []*mcp.Tool{
		{Name: "read", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		{Name: "contradiction", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: &yes}},
		{Name: "twice", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		{Name: "twice"},
		{Name: "both", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		{Name: "both", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		{Name: "write", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false}},
		{Name: "plain"},
	}
	auto := &config.Server{Unlock: &config.Unlock{LockUnlessReadOnly: true}}
	both := &config.Server{Unlock: &config.Unlock{LockUnlessReadOnly: true, Tools: []string{"read*"}}}
	off := &config.Server{Unlock: &config.Unlock{Tools: []string{"w*"}}}
	tests := []struct {
		name string
		info Info
		tool string
		want bool
	}{
		{"no unlock settings", Info{Config: &config.Server{}, Tools: tools}, "write", false},
		{"option on: read-only is open", Info{Config: auto, Tools: tools}, "read", false},
		{"option on: explicitly not read-only is locked", Info{Config: auto, Tools: tools}, "write", true},
		{"option on: no annotations is locked", Info{Config: auto, Tools: tools}, "plain", true},
		{"option on: a tool that is not listed is locked", Info{Config: auto, Tools: tools}, "other", true},
		{"option on: readOnlyHint with destructiveHint is not believed", Info{Config: auto, Tools: tools}, "contradiction", true},
		{"option on: a name listed twice is open only if every entry is read-only", Info{Config: auto, Tools: tools}, "both", false},
		{"option on: a name listed twice with one entry not read-only is locked", Info{Config: auto, Tools: tools}, "twice", true},
		{"option on: no tool list is locked", Info{Config: auto}, "read", true},
		{"option on: a pattern wins over the hint", Info{Config: both, Tools: tools}, "read", true},
		{"option off: the hint changes nothing", Info{Config: off, Tools: tools}, "read", false},
		{"option off: patterns lock", Info{Config: off, Tools: tools}, "write", true},
		{"option off: no annotations is open", Info{Config: off, Tools: tools}, "plain", false},
	}
	for _, tc := range tests {
		if got := tc.info.Locked(tc.tool); got != tc.want {
			t.Errorf("%s: Locked(%q) = %v, want %v", tc.name, tc.tool, got, tc.want)
		}
	}
	if ReadOnlyHint(nil) {
		t.Error("ReadOnlyHint(nil) = true, want false")
	}
}
