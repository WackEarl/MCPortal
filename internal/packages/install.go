package packages

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// writeShared writes a file that the installer (which may run as another
// user) must be able to replace. MCPortal does not chown: in the image it
// has no CAP_CHOWN, so the file is simply writable for everyone while the
// install runs.
func writeShared(path, content string) error {
	if err := os.WriteFile(path, []byte(content), 0o666); err != nil { //nolint:gosec // G306: the installer must be able to replace it
		return err
	}
	return os.Chmod(path, 0o666) //nolint:gosec // G302: see above; the umask must not narrow it
}

// openForInstall makes the new install directory writable for the installer.
func openForInstall(dir string) error {
	return os.Chmod(dir, 0o777) //nolint:gosec // G302: the installer runs as another user and MCPortal cannot chown
}

// closeInstall takes the write bits of group and others from the top of a
// finished install directory again.
func closeInstall(dir string) error {
	return os.Chmod(dir, 0o755) //nolint:gosec // G302: readable and searchable for the servers
}

// removeTree deletes an install directory. What the installer created belongs
// to the installer's user, and MCPortal (without CAP_DAC_OVERRIDE) may not be
// allowed to delete inside it: then the contents are deleted under that user.
func (m *Manager) removeTree(ctx context.Context, dir string) error {
	err := os.RemoveAll(dir)
	if err == nil || m.uid == nil {
		return err
	}
	// The caller's context may be the reason for the cleanup.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if out, rerr := m.run.Run(ctx, Cmd{Dir: filepath.Dir(dir), Name: "find", Args: []string{dir, "-mindepth", "1", "-delete"}, Env: m.installerEnv()}); rerr != nil {
		return installError("removing "+dir, out, rerr)
	}
	return os.RemoveAll(dir)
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
	if err := writeShared(filepath.Join(dir, "package.json"), string(pkg)+"\n"); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInstall, err)
	}
	sub := "install"
	if locked {
		if err := writeShared(filepath.Join(dir, "package-lock.json"), lockedText); err != nil {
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
		if err := writeShared(reqs, lockedText); err != nil {
			return "", fmt.Errorf("%w: %w", ErrInstall, err)
		}
	} else {
		in := filepath.Join(dir, "requirements.in")
		if err := writeShared(in, ref.Name+"=="+ref.Version+"\n"); err != nil {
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
