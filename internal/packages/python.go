package packages

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"unicode"
)

// FindPython asks uv for the path of an installed interpreter of version. uv
// runs like the installers, with the servers' user and the installers'
// environment, and in "/", so that no virtual environment of the working
// directory is found. An error that wraps *exec.ExitError means that uv ran
// and did not succeed.
func (m *Manager) FindPython(ctx context.Context, version string) (string, error) {
	out, err := m.run.Run(ctx, Cmd{
		Dir: "/", Name: "uv", Env: m.installerEnv(),
		Args: []string{"python", "find", "--no-project", version},
	})
	if err != nil {
		return "", err
	}
	// The path is the last line; warnings come before it. It is printed to the
	// terminal, and uv reads it from a cache that the servers can write to.
	lines := strings.Split(strings.TrimSpace(out), "\n")
	path := strings.TrimSpace(lines[len(lines)-1])
	if !filepath.IsAbs(path) || strings.ContainsFunc(path, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return "", errors.New("uv did not answer with a usable path")
	}
	return path, nil
}
