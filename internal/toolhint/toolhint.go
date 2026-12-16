// Package toolhint is the one place that decides whether a tool counts as
// read-only. The decision is a security rule (it opens locked tools and allows
// a call to be sent a second time), so it must not exist in several copies
// that can drift apart.
package toolhint

import "github.com/modelcontextprotocol/go-sdk/mcp"

// ReadOnly reports whether the server describes t as read-only. It is the
// server's own claim, not a fact: a tool without annotations is not read-only,
// and neither is one that also says destructiveHint: true (the two hints
// contradict each other, so the claim is not believed). When in doubt the tool
// counts as not read-only: that keeps it locked and never sends it twice.
func ReadOnly(t *mcp.Tool) bool {
	if t == nil || t.Annotations == nil || !t.Annotations.ReadOnlyHint {
		return false
	}
	d := t.Annotations.DestructiveHint
	return d == nil || !*d
}

// ReadOnlyTool reports whether the tool list describes the tool called name as
// read-only. A name that is not in the list is not read-only. If the list has
// the name more than once (a misbehaving server), every entry must claim it.
func ReadOnlyTool(tools []*mcp.Tool, name string) bool {
	found := false
	for _, t := range tools {
		if t == nil || t.Name != name {
			continue
		}
		if !ReadOnly(t) {
			return false
		}
		found = true
	}
	return found
}
