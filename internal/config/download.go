package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/WackEarl/mcportal/internal/argrules"
)

// Limits and defaults of the settings of a download server.
const (
	MaxDownloadHosts       = 64
	MaxDownloadDirectories = 16
	// DefaultDownloadMB and MaxDownloadMB are sizes of one file in MiB.
	DefaultDownloadMB      = 100
	MaxDownloadMB          = 4096
	DefaultDownloadMinutes = 15
	MaxDownloadMinutes     = 120
)

// Download holds the settings of a server of type "download", which MCPortal
// runs itself: it loads files from the hosts into the directories.
type Download struct {
	// Hosts are the names that files may come from; "*" stands for one or more
	// characters inside one label.
	Hosts []string
	// Directories are the clean, absolute paths that files may be written to.
	Directories []string
	// MaxMB is the largest file in MiB.
	MaxMB int
	// TimeoutMinutes is the longest time that one download may take.
	TimeoutMinutes int
}

// downloadFields are the fields that only make sense for type "download".
var downloadFields = []string{"hosts", "directories", "maxMB", "timeoutMinutes"}

// downloadServerFields are the other fields that a download server may have.
var downloadServerFields = []string{
	"type", "description", "idleMinutes", "allowTools", "denyTools", "unlock", "rateLimit", "pinTools", "secretScan", "redactResults",
	"omitResultFields",
}

// parseDownload reads the settings of a download server. The type is new, so a
// field that it does not know is an error and not a warning: a misspelt "maxMB"
// must not leave the server with the default.
func parseDownload(fields map[string]json.RawMessage, o *secretOptions) (*Download, error) {
	for _, k := range slices.Sorted(maps.Keys(fields)) {
		if !slices.Contains(downloadFields, k) && !slices.Contains(downloadServerFields, k) {
			return nil, fmt.Errorf("field %q is not supported for type \"download\"", k)
		}
	}
	d := &Download{MaxMB: DefaultDownloadMB, TimeoutMinutes: DefaultDownloadMinutes}
	var err error
	if d.Hosts, err = stringList(fields, "hosts", MaxDownloadHosts); err != nil {
		return nil, err
	}
	for _, h := range d.Hosts {
		if !validHostPattern(h) {
			return nil, errors.New("\"hosts\" must list host names in lower case like \"downloads.example.com\" or \"cdn*.example.net\": no address, port or path, and no \"*\" in the last two labels")
		}
	}
	if d.Directories, err = stringList(fields, "directories", MaxDownloadDirectories); err != nil {
		return nil, err
	}
	for i, dir := range d.Directories {
		if d.Directories[i], err = checkDownloadDir(dir, o.protected); err != nil {
			return nil, err
		}
	}
	if err := downloadInt(fields, "maxMB", &d.MaxMB, MaxDownloadMB); err != nil {
		return nil, err
	}
	if err := downloadInt(fields, "timeoutMinutes", &d.TimeoutMinutes, MaxDownloadMinutes); err != nil {
		return nil, err
	}
	return d, nil
}

// stringList reads a required list of 1 to limit strings.
func stringList(fields map[string]json.RawMessage, key string, limit int) ([]string, error) {
	var list []string
	if err := json.Unmarshal(fields[key], &list); err != nil || len(list) == 0 || len(list) > limit {
		return nil, fmt.Errorf("a download server needs %q, a list of 1 to %d strings", key, limit)
	}
	return list, nil
}

// downloadInt reads an optional integer from 1 to limit; dst keeps its value
// without the field.
func downloadInt(fields map[string]json.RawMessage, key string, dst *int, limit int) error {
	raw, ok := fields[key]
	if !ok {
		return nil
	}
	var n *int // null is no integer
	if err := json.Unmarshal(raw, &n); err != nil || n == nil || *n < 1 || *n > limit {
		return fmt.Errorf("%q must be an integer from 1 to %d", key, limit)
	}
	*dst = *n
	return nil
}

var (
	hostLabel    = regexp.MustCompile(`^[a-z0-9*](?:[a-z0-9*-]{0,61}[a-z0-9*])?$`)
	numericLabel = regexp.MustCompile(`^(?:[0-9]+|0x[0-9a-f]*)$`)
)

// validHostPattern reports whether h is a host name of at least two labels, with
// "*" only before the last two. A last label that is a number makes an IP
// address (also 127.1 and 0x7f.1), not a name.
func validHostPattern(h string) bool {
	labels := strings.Split(h, ".")
	if len(h) > 253 || len(labels) < 2 {
		return false
	}
	for i, l := range labels {
		if !hostLabel.MatchString(l) || i >= len(labels)-2 && strings.Contains(l, "*") {
			return false
		}
	}
	return !numericLabel.MatchString(labels[len(labels)-1])
}

// checkDownloadDir returns the clean form of a directory that files may be
// written to. It must not hold, or be in, a directory that belongs to MCPortal
// or to the system: neither by its name nor through a symbolic link.
func checkDownloadDir(dir string, protected []string) (string, error) {
	clean, ok := argrules.CleanPath(dir)
	if !ok || slices.Contains(strings.Split(dir, "/"), "..") || strings.Contains(dir, "${") {
		return "", errors.New("\"directories\" must list absolute paths without \"..\" and without references like ${VAR}")
	}
	if clean == "/" {
		return "", errors.New("\"directories\" must not list \"/\"")
	}
	resolved := resolvePath(clean)
	for _, p := range slices.Concat([]string{"/proc", "/sys", "/dev"}, protected) {
		for _, a := range []string{clean, resolved} {
			for _, b := range []string{p, resolvePath(p)} {
				if argrules.Under(a, b) || argrules.Under(b, a) {
					return "", fmt.Errorf("directory %q overlaps with %s, which files must not be loaded into", clean, p)
				}
			}
		}
	}
	return clean, nil
}

// resolvePath resolves the symbolic links of the part of p that exists. p is
// clean and absolute.
func resolvePath(p string) string {
	rest := ""
	for dir := p; ; dir = filepath.Dir(dir) {
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(resolved, rest)
		}
		if dir == "/" {
			return p
		}
		rest = filepath.Join(filepath.Base(dir), rest)
	}
}

// WithProtectedDirs names directories of MCPortal that a download server must
// not write to.
func WithProtectedDirs(dirs ...string) Option {
	return func(o *secretOptions) {
		for _, d := range dirs {
			if d == "" {
				continue
			}
			// Abs fails only without a working directory; the cleaned path then
			// matches nothing that is absolute, like the relative path itself.
			if abs, err := filepath.Abs(d); err == nil {
				d = abs
			}
			o.protected = append(o.protected, d)
		}
	}
}

// protectConfig adds the directory of the config file that is loaded, which need
// not be the one of the settings (--config), and if the file is a symbolic link
// the directory that it is really in.
func protectConfig(path string, opts []Option) []Option {
	dirs := []string{filepath.Dir(path)}
	if target, err := filepath.EvalSymlinks(path); err == nil {
		dirs = append(dirs, filepath.Dir(target))
	}
	return append(slices.Clone(opts), WithProtectedDirs(dirs...))
}

func downloadEqual(a, b *Download) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.MaxMB == b.MaxMB && a.TimeoutMinutes == b.TimeoutMinutes && slices.Equal(a.Hosts, b.Hosts) && slices.Equal(a.Directories, b.Directories)
}
