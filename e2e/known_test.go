package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

// A known issue is a finding that is written down (a ticket exists) and not
// fixed in the version under test yet. Its scenario asserts the behaviour the
// ticket asks for. While the version still shows the bug, the scenario does
// not fail the run: it is listed in known-issues.md (job summary and the issue
// of a red run) so that it cannot be forgotten. When the fix is in, the
// scenario passes, the report says so, and the marker can go. With
// E2E_STRICT_KNOWN=1 a known issue fails the run like any other finding.

type knownResult struct {
	ticket, what string
	reproduced   bool
	detail       string
}

var (
	knownMu      sync.Mutex
	knownResults []knownResult
)

// knownIssue runs check, which returns nil when the behaviour is as intended
// and a description of what went wrong when the bug is still there. A problem
// of the test itself (stack down, unexpected answer before the point under
// test) must not be returned but reported with t.Fatal.
func knownIssue(t *testing.T, ticket, what string, check func() error) {
	t.Helper()
	err := check()
	knownMu.Lock()
	knownResults = append(knownResults, knownResult{ticket: ticket, what: what, reproduced: err != nil, detail: fmt.Sprint(err)})
	knownMu.Unlock()
	switch {
	case err == nil:
		t.Logf("KNOWN ISSUE %s is fixed in this version: %s. Remove the marker.", ticket, what)
	case stack.strictKnown:
		t.Fatalf("%s (%s): %v", what, ticket, err)
	default:
		t.Logf("KNOWN ISSUE %s still reproduced: %s: %v", ticket, what, err)
	}
}

// writeKnownReport writes known-issues.md into the artifacts, and the same text
// to the step summary of GitHub Actions when there is one.
func writeKnownReport() {
	knownMu.Lock()
	defer knownMu.Unlock()
	if len(knownResults) == 0 {
		return
	}
	sort.Slice(knownResults, func(i, j int) bool { return knownResults[i].ticket < knownResults[j].ticket })
	var b strings.Builder
	b.WriteString("### Known issues\n\n")
	b.WriteString("| Ticket | Scenario | State |\n|---|---|---|\n")
	for _, k := range knownResults {
		state := "fixed in this version, remove the marker"
		if k.reproduced {
			state = "still reproduced: " + oneLine(k.detail)
		}
		fmt.Fprintf(&b, "| %s | %s | %s |\n", k.ticket, k.what, state)
	}
	_ = os.WriteFile(filepath.Join(stack.artifacts, "known-issues.md"), []byte(b.String()), 0o644) //nolint:gosec // a report, not a secret
	if p := os.Getenv("GITHUB_STEP_SUMMARY"); p != "" {
		if f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o644); err == nil { //nolint:gosec // GitHub's own path
			_, _ = f.WriteString("\n" + b.String())
			_ = f.Close()
		}
	}
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return strings.ReplaceAll(s, "|", "/")
}
