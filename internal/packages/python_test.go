package packages

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestFindPythonCommand(t *testing.T) {
	var got Cmd
	m := New(t.Context(), Options{
		Lookup: func(k string) (string, bool) {
			v, ok := map[string]string{"HOME": "/cache/home", "MCPORTAL_TEST_VALUE": "x"}[k]
			return v, ok
		},
		Runner: runnerFunc(func(_ context.Context, c Cmd) (string, error) {
			got = c
			return "/opt/x/python3", nil
		}),
	})
	defer m.Close()
	if _, err := m.FindPython(t.Context(), "3.13"); err != nil {
		t.Fatal(err)
	}
	if got.Name != "uv" || got.Dir != "/" || got.KeepUID || got.Stdin != "" {
		t.Errorf("command: name %q, dir %q, keepUID %v, stdin %q", got.Name, got.Dir, got.KeepUID, got.Stdin)
	}
	if want := []string{"python", "find", "--no-project", "3.13"}; !slices.Equal(got.Args, want) {
		t.Errorf("args %q, want %q", got.Args, want)
	}
	if !slices.Contains(got.Env, "HOME=/cache/home") || !slices.Contains(got.Env, "UV_NO_CONFIG=1") {
		t.Errorf("environment of the installers missing: %q", got.Env)
	}
	if slices.ContainsFunc(got.Env, func(e string) bool { return strings.HasPrefix(e, "MCPORTAL_") }) {
		t.Errorf("environment has other variables: %q", got.Env)
	}
}

func TestFindPythonProcess(t *testing.T) {
	dir := t.TempDir()
	// Prints /leaked when it sees the variable, its working directory else.
	script := "#!/bin/sh\nif [ -n \"${MCPORTAL_TEST_VALUE+x}\" ]; then echo /leaked; else echo \"/cwd$(pwd -P)\"; fi\n"
	if err := os.WriteFile(filepath.Join(dir, "uv"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("MCPORTAL_TEST_VALUE", "x")
	m := New(t.Context(), Options{})
	defer m.Close()
	got, err := m.FindPython(t.Context(), "3.12")
	if err != nil || got != "/cwd/" {
		t.Errorf("got %q, %v; want /cwd/", got, err)
	}
}

func TestFindPythonOutput(t *testing.T) {
	for _, tc := range []struct {
		name, out, want string
	}{
		{"path", "/opt/x/python3\n", "/opt/x/python3"},
		{"warning first", "warning: something\n/opt/x/python3", "/opt/x/python3"},
		{"empty", "", ""},
		{"relative", "bin/python3", ""},
		{"warning last", "/opt/x/python3\nwarning: something", ""},
		{"escape", "/opt/\x1b[2Jpython3", ""},
		{"carriage return", "/opt/x\rpython3", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := New(t.Context(), Options{Runner: runnerFunc(func(context.Context, Cmd) (string, error) { return tc.out, nil })})
			defer m.Close()
			got, err := m.FindPython(t.Context(), "3.12")
			if got != tc.want || (err == nil) != (tc.want != "") {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
			if err != nil && tc.out != "" && strings.Contains(err.Error(), "python3") {
				t.Errorf("the error repeats the output: %q", err)
			}
		})
	}
}
