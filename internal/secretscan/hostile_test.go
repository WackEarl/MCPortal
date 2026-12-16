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
	case "bearer":
		for b.Len() < n {
			b.WriteString("Bearer aaaa")
		}
	}
	return b.String()[:n]
}

var hostileKinds = []string{"literals", "runs", "one run", "urls", "refused", "bearer"}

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
