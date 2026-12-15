package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const seedContent = `{"mcpServers": {"demo": {"command": "x"}}}` + "\n"

// noTemp fails the test when the directory holds more than want.
func noTemp(t *testing.T, dir string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("directory holds %v, want %v (a temporary file was left behind)", got, want)
	}
}

func TestEnsureDefaultWritesMissingAndEmptyFiles(t *testing.T) {
	for _, tc := range []struct {
		name     string
		existing *string // nil: the file does not exist
		mode     os.FileMode
		want     SeedMode
	}{
		{name: "missing", want: SeedCreated},
		{name: "0 bytes", existing: new(""), mode: 0o644, want: SeedFilled},
		{name: "spaces and newlines", existing: new(" \n\t\r\n  "), mode: 0o644, want: SeedFilled},
		{name: "empty file with a restrictive mode", existing: new(""), mode: 0o400, want: SeedFilled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "mcp.json")
			if tc.existing != nil {
				if err := os.WriteFile(path, []byte(*tc.existing), tc.mode); err != nil {
					t.Fatal(err)
				}
			}
			got, err := EnsureDefault(path, []byte(seedContent))
			if err != nil || got != tc.want {
				t.Fatalf("EnsureDefault = %q, %v; want %q, nil", got, err, tc.want)
			}
			data, err := os.ReadFile(path)
			if err != nil || string(data) != seedContent {
				t.Errorf("file = %q, %v; want %q", data, err, seedContent)
			}
			fi, err := os.Stat(path)
			if err != nil || fi.Mode().Perm() != 0o600 {
				t.Errorf("mode = %v, %v; want 0600 (what FilePermissionWarning wants)", fi.Mode().Perm(), err)
			}
			if w := FilePermissionWarning(path, nil, nil); w != "" {
				t.Errorf("the written file gets a permission warning: %s", w)
			}
			if _, err := Load(t.Context(), path, func(string) (string, bool) { return "", false }); err != nil {
				t.Errorf("Load of the written file = %v", err)
			}
			noTemp(t, dir, "mcp.json")
		})
	}
}

func TestEnsureDefaultNeverTouchesContent(t *testing.T) {
	for name, body := range map[string]string{
		"valid":               `{"mcpServers": {}}`,
		"broken json":         `{`,
		"one character":       `x`,
		"comment":             `// mine`,
		"content after blank": "\n\n  {}\n",
		"null byte":           "\x00",
		"large":               strings.Repeat(" ", 5000) + "x",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "mcp.json")
			if err := os.WriteFile(path, []byte(body), 0o640); err != nil {
				t.Fatal(err)
			}
			before, _ := os.Stat(path)
			got, err := EnsureDefault(path, []byte(seedContent))
			if err != nil {
				t.Fatalf("EnsureDefault = %v", err)
			}
			data, _ := os.ReadFile(path)
			after, _ := os.Stat(path)
			if got != SeedNone || string(data) != body {
				t.Errorf("EnsureDefault = %q, file = %q; want SeedNone and %q unchanged", got, data, body)
			}
			if after.Mode() != before.Mode() || !after.ModTime().Equal(before.ModTime()) {
				t.Errorf("mode or mtime changed: %v %v -> %v %v", before.Mode(), before.ModTime(), after.Mode(), after.ModTime())
			}
			noTemp(t, dir, "mcp.json")
		})
	}
}

func TestEnsureDefaultLeavesOddPathsAlone(t *testing.T) {
	dir := t.TempDir()
	asDir := filepath.Join(dir, "isdir")
	if err := os.Mkdir(asDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(dir, "dangling")
	if err := os.Symlink(filepath.Join(dir, "nowhere"), dangling); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{asDir, dangling} {
		if got, err := EnsureDefault(path, []byte(seedContent)); err != nil || got != SeedNone {
			t.Errorf("EnsureDefault(%s) = %q, %v; want SeedNone, nil", filepath.Base(path), got, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "nowhere")); err == nil {
		t.Error("the target of a dangling link was created")
	}
}

func TestEnsureDefaultKeepsASymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real.json")
	link := filepath.Join(dir, "mcp.json")
	if err := os.WriteFile(target, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real.json", link); err != nil {
		t.Fatal(err)
	}
	if got, err := EnsureDefault(link, []byte(seedContent)); err != nil || got != SeedFilled {
		t.Fatalf("EnsureDefault = %q, %v; want %q", got, err, SeedFilled)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the link was replaced by a file: %v, %v", fi, err)
	}
	if data, _ := os.ReadFile(target); string(data) != seedContent {
		t.Errorf("target = %q, want the content", data)
	}
}

func TestEnsureDefaultFailsCleanly(t *testing.T) {
	t.Run("directory missing", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "no", "such", "mcp.json")
		if got, err := EnsureDefault(path, []byte(seedContent)); err == nil || got != SeedNone {
			t.Errorf("EnsureDefault = %q, %v; want SeedNone and an error", got, err)
		}
		if _, err := os.Stat(filepath.Dir(path)); err == nil {
			t.Error("the parent directory was created")
		}
	})
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	t.Run("directory read-only, missing file", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		path := filepath.Join(dir, "mcp.json")
		if got, err := EnsureDefault(path, []byte(seedContent)); err == nil || got != SeedNone {
			t.Errorf("EnsureDefault = %q, %v; want SeedNone and an error", got, err)
		}
		noTemp(t, dir)
	})
	t.Run("empty file in a read-only directory is written in place", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "mcp.json")
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		if got, err := EnsureDefault(path, []byte(seedContent)); err != nil || got != SeedFilledInPlace {
			t.Fatalf("EnsureDefault = %q, %v; want %q", got, err, SeedFilledInPlace)
		}
		if data, _ := os.ReadFile(path); string(data) != seedContent {
			t.Errorf("file = %q, want the content", data)
		}
		if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o644 {
			t.Errorf("mode = %v, want the mode of the existing file (0644)", fi.Mode().Perm())
		}
	})
	t.Run("empty read-only file", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "mcp.json")
		if err := os.WriteFile(path, nil, 0o444); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		if got, err := EnsureDefault(path, []byte(seedContent)); err == nil || got != SeedNone {
			t.Errorf("EnsureDefault = %q, %v; want SeedNone and an error", got, err)
		}
		if data, _ := os.ReadFile(path); len(data) != 0 {
			t.Errorf("file = %q, want it unchanged (empty)", data)
		}
	})
}

// TestEnsureDefaultKeepsContentThatAppearsMeanwhile: an operator who saves
// the file between the first look and the replacement wins.
func TestEnsureDefaultKeepsContentThatAppearsMeanwhile(t *testing.T) {
	const mine = `{"mcpServers": {"mine": {"command": "x"}}}`
	for _, tc := range []struct {
		name  string
		write func(path string)
	}{
		{"content written", func(path string) { _ = os.WriteFile(path, []byte(mine), 0o600) }},
		{"file removed", func(path string) { _ = os.Remove(path) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "mcp.json")
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			beforeReplace = tc.write
			t.Cleanup(func() { beforeReplace = nil })
			got, err := EnsureDefault(path, []byte(seedContent))
			if err != nil || got != SeedNone {
				t.Fatalf("EnsureDefault = %q, %v; want SeedNone, nil", got, err)
			}
			data, err := os.ReadFile(path)
			if tc.name == "content written" && string(data) != mine {
				t.Errorf("file = %q, %v; want the operator's content %q", data, err, mine)
			}
			if tc.name == "file removed" && err == nil {
				t.Errorf("file = %q, want it still gone", data)
			}
			entries, _ := os.ReadDir(dir)
			for _, e := range entries {
				if e.Name() != "mcp.json" {
					t.Errorf("temporary file %s was left behind", e.Name())
				}
			}
		})
	}
}
