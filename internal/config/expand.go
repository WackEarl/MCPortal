package config

import (
	"errors"
	"fmt"
	"strings"
)

// errInvalidExpr does not repeat the expression: it may be part of a value.
var errInvalidExpr = errors.New("invalid ${...} expression")

// MissingVarError reports a ${VAR} reference without a value and without a
// default. It names the variable, never a value.
type MissingVarError struct {
	Name string
}

func (e *MissingVarError) Error() string {
	return fmt.Sprintf("environment variable %s is not set and has no default", e.Name)
}

// LookupFunc returns the value of an environment variable.
type LookupFunc func(name string) (string, bool)

// Expand replaces ${VAR} and ${VAR:-default} in s. "$${" produces a literal
// "${". Values are inserted once; they are not expanded again. A variable
// without a value and without a default is an error (*MissingVarError). A
// ${file:...} reference is an error here: only the fields that take one
// read files (see resolver).
func Expand(s string, lookup LookupFunc) (string, error) {
	return expand(s, lookup, nil)
}

// fileFunc returns the value of the secret file at a path. A nil fileFunc
// does not take ${file:...} references.
type fileFunc func(path string) (string, error)

// filePrefix starts the expression of a file reference: ${file:/secrets/x}.
const filePrefix = "file:"

func expand(s string, lookup LookupFunc, file fileFunc) (string, error) {
	if !strings.Contains(s, "${") {
		return s, nil
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		if strings.HasPrefix(s[i:], "$${") {
			b.WriteString("${")
			i += 3
			continue
		}
		if !strings.HasPrefix(s[i:], "${") {
			b.WriteByte(s[i])
			i++
			continue
		}
		end := strings.IndexByte(s[i+2:], '}')
		if end < 0 {
			return "", fmt.Errorf("unterminated ${ at offset %d", i)
		}
		expr := s[i+2 : i+2+end]
		if path, isFile := strings.CutPrefix(expr, filePrefix); isFile {
			v, err := expandFile(path, file)
			if err != nil {
				return "", err
			}
			b.WriteString(v)
			i += 2 + end + 1
			continue
		}
		name, def, hasDef := strings.Cut(expr, ":-")
		if !validVarName(name) {
			return "", errInvalidExpr
		}
		v, ok := lookup(name)
		switch {
		case ok && v != "":
			b.WriteString(v)
		case hasDef:
			b.WriteString(def)
		case ok:
			// Set but empty without a default: an empty value is what the
			// operator configured.
		default:
			return "", &MissingVarError{Name: name}
		}
		i += 2 + end + 1
	}
	return b.String(), nil
}

// expandFile is the value of ${file:path}. The errors never echo anything
// but a plain path (see FileSecretError).
func expandFile(path string, file fileFunc) (string, error) {
	switch {
	case file == nil:
		return "", errFileNotAllowed
	case strings.Contains(path, ":-"):
		return "", errFileDefault
	}
	return file(path)
}

// resolver expands the references of a config: ${VAR} from the environment
// and, in the fields that take them, ${file:...} from the secrets directory.
type resolver struct {
	lookup LookupFunc
	files  *secretReader
	// bot, if set, replaces the ${bot.…} references before anything else.
	bot func(botRef) (string, error)
	// dryDir, if set, makes a ${file:...} reference a check of its path below
	// this directory and a stand-in value: no file is read (files is nil).
	dryDir string
}

// expand expands s. allowFile says whether the field takes ${file:...}:
// only env and headers of a server and secret and headers of an event
// receiver do. command, args and url are visible in the process list and
// in logs, and a secret does not belong there.
func (r *resolver) expand(s string, allowFile bool) (string, error) {
	if r.bot != nil {
		var err error
		if s, err = walkBot(s, r.bot); err != nil {
			return "", err
		}
	}
	if allowFile && r.dryDir != "" {
		return expand(s, r.lookup, func(path string) (string, error) {
			if err := checkSecretPath(r.dryDir, path); err != nil {
				return "", err
			}
			return dummyValue, nil
		})
	}
	if allowFile {
		return expand(s, r.lookup, r.files.value)
	}
	return expand(s, r.lookup, nil)
}

// safeExpandError returns err if its text is safe to show (a missing
// variable, a problem of a secret file, a ${file:...} where none is
// allowed) and a fixed text for anything else, as an invalid name may be a
// value that was typed in the wrong place.
func safeExpandError(err error) error {
	if mv, ok := errors.AsType[*MissingVarError](err); ok {
		return mv
	}
	if fe, ok := errors.AsType[*FileSecretError](err); ok {
		return fe
	}
	if errors.Is(err, errFileNotAllowed) || errors.Is(err, errFileDefault) {
		return err
	}
	return errInvalidExpr
}

func validVarName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		switch {
		case r == '_', r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}
