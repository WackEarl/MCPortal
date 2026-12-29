// Package toolfilter implements allowTools/denyTools patterns: an exact tool
// name or a prefix followed by "*".
package toolfilter

import (
	"strings"
	"unicode"
)

// MaxPatternBytes is the longest tool pattern of the configuration.
const MaxPatternBytes = 256

// Filter decides which tools of a server are visible. The zero value and a
// nil *Filter allow everything.
type Filter struct {
	allow []string
	deny  []string
	// and is a second filter that must allow the tool too (see And).
	and *Filter
}

// New returns a filter. An empty allow list allows all tools; deny wins
// over allow.
func New(allow, deny []string) *Filter {
	return &Filter{allow: allow, deny: deny}
}

// And returns a filter that lets a tool through only if both f and g do. Either
// may be nil (allow everything); f and g are not changed.
func (f *Filter) And(g *Filter) *Filter {
	switch {
	case g == nil:
		return f
	case f == nil:
		return g
	}
	c := *f
	c.and = c.and.And(g)
	return &c
}

// Patterns returns the allow and deny patterns of f itself (not those of a
// filter that was ANDed to it); nil for a nil filter.
func (f *Filter) Patterns() (allow, deny []string) {
	if f == nil {
		return nil, nil
	}
	return f.allow, f.deny
}

// Allowed reports whether tool is visible.
func (f *Filter) Allowed(tool string) bool {
	if f == nil {
		return true
	}
	if len(f.allow) > 0 && !MatchAny(f.allow, tool) {
		return false
	}
	if MatchAny(f.deny, tool) {
		return false
	}
	return f.and.Allowed(tool)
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

// ValidPattern reports whether p can be meant as a tool pattern: an exact name
// or a prefix followed by "*" (just "*" is every tool), at most MaxPatternBytes
// long. A "*" elsewhere would be compared as text, and a space or a character
// that is not seen is a slip: such a pattern matches no tool and does nothing.
func ValidPattern(p string) bool {
	if p == "" || len(p) > MaxPatternBytes || strings.Contains(strings.TrimSuffix(p, "*"), "*") {
		return false
	}
	return !strings.ContainsFunc(p, blank)
}

// blank reports whether r is white space or is not seen in a name.
func blank(r rune) bool {
	switch r {
	case ' ', 0x2800, 0x16FE4, 0x1D159: // the last three are blanks that count as printable
		return true
	}
	return !unicode.IsPrint(r) || unicode.In(r, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point)
}

// Match reports whether tool matches pattern ("name" or "prefix*").
func Match(pattern, tool string) bool {
	if prefix, ok := strings.CutSuffix(pattern, "*"); ok {
		return strings.HasPrefix(tool, prefix)
	}
	return pattern == tool
}
