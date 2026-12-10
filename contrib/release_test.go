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

func checkPlatforms(t *testing.T, index string, env ...string) (string, error) {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not installed")
	}
	cmd := exec.CommandContext(t.Context(), "bash", "check-platforms.sh", "-")
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = strings.NewReader(index)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestCheckPlatforms(t *testing.T) {
	entry := func(os, arch string) string {
		return `{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:aa","size":1,"platform":{"os":"` + os + `","architecture":"` + arch + `"}}`
	}
	index := func(entries ...string) string {
		return `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[` + strings.Join(entries, ",") + `]}`
	}
	tests := []struct {
		name    string
		index   string
		env     []string
		wantErr string // empty: must pass
	}{
		{"both platforms", index(entry("linux", "amd64"), entry("linux", "arm64")), nil, ""},
		{"attestation manifests are ignored", index(entry("linux", "amd64"), entry("linux", "arm64"), entry("unknown", "unknown")), nil, ""},
		{"amd64 only", index(entry("linux", "amd64")), nil, "linux/arm64"},
		{"arm64 only", index(entry("linux", "arm64")), nil, "linux/amd64"},
		{"wrong os", index(entry("windows", "amd64"), entry("linux", "arm64")), nil, "linux/amd64"},
		{"empty index", index(), nil, "linux/amd64"},
		{"single-platform manifest, no index", `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","layers":[]}`, nil, "not an image index"},
		{"not JSON", `nope`, nil, "not an image index"},
		{"another platform list", index(entry("linux", "amd64")), []string{"PLATFORMS=linux/amd64"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := checkPlatforms(t, tt.index, tt.env...)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("check-platforms.sh failed: %v\n%s", err, out)
				}
				return
			}
			if err == nil {
				t.Fatalf("check-platforms.sh passed, want an error mentioning %q\n%s", tt.wantErr, out)
			}
			if !strings.Contains(out, tt.wantErr) {
				t.Errorf("output = %q, want it to mention %q", out, tt.wantErr)
			}
		})
	}
}

// The release builds both platforms and checks the pushed manifest before it
// signs anything; the pull request build checks it too.
func TestWorkflowsCheckPlatforms(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join("..", ".github", "workflows", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	release, ci := read("release.yml"), read("ci.yml")
	if !strings.Contains(release, "platforms: linux/amd64,linux/arm64") {
		t.Error("release.yml does not build linux/amd64 and linux/arm64")
	}
	check, sign := strings.Index(release, "contrib/check-platforms.sh"), strings.Index(release, "cosign sign --yes")
	if check < 0 || sign < 0 || check > sign {
		t.Errorf("release.yml must run contrib/check-platforms.sh (at %d) before `cosign sign --yes` (at %d)", check, sign)
	}
	if !strings.Contains(ci, "contrib/check-platforms.sh") {
		t.Error("ci.yml does not check the platforms of the multi-arch image build")
	}
}
