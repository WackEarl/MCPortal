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
// scenario passes, the report says so (in its own paragraph above the table, in
// the job summary and in the issue of a red run, and as a notice annotation of
// the run), and the marker can go. With E2E_STRICT_KNOWN=1 a known issue fails
// the run like any other finding.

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
//
//nolint:unused // no finding is open right now; the next one uses it again (README, "Known issues")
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

// writeKnownReport writes known-issues.md into the artifacts. The workflow puts
// it into the job summary and into the summary that the issue of a red run is
// made from. When a known issue has been fixed, the file starts with a paragraph
// of its own for that, and a notice annotation says the same on the run page,
// because a green run opens no issue.
func writeKnownReport() {
	knownMu.Lock()
	defer knownMu.Unlock()
	if len(knownResults) == 0 {
		return
	}
	sort.Slice(knownResults, func(i, j int) bool { return knownResults[i].ticket < knownResults[j].ticket })
	var fixed []string
	for _, k := range knownResults {
		if !k.reproduced {
			fixed = append(fixed, k.ticket)
		}
	}
	var b strings.Builder
	b.WriteString("### Known issues\n\n")
	if len(fixed) > 0 {
		msg := "fixed in this version: " + strings.Join(fixed, ", ") + ". Remove the knownIssue(...) marker of each in e2e/."
		b.WriteString("> **Known issue " + msg + "**\n\n")
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			fmt.Printf("::notice title=E2E: known issue fixed::%s\n", msg)
		}
	}
	b.WriteString("| Ticket | Scenario | State |\n|---|---|---|\n")
	for _, k := range knownResults {
		state := "fixed in this version, remove the marker"
		if k.reproduced {
			state = "still reproduced: " + oneLine(k.detail)
		}
		fmt.Fprintf(&b, "| %s | %s | %s |\n", k.ticket, k.what, state)
	}
	_ = os.WriteFile(filepath.Join(stack.artifacts, "known-issues.md"), []byte(b.String()), 0o644) //nolint:gosec // a report, not a secret
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return strings.ReplaceAll(s, "|", "/")
}
