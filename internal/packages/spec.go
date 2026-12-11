// Package packages installs the packages of stdio servers once into a
// persistent directory, from fixed versions and a lock file, so that a server
// starts from files on disk instead of fetching with npx or uvx on every
// start.
package packages

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Ecosystem is where a package comes from.
type Ecosystem string

// Supported ecosystems.
const (
	NPM  Ecosystem = "npm"
	PyPI Ecosystem = "pypi"
)

// Spec is a package at one exact version.
type Spec struct {
	Ecosystem Ecosystem
	Name      string
	Version   string
}

var (
	// npmName follows npm's naming rules: lower case, an optional @scope/.
	npmName = regexp.MustCompile(`^(?:@[a-z0-9][a-z0-9._~-]{0,213}/)?[a-z0-9][a-z0-9._~-]{0,213}$`)
	// npmVersion is a semantic version with an optional pre-release part;
	// ranges, tags and build metadata are refused.
	npmVersion = regexp.MustCompile(`^(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)
	// pypiName is a distribution name as in PEP 508.
	pypiName = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9._-]{0,212}[A-Za-z0-9])?$`)
	// pypiVersion is a plain PEP 440 version: release, pre-release,
	// post-release and dev parts; no epoch, no local version, no wildcard.
	pypiVersion = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)*(?:(?:a|b|rc)[0-9]+)?(?:\.post[0-9]+)?(?:\.dev[0-9]+)?$`)
)

// ErrInvalidSpec is returned for a package that is not written as
// "npm:<name>@<version>" or "pypi:<name>==<version>".
var ErrInvalidSpec = errors.New("invalid package")

// ParseSpec parses "npm:<name>@<version>" and "pypi:<name>==<version>". The
// version must be exact: a range, a tag such as "latest" or no version at
// all is refused, because the point is that the same files run every time.
func ParseSpec(s string) (Spec, error) {
	eco, rest, ok := strings.Cut(s, ":")
	if !ok {
		return Spec{}, fmt.Errorf("%w: want npm:<name>@<version> or pypi:<name>==<version>", ErrInvalidSpec)
	}
	switch Ecosystem(eco) {
	case NPM:
		// The scope's @ is the first character; the version follows the last @.
		at := strings.LastIndexByte(rest, '@')
		if at <= 0 {
			return Spec{}, fmt.Errorf("%w: npm package needs an exact version: npm:<name>@<version>", ErrInvalidSpec)
		}
		sp := Spec{Ecosystem: NPM, Name: rest[:at], Version: rest[at+1:]}
		if !npmName.MatchString(sp.Name) {
			return Spec{}, fmt.Errorf("%w: %q is not a valid npm package name", ErrInvalidSpec, sp.Name)
		}
		if !npmVersion.MatchString(sp.Version) {
			return Spec{}, fmt.Errorf("%w: %q is not an exact version (x.y.z); ranges and tags such as latest are not accepted", ErrInvalidSpec, sp.Version)
		}
		return sp, nil
	case PyPI:
		name, version, ok := strings.Cut(rest, "==")
		if !ok {
			return Spec{}, fmt.Errorf("%w: pypi package needs an exact version: pypi:<name>==<version>", ErrInvalidSpec)
		}
		if !pypiName.MatchString(name) {
			return Spec{}, fmt.Errorf("%w: %q is not a valid PyPI package name", ErrInvalidSpec, name)
		}
		if !pypiVersion.MatchString(version) {
			return Spec{}, fmt.Errorf("%w: %q is not an exact version; ranges, wildcards and local versions are not accepted", ErrInvalidSpec, version)
		}
		return Spec{Ecosystem: PyPI, Name: name, Version: version}, nil
	default:
		return Spec{}, fmt.Errorf("%w: unknown source %q (use npm: or pypi:)", ErrInvalidSpec, eco)
	}
}

// String returns the form that ParseSpec accepts.
func (s Spec) String() string {
	if s.Ecosystem == PyPI {
		return "pypi:" + s.Name + "==" + s.Version
	}
	return "npm:" + s.Name + "@" + s.Version
}

// WithVersion returns the spec at another version.
func (s Spec) WithVersion(version string) Spec {
	s.Version = version
	return s
}

// Ref is a package as a server uses it.
type Ref struct {
	Spec
	// Bin names the executable when the package offers several. Empty: the
	// one named like the package, or the only one.
	Bin string
	// Python is the interpreter of a PyPI package ("3.12"); empty means the
	// manager's default.
	Python string
}

var pypiSeparators = regexp.MustCompile(`[-_.]+`)

// normalizePyPI turns a PyPI name into the form that wheel file names and
// installed metadata use: lower case, runs of "-", "_" and "." as one "_".
func normalizePyPI(name string) string {
	return strings.ToLower(pypiSeparators.ReplaceAllString(name, "_"))
}
