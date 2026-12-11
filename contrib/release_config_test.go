// Package contrib holds the scripts of the build and release; its tests
// check them.
package contrib

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// OpenSSF Scorecard's Signed-Releases check only counts provenance that is a
// release asset whose name ends in .intoto.jsonl. release.yml therefore
// uploads the bundle of the build provenance attestation under that name,
// after the attestation step.
func TestReleaseWorkflowUploadsProvenanceAsset(t *testing.T) {
	b, err := os.ReadFile("../.github/workflows/release.yml")
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)
	start := strings.Index(text, "\n  binaries:\n")
	if start < 0 {
		t.Fatal("release.yml: no binaries job")
	}
	job := text[start+1:]
	// The next job starts at two spaces of indentation.
	if next := regexp.MustCompile(`\n  [a-z][a-z-]*:\n`).FindStringIndex(job); next != nil {
		job = job[:next[0]]
	}
	steps := strings.Split(job, "\n      - ")
	attest, upload := -1, -1
	for i, s := range steps {
		if strings.Contains(s, "uses: actions/attest@") && strings.Contains(s, "\n        id: provenance\n") {
			attest = i
		}
		if strings.Contains(s, "gh release upload") && strings.Contains(s, "provenance.intoto.jsonl") &&
			strings.Contains(s, "BUNDLE: ${{ steps.provenance.outputs.bundle-path }}") {
			upload = i
		}
	}
	if attest < 0 {
		t.Fatal("release.yml: the build provenance attestation step has no id 'provenance'")
	}
	if upload < 0 {
		t.Fatal("release.yml: no step uploads provenance.intoto.jsonl from steps.provenance.outputs.bundle-path")
	}
	if upload < attest {
		t.Fatalf("release.yml: provenance upload (step %d) runs before the attestation (step %d)", upload, attest)
	}
}
