// Package contrib holds the scripts of the build and release; its tests
// check them.
package contrib

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func releaseNotes(t *testing.T, version, changelog string) (string, error) {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "bash", "release-notes.sh", version, changelog).Output()
	return string(out), err
}

func TestReleaseNotes(t *testing.T) {
	changelog := filepath.Join(t.TempDir(), "CHANGELOG.md")
	body := `# Changelog

## [Unreleased]

## [1.0.0-rc2] - 2027-01-02

### Fixed

- Second.

## [1.0.0-rc1] - 2027-01-01

### Added

- First.

## [0.9.0] - 2026-12-01
`
	if err := os.WriteFile(changelog, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := releaseNotes(t, "v1.0.0-rc1", changelog)
	if err != nil || got != "### Added\n\n- First.\n" {
		t.Errorf("notes of v1.0.0-rc1 = %q, %v", got, err)
	}
	got, err = releaseNotes(t, "1.0.0-rc2", changelog)
	if err != nil || got != "### Fixed\n\n- Second.\n" {
		t.Errorf("notes of 1.0.0-rc2 = %q, %v", got, err)
	}
	// "1.0.0" must not match the section of "1.0.0-rc2".
	for _, v := range []string{"v1.0.0", "v0.9.0", "v2.0.0"} {
		if got, err := releaseNotes(t, v, changelog); err == nil {
			t.Errorf("notes of %s = %q, want an error (no or an empty section)", v, got)
		}
	}
}

// GoReleaser skips its changelog pipe, and with it the notes passed with
// --release-notes, when changelog.disable is set; the release body would be
// empty.
func TestReleaseConfigKeepsNotes(t *testing.T) {
	b, err := os.ReadFile("../.goreleaser.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg := string(b)
	for line := range strings.SplitSeq(cfg, "\n") {
		if strings.HasPrefix(line, "changelog:") {
			t.Errorf(".goreleaser.yaml has a changelog section; disabling it drops the release notes")
		}
	}
	if !strings.Contains(cfg, `name_template: "{{ .ProjectName }} {{ .Tag }}"`) {
		t.Error(`release.name_template is not "{{ .ProjectName }} {{ .Tag }}"`)
	}
}

// The newest released version in CHANGELOG.md has notes, so a release from
// its tag would have a body.
func TestLatestChangelogSectionHasNotes(t *testing.T) {
	b, err := os.ReadFile("../CHANGELOG.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "## [Unreleased]") {
		t.Error("CHANGELOG.md has no [Unreleased] section")
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		if !strings.HasPrefix(line, "## [") || strings.HasPrefix(line, "## [Unreleased]") {
			continue
		}
		version, _, _ := strings.Cut(strings.TrimPrefix(line, "## ["), "]")
		if got, err := releaseNotes(t, version, "../CHANGELOG.md"); err != nil || strings.TrimSpace(got) == "" {
			t.Fatalf("no release notes for %s: %v", version, err)
		}
		return
	}
	t.Skip("no released version yet")
}
