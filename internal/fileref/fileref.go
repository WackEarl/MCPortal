// Package fileref reads and writes the references that stand for an uploaded
// file in the arguments of a call: "mcportal-file:sha256:<64 hex>:<bytes>". A
// reference names the content, so whoever approves a call approves exactly that
// content.
package fileref

import (
	"strconv"
	"strings"
)

// Prefix is how every reference starts. A string that starts with it and is not
// a valid reference is a mistake, not a text.
const Prefix = "mcportal-file:"

const (
	algo   = "sha256:"
	hexLen = 64
)

// Ref names a file by its content.
type Ref struct {
	SHA256 string // 64 lower-case hex digits
	Size   int64
}

func (r Ref) String() string { return Prefix + algo + r.SHA256 + ":" + strconv.FormatInt(r.Size, 10) }

// Is reports whether s claims to be a reference.
func Is(s string) bool { return strings.HasPrefix(s, Prefix) }

// Parse reads a reference. There is one way to write it: lower-case digits and
// a plain number.
func Parse(s string) (Ref, bool) {
	rest, ok := strings.CutPrefix(s, Prefix+algo)
	if !ok || len(rest) < hexLen+2 || rest[hexLen] != ':' {
		return Ref{}, false
	}
	sum, num := rest[:hexLen], rest[hexLen+1:]
	for i := range len(sum) {
		if c := sum[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return Ref{}, false
		}
	}
	n, err := strconv.ParseInt(num, 10, 64)
	if err != nil || n < 0 || strconv.FormatInt(n, 10) != num {
		return Ref{}, false
	}
	return Ref{SHA256: sum, Size: n}, true
}
