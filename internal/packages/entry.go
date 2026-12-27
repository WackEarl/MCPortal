package packages

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var binName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// ValidBin reports whether s is usable as the "bin" setting: a plain file
// name, no path.
func ValidBin(s string) bool { return binName.MatchString(s) }

// entry finds the executable of an installed package.
func (m *Manager) entry(ref Ref) (Entry, error) {
	dir := m.installDir(ref)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return Entry{}, fmt.Errorf("%w: %s: %w", ErrNoEntry, ref.Spec, err)
	}
	defer root.Close()
	var file string
	switch ref.Ecosystem {
	case PyPI:
		file, err = pypiScript(ref, root)
	default:
		file, err = npmBin(ref, root)
	}
	if err != nil {
		return Entry{}, err
	}
	if ref.Ecosystem == PyPI && isInterpreter(root, file) {
		return Entry{Command: filepath.Join(dir, file)}, nil
	}
	return launcher(root, dir, file)
}

// npmBin picks the file named by the "bin" of the installed package.json. Like
// pypiScript it returns the path below the install directory.
func npmBin(ref Ref, root *os.Root) (string, error) {
	pkgDir := filepath.Join("node_modules", filepath.FromSlash(ref.Name))
	b, err := readIn(root, filepath.Join(pkgDir, "package.json"))
	if err != nil {
		return "", fmt.Errorf("%w: %s: %w", ErrNoEntry, ref.Spec, err)
	}
	var pj struct {
		Bin json.RawMessage `json:"bin"`
	}
	if err := json.Unmarshal(b, &pj); err != nil {
		return "", fmt.Errorf("%w: %s has an unreadable package.json", ErrNoEntry, ref.Spec)
	}
	bins := map[string]string{}
	short := ref.Name[strings.LastIndexByte(ref.Name, '/')+1:]
	var single string
	if err := json.Unmarshal(pj.Bin, &single); err == nil && single != "" {
		bins[short] = single
	} else if err := json.Unmarshal(pj.Bin, &bins); err != nil && len(pj.Bin) > 0 && string(pj.Bin) != "null" {
		return "", fmt.Errorf("%w: %s has an unreadable \"bin\"", ErrNoEntry, ref.Spec)
	}
	name, err := chooseBin(ref, slices.Sorted(maps.Keys(bins)), short)
	if err != nil {
		return "", err
	}
	rel := bins[name]
	if !filepath.IsLocal(rel) {
		return "", fmt.Errorf("%w: %s: bin %q points outside the package", ErrNoEntry, ref.Spec, name)
	}
	return filepath.Join(pkgDir, rel), nil
}

// chooseBin picks the executable: the configured one, else the one named like
// the package, else the only one.
func chooseBin(ref Ref, names []string, preferred string) (string, error) {
	switch {
	case len(names) == 0:
		return "", fmt.Errorf("%w: %s has no executable (no \"bin\" in its package.json); it is not a command line server", ErrNoEntry, ref.Spec)
	case ref.Bin != "":
		if slices.Contains(names, ref.Bin) {
			return ref.Bin, nil
		}
		return "", fmt.Errorf("%w: %s has no executable %q; it offers: %s", ErrNoEntry, ref.Spec, ref.Bin, strings.Join(names, ", "))
	case slices.Contains(names, preferred):
		return preferred, nil
	case len(names) == 1:
		return names[0], nil
	default:
		return "", fmt.Errorf("%w: %s offers several executables (%s); choose one with \"bin\"", ErrNoEntry, ref.Spec, strings.Join(names, ", "))
	}
}

// pypiScript picks a console script of the installed distribution.
func pypiScript(ref Ref, root *os.Root) (string, error) {
	venvBin := filepath.Join("venv", "bin")
	infos := distInfos(root)
	want := normalizePyPI(ref.Name)
	var scripts []string
	for _, info := range infos {
		base := strings.TrimSuffix(filepath.Base(info), ".dist-info")
		name, _, _ := strings.Cut(base, "-")
		if normalizePyPI(name) != want {
			continue
		}
		b, err := readIn(root, filepath.Join(info, "entry_points.txt"))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("%w: %s: %w", ErrNoEntry, ref.Spec, err)
		}
		scripts = append(scripts, consoleScripts(b)...)
	}
	slices.Sort(scripts)
	scripts = slices.Compact(scripts)
	short := ref.Name
	if ref.Bin != "" && !slices.Contains(scripts, ref.Bin) {
		// A script that the metadata does not list (data scripts of a wheel).
		script := filepath.Join(venvBin, ref.Bin)
		if fi, err := root.Stat(script); (err == nil && fi.Mode().IsRegular()) || isInterpreter(root, script) {
			return script, nil
		}
	}
	// The package's own name in the spellings that scripts use.
	preferred := short
	for _, c := range []string{ref.Name, strings.ReplaceAll(ref.Name, "_", "-"), strings.ReplaceAll(ref.Name, "-", "_")} {
		if slices.Contains(scripts, c) {
			preferred = c
			break
		}
	}
	name, err := chooseBin(ref, scripts, preferred)
	if err != nil {
		return "", err
	}
	return filepath.Join(venvBin, name), nil
}

// distInfos lists the metadata directories of the installed distributions.
func distInfos(root *os.Root) []string {
	lib := filepath.Join("venv", "lib")
	versions, _ := listIn(root, lib)
	var out []string
	for _, v := range versions {
		if !strings.HasPrefix(v, "python") {
			continue
		}
		site := filepath.Join(lib, v, "site-packages")
		names, _ := listIn(root, site)
		for _, n := range names {
			if strings.HasSuffix(n, ".dist-info") {
				out = append(out, filepath.Join(site, n))
			}
		}
	}
	return out
}

var interpreterName = regexp.MustCompile(`^python[0-9.]*$`)

// isInterpreter reports whether file is the interpreter of the virtual
// environment ("bin": "python"). It is a link to the image's Python, outside
// of the install directory, so it is started without being looked into.
func isInterpreter(root *os.Root, file string) bool {
	if !interpreterName.MatchString(filepath.Base(file)) {
		return false
	}
	fi, err := root.Lstat(file)
	return err == nil && fi.Mode()&fs.ModeSymlink != 0
}

// consoleScripts reads the names of [console_scripts] and [gui_scripts] from
// an entry_points.txt.
func consoleScripts(b []byte) []string {
	var out []string
	in := false
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "" || strings.HasPrefix(line, "#"):
		case strings.HasPrefix(line, "["):
			in = line == "[console_scripts]" || line == "[gui_scripts]"
		case in:
			if name, _, ok := strings.Cut(line, "="); ok {
				out = append(out, strings.TrimSpace(name))
			}
		}
	}
	return out
}

// launcher decides how to run a file: a native executable and a script with a
// "#!" line directly, a plain JavaScript file with node.
func launcher(root *os.Root, dir, rel string) (Entry, error) {
	file := filepath.Join(dir, rel)
	f, fi, err := openIn(root, rel)
	if err != nil {
		return Entry{}, fmt.Errorf("%w: %w", ErrNoEntry, err)
	}
	defer f.Close()
	head := make([]byte, 4)
	n, _ := f.Read(head)
	head = head[:n]
	executable := fi.Mode().Perm()&0o001 != 0 // the children run as "other"
	isJS := slices.Contains([]string{".js", ".mjs", ".cjs"}, filepath.Ext(file))
	switch {
	case bytes.HasPrefix(head, []byte("\x7fELF")) || bytes.HasPrefix(head, []byte("#!")):
		if executable {
			return Entry{Command: file}, nil
		}
		if isJS {
			return Entry{Command: "node", Args: []string{file}}, nil
		}
		return Entry{}, fmt.Errorf("%w: %s is not executable", ErrNoEntry, filepath.Base(file))
	case isJS:
		return Entry{Command: "node", Args: []string{file}}, nil
	}
	return Entry{}, fmt.Errorf("%w: %s is neither a native executable, a script with a #! line nor a JavaScript file", ErrNoEntry, filepath.Base(file))
}
