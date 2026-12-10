package config

import (
	"fmt"
	"strings"
)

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
// without a value and without a default is an error (*MissingVarError).
func Expand(s string, lookup LookupFunc) (string, error) {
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
		name, def, hasDef := strings.Cut(expr, ":-")
		if !validVarName(name) {
			return "", fmt.Errorf("invalid variable name %q", name)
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
