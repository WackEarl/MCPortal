package packages

import (
	"context"
	"fmt"
	"strings"
)

// Latest asks the registry for the newest stable version of a package. It
// installs nothing. A PyPI package is looked up for the interpreter of ref. npm
// and uv run in "/", so that they find no settings in the working directory.
func (m *Manager) Latest(ctx context.Context, ref Ref) (string, error) {
	spec := ref.Spec
	ctx, cancel := context.WithTimeout(ctx, m.timeout)
	defer cancel()
	switch spec.Ecosystem {
	case PyPI:
		// Resolving the bare name gives the newest version that fits the
		// interpreter and is not a pre-release.
		out, err := m.run.Run(ctx, Cmd{
			Dir: "/", Name: "uv", Env: m.installerEnv(), Stdin: spec.Name + "\n",
			Args: []string{"pip", "compile", "--no-header", "--no-annotate", "--python-version", m.pythonOf(ref), "-"},
		})
		if err != nil {
			return "", installError("looking up "+spec.Name, out, err)
		}
		for _, line := range requirementLine.FindAllStringSubmatch(out, -1) {
			if normalizePyPI(line[1]) == normalizePyPI(spec.Name) && pypiVersion.MatchString(line[2]) {
				return line[2], nil
			}
		}
		return "", fmt.Errorf("%w: no version of %s found", ErrInstall, spec.Name)
	default:
		out, err := m.run.Run(ctx, Cmd{
			Dir: "/", Name: "npm", Env: m.installerEnv(),
			Args: []string{"view", spec.Name, "version", "--loglevel=error"},
		})
		if err != nil {
			return "", installError("looking up "+spec.Name, out, err)
		}
		v := strings.TrimSpace(out)
		if !npmVersion.MatchString(v) {
			return "", fmt.Errorf("%w: npm answered %q for %s, which is not a version", ErrInstall, v, spec.Name)
		}
		return v, nil
	}
}
