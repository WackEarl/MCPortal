package packages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// remove deletes an install with MCPortal's own files of it. The marker goes
// first: what is left after an interruption does not count as installed.
func (m *Manager) remove(ctx context.Context, dir string) error {
	meta := m.metaOf(dir)
	if err := os.Remove(filepath.Join(meta, markerName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := m.removeTree(ctx, dir); err != nil {
		return err
	}
	return os.RemoveAll(meta)
}

// removeTree deletes an install directory. What the installer created belongs
// to the installer's user, and MCPortal (without CAP_DAC_OVERRIDE) may not be
// allowed to delete inside it: then the contents are deleted under that user.
// That user in turn cannot delete the entries of the directory itself, so the
// rest is MCPortal's again, and only its error counts.
func (m *Manager) removeTree(ctx context.Context, dir string) error {
	_ = closeWorkDir(dir) // of an interrupted install: nothing new may appear in it now
	err := os.RemoveAll(dir)
	if err == nil || m.uid == nil {
		return err
	}
	// The caller's context may be the reason for the cleanup.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	_, _ = m.run.Run(ctx, Cmd{Dir: filepath.Dir(dir), Name: "find", Args: []string{dir, "-mindepth", "1", "-delete"}, Env: m.installerEnv()})
	return os.RemoveAll(dir)
}

// writeAsInstaller lets the installer's user create a file in the install
// directory; MCPortal itself creates none there.
func (m *Manager) writeAsInstaller(ctx context.Context, dir, name, content string) error {
	out, err := m.run.Run(ctx, Cmd{
		Dir: dir, Name: "sh", Args: []string{"-c", `umask 022 && rm -f -- "$1" && cat > "$1"`, "sh", name},
		Env: m.installerEnv(), Stdin: content,
	})
	if err != nil {
		return installError("writing "+name, out, err)
	}
	return nil
}

// readResult reads a file that the installer left in the install directory.
func (m *Manager) readResult(dir, name string) (string, error) {
	var owners []uint32
	if m.uid != nil {
		owners = []uint32{*m.uid}
	}
	b, err := readFile(dir, name, owners...)
	return string(b), err
}

// installError wraps an installer failure with the tail of its output.
func installError(what string, output string, err error) error {
	out := strings.TrimSpace(output)
	if out == "" {
		return fmt.Errorf("%w: %s: %w", ErrInstall, what, err)
	}
	return fmt.Errorf("%w: %s: %w\n%s", ErrInstall, what, err, out)
}

// installNPM installs the package into dir with npm. With a lock entry the
// exact tree of the entry is installed (npm ci, which checks every integrity
// hash); without one npm resolves the tree and the result becomes the entry.
// MCPortal keeps its copies of the input and of the result in meta. It returns
// the package-lock.json that was used.
func (m *Manager) installNPM(ctx context.Context, ref Ref, dir, meta, lockedText string, locked bool) (string, error) {
	pkg, err := json.Marshal(map[string]any{
		"name": "mcportal-package", "private": true,
		"dependencies": map[string]string{ref.Name: ref.Version},
	})
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInstall, err)
	}
	pkg = append(pkg, '\n')
	if err := writeFileAtomic(filepath.Join(meta, "package.json"), pkg, 0o644); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInstall, err)
	}
	if err := m.writeAsInstaller(ctx, dir, "package.json", string(pkg)); err != nil {
		return "", err
	}
	sub := "install"
	if locked {
		if err := m.writeAsInstaller(ctx, dir, "package-lock.json", lockedText); err != nil {
			return "", err
		}
		sub = "ci"
	}
	out, err := m.run.Run(ctx, Cmd{Dir: dir, Name: "npm", Args: []string{sub, "--no-audit", "--no-fund", "--loglevel=error"}, Env: m.installerEnv()})
	if err != nil {
		return "", installError("npm "+sub+" "+ref.String(), out, err)
	}
	resolved, err := m.readResult(dir, "package-lock.json")
	if err != nil {
		return "", fmt.Errorf("%w: npm left no usable package-lock.json: %w", ErrInstall, err)
	}
	var lock struct {
		Packages map[string]struct {
			Version   string `json:"version"`
			Integrity string `json:"integrity"`
		} `json:"packages"`
	}
	if err := json.Unmarshal([]byte(resolved), &lock); err != nil {
		return "", fmt.Errorf("%w: package-lock.json is not valid JSON", ErrInstall)
	}
	top := lock.Packages["node_modules/"+ref.Name]
	if top.Version != ref.Version {
		return "", fmt.Errorf("%w: npm installed %s@%q, want %q", ErrInstall, ref.Name, top.Version, ref.Version)
	}
	if top.Integrity == "" {
		return "", fmt.Errorf("%w: the lock has no integrity hash for %s; refusing a package without one", ErrInstall, ref.Spec)
	}
	if err := writeFileAtomic(filepath.Join(meta, "package-lock.json"), []byte(resolved), 0o644); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInstall, err)
	}
	return resolved, nil
}

// installPyPI installs the package into a virtual environment in dir with uv.
// The tree is resolved for every platform with all file hashes; installing
// requires those hashes. uv reads its inputs from meta, where only MCPortal
// writes. It returns the requirements that were used.
func (m *Manager) installPyPI(ctx context.Context, ref Ref, dir, meta, lockedText string, locked bool) (string, error) {
	py := m.pythonOf(ref)
	env := m.installerEnv()
	venv := filepath.Join(dir, "venv")
	if out, err := m.run.Run(ctx, Cmd{Dir: dir, Name: "uv", Args: []string{"venv", "--no-project", "--python", py, venv}, Env: env}); err != nil {
		return "", installError("uv venv (python "+py+"; interpreters are not downloaded, they must be in the image)", out, err)
	}
	resolved := lockedText
	if !locked {
		in := filepath.Join(meta, "requirements.in")
		if err := writeFileAtomic(in, []byte(ref.Name+"=="+ref.Version+"\n"), 0o644); err != nil {
			return "", fmt.Errorf("%w: %w", ErrInstall, err)
		}
		args := []string{"pip", "compile", "--universal", "--generate-hashes", "--no-header", "--no-annotate", "--python-version", py, "-o", filepath.Join(dir, "requirements.txt"), in}
		if out, err := m.run.Run(ctx, Cmd{Dir: dir, Name: "uv", Args: args, Env: env}); err != nil {
			return "", installError("uv pip compile "+ref.String(), out, err)
		}
		var err error
		if resolved, err = m.readResult(dir, "requirements.txt"); err != nil {
			return "", fmt.Errorf("%w: uv left no usable requirements: %w", ErrInstall, err)
		}
	}
	if err := checkRequirements(ref.Spec, resolved); err != nil {
		return "", err
	}
	reqs := filepath.Join(meta, "requirements.txt")
	if err := writeFileAtomic(reqs, []byte(resolved), 0o644); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInstall, err)
	}
	args := []string{"pip", "install", "--python", filepath.Join(venv, "bin", "python"), "--require-hashes", "--no-deps", "--compile-bytecode", "-r", reqs}
	if out, err := m.run.Run(ctx, Cmd{Dir: dir, Name: "uv", Args: args, Env: env}); err != nil {
		return "", installError("uv pip install "+ref.String(), out, err)
	}
	return resolved, nil
}

var requirementLine = regexp.MustCompile(`(?m)^([A-Za-z0-9][A-Za-z0-9._-]*)==([^\s;\\]+)`)

// checkRequirements makes sure the requirements pin the package itself at its
// version and that hashes are present.
func checkRequirements(spec Spec, text string) error {
	for _, m := range requirementLine.FindAllStringSubmatch(text, -1) {
		if normalizePyPI(m[1]) == normalizePyPI(spec.Name) && m[2] == spec.Version {
			if !strings.Contains(text, "--hash=sha256:") {
				return fmt.Errorf("%w: the resolved requirements for %s carry no hashes; refusing to install without them", ErrInstall, spec)
			}
			return nil
		}
	}
	return fmt.Errorf("%w: the resolved requirements do not pin %s", ErrInstall, spec)
}
