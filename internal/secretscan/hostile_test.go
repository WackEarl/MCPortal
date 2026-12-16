package secretscan

import (
	"strings"
	"testing"
	"time"
)

// hostileText is text of n bytes made to be slow: every literal of every rule
// over and over, and long runs of the characters that the rules accept after
// their prefixes.
func hostileText(kind string, n int) string {
	var lits []string
	for _, r := range rules {
		lits = append(lits, r.lits...)
	}
	var b strings.Builder
	switch kind {
	case "literals": // all prefixes, mixed, with short runs
		for b.Len() < n {
			for _, l := range lits {
				b.WriteString(l)
				b.WriteString("aB3_-.x")
			}
		}
	case "runs": // every prefix followed by a long run of token characters
		run := strings.Repeat("aB3_-", 2000)
		for b.Len() < n {
			for _, l := range lits {
				b.WriteString(l)
				b.WriteString(run)
			}
		}
	case "one run": // one run behind one prefix
		b.WriteString("ghp_")
		b.WriteString(strings.Repeat("a", n))
	case "urls": // scheme separators without a password
		for b.Len() < n {
			b.WriteString("a://b:cccc")
		}
	case "refused": // a prefix after a letter again and again, each followed by a long key
		for b.Len() < n {
			b.WriteString("ask-")
		}
	case "jwt-refused": // a chain of prefixes behind a letter, each one inside the key of the one before
		b.WriteString("a")
		for b.Len() < n-len(jwtTail) {
			b.WriteString("eyJ")
		}
		b.WriteString(jwtTail)
	case "bearer":
		for b.Len() < n {
			b.WriteString("Bearer aaaa")
		}
	}
	return b.String()[:n]
}

const jwtTail = ".eyJaaaaaaaa."

var hostileKinds = []string{"literals", "runs", "one run", "urls", "refused", "jwt-refused", "bearer"}

// A hostile text must cost time in proportion to its size (the expressions have
// no backtracking): 1 MiB in a few seconds even under the race detector. The
// numbers of the 8 MiB limit are in BenchmarkScanHostile.
func TestHostileTextCostsTimeInProportionToItsSize(t *testing.T) {
	const size = 1 << 20
	for _, kind := range hostileKinds {
		text := hostileText(kind, size)
		start := time.Now()
		ScanText("x", text)
		if d := time.Since(start); d > 10*time.Second {
			t.Errorf("%s: %d bytes took %v, want a few seconds at most", kind, size, d)
		}
	}
}

// A chain of the prefix of a rule behind a letter must cost time in proportion
// to its length for every rule that looks at the character before its match (the
// match of an unbounded rule can contain the next prefix): the shapes below are
// quadratic when a rule that needs nested() lacks it (16 KiB took 4.6 s, 64 KiB
// 95 s for jwt).
func TestPrefixChainsCostTimeInProportionToTheirLength(t *testing.T) {
	const size = 32 << 10
	filler := strings.Repeat("a", 40)
	for _, r := range rules {
		if !r.lead {
			continue
		}
		for _, lit := range r.lits {
			shapes := map[string]string{
				"bare":      "a" + strings.Repeat(lit, size/len(lit)),
				"filled":    "a" + strings.Repeat(lit+filler, size/(len(lit)+len(filler))),
				"dashed":    "a" + strings.Repeat(lit+"-", size/(len(lit)+1)),
				"dotted":    "a" + strings.Repeat(lit, size/len(lit)) + ".eyJaaaaaaaa.",
				"separated": "a" + strings.Repeat(lit+" ", size/(len(lit)+1)),
			}
			for name, text := range shapes {
				start := time.Now()
				ScanText("x", text)
				if d := time.Since(start); d > 2*time.Second {
					t.Errorf("%s %q %s: %d bytes took %v", r.kind, lit, name, len(text), d)
				}
			}
		}
	}
}

// nested must refuse a rule whose literal is not what the match starts with.
func TestNestedRefusesAMatchThatDoesNotStartWithItsLiteral(t *testing.T) {
	for _, tc := range []struct {
		name string
		r    rule
	}{
		{"telegram", newRule("t", []string{":AA"}, `[0-9]{8,10}:AA[A-Za-z0-9_-]{33}`).leadAlnum()},
		{"two literals", newRule("t", []string{"ab_", "cd_"}, `(?:ab|cd)_[a-z]{40,}`).leadAlnum()},
		{"no lead", newRule("t", []string{"ab_"}, `ab_[a-z]{40,}`)},
		{"fold", newFoldRule("t", []string{"ab_"}, `(?i)ab_[a-z]{40,}`).leadAlnum()},
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: nested did not refuse the rule", tc.name)
				}
			}()
			tc.r.nested()
		}()
	}
}

// BenchmarkScanHostile measures the worst case of one scan: MaxScanBytes of text
// made to be slow.
func BenchmarkScanHostile(b *testing.B) {
	for _, kind := range hostileKinds {
		text := hostileText(kind, MaxScanBytes-1024)
		b.Run(strings.ReplaceAll(kind, " ", "-"), func(b *testing.B) {
			for b.Loop() {
				ScanText("x", text)
			}
		})
	}
}
