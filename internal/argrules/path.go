package argrules

import (
	"path"
	"slices"
	"strings"
)

// CleanPath puts a path argument in the one form in which it is compared with
// a root: absolute, "." and ".." resolved, repeated slashes folded. It refuses
// (false) what it cannot read with certainty, so that the caller locks:
//
//   - a relative path (the tool's working directory is not known), "~" and
//     URLs (they do not start with "/");
//   - a backslash (a separator on some systems), a control character (NUL cuts
//     a name short in C) and a percent-escape (%2e%2e, %2f: a tool that decodes
//     what it gets reads another path than the one compared);
//   - a path longer than MaxStringBytes.
//
// ".." is resolved lexically and cannot climb above "/". Symbolic links, case
// folding of the file system and Unicode normalisation are not known to
// MCPortal: a rule bounds what a bot may do by its words, the tool or its
// container must still bound what a path may reach (see the specification).
func CleanPath(s string) (string, bool) {
	if s == "" || len(s) > MaxStringBytes || s[0] != '/' {
		return "", false
	}
	for i := range len(s) {
		switch c := s[i]; {
		case c < 0x20 || c == 0x7f || c == '\\':
			return "", false
		case c == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]):
			return "", false
		}
	}
	return path.Clean(s), true
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// cleanRoot is CleanPath for a root of the configuration, which in addition
// must not contain a ".." element: it is written by the operator, who means
// the directory it names.
func cleanRoot(s string) (string, bool) {
	if slices.Contains(strings.Split(s, "/"), "..") {
		return "", false
	}
	return CleanPath(s)
}

// Under reports whether the cleaned path p is root or below it. Both must come
// from CleanPath. The root "/" holds every path.
func Under(p, root string) bool {
	if root == "/" {
		return true
	}
	return p == root || strings.HasPrefix(p, root+"/")
}
