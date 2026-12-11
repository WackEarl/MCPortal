package packages

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// chownChild gives dir to the children's UID/GID, so that the installers
// (which run as that user) can write into it. Without a separate UID there is
// nothing to do.
func (m *Manager) chownChild(path string) error {
	if m.uid == nil || m.gid == nil {
		return nil
	}
	uid, gid, err := childIDs(*m.uid, *m.gid)
	if err != nil {
		return err
	}
	if os.Geteuid() != 0 {
		return nil
	}
	return os.Lchown(path, uid, gid)
}

// childIDs converts the configured IDs for the chown calls; an ID that does
// not fit is refused instead of wrapping around.
func childIDs(uid, gid uint32) (int, int, error) {
	if uid > math.MaxInt32 || gid > math.MaxInt32 {
		return 0, 0, fmt.Errorf("child uid/gid %d/%d out of range", uid, gid)
	}
	return int(uid), int(gid), nil
}

// writeOwned writes a file that the installer (running as the child user)
// must be able to replace.
func (m *Manager) writeOwned(path, content string) error {
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil { //nolint:gosec // G306: readable for the children
		return err
	}
	return m.chownChild(path)
}

// handOver makes a finished install immutable for the children: owned by
// root (when MCPortal is root) and writable by nobody but the owner, still
// readable and executable for everyone. A server can then not change the
// code that the next start runs.
func handOver(dir string) error {
	owner := os.Geteuid() == 0
	// The installer's processes may still run (a detached child of an install
	// script) and can swap paths for symlinks while this walks the tree. A
	// root-scoped handle keeps every change inside dir.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if owner {
			if err := root.Lchown(rel, 0, 0); err != nil {
				return err
			}
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		info, err := root.Lstat(rel)
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return nil
		}
		mode := info.Mode().Perm() &^ 0o022
		mode |= 0o044 // readable for all
		if mode&0o100 != 0 || info.IsDir() {
			mode |= 0o011 // searchable / executable for all
		}
		if mode == info.Mode().Perm() {
			return nil
		}
		return root.Chmod(rel, mode)
	})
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
// It returns the package-lock.json that was used.
func (m *Manager) installNPM(ctx context.Context, ref Ref, dir, lockedText string, locked bool) (string, error) {
	pkg, err := json.Marshal(map[string]any{
		"name": "mcportal-package", "private": true,
		"dependencies": map[string]string{ref.Name: ref.Version},
	})
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInstall, err)
	}
	if err := m.writeOwned(filepath.Join(dir, "package.json"), string(pkg)+"\n"); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInstall, err)
	}
	sub := "install"
	if locked {
		if err := m.writeOwned(filepath.Join(dir, "package-lock.json"), lockedText); err != nil {
			return "", fmt.Errorf("%w: %w", ErrInstall, err)
		}
		sub = "ci"
	}
	out, err := m.run.Run(ctx, Cmd{Dir: dir, Name: "npm", Args: []string{sub, "--no-audit", "--no-fund", "--loglevel=error"}, Env: m.installerEnv()})
	if err != nil {
		return "", installError("npm "+sub+" "+ref.String(), out, err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "package-lock.json"))
	if err != nil {
		return "", fmt.Errorf("%w: npm wrote no package-lock.json: %w", ErrInstall, err)
	}
	var lock struct {
		Packages map[string]struct {
			Version   string `json:"version"`
			Integrity string `json:"integrity"`
		} `json:"packages"`
	}
	if err := json.Unmarshal(b, &lock); err != nil {
		return "", fmt.Errorf("%w: package-lock.json is not valid JSON", ErrInstall)
	}
	top := lock.Packages["node_modules/"+ref.Name]
	if top.Version != ref.Version {
		return "", fmt.Errorf("%w: npm installed %s@%q, want %q", ErrInstall, ref.Name, top.Version, ref.Version)
	}
	if top.Integrity == "" {
		return "", fmt.Errorf("%w: the lock has no integrity hash for %s; refusing a package without one", ErrInstall, ref.Spec)
	}
	return string(b), nil
}

// installPyPI installs the package into a virtual environment in dir with uv.
// The tree is resolved for every platform with all file hashes; installing
// requires those hashes. It returns the requirements that were used.
func (m *Manager) installPyPI(ctx context.Context, ref Ref, dir, lockedText string, locked bool) (string, error) {
	py := m.pythonOf(ref)
	env := m.installerEnv()
	venv := filepath.Join(dir, "venv")
	if out, err := m.run.Run(ctx, Cmd{Dir: dir, Name: "uv", Args: []string{"venv", "--no-project", "--python", py, venv}, Env: env}); err != nil {
		return "", installError("uv venv (python "+py+"; interpreters are not downloaded, they must be in the image)", out, err)
	}
	reqs := filepath.Join(dir, "requirements.txt")
	if locked {
		if err := m.writeOwned(reqs, lockedText); err != nil {
			return "", fmt.Errorf("%w: %w", ErrInstall, err)
		}
	} else {
		in := filepath.Join(dir, "requirements.in")
		if err := m.writeOwned(in, ref.Name+"=="+ref.Version+"\n"); err != nil {
			return "", fmt.Errorf("%w: %w", ErrInstall, err)
		}
		args := []string{"pip", "compile", "--universal", "--generate-hashes", "--no-header", "--no-annotate", "--python-version", py, "-o", reqs, in}
		if out, err := m.run.Run(ctx, Cmd{Dir: dir, Name: "uv", Args: args, Env: env}); err != nil {
			return "", installError("uv pip compile "+ref.String(), out, err)
		}
	}
	b, err := os.ReadFile(reqs)
	if err != nil {
		return "", fmt.Errorf("%w: uv wrote no requirements: %w", ErrInstall, err)
	}
	if err := checkRequirements(ref.Spec, string(b)); err != nil {
		return "", err
	}
	args := []string{"pip", "install", "--python", filepath.Join(venv, "bin", "python"), "--require-hashes", "--no-deps", "--compile-bytecode", "-r", reqs}
	if out, err := m.run.Run(ctx, Cmd{Dir: dir, Name: "uv", Args: args, Env: env}); err != nil {
		return "", installError("uv pip install "+ref.String(), out, err)
	}
	return string(b), nil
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
