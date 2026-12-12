package unlock

import (
	"fmt"
	"strings"
	"unicode"
)

// EscapeInvisible makes invisible and direction-changing characters of s
// visible as \uXXXX, so that text written by a model cannot hide anything
// from the operator who reads it. Spaces and line breaks stay.
func EscapeInvisible(s string) string {
	var out strings.Builder
	for _, r := range s {
		if r != '\n' && (unicode.Is(unicode.Cf, r) || !unicode.IsPrint(r) && r != ' ') {
			fmt.Fprintf(&out, "\\u%04x", r)
			continue
		}
		out.WriteRune(r)
	}
	return out.String()
}
