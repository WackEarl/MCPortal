package packages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeRunner stands in for npm and uv: it writes the files they would write.
type fakeRunner struct {
	t *testing.T

	mu    sync.Mutex
	calls []string // "name arg0 arg1", in order

	// gate, when set, blocks every npm/uv install until it is closed.
	gate chan struct{}
	// integrity is written into lock files; tests change it to simulate a
	// registry that serves different content for the same version.
	integrity string
	// bins is the "bin" field written into package.json (JSON text).
	bins string
	// scripts are the console scripts of a PyPI package.
	scripts []string
	// fail makes the command with this subcommand fail.
	fail string
	// latest is answered to version lookups.
	latest string
	// before and after, when set, see every command; after only when it worked.
	before, after func(Cmd)
}

func newFakeRunner(t *testing.T) *fakeRunner {
	t.Helper()
	return &fakeRunner{t: t, integrity: "sha512-AAAA", bins: `{"tool": "dist/index.js"}`, scripts: []string{"tool"}, latest: "9.9.9"}
}

func (f *fakeRunner) record(c Cmd) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, c.Name+" "+strings.Join(c.Args, " "))
}

func (f *fakeRunner) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (f *fakeRunner) Run(ctx context.Context, c Cmd) (string, error) {
	f.record(c)
	if f.before != nil {
		f.before(c)
	}
	out, err := f.do(ctx, c)
	if err == nil && f.after != nil {
		f.after(c)
	}
	return out, err
}

func (f *fakeRunner) do(ctx context.Context, c Cmd) (string, error) {
	if f.gate != nil && len(c.Args) > 0 && (c.Args[0] == "install" || c.Args[0] == "ci" || c.Args[0] == "venv") {
		select {
		case <-f.gate:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	sub := strings.Join(c.Args[:min(2, len(c.Args))], " ")
	if f.fail != "" && strings.HasPrefix(c.Name+" "+strings.Join(c.Args, " "), f.fail) {
		return "boom: registry said no", errors.New("exit status 1")
	}
	switch {
	case c.Name == "mkdir":
		dir := c.Args[len(c.Args)-1]
		if err := os.Mkdir(dir, 0o755); err != nil {
			return "", err
		}
		return "", os.Chmod(dir, 0o775) // -m 0775
	case c.Name == "sh": // writes its input to the file named by the last argument
		return "", replaceFile(filepath.Join(c.Dir, c.Args[len(c.Args)-1]), c.Stdin)
	case c.Name == "npm" && c.Args[0] == "view":
		return f.latest + "\n", nil
	case c.Name == "npm":
		return "", f.npm(c)
	case c.Name == "uv" && sub == "venv --no-project":
		venv := c.Args[len(c.Args)-1]
		must(f.t, os.MkdirAll(filepath.Join(venv, "bin"), 0o755))
		must(f.t, os.MkdirAll(filepath.Join(venv, "lib", "python3.12", "site-packages"), 0o755))
		return "", nil
	case c.Name == "uv" && sub == "pip compile":
		if c.Args[len(c.Args)-1] == "-" {
			return "tool==" + f.latest + "\n", nil
		}
		return "", f.compile(c)
	case c.Name == "uv" && sub == "pip install":
		return "", f.pipInstall(c)
	}
	f.t.Errorf("unexpected command %s %v", c.Name, c.Args)
	return "", errors.New("unexpected")
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// replaceFile writes a new file at path, whatever was there.
func replaceFile(path, content string) error {
	if err := os.RemoveAll(path); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o644)
}

func (f *fakeRunner) npm(c Cmd) error {
	b, err := os.ReadFile(filepath.Join(c.Dir, "package.json"))
	if err != nil {
		return err
	}
	var pj struct{ Dependencies map[string]string }
	if err := json.Unmarshal(b, &pj); err != nil {
		return err
	}
	for name, ver := range pj.Dependencies {
		if c.Args[0] == "install" {
			lock := fmt.Sprintf(`{"lockfileVersion": 3, "packages": {"node_modules/%s": {"version": %q, "integrity": %q}}}`, name, ver, f.integrity)
			if err := replaceFile(filepath.Join(c.Dir, "package-lock.json"), lock); err != nil {
				return err
			}
		} else if _, err := os.Stat(filepath.Join(c.Dir, "package-lock.json")); err != nil {
			return errors.New("npm ci needs a lock file")
		}
		pkg := filepath.Join(c.Dir, "node_modules", filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Join(pkg, "dist"), 0o755); err != nil {
			return err
		}
		pjson := fmt.Sprintf(`{"name": %q, "version": %q, "bin": %s}`, name, ver, f.bins)
		if err := os.WriteFile(filepath.Join(pkg, "package.json"), []byte(pjson), 0o644); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(pkg, "dist", "index.js"), []byte("#!/usr/bin/env node\nconsole.log(1)\n"), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(pkg, "dist", "other.js"), []byte("console.log(2)\n"), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeRunner) compile(c Cmd) error {
	in, err := os.ReadFile(c.Args[len(c.Args)-1])
	if err != nil {
		return err
	}
	out := c.Args[len(c.Args)-2] // ... -o <file> <in>
	text := strings.TrimSpace(string(in)) + " \\\n    --hash=sha256:" + strings.Repeat("ab", 32) + "\n"
	if f.integrity != "sha512-AAAA" {
		text += "other==1.0 \\\n    --hash=sha256:" + strings.Repeat("cd", 32) + "\n"
	}
	return replaceFile(out, text)
}

func (f *fakeRunner) pipInstall(c Cmd) error {
	reqs := c.Args[len(c.Args)-1]
	b, err := os.ReadFile(reqs)
	if err != nil {
		return err
	}
	line := strings.Fields(string(b))[0]
	name, ver, _ := strings.Cut(line, "==")
	venv := filepath.Dir(filepath.Dir(c.Args[3])) // --python <venv>/bin/python
	info := filepath.Join(venv, "lib", "python3.12", "site-packages", strings.ReplaceAll(name, "-", "_")+"-"+ver+".dist-info")
	must(f.t, os.MkdirAll(info, 0o755))
	var eps strings.Builder
	eps.WriteString("[console_scripts]\n")
	for _, s := range f.scripts {
		eps.WriteString(s + " = pkg.main:run\n")
		must(f.t, os.WriteFile(filepath.Join(venv, "bin", s), []byte("#!"+venv+"/bin/python\n"), 0o755))
	}
	return os.WriteFile(filepath.Join(info, "entry_points.txt"), []byte(eps.String()), 0o644)
}

// runnerFunc adapts a function to Runner.
type runnerFunc func(context.Context, Cmd) (string, error)

func (f runnerFunc) Run(ctx context.Context, c Cmd) (string, error) { return f(ctx, c) }
