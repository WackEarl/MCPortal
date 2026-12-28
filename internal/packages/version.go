package packages

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
)

// CompareVersions orders two versions that ParseSpec accepts: -1 when a is
// older than b, 0 when they are the same version and 1 when a is newer. npm
// versions follow the precedence of SemVer 2.0, PyPI versions that of PEP 440.
func CompareVersions(eco Ecosystem, a, b string) int {
	if eco == PyPI {
		return comparePyPI(a, b)
	}
	return compareSemVer(a, b)
}

// compareNumbers compares two runs of digits of any length.
func compareNumbers(a, b string) int {
	a, b = strings.TrimLeft(a, "0"), strings.TrimLeft(b, "0")
	return cmp.Or(cmp.Compare(len(a), len(b)), strings.Compare(a, b))
}

// compareRelease compares dot separated numbers; a missing one counts as zero.
func compareRelease(a, b string) int {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i := range max(len(x), len(y)) {
		var p, q string
		if i < len(x) {
			p = x[i]
		}
		if i < len(y) {
			q = y[i]
		}
		if c := compareNumbers(p, q); c != 0 {
			return c
		}
	}
	return 0
}

// rank is 1 for a version without the part, so that compare can put it before
// or after the versions that have it.
func rank(present bool) int {
	if present {
		return 0
	}
	return 1
}

func compareSemVer(a, b string) int {
	aRel, aPre, aHas := strings.Cut(a, "-")
	bRel, bPre, bHas := strings.Cut(b, "-")
	// A pre-release is older than its release.
	if c := cmp.Or(compareRelease(aRel, bRel), cmp.Compare(rank(aHas), rank(bHas))); c != 0 {
		return c
	}
	// Then identifier by identifier; the shorter list is older.
	return slices.CompareFunc(strings.Split(aPre, "."), strings.Split(bPre, "."), func(p, q string) int {
		pn, qn := isNumber(p), isNumber(q)
		switch {
		case pn && qn:
			return compareNumbers(p, q)
		case pn != qn: // a number is older than a text
			return cmp.Compare(rank(pn), rank(qn))
		}
		return strings.Compare(p, q)
	})
}

func isNumber(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }

// pep440 splits what pypiVersion accepts: release, pre-release, post-release
// and dev part.
var pep440 = regexp.MustCompile(`^([0-9.]+)(?:(a|b|rc)([0-9]+))?(?:\.post([0-9]+))?(?:\.dev([0-9]+))?$`)

func comparePyPI(a, b string) int {
	x, y := pep440.FindStringSubmatch(a), pep440.FindStringSubmatch(b)
	if x == nil || y == nil {
		return strings.Compare(a, b) // not reached with accepted versions
	}
	// phase orders what comes before the post and dev parts: a dev release of
	// the final version, then a, b, rc, then the final version itself.
	phase := func(m []string) int {
		switch {
		case m[2] != "":
			return slices.Index([]string{"a", "b", "rc"}, m[2]) + 1
		case m[4] == "" && m[5] != "":
			return 0
		}
		return 4
	}
	return cmp.Or(
		compareRelease(x[1], y[1]),
		cmp.Compare(phase(x), phase(y)),
		compareNumbers(x[3], y[3]),
		// Without a post part before every post-release, also before .post0.
		cmp.Compare(rank(y[4] != ""), rank(x[4] != "")),
		compareNumbers(x[4], y[4]),
		// Without a dev part after every dev release.
		cmp.Compare(rank(x[5] != ""), rank(y[5] != "")),
		compareNumbers(x[5], y[5]),
	)
}
