package toolhint

import (
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func annotated(name string, readOnly bool, destructive *bool) *mcp.Tool {
	return &mcp.Tool{Name: name, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: readOnly, DestructiveHint: destructive}}
}

func TestReadOnly(t *testing.T) {
	yes, no := true, false
	tests := []struct {
		name string
		tool *mcp.Tool
		want bool
	}{
		{"nil tool", nil, false},
		{"no annotations", &mcp.Tool{Name: "t"}, false},
		{"readOnlyHint false", annotated("t", false, nil), false},
		{"readOnlyHint true", annotated("t", true, nil), true},
		{"readOnlyHint true, destructiveHint false", annotated("t", true, &no), true},
		{"contradiction: readOnlyHint true, destructiveHint true", annotated("t", true, &yes), false},
		{"destructiveHint true alone", annotated("t", false, &yes), false},
	}
	for _, tc := range tests {
		if got := ReadOnly(tc.tool); got != tc.want {
			t.Errorf("%s: ReadOnly() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestReadOnlyTool(t *testing.T) {
	yes := true
	tools := []*mcp.Tool{
		annotated("read", true, nil),
		annotated("contradiction", true, &yes),
		annotated("twice", true, nil),
		{Name: "twice"},
		annotated("contradiction-twice", true, nil),
		annotated("contradiction-twice", true, &yes),
		annotated("both", true, nil),
		annotated("both", true, nil),
		annotated("write", false, nil),
		{Name: "plain"},
		nil,
	}
	tests := []struct {
		name string
		tool string
		want bool
	}{
		{"read-only", "read", true},
		{"contradiction", "contradiction", false},
		{"listed twice, one entry without the claim", "twice", false},
		{"listed twice, the later entry contradicts itself", "contradiction-twice", false},
		{"listed twice, both claim it", "both", true},
		{"writing", "write", false},
		{"no annotations", "plain", false},
		{"not listed", "other", false},
	}
	for _, tc := range tests {
		if got := ReadOnlyTool(tools, tc.tool); got != tc.want {
			t.Errorf("%s: ReadOnlyTool(%q) = %v, want %v", tc.name, tc.tool, got, tc.want)
		}
	}
	if ReadOnlyTool(nil, "read") {
		t.Error("ReadOnlyTool(nil list) = true, want false")
	}
}
