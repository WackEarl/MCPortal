// Package toolfilter implements allowTools/denyTools patterns: an exact tool
// name or a prefix followed by "*".
package toolfilter

import "strings"

// Filter decides which tools of a server are visible. The zero value and a
// nil *Filter allow everything.
type Filter struct {
	allow []string
	deny  []string
}

// New returns a filter. An empty allow list allows all tools; deny wins
// over allow.
func New(allow, deny []string) *Filter {
	return &Filter{allow: allow, deny: deny}
}

// Allowed reports whether tool is visible.
func (f *Filter) Allowed(tool string) bool {
	if f == nil {
		return true
	}
	if len(f.allow) > 0 && !MatchAny(f.allow, tool) {
		return false
	}
	return !MatchAny(f.deny, tool)
}

// MatchAny reports whether tool matches one of the patterns.
func MatchAny(patterns []string, tool string) bool {
	for _, p := range patterns {
		if Match(p, tool) {
			return true
		}
	}
	return false
}

// Match reports whether tool matches pattern ("name" or "prefix*").
func Match(pattern, tool string) bool {
	if prefix, ok := strings.CutSuffix(pattern, "*"); ok {
		return strings.HasPrefix(tool, prefix)
	}
	return pattern == tool
}
