package unlock

import (
	"fmt"
	"slices"
	"strings"
)

// ToolSeparator stands between the names of a list of tools where it is one
// text, such as the parameter "tools" of the unlock action. The space lets a
// long list wrap.
const ToolSeparator = ", "

// MaxToolName is the longest tool name a request can hold, in bytes: what
// approk's unlock action accepts.
const MaxToolName = 128

// CheckToolList checks the form of the list of tools of a request: between one
// and limit names, each the exact name of one tool and none twice. The error is
// ErrNotAllowed; it repeats no name that is too long.
func CheckToolList(tools []string, limit int) error {
	if len(tools) == 0 || len(tools) > limit {
		return fmt.Errorf("%w: \"tools\" must name between 1 and %d tools of this server, not %d", ErrNotAllowed, limit, len(tools))
	}
	for i, tool := range tools {
		switch {
		case tool == "" || len(tool) > MaxToolName:
			return fmt.Errorf("%w: every entry of \"tools\" must be a tool name of 1 to %d characters", ErrNotAllowed, MaxToolName)
		case strings.Contains(tool, "*"):
			return fmt.Errorf("%w: \"tools\" must hold the names of single tools, not the pattern %q", ErrNotAllowed, tool)
		case slices.Contains(tools[:i], tool):
			return fmt.Errorf("%w: \"tools\" names %q twice", ErrNotAllowed, tool)
		}
	}
	return nil
}

// sameTools reports whether a and b, neither with a name twice, name the same
// tools in any order.
func sameTools(a, b []string) bool {
	return len(a) == len(b) && !slices.ContainsFunc(a, func(tool string) bool { return !slices.Contains(b, tool) })
}
